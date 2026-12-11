//go:build e2e && linux

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBrowserH264CameraDecodesAcrossALayerSwitch publishes Chromium's
// camera in H.264 with BBB's default profile, so LiveKit forwards one of
// its two layers. Midway, the page stops sending h for a while, as in
// TestBrowserSimulcastMediaTimestamps. LiveKit then forwards q, until it
// takes h back.
//
// The file must hold h, then q, then h, and pass the oracle's H.264 checks.
// Two blocks may share a PTS only if they hold one captured frame. The frames
// read must be in the file, as assertScreenFramesWritten checks. ffmpeg must
// decode the file across both switches, as in TestH264ClipDecodes.
func TestBrowserH264CameraDecodesAcrossALayerSwitch(t *testing.T) {
	RequireBrowser(t)

	checkBrowserLayerSwitch(t, CameraCodec{Video: "h264"})
}

// checkBrowserLayerSwitch runs TestBrowserH264CameraDecodesAcrossALayerSwitch's
// scenario, with its checks, on a camera in codec.
func checkBrowserLayerSwitch(t *testing.T, codec CameraCodec) {
	const (
		dropFor = 3 * time.Second
		// How long each wait for LiveKit to take h may last. LiveKit can need h
		// to flow for 10 s, and for 10 s more if Chromium then stops h.
		// onHAfterStop and onH add 14 s.
		upSwitchWait = 40 * time.Second
		// This long with no request to h shows that LiveKit took it.
		onH = 2 * time.Second
		// The same after Chromium stopped h: over the 10 s in waitForH.
		onHAfterStop   = 12 * time.Second
		stopTailFrames = 1 // as in checkBrowserCamera
	)

	s := NewStack(t, StackOptions{RecorderConfig: fullTracePayloads(t)})
	room := "e2e-browser-switch-" + uuid.NewString()[:8]
	peer := s.NewBrowser().JoinAsBBB(room, "e2e-browser")
	cam := peer.PublishBBBCameraCodec("camera", bbbDefaultCameraProfile, codec)

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	codecs := []string{"video/" + codec.Video}
	if !codec.NoBackup {
		codecs = append(codecs, "video/vp8")
	}
	listed, err := s.LiveKit.listedTracks(ctx, room, peer.Identity)
	require.NoError(t, err)
	require.Contains(t, listed, cam.SID)
	assert.Equal(t, codecs, publicationCodecs(listed[cam.SID]), "the codecs LiveKit lists")
	assert.Equal(t, layerSizes(bbbCameraLayers), layerSizes(listedLayers(ctx, t, s.LiveKit, room, cam.SID, codecs[0])),
		"camera: the %s layers LiveKit lists", codec.Video)

	hStats := func() SenderStat {
		st, ok := peer.SenderStats(cam.SID)["h"]
		require.True(t, ok, "camera: no outbound-rtp stats for h")
		return st
	}
	// LiveKit asks h for a key frame about once a second, until it takes h. If
	// Chromium then stops h for a moment, LiveKit goes back to q, and asks h
	// again only once h has flowed for 10 s. The wait polls on the test's
	// goroutine, as testBrowserSimulcast's do.
	waitForH := func(before SenderStat, what string) {
		deadline := time.Now().Add(upSwitchWait)
		last, since, quiet := before, time.Now(), onH
		for last.PLICount == before.PLICount || time.Since(since) < quiet {
			require.True(t, time.Now().Before(deadline), "LiveKit did not take h %s, or requests to h go on", what)
			time.Sleep(250 * time.Millisecond)
			st := hStats()
			switch {
			case st.PacketsSent == last.PacketsSent:
				t.Logf("camera: h sent nothing %s, at %d packets and %d PLIs", what, st.PacketsSent, st.PLICount)
				since, quiet = time.Now(), onHAfterStop
			case st.PLICount != last.PLICount:
				since, quiet = time.Now(), onH
			}
			last = st
		}
	}

	before := hStats()
	rec := record(ctx, t, s, room, cam.SID)
	waitForH(before, "at the start")

	peer.SetCameraLayer(cam.SID, "h", false)
	dropped := time.Now()
	time.Sleep(dropFor)
	before = hStats()
	peer.SetCameraLayer(cam.SID, "h", true)
	restored := time.Now()
	waitForH(before, "back")

	_, err = s.Driver.StopAndWait(ctx, rec.SessionID)
	require.NoError(t, err)

	for rid, st := range peer.SenderStats(cam.SID) {
		t.Logf("sender %q: %s by %s, %d packets, %d PLIs", rid, st.Codec, st.EncoderImplementation, st.PacketsSent, st.PLICount)
	}

	p := placeOnCaptureClock(ctx, t, s, "camera", rec, cam.SID)
	webm := p.Out.WebM
	t.Logf("%s: blocks=%d keyFrames=%d size=%dx%d pts=[%d,%d] maxGap=%dms",
		codec.Video, webm.Blocks, codecKeyFrames(t, webm), webm.Width, webm.Height, webm.FirstPTS, webm.LastPTS, webm.MaxGapMs)
	checkTrackCodec(t, corpus.Codec(codec.Video), webm)
	assert.NoError(t, webm.CheckMonotonic())
	t.Logf("camera: %d blocks repeat an earlier block's PTS", assertRepeatsHoldOneFrame(t, "camera", p))
	assertScreenFramesWritten(t, p.Out, stopTailFrames)

	require.GreaterOrEqual(t, len(webm.PTS), 2, "blocks")
	last := time.Duration(webm.PTS[len(webm.PTS)-1]-webm.PTS[len(webm.PTS)-2]) * time.Millisecond
	span := time.Duration(webm.LastPTS-webm.FirstPTS)*time.Millisecond + last
	t.Run("ffmpeg", func(t *testing.T) {
		checkDecodes(t, rec.Path, webm.Blocks, span, time.Duration(webm.MaxGapMs)*time.Millisecond)

		// The size of each picture, one per block: baseline H.264 and VP9
		// decode in the order they are sent.
		out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v:0",
			"-show_entries", "frame=width,height", "-of", "csv=p=0:s=x", rec.Path).Output()
		require.NoError(t, err, "ffprobe frame sizes")
		sizes := strings.Fields(string(out))
		require.Len(t, sizes, len(p.Blocks), "ffprobe: pictures")

		for i := 1; i < len(p.Blocks); i++ {
			if p.Blocks[i].PTS == p.Blocks[i-1].PTS {
				t.Logf("camera: the blocks at %d ms are %s, then %s", p.Blocks[i].PTS, sizes[i-1], sizes[i])
			}
		}

		// Any size but h's is q, as in testBrowserSimulcast.
		h := fmt.Sprintf("%dx%d", bbbCameraLayers[1].Width, bbbCameraLayers[1].Height)
		var down, up bool
		prev := ""
		for i, size := range sizes {
			if size == prev {
				continue
			}

			at := p.placed(p.Blocks[i])
			t.Logf("camera: %s from the block placed %v after h stopped", size, at.Sub(dropped))
			down = down || (prev == h && at.After(dropped) && at.Before(restored))
			up = up || (down && size == h && at.After(restored))
			prev = size
		}

		assert.True(t, down, "camera: no switch from h to q while h was stopped")
		assert.True(t, up, "camera: no switch from q back to h")
	})
}
