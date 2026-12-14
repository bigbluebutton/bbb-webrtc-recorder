//go:build e2e && linux

package e2e

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/pubsub/events"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/google/uuid"
	"github.com/livekit/protocol/livekit"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bbbCameraLayers are the layers BBB's client publishes a 640x480 camera
// with under its default profile, "medium" (200 kbps). The lower layer
// comes from the "low" profile (100 kbps), which livekit-client signals as
// LOW (rid q) at 451x338. The top layer is MEDIUM (rid h). The recorder asks
// for HIGH and gets h.
var bbbCameraLayers = []*livekit.VideoLayer{
	{Quality: livekit.VideoQuality_LOW, Width: 451, Height: 338, Bitrate: 100_000},
	{Quality: livekit.VideoQuality_MEDIUM, Width: 640, Height: 480, Bitrate: 200_000},
}

// TestSimulcastMediaTimestampsPlaceEachFrame records a camera published
// with BBB's default layers, and a microphone, one session each. Midway,
// the camera stops sending h for a while, as a browser does when its
// bandwidth estimate drops. LiveKit moves the recorder to q, then back to h
// once h has flowed again for long enough.
//
// LiveKit rewrites the timestamps of the layer it switches to, through the
// publisher's sender reports. Every frame must still land where it was
// sent, as in TestMediaTimestampsPlaceEachFrame, whichever layer it came
// from.
func TestSimulcastMediaTimestampsPlaceEachFrame(t *testing.T) {
	runSimulcast(t, func(pub *Publisher) []*PubTrack {
		// Each layer is its own stream, with sequence numbers, timestamps and
		// picture IDs of its own, as libwebrtc sends them.
		q, err := corpus.GenerateVP8(corpus.VP8Options{
			FPS: simulcastCameraFPS, Duration: 30 * time.Second, Width: 451, Height: 338,
			KeyPackets: 2, DeltaPackets: 1, StartSeq: 31000, StartTS: 0x2a6b_19c4, StartPictureID: 7000,
		})
		require.NoError(t, err)
		h, err := corpus.GenerateVP8(corpus.VP8Options{
			FPS: simulcastCameraFPS, Duration: 30 * time.Second, Width: 640, Height: 480,
			StartSeq: 4000, StartTS: 0x8d10_7e22, StartPictureID: 21000,
		})
		require.NoError(t, err)

		return pub.PublishVP8Simulcast("camera",
			TrackOptions{Layer: bbbCameraLayers[0], Schedule: q, KeyframeDelay: simulcastKeyframeDelay, TagFrames: true, TagOffset: simulcastQTagOffset},
			TrackOptions{Layer: bbbCameraLayers[1], Schedule: h, KeyframeDelay: simulcastKeyframeDelay, TagFrames: true},
		)
	})
}

const (
	simulcastCameraFPS     = 20
	simulcastKeyframeDelay = 100 * time.Millisecond
	// q's frames are tagged from here, h's from 0.
	simulcastQTagOffset = 1_000_000
	// How many rooms runSimulcast tries. LiveKit sends q in about 1 of 100.
	simulcastRooms = 3
)

// simulcastRun is what runSimulcast recorded.
type simulcastRun struct {
	Cam *PubTrack // the h layer
	Rec *Recording
}

// runSimulcast records the camera whose layers publish returns, q then h,
// and a microphone, in up to simulcastRooms rooms. It checks what
// TestSimulcastMediaTimestampsPlaceEachFrame says.
//
// LiveKit can handle a new camera's first status changes of h out of order.
// It then sends q until h has stopped and flowed again for 10 s. Such a run
// has no switch from h to q, so runSimulcast starts again in a new room,
// unless a check of that run failed.
func runSimulcast(t *testing.T, publish func(*Publisher) []*PubTrack) *simulcastRun {
	t.Helper()

	// The trace needs whole payloads: sentLayerAt reads the frame tags in them.
	s := NewStack(t, StackOptions{RecorderConfig: fullTracePayloads(t)})
	for range simulcastRooms {
		if r := runSimulcastRoom(t, s, publish); r != nil {
			return r
		}
		if t.Failed() {
			require.FailNow(t, "a check failed in a room where LiveKit sent q, not h, just before h stopped")
		}
	}
	require.FailNow(t, "LiveKit sent the recorder q, not h, just before h stopped", "in each of %d rooms", simulcastRooms)

	return nil
}

// runSimulcastRoom is one try of runSimulcast, in a room of its own. It
// returns nil if LiveKit was sending the recorder q just before h stopped.
// Such a try must still pass every other check of runSimulcast.
func runSimulcastRoom(t *testing.T, s *Stack, publish func(*Publisher) []*PubTrack) *simulcastRun {
	t.Helper()

	const (
		// Before h stops, and for how long.
		beforePause = 3 * time.Second
		pauseFor    = 3 * time.Second
		// LiveKit takes h back once it has flowed for 10 s.
		upSwitchWait = 20 * time.Second
		afterUp      = 2 * time.Second
	)

	room := "e2e-simulcast-" + uuid.NewString()[:8]
	pub := s.NewPublisher(room, "e2e-publisher")
	defer pub.Close()

	audio, err := corpus.GenerateOpus(corpus.OpusOptions{Duration: 30 * time.Second})
	require.NoError(t, err)

	layers := publish(pub)
	require.Len(t, layers, 2, "camera layers")
	camQ, camH := layers[0], layers[1]
	mic := pub.PublishOpus(TrackOptions{Name: "microphone", Schedule: audio, TagFrames: true})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	require.NoError(t, pub.WaitPublished(ctx, camH, mic))

	recCam, err := s.Driver.StartRecording(ctx, room, camH.SID)
	require.NoError(t, err)
	recMic, err := s.Driver.StartRecording(ctx, room, mic.SID)
	require.NoError(t, err)

	for _, rec := range []*Recording{recCam, recMic} {
		_, err = s.Driver.WaitRtpStatus(ctx, rec.From, rec.SessionID, "flowing")
		require.NoError(t, err)
	}

	time.Sleep(beforePause)
	camH.Pause()
	paused := time.Since(camH.Start())
	time.Sleep(pauseFor)
	camH.Resume()
	resumed := time.Since(camH.Start())

	// LiveKit asks h for a key frame when it takes it back.
	require.Eventually(t, func() bool {
		return slices.ContainsFunc(camH.PLIs(), func(at time.Duration) bool { return at > resumed })
	}, upSwitchWait, 100*time.Millisecond, "LiveKit did not take h back")
	time.Sleep(afterUp)

	stops := map[string]*events.RecordingStopped{}
	for _, rec := range []*Recording{recCam, recMic} {
		stops[rec.SessionID], err = s.Driver.StopAndWait(ctx, rec.SessionID)
		require.NoError(t, err)
	}

	// Frames by tag, with when their first packet was due.
	camSends := frameSends(camH)
	for frame, at := range frameSends(camQ) {
		camSends[simulcastQTagOffset+frame] = at
	}

	places := map[string]placement{}
	for _, c := range []struct {
		name    string
		rec     *Recording
		sends   map[int]time.Time
		maxStep time.Duration
	}{{"camera", recCam, camSends, recorder.MaxVideoStep}, {"microphone", recMic, frameSends(mic), recorder.MaxAudioStep}} {
		p, _ := checkPlacement(ctx, t, s.Driver, c.name, c.rec, c.sends, stops[c.rec.SessionID], c.maxStep)
		places[c.name] = p
	}

	assertLipSync(t, "lip sync", places["camera"], places["microphone"])

	if sentLayerAt(t, recCam, camH.SID, camSends, camH.Start().Add(paused)) == "q" {
		t.Logf("camera: LiveKit was sending q just before h stopped, in room %s", room)
		return nil
	}

	// The file must hold both switches: from h to q while h was stopped,
	// and from q back to h after it resumed.
	var down, up bool
	prev := ""
	for _, b := range places["camera"].Blocks {
		layer, sentAt := "h", camSends[b.Frame].Sub(camH.Start())
		if b.Frame >= simulcastQTagOffset {
			layer = "q"
		}

		if layer != prev {
			t.Logf("camera: from %s from frame %d, sent %v after the camera started", layer, b.Frame%simulcastQTagOffset, sentAt)
		}

		down = down || (prev == "h" && layer == "q" && sentAt > paused)
		up = up || (down && prev == "q" && layer == "h" && sentAt > resumed)
		prev = layer
	}

	assert.True(t, down, "camera: no switch from h to q while h was stopped")
	assert.True(t, up, "camera: no switch from q back to h")

	return &simulcastRun{Cam: camH, Rec: recCam}
}

// sentLayerAt returns the layer, q or h, that LiveKit was sending rec at the
// time at. That is the layer of the last frame read that was sent before at,
// or "" if there is none. It comes from the trace, so a frame missing from
// the file does not change it.
func sentLayerAt(t *testing.T, rec *Recording, trackID string, sends map[int]time.Time, at time.Time) string {
	t.Helper()

	trace, err := corpus.ReadFile(TracePath(rec.Path, trackID))
	require.NoError(t, err, "trace capture")

	layer := ""
	for _, r := range trace.Records {
		// Not every packet holds its frame's tag, and padding holds none.
		tag, ok := corpus.TaggedFrame(r.Pay)
		sentAt, sent := sends[int(tag)]
		if !ok || !sent || !sentAt.Before(at) {
			continue
		}

		layer = "h"
		if tag >= simulcastQTagOffset {
			layer = "q"
		}
	}

	return layer
}
