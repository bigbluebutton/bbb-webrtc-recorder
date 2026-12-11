//go:build e2e && linux

package e2e

import "testing"

// TestAV1FlowingFollowsFirstMedia is TestH264FlowingFollowsFirstMedia on an
// AV1 camera.
func TestAV1FlowingFollowsFirstMedia(t *testing.T) {
	checkCodecFlowing(t, (*Publisher).PublishAV1, av1Camera)
}
