//go:build e2e && linux

package e2e

import (
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// TestBrowserAV1ScreenShare is TestBrowserVP9ScreenShare in AV1.
//
// Without scalabilityMode, a large key unit can arrive too slowly for the
// jitter buffer, which then drops it. assertScreenFramesWritten allows that.
func TestBrowserAV1ScreenShare(t *testing.T) {
	RequireBrowser(t)

	t.Run("L1T3", func(t *testing.T) { checkBrowserScreenShare(t, corpus.CodecAV1, "L1T3") })
	t.Run("no-scalability-mode", func(t *testing.T) { checkBrowserScreenShare(t, corpus.CodecAV1, "") })
}
