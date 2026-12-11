//go:build e2e && linux

package e2e

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBrowserH264Camera publishes Chromium's fake camera in H.264 with BBB's
// low profile, as BBB's client would with videoCodec 'h264' in its camera
// publish options. Chromium encodes it with OpenH264, and each case records it
// for 10 s. The file must be .mkv, hold H.264 and pass the oracle's checks,
// and decode with ffmpeg as in TestH264ClipDecodes. Each block must hold a
// frame read.
//
// The first case turns livekit-client's backup codec off, so LiveKit lists
// H.264 alone. The second keeps livekit-client's default, a VP8 backup. The
// recorder must still get H.264.
func TestBrowserH264Camera(t *testing.T) {
	RequireBrowser(t)

	for _, c := range []browserCamera{
		{name: "no-backup", codec: CameraCodec{Video: "h264", NoBackup: true}, listed: []string{mimeH264}},
		{name: "vp8-backup", codec: CameraCodec{Video: "h264"}, listed: []string{mimeH264, "video/vp8"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.profile, c.ext = "low", ".mkv"
			checkBrowserCamera(t, c)
		})
	}
}

type browserCamera struct {
	name    string
	profile string
	codec   CameraCodec
	listed  []string // the codecs LiveKit must list, codec first
	ext     string
	// noDescriptor removes the dependency descriptor from Chromium's offers.
	noDescriptor bool
}

// checkBrowserCamera runs TestBrowserH264Camera's scenario, with its checks, on
// the camera c.
func checkBrowserCamera(t *testing.T, c browserCamera) {
	const (
		recordFor = 10 * time.Second
		// Frames read but not written at stop, as in the baseline.
		stopTailFrames = 1
	)

	s := NewStack(t, StackOptions{RecorderConfig: fullTracePayloads(t)})
	room := "e2e-browser-camera-" + uuid.NewString()[:8]
	peer := s.NewBrowser().JoinAsBBB(room, "e2e-browser")
	if c.noDescriptor {
		peer.RemoveHeaderExtension(dependencyDescriptorURI)
	}
	cam := peer.PublishBBBCameraCodec("camera", c.profile, c.codec)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	listed, err := s.LiveKit.listedTracks(ctx, room, peer.Identity)
	require.NoError(t, err)
	require.Contains(t, listed, cam.SID)
	assert.Equal(t, c.listed, publicationCodecs(listed[cam.SID]), "the codecs LiveKit lists")
	mime := c.listed[0]

	rec := record(ctx, t, s, room, cam.SID)
	assert.Equal(t, []string{mime}, rec.Codecs, "startRecordingResponse codecs")
	assert.Equal(t, c.ext, filepath.Ext(rec.Path), "startRecordingResponse fileName")
	time.Sleep(recordFor)
	_, err = s.Driver.StopAndWait(ctx, rec.SessionID)
	require.NoError(t, err)

	stats := peer.SenderStats(cam.SID)
	require.NotEmpty(t, stats, "Chromium's senders of the camera")
	for rid, st := range stats {
		t.Logf("sender %q: %s by %s, %d packets, %d PLIs", rid, st.Codec, st.EncoderImplementation, st.PacketsSent, st.PLICount)
		assert.True(t, strings.EqualFold(mime, st.Codec), "sender %q codec %s", rid, st.Codec)
	}

	out := ReadOutput(t, rec, cam.SID)
	webm := out.WebM
	codec := corpus.Codec(c.codec.Video)
	frames := readFrames(t, out.Trace)
	layered := 0
	for _, f := range frames {
		if f.Layers > 1 {
			layered++
		}
	}
	t.Logf("%s: blocks=%d keyFrames=%d size=%dx%d pts=[%d,%d] maxGap=%dms; trace: frames=%d layered=%d plis=%v",
		c.ext, webm.Blocks, codecKeyFrames(t, webm), webm.Width, webm.Height, webm.FirstPTS, webm.LastPTS, webm.MaxGapMs,
		out.ReadFrames, layered, out.PLIs)

	if codec == corpus.CodecVP9 {
		require.Positive(t, layered, "pictures of several frames read")
	}
	if codec != corpus.CodecH264 {
		assert.Equal(t, !c.noDescriptor, slices.Contains(peer.HeaderExtensions(cam.SID), dependencyDescriptorURI),
			"Chromium sends the dependency descriptor")
	}

	assert.Equal(t, codec, out.Trace.Header.Codec, "trace codec")
	checkTrackCodec(t, codec, webm)
	assert.NoError(t, webm.CheckMonotonic())
	assert.NoError(t, webm.CheckNoDuplicatePTS())

	blocks := pairBlocks(t, out, frames)
	unwritable := 0
	if c.noDescriptor {
		unwritable = slices.IndexFunc(screenFramesRead(t, out.Trace), func(f screenFrame) bool { return f.Key && f.Complete })
		require.GreaterOrEqual(t, unwritable, 0, "a whole key picture read")
		assert.Equal(t, frames[unwritable].TS, blocks[0].Frame.TS, "the file starts at the first whole key picture read")
		// See TestBrowserVP9Camera.
		if codec == corpus.CodecVP9 {
			assert.Positive(t, unwritable, "pictures read before the first whole key picture")
		}
	}
	if unwritable > 0 {
		asked := slices.IndexFunc(out.Trace.Records, func(r corpus.Record) bool {
			return r.T == corpus.RecordPLI && r.AtUs < blocks[0].Frame.Read
		})
		assert.GreaterOrEqual(t, asked, 0, "the recorder's key frame request before the first block: %v", out.PLIs)
	} else {
		assert.Empty(t, out.PLIs, "recorder keyframe requests")
	}
	assert.LessOrEqual(t, webm.Blocks, out.ReadFrames, "frames written but never read")
	assert.LessOrEqual(t, out.ReadFrames-webm.Blocks, stopTailFrames+unwritable, "frames read but not written")

	require.GreaterOrEqual(t, len(webm.PTS), 2, "blocks")
	last := time.Duration(webm.PTS[len(webm.PTS)-1]-webm.PTS[len(webm.PTS)-2]) * time.Millisecond
	span := time.Duration(webm.LastPTS-webm.FirstPTS)*time.Millisecond + last
	t.Run("ffmpeg", func(t *testing.T) {
		checkDecodes(t, rec.Path, webm.Blocks, span, time.Duration(webm.MaxGapMs)*time.Millisecond)
	})
}
