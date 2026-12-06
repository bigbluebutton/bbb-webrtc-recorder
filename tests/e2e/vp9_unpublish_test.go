//go:build e2e && linux

package e2e

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestVP9UnpublishWritesEveryFrame is TestH264UnpublishWritesNoBlankFrames on
// a tagged VP9 camera. LiveKit sends no blank frames in VP9, so every frame
// read is one the camera sent, and must be in the file.
func TestVP9UnpublishWritesEveryFrame(t *testing.T) {
	// The unpublish can cut the last frame short.
	const tailFrames = 1

	r := runUnpublish(t, func(pub *Publisher) *PubTrack {
		return pub.PublishVP9(TrackOptions{Name: "camera", Schedule: vp9Camera(t, 15, 30*time.Second), TagFrames: true})
	})

	blocks := readTaggedBlocks(t, r.Rec.Path)
	assertEveryFrame(t, blocks)
	assert.LessOrEqual(t, len(blocks), r.Out.ReadFrames, "frames written but never read")
	assert.LessOrEqual(t, r.Out.ReadFrames-len(blocks), tailFrames, "frames read but not written")
}
