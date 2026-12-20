//go:build e2e && linux

package e2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestH264UnpublishWritesNoBlankFrames records the H.264 clip, then the
// publisher unpublishes the camera, as a browser does when its user stops
// sharing. LiveKit closes the recorder's downtrack, and before 1.14 sends it a
// few blank 2x2 key frames first. The driver then stops the session, as the
// SFU does on track_unpublished. The blank frames must stay out of the file,
// which must hold only the clip's pictures.
func TestH264UnpublishWritesNoBlankFrames(t *testing.T) {
	const frameInterval = time.Second / clipFPS

	r := runUnpublish(t, func(pub *Publisher) *PubTrack {
		return pub.PublishH264(TrackOptions{Name: "camera", Schedule: h264ClipSchedule(t), KeyframeFromSchedule: true})
	})
	mkv := r.Out.WebM

	// pion's payloader puts only an SPS and a PPS in a STAP-A, ahead of the
	// IDR's fragments. So a STAP-A that ends a frame is a blank frame.
	blank := 0
	for _, r := range r.Out.Trace.Records {
		if r.T == corpus.RecordRTP && !r.Pad && r.M && len(r.Pay) > 0 && r.Pay[0]&0x1f == 24 {
			blank++
		}
	}

	t.Logf("blank frames read: %d", blank)

	// From 1.14 on, LiveKit sends none to a Go SDK subscriber of kind egress,
	// which the recorder is.
	var major, minor int
	_, err := fmt.Sscanf(r.LiveKitVersion, "%d.%d", &major, &minor)
	require.NoError(t, err, "livekit-server's version")
	if major == 1 && minor < 14 {
		assert.Positive(t, blank, "LiveKit's blank frames read")
	} else {
		assert.Zero(t, blank, "LiveKit's blank frames read")
	}

	span := time.Duration(mkv.LastPTS-mkv.FirstPTS)*time.Millisecond + frameInterval
	t.Run("ffmpeg", func(t *testing.T) { checkDecodes(t, r.Rec.Path, mkv.Blocks, span, frameInterval) })
	t.Run("pictures", func(t *testing.T) { checkClipPictures(t, r.Rec.Path, h264ClipPath, mkv) })
}

type unpublishRun struct {
	Rec            *Recording
	Out            *Output
	LiveKitVersion string
}

// runUnpublish records the camera that publish returns, 640x360 at 15 fps,
// until its publisher unpublishes it. It checks the file with the oracle.
func runUnpublish(t *testing.T, publish func(*Publisher) *PubTrack) *unpublishRun {
	t.Helper()

	const (
		cameraFPS = 15
		recordFor = 3 * time.Second
		// The SFU's stop follows LiveKit's track_unpublished webhook.
		stopAfterUnpublish = 500 * time.Millisecond
	)

	s := NewStack(t, StackOptions{})
	room := "e2e-unpublish-" + uuid.NewString()[:8]
	pub := s.NewPublisher(room, "e2e-publisher")
	cam := publish(pub)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	require.NoError(t, pub.WaitPublished(ctx, cam))

	rec := record(ctx, t, s, room, cam.SID)
	time.Sleep(recordFor)

	version := pub.Room.ServerInfo().GetVersion()
	require.NoError(t, pub.Room.LocalParticipant.UnpublishTrack(cam.SID))
	require.NoError(t, waitTracksUnlisted(ctx, s.LiveKit, room, pub.Identity, cam.SID))
	time.Sleep(stopAfterUnpublish)
	unrecord(ctx, t, s, "camera", rec)

	out := ReadOutput(t, rec, cam.SID)
	webm := out.WebM
	t.Logf("%s: blocks=%d keyFrames=%d size=%dx%d pts=[%d,%d] maxGap=%dms; trace: frames=%d plis=%v",
		cam.codec, webm.Blocks, codecKeyFrames(t, webm), webm.Width, webm.Height, webm.FirstPTS, webm.LastPTS, webm.MaxGapMs,
		out.ReadFrames, out.PLIs)

	checkTrackCodec(t, cam.codec, webm)
	assert.Equal(t, [2]int{640, 360}, [2]int{webm.Width, webm.Height}, "the key frame's size in the track entry")
	assert.NoError(t, webm.CheckMonotonic())
	assert.NoError(t, webm.CheckNoDuplicatePTS())
	assert.LessOrEqual(t, webm.MaxGapMs, int64(2*1000/cameraFPS), "PTS gap")

	return &unpublishRun{Rec: rec, Out: out, LiveKitVersion: version}
}
