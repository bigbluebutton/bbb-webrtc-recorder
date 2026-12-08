//go:build e2e && linux

package e2e

import (
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

const mimeVP9 = "video/vp9"

// vp9Camera is the VP9 schedule the synthetic scenarios publish: one frame a
// picture, in several packets.
func vp9Camera(t *testing.T, fps float64, d time.Duration) *corpus.Trace {
	t.Helper()

	sched, err := corpus.GenerateVP9(corpus.VP9Options{FPS: fps, Duration: d, SpreadUs: 2000})
	require.NoError(t, err)

	return sched
}

// TestVP9BaselineRecording is TestH264BaselineRecording on a VP9 camera. The
// file must be WebM and pass the oracle's VP9 checks.
func TestVP9BaselineRecording(t *testing.T) {
	checkCodecBaseline(t, webrtc.MimeTypeVP9, ".webm", (*Publisher).PublishVP9, vp9Camera)
}
