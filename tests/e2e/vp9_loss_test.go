//go:build e2e && linux

package e2e

import (
	"fmt"
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestVP9UnrepairedLossRequestsKeyframe is TestUnrepairedLossRequestsKeyframe
// on a VP9 camera. The file must skip the picture that lost a packet and each
// one after it, up to the key picture the recorder's request brings.
func TestVP9UnrepairedLossRequestsKeyframe(t *testing.T) {
	for _, sc := range unrepairedLossScenarios(corpus.CodecVP9) {
		t.Run(fmt.Sprintf("%gfps", sc.fps), func(t *testing.T) { checkUnrepairedLoss(t, sc) })
	}
}
