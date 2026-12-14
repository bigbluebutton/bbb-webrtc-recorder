//go:build e2e && linux

package e2e

import "testing"

// dependencyDescriptorURI is the RTP header extension from which LiveKit reads
// the layer of a VP9 or AV1 frame. Without it, LiveKit reads VP9's payload
// descriptor, and forwards every layer of AV1.
const dependencyDescriptorURI = "https://aomediacodec.github.io/av1-rtp-spec/#dependency-descriptor-rtp-header-extension"

// TestBrowserVP9Camera is TestBrowserH264Camera in VP9, with BBB's hd profile.
// livekit-client publishes it as SVC L3T3_KEY. Chromium sends two spatial
// layers at hd's bitrate, and only one at the default profile's bitrate. The
// file must be .webm, with one block for each picture.
//
// With the dependency descriptor, only key pictures reach the recorder with a
// frame of each layer. The last case removes the descriptor from Chromium's
// offers. Every picture then has a frame of each layer, but LiveKit does not
// send the first picture's base layer whole. So the file must start at a key
// picture the recorder asked for, the first one read whole.
func TestBrowserVP9Camera(t *testing.T) {
	RequireBrowser(t)

	for _, c := range []browserCamera{
		{name: "no-backup", codec: CameraCodec{Video: "vp9", NoBackup: true}, listed: []string{mimeVP9}},
		{name: "vp8-backup", codec: CameraCodec{Video: "vp9"}, listed: []string{mimeVP9, "video/vp8"}},
		{name: "no-dependency-descriptor", codec: CameraCodec{Video: "vp9"}, listed: []string{mimeVP9, "video/vp8"}, noDescriptor: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.profile, c.ext = "hd", ".webm"
			checkBrowserCamera(t, c)
		})
	}
}
