//go:build e2e && linux

package e2e

import "testing"

// TestBrowserVP9CameraDecodesAcrossALayerSwitch is
// TestBrowserH264CameraDecodesAcrossALayerSwitch in VP9. With simulcast and
// scalabilityMode 'L1T3', livekit-client publishes each layer as a stream of
// its own.
func TestBrowserVP9CameraDecodesAcrossALayerSwitch(t *testing.T) {
	RequireBrowser(t)

	t.Run("vp8-backup", func(t *testing.T) {
		checkBrowserLayerSwitch(t, CameraCodec{Video: "vp9", ScalabilityMode: "L1T3"})
	})
	t.Run("no-backup", func(t *testing.T) {
		checkBrowserLayerSwitch(t, CameraCodec{Video: "vp9", ScalabilityMode: "L1T3", NoBackup: true})
	})
}
