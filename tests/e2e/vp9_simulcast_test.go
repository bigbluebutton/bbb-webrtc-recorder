//go:build e2e && linux

package e2e

import (
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/stretchr/testify/require"
)

// TestVP9SimulcastMediaTimestampsPlaceEachFrame is
// TestH264SimulcastMediaTimestampsPlaceEachFrame on a VP9 camera.
func TestVP9SimulcastMediaTimestampsPlaceEachFrame(t *testing.T) {
	r := runSimulcast(t, func(pub *Publisher) []*PubTrack {
		q, err := corpus.GenerateVP9(corpus.VP9Options{
			FPS: simulcastCameraFPS, Duration: 30 * time.Second, Width: 451, Height: 338,
			KeyPackets: 2, DeltaPackets: 1, StartSeq: 31000, StartTS: 0x2a6b_19c4, StartPictureID: 7000,
		})
		require.NoError(t, err)
		h, err := corpus.GenerateVP9(corpus.VP9Options{
			FPS: simulcastCameraFPS, Duration: 30 * time.Second, Width: 640, Height: 480,
			SpreadUs: 2000, StartSeq: 4000, StartTS: 0x8d10_7e22, StartPictureID: 21000,
		})
		require.NoError(t, err)

		return pub.PublishVP9Simulcast("camera",
			TrackOptions{Layer: bbbCameraLayers[0], Schedule: q, KeyframeDelay: simulcastKeyframeDelay, TagFrames: true, TagOffset: simulcastQTagOffset},
			TrackOptions{Layer: bbbCameraLayers[1], Schedule: h, KeyframeDelay: simulcastKeyframeDelay, TagFrames: true},
		)
	})

	checkSimulcastTrack(t, r)
}
