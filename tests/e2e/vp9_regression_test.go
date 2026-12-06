//go:build e2e && linux

package e2e

import "testing"

// TestVP9CodecRegressionStopsAsClosed is TestH264CodecRegressionStopsAsClosed
// on a VP9 camera.
func TestVP9CodecRegressionStopsAsClosed(t *testing.T) {
	checkCodecRegression(t, vp9Capability, vp9Camera)
}
