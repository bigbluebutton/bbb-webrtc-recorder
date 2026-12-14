//go:build e2e && linux

package e2e

import (
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAV1SimulcastMediaTimestampsPlaceEachFrame is
// TestH264SimulcastMediaTimestampsPlaceEachFrame on an AV1 camera. Each
// layer has its own sequence header, so it changes at both switches. The
// recorder must write the key unit that brings a new one, not refuse it and
// ask for another.
func TestAV1SimulcastMediaTimestampsPlaceEachFrame(t *testing.T) {
	r := runSimulcast(t, func(pub *Publisher) []*PubTrack {
		q, err := corpus.GenerateAV1(corpus.AV1Options{
			FPS: simulcastCameraFPS, Duration: 30 * time.Second, Width: 451, Height: 338,
			KeyPackets: 2, DeltaPackets: 1, StartSeq: 31000, StartTS: 0x2a6b_19c4,
		})
		require.NoError(t, err)
		h, err := corpus.GenerateAV1(corpus.AV1Options{
			FPS: simulcastCameraFPS, Duration: 30 * time.Second, Width: 640, Height: 480,
			SpreadUs: 2000, StartSeq: 4000, StartTS: 0x8d10_7e22,
		})
		require.NoError(t, err)

		return pub.PublishAV1Simulcast("camera",
			TrackOptions{Layer: bbbCameraLayers[0], Schedule: q, KeyframeDelay: simulcastKeyframeDelay, TagFrames: true, TagOffset: simulcastQTagOffset},
			TrackOptions{Layer: bbbCameraLayers[1], Schedule: h, KeyframeDelay: simulcastKeyframeDelay, TagFrames: true},
		)
	})

	out := checkSimulcastTrack(t, r)
	assert.Empty(t, out.PLIs, "recorder keyframe requests")
}
