//go:build e2e && linux

package e2e

import "testing"

// TestBrowserAV1CameraDecodesAcrossALayerSwitch is
// TestBrowserH264CameraDecodesAcrossALayerSwitch in AV1, published as in
// TestBrowserVP9CameraDecodesAcrossALayerSwitch.
//
// Each layer has its own sequence header, so a switch brings a new one. The
// blocks must hold each new one, or the frames after it do not decode. The
// CodecPrivate must keep the first, since players read it before any block.
func TestBrowserAV1CameraDecodesAcrossALayerSwitch(t *testing.T) {
	RequireBrowser(t)

	t.Run("vp8-backup", func(t *testing.T) {
		checkBrowserLayerSwitch(t, CameraCodec{Video: "av1", ScalabilityMode: "L1T3"})
	})
	t.Run("no-backup", func(t *testing.T) {
		checkBrowserLayerSwitch(t, CameraCodec{Video: "av1", ScalabilityMode: "L1T3", NoBackup: true})
	})
}
