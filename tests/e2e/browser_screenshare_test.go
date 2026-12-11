//go:build e2e && linux

package e2e

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/google/uuid"
	lkcodec "github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// The recorder's livekit.go videoJitterLatency. Its jitter buffer drops
	// a frame still incomplete this long after its first packet. The track
	// buffer then asks for a key frame (packet_drop).
	videoJitterLatency = 2 * time.Second
	// A frame is slow when its jitter buffer sample takes this long (see
	// assertScreenFramesWritten). The read loop hands a packet to the jitter
	// buffer up to readToArrival after the trace reads it, later on a loaded
	// runner under -race. The buffer's timer can only fire late. 200 ms is a
	// chosen margin for that, 40 times readToArrival, not a derived bound.
	slowFrameSpan = videoJitterLatency - 200*time.Millisecond
)

// TestBrowserH264ScreenShare publishes a 1920x1080 canvas from Chromium as
// BBB's client publishes a screen share in H.264. The canvas shows a slide,
// a code editor or a web page, a new one every 1.5 s for 21 s. Both layers
// encode about 5 fps (see publishScreenCanvas in runner.mjs). Midway a
// viewer joins, and LiveKit asks Chromium for a key frame, which the
// recorder gets too.
//
// A key frame of a full screen spans far more FU-A packets than a camera's,
// and Chromium's pacer takes hundreds of ms to send it. How long depends on
// how fast Chromium's bandwidth estimate rises, not on the layer LiveKit
// forwards. In a typical run the slowest key frame takes about 0.6 to
// 0.95 s. In a first run on a cold host, key frames have taken up to about
// 1.9 s, close to the jitter buffer's 2 s.
//
// The jitter buffer drops a frame that takes longer, a known limit.
// assertScreenFramesWritten checks the file by the buffer's rules. So the
// test fails if the recorder's videoJitterLatency drops below the run's
// slowest key frame. A latency between that and slowFrameSpan passes a
// typical run.
//
// The .mkv file must have the screen's size, and pass the oracle's H.264
// checks and ffmpeg's, as in TestH264ClipDecodes.
func TestBrowserH264ScreenShare(t *testing.T) {
	RequireBrowser(t)

	checkBrowserScreenShare(t, corpus.CodecH264, "")
}

// checkBrowserScreenShare runs TestBrowserH264ScreenShare's scenario, with its
// checks, on a screen share in codec with livekit-client's scalabilityMode.
func checkBrowserScreenShare(t *testing.T, codec corpus.Codec, scalabilityMode string) {
	const (
		width, height = 1920, 1080
		// A new screen this often, as a presenter moves through slides and
		// windows.
		showEvery = 1500 * time.Millisecond
		screens   = 14
		// The viewer joins after this many screens, 9 s into the
		// recording.
		viewerAfter = 6
		// lksdk calls OnTrackSubscribed on the viewer's first packet, after
		// ICE and DTLS (0.1-0.3 s on loopback). That packet is padding LiveKit
		// sends until the key frame arrives. 10 s leaves room for a slow
		// runner.
		viewerSubscribeWithin = 10 * time.Second
		// After the subscription, how long the test waits for Chromium to
		// count the viewer's PLI. Chromium sent the key frame after the PLI,
		// but the page reads the count through getStats, which can lag by a
		// few hundred ms.
		viewerPLIWithin = time.Second
		// Frames read but not written at stop, as in the baseline.
		stopTailFrames = 1
	)

	s := NewStack(t, StackOptions{RecorderConfig: fullTracePayloads(t)})
	mime := "video/" + string(codec)
	room := "e2e-browser-screen-" + uuid.NewString()[:8]
	peer := s.NewBrowser().JoinAsBBB(room, "e2e-presenter")
	screen := peer.PublishBBBScreenCanvas("screenshare", width, height, string(codec), scalabilityMode)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	listed, err := s.LiveKit.listedTracks(ctx, room, peer.Identity)
	require.NoError(t, err)
	require.Contains(t, listed, screen.SID)
	assert.Equal(t, livekit.TrackSource_SCREEN_SHARE, listed[screen.SID].Source, "the source LiveKit lists")
	require.Equal(t, []string{mime, "video/vp8"}, publicationCodecs(listed[screen.SID]), "the codecs LiveKit lists")
	// Without scalabilityMode, LiveKit takes VP9 and AV1 for one SVC stream.
	mode := livekit.VideoLayer_ONE_SPATIAL_LAYER_PER_STREAM
	if (codec == corpus.CodecVP9 || codec == corpus.CodecAV1) && scalabilityMode == "" {
		mode = livekit.VideoLayer_MULTIPLE_SPATIAL_LAYERS_PER_STREAM
	}
	assert.Equal(t, mode, listed[screen.SID].Codecs[0].VideoLayerMode, "the layer mode LiveKit lists")

	// livekit-client signals bbbScreenPresets as q and h, at the capture's
	// size: both presets are larger.
	layers := []*livekit.VideoLayer{
		{Quality: livekit.VideoQuality_LOW, Width: width, Height: height, Bitrate: uint32(bbbScreenPresets[0].MaxBitrate)},
		{Quality: livekit.VideoQuality_MEDIUM, Width: width, Height: height, Bitrate: uint32(bbbScreenPresets[1].MaxBitrate)},
	}
	assert.Equal(t, layerSizes(layers), layerSizes(listedLayers(ctx, t, s.LiveKit, room, screen.SID, mime)),
		"the %s layers LiveKit lists", mime)

	// LiveKit can ask either layer for a key frame. The count does not tell
	// which subscriber a request is for, so any request passes the check.
	plis := func() int {
		n := 0
		for _, st := range peer.SenderStats(screen.SID) {
			n += st.PLICount
		}

		return n
	}

	rec := record(ctx, t, s, room, screen.SID)
	assert.Equal(t, []string{mime}, rec.Codecs, "startRecordingResponse codecs")

	next := time.Now()
	for scene := 1; scene <= screens; scene++ {
		next = next.Add(showEvery)
		time.Sleep(time.Until(next))
		peer.DrawScreen(scene)

		if scene != viewerAfter {
			continue
		}

		before, joined := plis(), time.Now()
		subscribed := joinViewer(t, s, room, "e2e-viewer", screen.SID)
		select {
		case <-subscribed:
			t.Logf("viewer: subscribed %v after joining", time.Since(joined))
			// Polled on the test's goroutine, as SenderStats needs.
			deadline := time.Now().Add(viewerPLIWithin)
			for plis() <= before && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			assert.Greater(t, plis(), before,
				"key frame requests to Chromium, on either layer, from the viewer's join to %v after its subscription", viewerPLIWithin)
		case <-time.After(viewerSubscribeWithin):
			assert.Fail(t, "the viewer did not subscribe to the screen share, so it asked for no key frame",
				"within %v", viewerSubscribeWithin)
		}
	}
	// Let the last screen's key frame arrive. At the stop, the readers flush
	// the jitter buffer before the writer closes. So a frame complete by then
	// is written, and an incomplete one is not required.
	time.Sleep(time.Until(next.Add(videoJitterLatency)))

	_, err = s.Driver.StopAndWait(ctx, rec.SessionID)
	require.NoError(t, err)

	sent := false
	for rid, st := range peer.SenderStats(screen.SID) {
		t.Logf("sender %q: %s by %s, %d packets, %d PLIs", rid, st.Codec, st.EncoderImplementation, st.PacketsSent, st.PLICount)
		if st.PacketsSent > 0 {
			sent = true
			assert.True(t, strings.EqualFold(mime, st.Codec), "sender %q codec %s", rid, st.Codec)
		}
	}
	assert.True(t, sent, "Chromium sent the screen")

	out := ReadOutput(t, rec, screen.SID)
	webm := out.WebM
	t.Logf("%s: blocks=%d keyFrames=%d size=%dx%d pts=[%d,%d] maxGap=%dms repeatedPTS=%d; trace: frames=%d plis=%v",
		codec, webm.Blocks, codecKeyFrames(t, webm), webm.Width, webm.Height, webm.FirstPTS, webm.LastPTS, webm.MaxGapMs,
		len(webm.DuplicatePTS), out.ReadFrames, out.PLIs)

	checkTrackCodec(t, codec, webm)
	assert.Equal(t, fmt.Sprintf("%dx%d", width, height), fmt.Sprintf("%dx%d", webm.Width, webm.Height), "the track's size")
	// Not CheckNoDuplicatePTS: LiveKit can switch the recorder's layer, and
	// two layers' frames of one capture can then share a PTS.
	assert.NoError(t, webm.CheckMonotonic())

	assertScreenFramesWritten(t, out, stopTailFrames)

	require.GreaterOrEqual(t, len(webm.PTS), 2, "blocks")
	last := time.Duration(webm.PTS[len(webm.PTS)-1]-webm.PTS[len(webm.PTS)-2]) * time.Millisecond
	span := time.Duration(webm.LastPTS-webm.FirstPTS)*time.Millisecond + last
	t.Run("ffmpeg", func(t *testing.T) {
		checkDecodes(t, rec.Path, webm.Blocks, span, time.Duration(webm.MaxGapMs)*time.Millisecond)
	})
}

// joinViewer joins room as a subscriber of every track, and reads what it
// gets. It takes lksdk's default codecs, H.264 and VP9 among them, as a
// browser does, so LiveKit keeps sending the screen share's codec (see
// TestH264CodecRegressionStopsAsClosed). The channel it returns closes when
// it subscribes to the track sid. It leaves when the test ends.
func joinViewer(t *testing.T, s *Stack, room, identity, sid string) <-chan struct{} {
	t.Helper()

	subscribed := make(chan struct{})
	var once sync.Once
	viewer, err := lksdk.ConnectToRoomWithToken(s.LiveKit.URL, s.LiveKit.Token(t, room, identity, nil),
		&lksdk.RoomCallback{ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed: func(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, _ *lksdk.RemoteParticipant) {
				if pub.SID() == sid {
					once.Do(func() { close(subscribed) })
				}
				go func() {
					for {
						if _, _, err := track.ReadRTP(); err != nil {
							return
						}
					}
				}()
			},
		}},
		lksdk.WithAutoSubscribe(true))
	require.NoError(t, err)
	t.Cleanup(viewer.Disconnect)

	return subscribed
}

// screenFrame is an H.264 or VP9 frame, or an AV1 temporal unit, in a trace.
type screenFrame struct {
	TS      uint32
	Packets int
	Bytes   int
	// Key reports that its first packet starts a key frame, by LiveKit's own
	// test: in H.264, that packet starts with an SPS.
	Key bool
	// Complete reports that its first packet can start a sample (see
	// screenFramesRead), and that every packet from it to the marker was
	// read.
	Complete bool
	// Span is the time from its first packet read to its last. The jitter
	// buffer drops the frame when Span reaches its latency.
	Span time.Duration
	// SampleSpan is the time from the first read of the jitter buffer
	// sample that the frame ends to the frame's last read. It is longer than
	// Span after a cut frame (see screenFramesRead). The buffer asks for a
	// key frame when SampleSpan reaches its latency.
	SampleSpan time.Duration
}

// paddingInFirstFrame returns the sequence numbers of the padding between
// tr's first media packet and its first marker.
//
// The jitter buffer drops padding until its first sample, so this padding
// leaves a gap in the first frame. The buffer drops that frame after its
// latency, and asks for a key frame.
func paddingInFirstFrame(tr *corpus.Trace) map[uint16]bool {
	var first, marker uint16
	media, marked := false, false
	for _, r := range tr.Records {
		if r.T != corpus.RecordRTP || r.Pad || marked {
			continue
		}
		if !media || int16(r.Seq-first) < 0 {
			first, media = r.Seq, true
		}
		marker, marked = r.Seq, r.M
	}

	inside := map[uint16]bool{}
	for _, r := range tr.Records {
		if r.T == corpus.RecordRTP && r.Pad && int16(r.Seq-first) > 0 && int16(r.Seq-marker) < 0 {
			inside[r.Seq] = true
		}
	}

	return inside
}

// screenFramesRead returns the frames of tr in the order of their first
// reads. A packet read again, e.g. over RTX, counts at its first read.
//
// The samples follow the vendored jitter buffer
// (third_party/media-sdk/jitter). A sample's first packet starts a NAL unit,
// a VP9 frame or an OBU. The sample runs to the next marker, with no sequence
// gap (isComplete). The buffer counts its latency from that first packet
// (popReady).
//
// LiveKit cuts a frame at a layer switch, and sends the new layer's key
// frame right after it with no sequence gap. The cut frame has no marker,
// so its sample ends with the key frame. Several cut frames in a row make
// one sample.
//
// Once the latency passes, the buffer drops the cut frames' packets, each
// when it has waited the latency, and asks for a key frame
// (dropIncomplete). The key frame waits from its own first packet, so only
// its Span decides whether the buffer drops it.
//
// LiveKit 1.13.5 to 1.13.9 give padding a payload, which the buffer also
// takes as a NAL unit, or an OBU, with no marker. Padding read before any
// media never reaches a sample, and padding inside the first frame leaves a
// gap there (see paddingInFirstFrame). The test takes other padding from the
// first media read on, which can only lengthen a sample.
//
// In VP9 such padding starts no frame. The buffer holds the frame behind it
// for the latency, then drops the padding and asks for a key frame.
//
// Padding with no payload is a sample of its own (paddingDepacketizer in
// trackbuffer.go).
func screenFramesRead(t *testing.T, tr *corpus.Trace) []screenFrame {
	t.Helper()

	var startsSample, startsKeyFrame func(payload []byte) bool
	var padHold time.Duration
	switch tr.Header.Codec {
	case corpus.CodecH264:
		startsSample, startsKeyFrame = (&codecs.H264Packet{}).IsPartitionHead, lkcodec.IsH264KeyFrame
	case corpus.CodecVP9:
		startsSample = (&codecs.VP9Packet{}).IsPartitionHead
		startsKeyFrame = func(payload []byte) bool { return lkcodec.IsVP9KeyFrame(nil, payload) }
		padHold = videoJitterLatency
	case corpus.CodecAV1:
		startsSample, startsKeyFrame = (&codecs.AV1Depacketizer{}).IsPartitionHead, lkcodec.IsAV1KeyFrame
	default:
		require.FailNow(t, "no frame starts", "codec %q", tr.Header.Codec)
	}

	type frameReads struct {
		first, last int64  // µs
		head, tail  uint16 // the lowest and highest sequence numbers read
		marker      uint16
		marked      bool
		headPay     []byte
		lens        map[uint16]int // payload length by sequence number
	}

	dropped := paddingInFirstFrame(tr)
	read := map[uint16]bool{} // media, and padding outside the first frame
	var order []uint32
	frames := map[uint32]*frameReads{}
	pads := map[uint16]int64{} // the reads of padding with a payload, by sequence number
	for _, r := range tr.Records {
		if r.T != corpus.RecordRTP || read[r.Seq] || dropped[r.Seq] {
			continue
		}
		read[r.Seq] = true
		if r.Pad {
			if len(r.Pay) > 0 && len(order) > 0 {
				pads[r.Seq] = r.AtUs - padHold.Microseconds()
			}

			continue
		}

		f := frames[r.TS]
		if f == nil {
			f = &frameReads{first: r.AtUs, last: r.AtUs, head: r.Seq, tail: r.Seq, headPay: r.Pay, lens: map[uint16]int{}}
			frames[r.TS] = f
			order = append(order, r.TS)
		}
		f.first, f.last = min(f.first, r.AtUs), max(f.last, r.AtUs)
		f.lens[r.Seq] = r.PLen
		if int16(r.Seq-f.head) < 0 {
			f.head, f.headPay = r.Seq, r.Pay
		}
		if int16(r.Seq-f.tail) > 0 {
			f.tail = r.Seq
		}
		if r.M {
			f.marker, f.marked = r.Seq, true
		}
	}

	// readUpTo reports whether f's first packet starts a sample, and every
	// packet from it to last was read.
	readUpTo := func(f *frameReads, last uint16) bool {
		if !startsSample(f.headPay) {
			return false
		}
		for seq := f.head; seq != last; seq++ {
			if !read[seq] {
				return false
			}
		}

		return true
	}
	cut := map[uint16]*frameReads{} // by the last packet read
	for _, f := range frames {
		if !f.marked && readUpTo(f, f.tail) {
			cut[f.tail] = f
		}
	}
	// sampleFirst returns the first read of the sample that ends with the
	// frame whose first packet is head, and whose first read is first.
	sampleFirst := func(head uint16, first int64) int64 {
		for {
			if at, ok := pads[head-1]; ok {
				first, head = min(first, at), head-1
			} else if c := cut[head-1]; c != nil {
				first, head = min(first, c.first), c.head
			} else {
				return first
			}
		}
	}

	out := make([]screenFrame, 0, len(order))
	for _, ts := range order {
		f := frames[ts]
		sf := screenFrame{
			TS: ts, Packets: len(f.lens), Key: startsKeyFrame(f.headPay),
			Complete:   f.marked && readUpTo(f, f.marker),
			Span:       time.Duration(f.last-f.first) * time.Microsecond,
			SampleSpan: time.Duration(f.last-sampleFirst(f.head, f.first)) * time.Microsecond,
		}
		for _, n := range f.lens {
			sf.Bytes += n
		}
		out = append(out, sf)
	}

	return out
}

// TestScreenFrameSamples checks the samples screenFramesRead finds on a
// synthetic trace. It runs without a browser.
func TestScreenFrameSamples(t *testing.T) {
	for _, c := range []struct {
		codec                             corpus.Codec
		keyStart, keyEnd, delta, cutDelta []byte
		afterPadding                      time.Duration // the sample of the frame after padding with a payload
	}{
		{corpus.CodecH264, []byte{0x67, 0x42}, []byte{0x65, 0x88}, []byte{0x41, 0x9a}, []byte{0x7c, 0x85}, 50 * time.Millisecond},
		{corpus.CodecVP9, []byte{0x08, 0x82}, []byte{0x04, 0x00}, []byte{0x4c, 0x86}, []byte{0x48, 0x86}, videoJitterLatency + 50*time.Millisecond},
		{corpus.CodecAV1, []byte{0x68, 0x01, 0x08, 0x30, 0x10}, []byte{0x90, 0x00}, []byte{0x10, 0x30, 0x30}, []byte{0x50, 0x30, 0x30}, 50 * time.Millisecond},
	} {
		t.Run(string(c.codec), func(t *testing.T) {
			var records []corpus.Record
			add := func(atMs int64, seq uint16, ts uint32, marker, pad bool, pay ...byte) {
				records = append(records, corpus.Record{
					T: corpus.RecordRTP, AtUs: atMs * 1000, Seq: seq, TS: ts, M: marker, Pad: pad, PLen: len(pay), Pay: pay,
				})
			}
			padding := make([]byte, 255)

			add(0, 1, 900, false, true, padding...)
			add(100, 2, 1000, false, false, c.keyStart...)
			add(150, 3, 1000, true, false, c.keyEnd...)
			// Two cut frames, then a key frame.
			add(200, 4, 2000, false, false, c.cutDelta...)
			add(250, 5, 2001, false, false, c.cutDelta...)
			add(300, 6, 2002, false, false, c.keyStart...)
			add(700, 7, 2002, true, false, c.keyEnd...)
			add(800, 8, 2002, false, true, padding...)
			add(850, 9, 3000, true, false, c.delta...)
			add(900, 10, 3000, false, true)
			add(950, 11, 4000, true, false, c.delta...)
			// A cut frame, then a sequence gap: 13 is never read.
			add(1000, 12, 5000, false, false, c.cutDelta...)
			add(1100, 14, 6000, true, false, c.delta...)

			samples := map[uint32]time.Duration{}
			var keys []uint32
			for _, f := range screenFramesRead(t, &corpus.Trace{Header: corpus.Header{Codec: c.codec}, Records: records}) {
				if f.Complete {
					samples[f.TS] = f.SampleSpan
				}
				if f.Key {
					keys = append(keys, f.TS)
				}
				if f.TS == 2002 {
					assert.Equal(t, 400*time.Millisecond, f.Span, "the key frame's own span")
				}
			}
			assert.Equal(t, map[uint32]time.Duration{
				1000: 50 * time.Millisecond, 2002: 500 * time.Millisecond, 3000: c.afterPadding, 4000: 0, 6000: 0,
			}, samples, "the sample spans of the complete frames")
			assert.Equal(t, []uint32{1000, 2002}, keys, "the key frames")

			// Padding before, inside and after the first frame.
			records = []corpus.Record{{T: corpus.RecordPLI}}
			add(0, 1, 900, false, true)
			add(50, 2, 900, false, true)
			// 4 and 5 are read before 3, and 7 after 8.
			add(90, 4, 1000, false, true)
			add(95, 5, 1000, false, false, c.keyEnd...)
			add(100, 3, 1000, false, false, c.keyStart...)
			add(120, 6, 1000, false, true, padding...)
			add(150, 8, 1000, true, false, c.keyEnd...)
			add(160, 7, 1000, false, true)
			add(200, 9, 1000, false, true)
			add(300, 10, 2000, false, false, c.keyStart...)
			add(350, 11, 2000, true, false, c.keyEnd...)

			tr := &corpus.Trace{Header: corpus.Header{Codec: c.codec}, Records: records}
			assert.Equal(t, map[uint16]bool{4: true, 6: true, 7: true}, paddingInFirstFrame(tr), "the padding inside the first frame")
			complete := map[uint32]bool{}
			for _, f := range screenFramesRead(t, tr) {
				complete[f.TS] = f.Complete
			}
			assert.Equal(t, map[uint32]bool{1000: false, 2000: true}, complete, "the complete frames")
		})
	}
}

// assertScreenFramesWritten checks the frames of out's trace, which must
// hold whole payloads (fullTracePayloads), against its file.
//
// A complete frame is slow when its SampleSpan is slowFrameSpan or more.
// Only a slow frame, or padding in the first frame, may make the recorder
// send a packet_drop request. A slow frame may be missing from the file.
//
// The file must hold every complete key frame whose own Span is under
// slowFrameSpan, from the first one read. This includes a slow key frame,
// as the jitter buffer then drops only the cut frames before it.
//
// As in TestBrowserH264Camera, at most stopTailFrames frames read may be
// missing from the file. The bound leaves out the frames the recorder
// cannot write:
//   - frames read before the first complete key frame;
//   - incomplete frames, e.g. one cut at a layer switch;
//   - a missing slow frame, and the frames after it until the next key
//     frame.
func assertScreenFramesWritten(t *testing.T, out *Output, stopTailFrames int) {
	t.Helper()

	written := map[uint32]bool{}
	for _, b := range pairBlocks(t, out, readFrames(t, out.Trace)) {
		written[b.Frame.TS] = true
	}

	var complete, slow, required, unwritable int
	var slowest time.Duration
	var missing []string
	started, dropped := false, false
	for _, f := range screenFramesRead(t, out.Trace) {
		isSlow := f.Complete && f.SampleSpan >= slowFrameSpan
		if f.Complete {
			complete, slowest = complete+1, max(slowest, f.SampleSpan)
		}
		if isSlow {
			slow++
		}
		if f.Key || isSlow {
			note := ""
			if isSlow {
				note = " (slow)"
			}
			t.Logf("frame ts=%d key=%v: %d bytes in %d packets, arrived over %v, its sample over %v; complete=%v written=%v%s",
				f.TS, f.Key, f.Bytes, f.Packets, f.Span, f.SampleSpan, f.Complete, written[f.TS], note)
		}

		switch {
		case f.Key && f.Complete && f.Span < slowFrameSpan:
			started, required, dropped = true, required+1, false
			if !written[f.TS] {
				missing = append(missing, fmt.Sprintf("ts=%d (%d packets over %v)", f.TS, f.Packets, f.Span))
			}
		case isSlow:
			started, dropped = started || f.Key, !written[f.TS]
			if dropped {
				unwritable++
			}
		case !started, !f.Complete, dropped:
			unwritable++
		}
	}

	t.Logf("frames: %d read, %d complete, %d slow, %d written, %d unwritable; key frames: %d required, %d missing; "+
		"the slowest sample arrived over %v",
		out.ReadFrames, complete, slow, out.WebM.Blocks, unwritable, required, len(missing), slowest)
	assert.Positive(t, required, "complete key frames that arrived within %v", slowFrameSpan)
	assert.Empty(t, missing, "complete key frames that arrived within %v but are not in the file", slowFrameSpan)
	padding := len(paddingInFirstFrame(out.Trace))
	if padding > 0 {
		t.Logf("padding packets in the first frame: %d", padding)
	}
	if slow == 0 && padding == 0 {
		assert.Zero(t, out.PLIs[reasonPacketDrop],
			"packet_drop key frame requests with no frame slower than %v, and no padding in the first frame", slowFrameSpan)
	}
	assert.LessOrEqual(t, out.WebM.Blocks, out.ReadFrames, "frames written but never read")
	assert.LessOrEqual(t, out.ReadFrames-out.WebM.Blocks, stopTailFrames+unwritable, "frames read but not written")
}
