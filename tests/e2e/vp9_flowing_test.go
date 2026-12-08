//go:build e2e && linux

package e2e

import "testing"

// TestVP9FlowingFollowsFirstMedia is TestH264FlowingFollowsFirstMedia on a
// VP9 camera.
func TestVP9FlowingFollowsFirstMedia(t *testing.T) {
	checkCodecFlowing(t, (*Publisher).PublishVP9, vp9Camera)
}
