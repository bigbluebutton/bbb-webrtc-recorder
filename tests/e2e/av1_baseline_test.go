//go:build e2e && linux

package e2e

import (
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/pion/webrtc/v4"
	"github.com/stretchr/testify/require"
)

const mimeAV1 = "video/av1"

// av1Camera is the AV1 schedule the synthetic scenarios publish: one frame a
// temporal unit, in several packets.
func av1Camera(t *testing.T, fps float64, d time.Duration) *corpus.Trace {
	t.Helper()

	sched, err := corpus.GenerateAV1(corpus.AV1Options{FPS: fps, Duration: d, SpreadUs: 2000})
	require.NoError(t, err)

	return sched
}

// TestAV1BaselineRecording is TestH264BaselineRecording on an AV1 camera,
// whose file is WebM.
func TestAV1BaselineRecording(t *testing.T) {
	checkCodecBaseline(t, webrtc.MimeTypeAV1, ".webm", (*Publisher).PublishAV1, av1Camera)
}
