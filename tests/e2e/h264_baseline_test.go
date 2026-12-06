//go:build e2e && linux

package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/pubsub/events"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const mimeH264 = "video/h264"

// h264Camera is the H.264 schedule the synthetic scenarios publish. Each
// frame has two slices, sent as FU-A fragments, so a frame spans packets as
// a real one does.
func h264Camera(t *testing.T, fps float64, d time.Duration) *corpus.Trace {
	t.Helper()

	sched, err := corpus.GenerateH264(corpus.H264Options{
		FPS: fps, Duration: d, Slices: 2, KeySlicePackets: 3, DeltaSlicePackets: 2, SpreadUs: 2000,
	})
	require.NoError(t, err)

	return sched
}

// TestH264BaselineRecording records an H.264 camera for about 8 s on a clean
// loopback path, one session, as TestBaselineRecording does for VP8. The
// file must be Matroska and hold each frame sent while it ran. Every block
// must pass the oracle's H.264 checks and land where its frame was sent.
func TestH264BaselineRecording(t *testing.T) {
	checkCodecBaseline(t, webrtc.MimeTypeH264, ".mkv", (*Publisher).PublishH264, h264Camera)
}

// checkCodecBaseline runs TestH264BaselineRecording's scenario, with its
// checks, on a camera of the codec mime. Its file must end in ext.
func checkCodecBaseline(t *testing.T, mime, ext string, publish func(*Publisher, TrackOptions) *PubTrack,
	camera func(*testing.T, float64, time.Duration) *corpus.Trace,
) {
	const (
		cameraFPS = 15
		recordFor = 8 * time.Second
		// Long enough that the schedule does not loop during the run.
		scheduleLen = 30 * time.Second
		// As in the baseline: the subscription, LiveKit's PLI and the
		// publisher's next frame come before the first frame.
		startupAllowance = time.Second
		stopTailFrames   = 1
	)

	s := NewStack(t, StackOptions{})
	room := "e2e-codec-baseline-" + uuid.NewString()[:8]
	pub := s.NewPublisher(room, "e2e-publisher")
	cam := publish(pub, TrackOptions{Name: "camera", Schedule: camera(t, cameraFPS, scheduleLen), TagFrames: true})

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	require.NoError(t, pub.WaitPublished(ctx, cam))

	listed, err := s.LiveKit.listedTracks(ctx, room, pub.Identity)
	require.NoError(t, err)
	require.Contains(t, listed, cam.SID)
	assert.True(t, strings.EqualFold(mime, listed[cam.SID].MimeType), "LiveKit lists %s", listed[cam.SID].MimeType)

	base, err := ScrapeMetrics(ctx, s.Recorder.MetricsURL)
	require.NoError(t, err)

	startSent := time.Now()
	rec, err := s.Driver.StartRecording(ctx, room, cam.SID)
	require.NoError(t, err)
	started := time.Now()
	assert.Equal(t, []string{strings.ToLower(mime)}, rec.Codecs, "startRecordingResponse codecs")

	_, err = s.Driver.WaitRtpStatus(ctx, rec.From, rec.SessionID, "flowing")
	require.NoError(t, err)

	time.Sleep(time.Until(started.Add(recordFor)))

	stopSent := time.Now()
	stop, err := s.Driver.StopAndWait(ctx, rec.SessionID)
	require.NoError(t, err)
	stoppedAt := time.Now()
	assert.Equal(t, events.StopReasonNormal, stop.Reason)

	after, err := ScrapeMetrics(ctx, s.Recorder.MetricsURL)
	require.NoError(t, err)
	delta := after.Delta(base)

	out := ReadOutput(t, rec, cam.SID)
	webm := out.WebM
	// The metrics name the codec as the publication does.
	labels := map[string]string{"source": "CAMERA", "kind": string(corpus.KindVideo), "mime": mime}
	written := int(delta.Sum(metricWrittenSamples, labels))
	sent, _ := cam.SentBetween(startSent.Sub(cam.Start()), stoppedAt.Sub(cam.Start()))

	t.Logf("%s: blocks=%d keyBlocks=%d keyFrames=%d size=%dx%d pts=[%d,%d] maxGap=%dms; "+
		"trace: frames=%d packets=%d pad=%d rtx=%d plis=%v; metrics: written=%d; publisher: sent=%d plis=%v",
		ext, webm.Blocks, webm.KeyBlocks, codecKeyFrames(t, webm), webm.Width, webm.Height, webm.FirstPTS, webm.LastPTS, webm.MaxGapMs,
		out.ReadFrames, out.ReadPackets, out.PadPackets, out.RTXPackets, out.PLIs, written, sent, cam.PLIs())

	checkTrackCodec(t, cam.codec, webm)
	assert.Equal(t, ext, filepath.Ext(rec.Path))
	assert.Equal(t, [2]int{640, 360}, [2]int{webm.Width, webm.Height}, "the key frame's size in the track entry")
	assert.GreaterOrEqual(t, codecKeyFrames(t, webm), 1, "%s key frames", mime)

	minFrames := int(cameraFPS * (stopSent.Sub(started) - startupAllowance).Seconds())
	assert.GreaterOrEqual(t, webm.Blocks, minFrames, "frames written")
	assert.LessOrEqual(t, webm.Blocks, sent, "more frames written than sent")
	assert.NoError(t, webm.CheckMonotonic())
	assert.NoError(t, webm.CheckNoDuplicatePTS())
	assert.LessOrEqual(t, webm.MaxGapMs, int64(2*1000/cameraFPS), "PTS gap")

	// LiveKit starts the downtrack at a key frame it asks for, and nothing
	// is lost after it.
	assert.NotEmpty(t, cam.PLIs(), "publisher PLIs")
	assert.Empty(t, out.PLIs, "recorder keyframe requests")

	h := out.Trace.Header
	assert.Equal(t, cam.codec, h.Codec, "trace codec")
	assert.Equal(t, cam.SID, h.TrackID)
	assertTraceEnded(t, "camera", out)
	assert.LessOrEqual(t, webm.Blocks, out.ReadFrames, "frames written but never read")
	assert.LessOrEqual(t, out.ReadFrames-webm.Blocks, stopTailFrames, "frames read but not written")
	assert.Equal(t, webm.Blocks, written, "%s %v", metricWrittenSamples, labels)

	p, _ := checkPlacement(ctx, t, s.Driver, "camera", rec, frameSends(cam), stop, recorder.MaxVideoStep)

	assertEveryFrame(t, p.Blocks)
}

// assertEveryFrame checks that each block holds the frame after the one
// before it, as it must with nothing lost. A PTS gap bound alone passes a
// file that misses one frame.
func assertEveryFrame(t *testing.T, blocks []taggedBlock) {
	t.Helper()

	var breaks []string
	for i := 1; i < len(blocks); i++ {
		if prev, cur := blocks[i-1].Frame, blocks[i].Frame; cur != prev+1 {
			breaks = append(breaks, fmt.Sprintf("frame %d after frame %d", cur, prev))
		}
	}
	assert.Empty(t, breaks, "blocks whose frame does not follow the block before")
}
