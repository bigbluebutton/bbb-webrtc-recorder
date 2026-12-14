//go:build e2e && linux

package e2e

import "testing"

// TestBrowserAV1Camera is TestBrowserVP9Camera in AV1, with a block for each
// temporal unit. Which layers reach the recorder depends on Chromium's CPU and
// bandwidth estimate, so no layer is required.
//
// Without the dependency descriptor, LiveKit forwards every layer. Unlike
// VP9's first picture, the first unit can be whole, and the recorder must then
// not ask for a key frame.
//
// The last case is BBB's default profile. Chromium lists two spatial layers
// in the sequence header, and at this bitrate sends only the lower one. The
// recorder must still write such units.
func TestBrowserAV1Camera(t *testing.T) {
	RequireBrowser(t)

	for _, c := range []browserCamera{
		{name: "no-backup", profile: "hd", codec: CameraCodec{Video: "av1", NoBackup: true}, listed: []string{mimeAV1}},
		{name: "vp8-backup", profile: "hd", codec: CameraCodec{Video: "av1"}, listed: []string{mimeAV1, "video/vp8"}},
		{name: "no-dependency-descriptor", profile: "hd", codec: CameraCodec{Video: "av1"}, listed: []string{mimeAV1, "video/vp8"}, noDescriptor: true},
		{name: "bbb-medium", profile: bbbDefaultCameraProfile, codec: CameraCodec{Video: "av1"}, listed: []string{mimeAV1, "video/vp8"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.ext = ".webm"
			checkBrowserCamera(t, c)
		})
	}
}
