//go:build e2e && linux

package e2e

import "testing"

// TestAV1UnpublishWritesEveryFrame is TestVP9UnpublishWritesEveryFrame on an
// AV1 camera. LiveKit sends no blank frames in AV1 either.
func TestAV1UnpublishWritesEveryFrame(t *testing.T) {
	checkUnpublishWritesEveryFrame(t, (*Publisher).PublishAV1, av1Camera)
}
