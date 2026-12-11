//go:build e2e && linux

package e2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/pubsub/events"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/google/uuid"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// README.md's "The H.264 clip", "The VP9 clip" and "The AV1 clip" say what
// each clip holds and how to make it.
const (
	h264ClipPath = "testdata/h264-cbp-640x360-15fps.h264"
	clipFPS      = 15
	clipFrames   = 60
	// Smaller than any slice of the H.264 clip, so every slice goes as FU-A
	// fragments.
	clipMTU = 300
	// A frame's packets go out over this span, as in the synthetic schedules.
	clipSpreadUs = 2000
)

func h264ClipSchedule(t *testing.T) *corpus.Trace {
	t.Helper()

	trace := clipSchedule(t, corpus.CodecH264, h264ClipPath, h264AccessUnits(t, h264ClipPath), &codecs.H264Payloader{}, 102)
	for _, r := range trace.Records {
		nalType := r.Pay[0] & 0x1f
		require.False(t, nalType == 1 || nalType == 5, "seq %d: a slice fits one packet at clipMTU", r.Seq)
	}

	return trace
}

// clipSchedule packetizes the frames of the clip at path into a sent schedule.
func clipSchedule(t *testing.T, codec corpus.Codec, path string, frames [][]byte, p rtp.Payloader, pt uint8) *corpus.Trace {
	t.Helper()

	require.Len(t, frames, clipFrames, "frames in %s", path)

	h := corpus.NewSyntheticHeader(corpus.KindVideo, 0, "tests/e2e "+path)
	h.Codec, h.ClockRate = codec, 90000
	trace := &corpus.Trace{Header: h}

	var seq uint16
	for f, frame := range frames {
		pays := p.Payload(clipMTU, frame)
		require.NotEmpty(t, pays, "frame %d", f)

		for j, pay := range pays {
			at := int64(f) * 1_000_000 / clipFPS
			if len(pays) > 1 {
				at += int64(j) * clipSpreadUs / int64(len(pays)-1)
			}

			trace.Records = append(trace.Records, corpus.Record{
				T: corpus.RecordRTP, AtUs: at, Seq: seq, TS: uint32(f * 90000 / clipFPS),
				M: j == len(pays)-1, PT: pt, PLen: len(pay), Pay: pay,
			})
			seq++
		}
	}

	return trace
}

// h264AccessUnits reads the Annex-B stream at path into access units, each
// its NAL units with start codes. A unit starts at a parameter set or SEI
// after a slice, or at a slice whose first_mb_in_slice is 0.
func h264AccessUnits(t *testing.T, path string) [][]byte {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	r, err := h264reader.NewReaderWithOptions(bytes.NewReader(data), h264reader.WithIncludeSEI(true))
	require.NoError(t, err)

	var (
		aus      [][]byte
		cur      []byte
		hasSlice bool
	)
	for {
		nal, err := r.NextNAL()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)

		slice := nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr || nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr
		// first_mb_in_slice 0 is exp-Golomb's single 1 bit.
		if hasSlice && (!slice || len(nal.Data) > 1 && nal.Data[1]&0x80 != 0) {
			aus, cur, hasSlice = append(aus, cur), nil, false
		}

		cur = append(append(cur, 0, 0, 0, 1), nal.Data...)
		hasSlice = hasSlice || slice
	}

	if hasSlice {
		aus = append(aus, cur)
	}

	return aus
}

// TestH264ClipDecodes records a real x264 clip, packetized as lksdk does
// but at clipMTU. KeyframeFromSchedule keeps the stream decodable
// across PLIs. Beyond the oracle, ffmpeg must decode the file with no
// error, and remux it as BBB's archive step does. README.md's row lists
// each check.
func TestH264ClipDecodes(t *testing.T) {
	checkClipDecodes(t, h264ClipPath, h264ClipSchedule(t), (*Publisher).PublishH264)
}

// checkClipDecodes checks what TestH264ClipDecodes says, for the clip at path
// and its schedule.
func checkClipDecodes(t *testing.T, path string, schedule *corpus.Trace, publish func(*Publisher, TrackOptions) *PubTrack) {
	const (
		// The clip loops past its 4 s.
		recordFor     = 6 * time.Second
		frameInterval = time.Second / clipFPS
		// The subscription, LiveKit's PLI and the key frame that answers it.
		startupAllowance = time.Second
	)

	s := NewStack(t, StackOptions{})
	room := "e2e-clip-" + uuid.NewString()[:8]
	pub := s.NewPublisher(room, "e2e-publisher")
	cam := publish(pub, TrackOptions{Name: "camera", Schedule: schedule, KeyframeFromSchedule: true})

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	require.NoError(t, pub.WaitPublished(ctx, cam))

	started := time.Now()
	rec := record(ctx, t, s, room, cam.SID)
	time.Sleep(recordFor)
	stopSent := time.Now()
	stop, err := s.Driver.StopAndWait(ctx, rec.SessionID)
	require.NoError(t, err)
	assert.Equal(t, events.StopReasonNormal, stop.Reason)

	out := ReadOutput(t, rec, cam.SID)
	webm := out.WebM
	first, sent := sentInFile(t, out, cam)

	t.Logf("%s: blocks=%d keyFrames=%d size=%dx%d pts=[%d,%d] maxGap=%dms; sent in its span=%d; plis=%v",
		cam.codec, webm.Blocks, codecKeyFrames(t, webm), webm.Width, webm.Height, webm.FirstPTS, webm.LastPTS, webm.MaxGapMs, sent, out.PLIs)

	checkTrackCodec(t, cam.codec, webm)
	assert.Equal(t, [2]int{640, 360}, [2]int{webm.Width, webm.Height}, "the key frame's size in the track entry")
	assert.NoError(t, webm.CheckMonotonic())
	assert.NoError(t, webm.CheckNoDuplicatePTS())
	assert.Empty(t, out.PLIs, "recorder keyframe requests")
	assert.GreaterOrEqual(t, webm.Blocks, int(clipFPS*(stopSent.Sub(started)-startupAllowance).Seconds()), "frames written")
	assert.Equal(t, sent, webm.Blocks, "blocks: the frames sent from the first block to the last")

	// The frames have no tag: it would change their pictures, and an AV1
	// show_existing_frame header has no room for one. The file holds every
	// frame in order, so block i is the i-th sent after the first. The
	// pictures check below holds that order.
	blocks := make([]taggedBlock, 0, webm.Blocks)
	for i, pts := range webm.PTS {
		blocks = append(blocks, taggedBlock{PTS: pts, Frame: first + i})
	}
	checkBlockPlacement(ctx, t, s.Driver, "camera", rec, blocks, frameSends(cam), stop, recorder.MaxVideoStep)

	span := time.Duration(webm.LastPTS-webm.FirstPTS)*time.Millisecond + frameInterval
	t.Run("ffmpeg", func(t *testing.T) { checkDecodes(t, rec.Path, webm.Blocks, span, frameInterval) })
	t.Run("pictures", func(t *testing.T) { checkClipPictures(t, rec.Path, path, webm) })
}

// sentInFile returns the index of the frame tr sent that out's first block
// holds. It also counts the frames sent from there to the last block's. The
// file starts at the first key frame read, and LiveKit moves timestamps by a
// constant, so PTS steps map to the trace's timestamps (traceFrames).
func sentInFile(t *testing.T, out *Output, tr *PubTrack) (first, count int) {
	t.Helper()

	frames := traceFrames(t, out.Trace, tr)
	l := readTraceLoss(t, out.Trace)
	require.NotEmpty(t, l.Keys, "key frames read")

	firstTS := l.Keys[0].TS
	lastTS := firstTS + uint32((out.WebM.LastPTS-out.WebM.FirstPTS)*90)

	// PTS are whole ms: the frame read within 1 ms after lastTS is the
	// file's last.
	var read []uint32
	for ts := range frames {
		read = append(read, ts)
	}
	i := slices.IndexFunc(read, func(ts uint32) bool { d := int32(ts - lastTS); return d >= 0 && d < 90 })
	require.GreaterOrEqual(t, i, 0, "no frame read at the last block's PTS")

	first = frames[firstTS]

	return first, frames[read[i]] - first + 1
}
