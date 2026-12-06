//go:build e2e && linux

package e2e

import (
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestVP9NACKRepairUnderLoss is TestH264NACKRepairUnderLoss on a VP9 camera.
func TestVP9NACKRepairUnderLoss(t *testing.T) {
	res := checkNACKRepairUnderLoss(t, corpus.CodecVP9)

	checkTrackCodec(t, corpus.CodecVP9, res.out.WebM)
}
