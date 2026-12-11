//go:build e2e && linux

package e2e

import "testing"

// TestAV1CodecRegressionStopsAsClosed is TestH264CodecRegressionStopsAsClosed
// on an AV1 camera.
func TestAV1CodecRegressionStopsAsClosed(t *testing.T) {
	checkCodecRegression(t, av1Capability, av1Camera)
}
