//go:build e2e && linux

package e2e

import (
	"fmt"
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestAV1UnrepairedLossRequestsKeyframe is TestUnrepairedLossRequestsKeyframe
// on an AV1 camera. The file must skip the temporal unit that lost a packet
// and each one after it, up to the key unit the recorder's request brings.
func TestAV1UnrepairedLossRequestsKeyframe(t *testing.T) {
	for _, sc := range unrepairedLossScenarios(corpus.CodecAV1) {
		t.Run(fmt.Sprintf("%gfps", sc.fps), func(t *testing.T) { checkUnrepairedLoss(t, sc) })
	}
}
