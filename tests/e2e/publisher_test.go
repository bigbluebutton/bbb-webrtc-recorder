//go:build e2e && linux

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	lkcodec "github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

// Publisher is a LiveKit participant that publishes generated media.
type Publisher struct {
	Identity string
	Room     *lksdk.Room

	t      *testing.T
	lk     *LiveKit
	room   string
	dir    string
	mu     sync.Mutex
	tracks []*PubTrack
	closed bool
}

// NewPublisher joins room as identity; its tracks' artifacts go to dir.
func NewPublisher(t *testing.T, lk *LiveKit, dir, room, identity string) *Publisher {
	t.Helper()

	r, err := lksdk.ConnectToRoomWithToken(lk.URL, lk.Token(t, room, identity, nil),
		&lksdk.RoomCallback{}, lksdk.WithAutoSubscribe(false))
	require.NoError(t, err, "publisher %s: connect", identity)

	p := &Publisher{Identity: identity, Room: r, t: t, lk: lk, room: room, dir: dir}
	t.Cleanup(p.Close)

	return p
}

// TrackOptions configures a published track; zero values select the defaults noted.
type TrackOptions struct {
	Name string
	// Source defaults to CAMERA for video and MICROPHONE for audio.
	Source livekit.TrackSource
	// Schedule is the sent schedule, e.g. from corpus.GenerateVP8. Each
	// record's packet is written at its atUs from the track's start. It
	// loops until the track stops, continuing sequence numbers, timestamps
	// and VP8 picture IDs.
	Schedule *corpus.Trace
	// KeyframeDelay is the encoder's PLI response time: the first frame due
	// at least this long after a PLI goes out as a key frame. PLIs while one
	// is pending coalesce, as encoders do.
	KeyframeDelay time.Duration
	// KeyframeSpread paces a PLI's key frame packets evenly over this span,
	// FIFO: frames due meanwhile queue behind it. 0 keeps the schedule's own
	// packet offsets.
	KeyframeSpread time.Duration
	// KeyframeFromSchedule answers a PLI with the schedule's next key frame,
	// then sends the frames after it. A real clip needs this: its delta
	// frames refer to the frames before them.
	KeyframeFromSchedule bool
	// Drop withholds a packet when it returns true. Its sequence number is
	// still used and it never reaches the NACK responder, so the loss is
	// unrepaired.
	Drop func(SentPacket) bool
	// Width and Height are the signalled video dimensions (default 640x480).
	Width, Height int
	// TagFrames writes each frame's index into its packets, after the
	// codec's header, for corpus.TaggedFrame to read from the recording.
	// See tag, and the corpus functions it calls, for where each codec's
	// frame takes it.
	TagFrames bool
	// TagOffset is added to each frame index TagFrames writes. Simulcast
	// layers use different offsets, so a tag read from the recording shows
	// which layer the frame came from.
	TagOffset int
	// Layer makes the track a simulcast layer; see PublishVP8Simulcast.
	Layer *livekit.VideoLayer
}

// SentPacket is one packet the publisher wrote, or withheld.
type SentPacket struct {
	At      time.Duration // since the track started sending
	Due     time.Duration // when the pacing scheduled it; At is later by the wakeup delay
	Seq     uint16
	TS      uint32
	Frame   int  // frame index since the track started
	Index   int  // the packet's index in its frame
	Key     bool // a key frame's packet
	PLIKey  bool // of a key frame sent for a PLI
	Marker  bool
	PLen    int
	Dropped bool
}

// PubTrack is a published track and its send loop.
type PubTrack struct {
	SID   string
	Kind  corpus.Kind
	Local *lksdk.LocalTrack
	Pub   *lksdk.LocalTrackPublication

	opts     TrackOptions
	codec    corpus.Codec
	frames   []schedFrame
	keyFrame []corpus.Record
	cancel   context.CancelFunc
	done     chan struct{}
	start    time.Time
	// tap, if set before the loop starts, sees each packet it writes.
	tap func(*rtp.Packet)

	mu         sync.Mutex
	plis       []time.Duration
	nacks      int
	pendingDue time.Duration // when the pending PLI's key frame is due
	pending    bool
	paused     bool
	sent       []SentPacket
}

type schedFrame struct {
	atUs int64
	ts   uint32
	recs []corpus.Record
	key  bool
}

var (
	vp8Capability  = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
	opusCapability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
	// Constrained baseline in packetization mode 1, as Chromium offers it.
	h264Capability = webrtc.RTPCodecCapability{
		MimeType:    webrtc.MimeTypeH264,
		ClockRate:   90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
	}
	vp9Capability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP9, ClockRate: 90000, SDPFmtpLine: "profile-id=0"}
	// pion and LiveKit register AV1 without an fmtp line.
	av1Capability = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeAV1, ClockRate: 90000}
)

// PublishVP8 publishes a VP8 track sending o.Schedule.
func (p *Publisher) PublishVP8(o TrackOptions) *PubTrack {
	return p.publishCamera(vp8Capability, o, 640, 480)
}

// PublishH264 publishes an H.264 track sending o.Schedule. The signalled
// size defaults to GenerateH264's.
func (p *Publisher) PublishH264(o TrackOptions) *PubTrack {
	return p.publishCamera(h264Capability, o, 640, 360)
}

// PublishVP9 publishes a VP9 track sending o.Schedule. The signalled size
// defaults to GenerateVP9's.
func (p *Publisher) PublishVP9(o TrackOptions) *PubTrack {
	return p.publishCamera(vp9Capability, o, 640, 360)
}

// PublishAV1 publishes an AV1 track sending o.Schedule. The signalled size
// defaults to GenerateAV1's.
func (p *Publisher) PublishAV1(o TrackOptions) *PubTrack {
	return p.publishCamera(av1Capability, o, 640, 360)
}

func (p *Publisher) publishCamera(c webrtc.RTPCodecCapability, o TrackOptions, width, height int) *PubTrack {
	if o.Source == livekit.TrackSource_UNKNOWN {
		o.Source = livekit.TrackSource_CAMERA
	}

	o.Width = withDefault(o.Width, width)
	o.Height = withDefault(o.Height, height)

	return p.publish(c, corpus.KindVideo, o)
}

// PublishOpus publishes an Opus track sending o.Schedule.
func (p *Publisher) PublishOpus(o TrackOptions) *PubTrack {
	if o.Source == livekit.TrackSource_UNKNOWN {
		o.Source = livekit.TrackSource_MICROPHONE
	}

	return p.publish(opusCapability, corpus.KindAudio, o)
}

func (p *Publisher) publish(c webrtc.RTPCodecCapability, kind corpus.Kind, o TrackOptions) *PubTrack {
	t := p.t
	t.Helper()

	tr := newPubTrack(t, c, kind, o)

	pub, err := p.Room.LocalParticipant.PublishTrack(tr.Local, &lksdk.TrackPublicationOptions{
		Name:        tr.opts.Name,
		Source:      tr.opts.Source,
		VideoWidth:  tr.opts.Width,
		VideoHeight: tr.opts.Height,
	})
	require.NoError(t, err, "publish %s", tr.opts.Name)

	tr.Pub = pub
	tr.SID = pub.SID()
	tr.startSending(time.Now())

	p.mu.Lock()
	p.tracks = append(p.tracks, tr)
	p.mu.Unlock()

	t.Logf("publisher %s: %s track %s (%s) sending", p.Identity, kind, tr.SID, tr.opts.Name)

	return tr
}

// PublishVP8Simulcast publishes one camera as simulcast layers, one track
// per entry of layers, each sending its own schedule. Each entry must set
// Layer: its quality picks the layer's rid, and its width and height
// replace the entry's. The layers start together: frame i of each is due
// at the same time, as an encoder sends one captured frame on every layer.
func (p *Publisher) PublishVP8Simulcast(name string, layers ...TrackOptions) []*PubTrack {
	p.t.Helper()

	return p.publishSimulcast(vp8Capability, name, layers)
}

// PublishH264Simulcast is PublishVP8Simulcast for H.264 layers.
func (p *Publisher) PublishH264Simulcast(name string, layers ...TrackOptions) []*PubTrack {
	p.t.Helper()

	return p.publishSimulcast(h264Capability, name, layers)
}

// PublishVP9Simulcast is PublishVP8Simulcast for VP9 layers.
func (p *Publisher) PublishVP9Simulcast(name string, layers ...TrackOptions) []*PubTrack {
	p.t.Helper()

	return p.publishSimulcast(vp9Capability, name, layers)
}

// PublishAV1Simulcast is PublishVP8Simulcast for AV1 layers.
func (p *Publisher) PublishAV1Simulcast(name string, layers ...TrackOptions) []*PubTrack {
	p.t.Helper()

	return p.publishSimulcast(av1Capability, name, layers)
}

func (p *Publisher) publishSimulcast(c webrtc.RTPCodecCapability, name string, layers []TrackOptions) []*PubTrack {
	t := p.t
	t.Helper()

	tracks := make([]*PubTrack, 0, len(layers))
	locals := make([]*lksdk.LocalTrack, 0, len(layers))

	for _, o := range layers {
		require.NotNil(t, o.Layer, "TrackOptions.Layer")

		o.Name = name
		o.Source = livekit.TrackSource_CAMERA
		o.Width, o.Height = int(o.Layer.Width), int(o.Layer.Height)

		tr := newPubTrack(t, c, corpus.KindVideo, o)
		tracks = append(tracks, tr)
		locals = append(locals, tr.Local)
	}

	pub, err := p.Room.LocalParticipant.PublishSimulcastTrack(locals, &lksdk.TrackPublicationOptions{
		Name:   name,
		Source: livekit.TrackSource_CAMERA,
	})
	require.NoError(t, err, "publish %s", name)

	start := time.Now()
	for _, tr := range tracks {
		tr.Pub = pub
		tr.SID = pub.SID()
		tr.startSending(start)
	}

	p.mu.Lock()
	p.tracks = append(p.tracks, tracks...)
	p.mu.Unlock()

	t.Logf("publisher %s: simulcast camera %s (%s) sending %d layers", p.Identity, pub.SID(), name, len(tracks))

	return tracks
}

// newPubTrack prepares a track's schedule and LocalTrack, not yet published.
func newPubTrack(t *testing.T, c webrtc.RTPCodecCapability, kind corpus.Kind, o TrackOptions) *PubTrack {
	t.Helper()

	require.NotNil(t, o.Schedule, "TrackOptions.Schedule")
	require.Equal(t, kind, o.Schedule.Header.Kind, "schedule kind")

	codec := o.Schedule.Header.Codec
	require.True(t, strings.EqualFold(c.MimeType, string(kind)+"/"+string(codec)),
		"a %s schedule on a %s track", codec, c.MimeType)

	if o.Name == "" {
		o.Name = string(kind)
	}

	tr := &PubTrack{Kind: kind, opts: o, codec: codec, done: make(chan struct{})}
	tr.frames = scheduleFrames(o.Schedule.Records, keyFrameStart(t, codec))
	require.NotEmpty(t, tr.frames, "schedule %s has no packets", o.Name)

	if kind == corpus.KindVideo {
		tr.keyFrame = templateKeyFrame(t, codec, tr.frames, o.Width, o.Height)
	}

	if o.KeyframeFromSchedule {
		require.True(t, slices.ContainsFunc(tr.frames, func(f schedFrame) bool { return f.key }),
			"schedule %s has no key frame", o.Name)
	}

	opts := []lksdk.LocalTrackOptions{lksdk.WithRTCPHandler(tr.onRTCP)}
	if o.Layer != nil {
		opts = append(opts, lksdk.WithSimulcast(o.Name, o.Layer))
	}

	local, err := lksdk.NewLocalTrack(c, opts...)
	require.NoError(t, err)

	tr.Local = local

	return tr
}

func (tr *PubTrack) startSending(start time.Time) {
	ctx, cancel := context.WithCancel(context.Background())
	tr.cancel = cancel

	tr.mu.Lock()
	tr.start = start
	tr.mu.Unlock()

	go tr.run(ctx, start)
}

// Close stops every track, writes their artifacts and leaves the room.
func (p *Publisher) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}

	p.closed = true
	tracks := p.tracks
	p.mu.Unlock()

	for _, tr := range tracks {
		tr.Stop()
		tr.writeArtifacts(p.t, p.dir, p.Identity)
	}

	p.Room.Disconnect()
}

// WaitPublished waits until LiveKit lists every track of tracks as
// published. LiveKit announces a track once its media arrives, and a
// recorder joining before that finds no track to subscribe to; the SFU
// starts recording on that announcement (track_published).
func (p *Publisher) WaitPublished(ctx context.Context, tracks ...*PubTrack) error {
	sids := make([]string, 0, len(tracks))
	for _, tr := range tracks {
		sids = append(sids, tr.SID)
	}

	return waitTracksListed(ctx, p.lk, p.room, p.Identity, sids...)
}

// waitTracksListed waits until LiveKit lists every track of sids as
// published by identity in room.
func waitTracksListed(ctx context.Context, lk *LiveKit, room, identity string, sids ...string) error {
	return waitTracks(ctx, lk, room, identity, true, sids)
}

// listedVP8Layers waits until LiveKit lists the VP8 layers of the track sid
// in room, and returns them.
func listedVP8Layers(ctx context.Context, t *testing.T, lk *LiveKit, room, sid string) []*livekit.VideoLayer {
	t.Helper()

	return listedLayers(ctx, t, lk, room, sid, webrtc.MimeTypeVP8)
}

// listedLayers is listedVP8Layers for the codec mime.
func listedLayers(ctx context.Context, t *testing.T, lk *LiveKit, room, sid, mime string) []*livekit.VideoLayer {
	t.Helper()

	var layers []*livekit.VideoLayer
	require.Eventually(t, func() bool {
		listed, err := lk.listedTracks(ctx, room, "")
		if err != nil || listed[sid] == nil {
			return false
		}

		for _, c := range listed[sid].Codecs {
			if strings.EqualFold(c.MimeType, mime) && len(c.Layers) > 0 {
				layers = c.Layers
				return true
			}
		}

		return false
	}, 10*time.Second, 50*time.Millisecond, "LiveKit does not list the %s layers of %s", mime, sid)

	return layers
}

// listedTracks returns the tracks LiveKit lists in room, by SID: those of
// identity, or of every participant when identity is empty.
func (lk *LiveKit) listedTracks(ctx context.Context, room, identity string) (map[string]*livekit.TrackInfo, error) {
	rs := lksdk.NewRoomServiceClient(lk.HTTPURL(), lk.APIKey, lk.APISecret)

	resp, err := rs.ListParticipants(ctx, &livekit.ListParticipantsRequest{Room: room})
	if err != nil {
		return nil, err
	}

	tracks := map[string]*livekit.TrackInfo{}
	for _, pi := range resp.Participants {
		if identity == "" || pi.Identity == identity {
			for _, ti := range pi.Tracks {
				tracks[ti.Sid] = ti
			}
		}
	}

	return tracks, nil
}

// publicationCodecs returns the MIME types LiveKit lists for a track,
// lowercased, primary codec first.
func publicationCodecs(info *livekit.TrackInfo) []string {
	var codecs []string
	add := func(m string) {
		if m = strings.ToLower(m); m != "" && !slices.Contains(codecs, m) {
			codecs = append(codecs, m)
		}
	}

	add(info.GetMimeType())
	for _, c := range info.GetCodecs() {
		add(c.GetMimeType())
	}

	return codecs
}

func waitTracksUnlisted(ctx context.Context, lk *LiveKit, room, identity string, sids ...string) error {
	return waitTracks(ctx, lk, room, identity, false, sids)
}

func waitTracks(ctx context.Context, lk *LiveKit, room, identity string, want bool, sids []string) error {
	for {
		listed, err := lk.listedTracks(ctx, room, identity)
		if err == nil && !slices.ContainsFunc(sids, func(sid string) bool { return (listed[sid] != nil) != want }) {
			return nil
		}

		select {
		case <-ctx.Done():
			if want {
				return fmt.Errorf("tracks not published: %w (last list error: %v)", ctx.Err(), err)
			}

			return fmt.Errorf("tracks still published: %w (last list error: %v)", ctx.Err(), err)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Start is when the track began sending; SentPacket.At and PLIs count from it.
func (tr *PubTrack) Start() time.Time {
	tr.mu.Lock()
	defer tr.mu.Unlock()

	return tr.start
}

// Stop ends the send loop and waits for it.
func (tr *PubTrack) Stop() {
	tr.cancel()
	<-tr.done
}

// Pause stalls the source: frames due until Resume are not sent and use no
// sequence numbers, so the receiver sees a timestamp jump, not a loss.
func (tr *PubTrack) Pause() {
	tr.mu.Lock()
	tr.paused = true
	tr.mu.Unlock()
}

// Resume ends a Pause from the next frame due.
func (tr *PubTrack) Resume() {
	tr.mu.Lock()
	tr.paused = false
	tr.mu.Unlock()
}

// PLIs returns the arrival time of each PLI or FIR received.
func (tr *PubTrack) PLIs() []time.Duration {
	tr.mu.Lock()
	defer tr.mu.Unlock()

	return append([]time.Duration(nil), tr.plis...)
}

// NACKs returns the number of NACK packets received.
func (tr *PubTrack) NACKs() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()

	return tr.nacks
}

// Sent returns every packet written or withheld so far.
func (tr *PubTrack) Sent() []SentPacket {
	tr.mu.Lock()
	defer tr.mu.Unlock()

	return append([]SentPacket(nil), tr.sent...)
}

// SentBetween counts the frames sent (fully or partly) and the key frames
// among them in [from, to) since the track's start.
func (tr *PubTrack) SentBetween(from, to time.Duration) (frames, keyFrames int) {
	last := -1

	for _, s := range tr.Sent() {
		if s.Dropped || s.At < from || s.At >= to || s.Frame == last {
			continue
		}

		last = s.Frame
		frames++

		if s.Key {
			keyFrames++
		}
	}

	return frames, keyFrames
}

// The RTCP handler runs on the track's RTCP reader goroutine: keep it short.
func (tr *PubTrack) onRTCP(pkt rtcp.Packet) {
	// pion hands a compound RTCP packet to every SSRC it names, so the
	// layers of a simulcast camera also read each other's PLIs and NACKs.
	if ssrc := uint32(tr.Local.SSRC()); ssrc != 0 && !slices.Contains(pkt.DestinationSSRC(), ssrc) {
		return
	}

	switch pkt.(type) {
	case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
		tr.mu.Lock()
		// A PLI can arrive as the track binds, before it starts sending.
		var at time.Duration
		if !tr.start.IsZero() {
			at = time.Since(tr.start)
		}

		tr.plis = append(tr.plis, at)

		if tr.Kind == corpus.KindVideo && !tr.pending {
			tr.pending = true
			tr.pendingDue = at + tr.opts.KeyframeDelay
		}
		tr.mu.Unlock()
	case *rtcp.TransportLayerNack:
		tr.mu.Lock()
		tr.nacks++
		tr.mu.Unlock()
	}
}

func (tr *PubTrack) run(ctx context.Context, start time.Time) {
	defer close(tr.done)

	frames := tr.frames
	first := frames[0]
	spanUs, spanTS := loopSpan(frames)

	seq := first.recs[0].Seq
	vp8 := tr.codec == corpus.CodecVP8
	var picID uint16
	if vp8 {
		picID, _ = corpus.VP8PictureID(first.recs[0].Pay)
	}

	var prevSend time.Duration
	// With KeyframeFromSchedule, frame i of a pass sends the schedule's
	// frame i+shift. Its timestamp and send time stay frame i's.
	shift := 0

	for loop := 0; ; loop++ {
		for i, f := range frames {
			frameAt := time.Duration(int64(loop)*spanUs+f.atUs-first.atUs) * time.Microsecond
			ts := f.ts + uint32(loop)*spanTS
			frame := loop*len(frames) + i
			at := (i + shift) % len(frames)

			if !sleepUntil(ctx, start.Add(frameAt)) {
				return
			}

			tr.mu.Lock()
			if tr.paused {
				tr.mu.Unlock()
				continue
			}

			src := f
			if tr.opts.KeyframeFromSchedule {
				src = frames[at]
			}

			pliKey := tr.pending && frameAt >= tr.pendingDue && !src.key
			if pliKey || src.key {
				tr.pending = false
			}
			tr.mu.Unlock()

			recs, offsets := src.recs, packetOffsets(src.recs, 0)
			switch {
			case pliKey && tr.opts.KeyframeFromSchedule:
				next := nextKeyFrame(frames, at)
				shift = (shift + next - at + len(frames)) % len(frames)
				recs, offsets = frames[next].recs, packetOffsets(frames[next].recs, tr.opts.KeyframeSpread)
			case pliKey:
				recs, offsets = tr.keyFrame, packetOffsets(tr.keyFrame, tr.opts.KeyframeSpread)
			}

			for j, r := range recs {
				sendAt := max(frameAt+offsets[j], prevSend)
				if !sleepUntil(ctx, start.Add(sendAt)) {
					return
				}

				prevSend = sendAt

				pkt := r.Packet()
				pkt.SequenceNumber = seq
				pkt.Timestamp = ts
				pkt.Marker = r.M && (loop == 0 || tr.Kind == corpus.KindVideo)

				if vp8 {
					corpus.SetVP8PictureID(pkt.Payload, picID)
				}

				if tr.opts.TagFrames {
					tr.tag(pkt.Payload, j, src.key || pliKey, uint32(tr.opts.TagOffset+frame))
				}

				s := SentPacket{
					At:     time.Since(start),
					Due:    sendAt,
					Seq:    seq,
					TS:     ts,
					Frame:  frame,
					Index:  j,
					Key:    src.key || pliKey,
					PLIKey: pliKey,
					Marker: pkt.Marker,
					PLen:   len(pkt.Payload),
				}
				s.Dropped = tr.opts.Drop != nil && tr.opts.Drop(s)

				if !s.Dropped {
					if tr.tap != nil {
						tr.tap(pkt)
					}

					// Fails only before the track is bound or after it is
					// closed; the packet is lost either way, as a real one would be.
					_ = tr.Local.WriteRTP(pkt, nil)
				}

				tr.mu.Lock()
				tr.sent = append(tr.sent, s)
				tr.mu.Unlock()

				seq++
			}

			picID = (picID + 1) & 0x7FFF
		}
	}
}

// nextKeyFrame returns the index of the first key frame of frames at or
// after i, wrapping around.
func nextKeyFrame(frames []schedFrame, i int) int {
	for d := range len(frames) {
		if k := (i + d) % len(frames); frames[k].key {
			return k
		}
	}

	return i
}

// tag writes the frame tag v into payload, packet j of its frame.
// TagH264Frame, TagVP9Frame and TagAV1Frame choose the packets to tag
// themselves, which need not be the first.
func (tr *PubTrack) tag(payload []byte, j int, key bool, v uint32) {
	switch {
	case tr.codec == corpus.CodecH264:
		corpus.TagH264Frame(payload, v)
	case tr.codec == corpus.CodecVP9:
		corpus.TagVP9Frame(payload, v)
	case tr.codec == corpus.CodecAV1:
		corpus.TagAV1Frame(payload, v)
	case j == 0:
		corpus.TagFrame(payload, tr.Kind, key, v)
	}
}

// writeArtifacts saves the sent schedule as a trace and a JSON summary of
// the track's PLIs, NACKs and withheld packets.
func (tr *PubTrack) writeArtifacts(t *testing.T, dir, identity string) {
	base := filepath.Join(dir, fmt.Sprintf("publisher.%s.%s", unsafeName.ReplaceAllString(identity, "_"), tr.SID))
	if rid := tr.Local.RID(); rid != "" {
		base += "." + rid
	}
	sent := tr.Sent()

	h := corpus.NewSyntheticHeader(tr.Kind, 0, "tests/e2e publisher")
	h.Codec, h.ClockRate = tr.codec, tr.opts.Schedule.Header.ClockRate
	h.TrackID = tr.SID
	h.EpochUnixUs = tr.Start().UnixMicro()
	h.Note = "sent schedule; withheld packets omitted"

	trace := &corpus.Trace{Header: h}
	var dropped []uint16

	for _, s := range sent {
		if s.Dropped {
			dropped = append(dropped, s.Seq)
			continue
		}

		trace.Records = append(trace.Records, corpus.Record{
			T: corpus.RecordRTP, AtUs: s.At.Microseconds(), Seq: s.Seq, TS: s.TS, M: s.Marker,
			PT: tr.opts.Schedule.Records[0].PT, PLen: s.PLen,
		})
	}

	if err := trace.WriteFile(base + ".sent.ndjson.gz"); err != nil {
		t.Logf("publisher artifacts: %v", err)
	}

	summary := map[string]any{
		"trackId":  tr.SID,
		"kind":     tr.Kind,
		"name":     tr.opts.Name,
		"start":    tr.Start(),
		"packets":  len(sent),
		"withheld": dropped,
		"plisAtMs": durationsMs(tr.PLIs()),
		"nacks":    tr.NACKs(),
	}

	if data, err := json.MarshalIndent(summary, "", "  "); err == nil {
		_ = os.WriteFile(base+".summary.json", data, 0o644)
	}
}

func durationsMs(ds []time.Duration) []float64 {
	out := make([]float64, len(ds))
	for i, d := range ds {
		out[i] = float64(d.Microseconds()) / 1000
	}

	return out
}

// scheduleFrames groups a schedule's RTP records into frames by timestamp.
// A frame is a key frame when keyStart accepts its first packet.
func scheduleFrames(recs []corpus.Record, keyStart func([]byte) bool) []schedFrame {
	var frames []schedFrame

	for _, r := range recs {
		if r.T != corpus.RecordRTP || r.RTX || r.Dup {
			continue
		}

		if n := len(frames); n == 0 || frames[n-1].ts != r.TS {
			frames = append(frames, schedFrame{atUs: r.AtUs, ts: r.TS, key: keyStart(r.Pay)})
		}

		f := &frames[len(frames)-1]
		f.recs = append(f.recs, r)
	}

	return frames
}

// loopSpan is one pass of the schedule plus one frame interval, in µs and
// RTP ticks, so the next pass continues at the schedule's frame rate.
func loopSpan(frames []schedFrame) (int64, uint32) {
	first, last := frames[0], frames[len(frames)-1]
	if len(frames) == 1 {
		return 20000, 960
	}

	n := int64(len(frames) - 1)
	us := last.atUs - first.atUs
	ts := last.ts - first.ts

	return us + us/n, ts + ts/uint32(n)
}

// packetOffsets gives each packet's offset from its frame's first: spread
// evenly over spread when it is set, else the schedule's own.
func packetOffsets(recs []corpus.Record, spread time.Duration) []time.Duration {
	out := make([]time.Duration, len(recs))

	for j, r := range recs {
		switch {
		case spread > 0 && len(recs) > 1:
			out[j] = spread * time.Duration(j) / time.Duration(len(recs)-1)
		default:
			out[j] = time.Duration(r.AtUs-recs[0].AtUs) * time.Microsecond
		}
	}

	return out
}

// templateKeyFrame is the schedule's first key frame, whose packets answer
// PLIs, or a generated one of codec if the schedule has none.
func templateKeyFrame(t *testing.T, codec corpus.Codec, frames []schedFrame, width, height int) []corpus.Record {
	for _, f := range frames {
		if f.key {
			return f.recs
		}
	}

	var (
		g   *corpus.Trace
		err error
	)
	switch codec {
	case corpus.CodecVP8:
		g, err = corpus.GenerateVP8(corpus.VP8Options{FPS: 1, Frames: 1, Width: width, Height: height})
	case corpus.CodecH264:
		g, err = corpus.GenerateH264(corpus.H264Options{FPS: 1, Frames: 1, Width: width, Height: height})
	case corpus.CodecVP9:
		g, err = corpus.GenerateVP9(corpus.VP9Options{FPS: 1, Frames: 1, Width: width, Height: height})
	case corpus.CodecAV1:
		g, err = corpus.GenerateAV1(corpus.AV1Options{FPS: 1, Frames: 1, Width: width, Height: height})
	default:
		require.FailNow(t, "no key frame generator", "codec %q", codec)
	}
	require.NoError(t, err)

	return g.Records
}

// keyFrameStart returns the test for a packet of codec that starts a key
// frame. As in LiveKit, an H.264 packet starts one when it carries an SPS.
func keyFrameStart(t *testing.T, codec corpus.Codec) func([]byte) bool {
	t.Helper()

	switch codec {
	case corpus.CodecVP8:
		return isVP8KeyFrameStart
	case corpus.CodecH264:
		return lkcodec.IsH264KeyFrame
	case corpus.CodecVP9:
		return func(p []byte) bool { return lkcodec.IsVP9KeyFrame(nil, p) }
	case corpus.CodecAV1:
		return lkcodec.IsAV1KeyFrame
	case corpus.CodecOpus:
		return func([]byte) bool { return false }
	default:
		require.FailNow(t, "no key frame test", "codec %q", codec)

		return nil
	}
}

// isVP8KeyFrameStart reports whether p starts a VP8 key frame.
func isVP8KeyFrameStart(p []byte) bool {
	_, key := corpus.VP8FrameStart(p)

	return key
}

func sleepUntil(ctx context.Context, at time.Time) bool {
	d := time.Until(at)
	if d <= 0 {
		return ctx.Err() == nil
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func withDefault(v, def int) int {
	if v == 0 {
		return def
	}

	return v
}
