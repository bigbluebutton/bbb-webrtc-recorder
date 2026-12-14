//go:build e2e && linux

package e2e

import (
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestAV1NACKRepairUnderLoss is TestH264NACKRepairUnderLoss on an AV1 camera.
func TestAV1NACKRepairUnderLoss(t *testing.T) {
	res := checkNACKRepairUnderLoss(t, corpus.CodecAV1)

	checkTrackCodec(t, corpus.CodecAV1, res.out.WebM)
}
