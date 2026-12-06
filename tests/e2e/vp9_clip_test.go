//go:build e2e && linux

package e2e

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/stretchr/testify/require"
)

const vp9ClipPath = "testdata/vp9-640x360-15fps.ivf"

// TestVP9ClipDecodes is TestH264ClipDecodes on a real libvpx clip.
func TestVP9ClipDecodes(t *testing.T) {
	checkClipDecodes(t, vp9ClipPath, vp9ClipSchedule(t), (*Publisher).PublishVP9)
}

func vp9ClipSchedule(t *testing.T) *corpus.Trace {
	t.Helper()

	return clipSchedule(t, corpus.CodecVP9, vp9ClipPath, ivfFrames(t, vp9ClipPath), &codecs.VP9Payloader{}, 98)
}

func ivfFrames(t *testing.T, path string) [][]byte {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	r, _, err := ivfreader.NewWith(bytes.NewReader(data))
	require.NoError(t, err)

	var frames [][]byte
	for {
		frame, _, err := r.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return frames
		}
		require.NoError(t, err)
		frames = append(frames, frame)
	}
}
