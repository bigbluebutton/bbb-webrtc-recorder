//go:build e2e && linux

package e2e

import (
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestH264NACKRepairUnderLoss is TestNACKRepairUnderLoss on an H.264 camera.
// The file must also pass the oracle's H.264 checks.
func TestH264NACKRepairUnderLoss(t *testing.T) {
	res := checkNACKRepairUnderLoss(t, corpus.CodecH264)

	checkTrackCodec(t, corpus.CodecH264, res.out.WebM)
}
