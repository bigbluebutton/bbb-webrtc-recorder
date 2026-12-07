//go:build e2e && linux

package e2e

import (
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestBrowserVP9ScreenShare is TestBrowserH264ScreenShare in VP9. With
// scalabilityMode 'L1T3', LiveKit forwards either layer, as in H.264. Its
// frames arrive within about 0.3 s.
//
// BBB's client sets no scalabilityMode. LiveKit then takes the second layer
// for a duplicate of the first, and forwards only the first, at 500 kbps and
// 1 to 3 fps. Its key pictures take up to about 2 s to arrive.
func TestBrowserVP9ScreenShare(t *testing.T) {
	RequireBrowser(t)

	t.Run("L1T3", func(t *testing.T) { checkBrowserScreenShare(t, corpus.CodecVP9, "L1T3") })
	t.Run("no-scalability-mode", func(t *testing.T) { checkBrowserScreenShare(t, corpus.CodecVP9, "") })
}
