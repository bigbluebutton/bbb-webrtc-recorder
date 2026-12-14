//go:build e2e && linux

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireFFmpeg skips t unless ffmpeg and ffprobe are on PATH. With
// E2E_FFMPEG_REQUIRED=1, as CI sets, it fails t instead.
func requireFFmpeg(t *testing.T) {
	t.Helper()

	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			if os.Getenv("E2E_FFMPEG_REQUIRED") == "1" {
				require.FailNow(t, bin+" is not on PATH, and E2E_FFMPEG_REQUIRED=1")
			}

			t.Skipf("%s is not on PATH: the ffmpeg checks need ffmpeg and ffprobe", bin)
		}
	}
}

// requireDecoder is requireFFmpeg for a track of codec, an oracle codec id.
// It returns the ffmpeg options that choose the decoder, which go before -i.
// AV1 needs oracle.AV1Decoder, and t skips or fails without it as without
// ffmpeg. The other codecs take ffmpeg's own choice, and get no options.
func requireDecoder(t *testing.T, codec string) []string {
	t.Helper()
	requireFFmpeg(t)

	if codec != oracle.CodecAV1 {
		return nil
	}

	if err := oracle.AV1Decoder.Check(); err != nil {
		if os.Getenv("E2E_FFMPEG_REQUIRED") == "1" {
			require.NoError(t, err, "E2E_FFMPEG_REQUIRED=1")
		}

		t.Skip(err)
	}

	return oracle.AV1Decoder.Args()
}

// fpsModeFlag returns the name of ffmpeg's video sync option, read once from
// ffmpeg -h full. ffmpeg before 5.1 has only -vsync, and ffmpeg 9 only
// -fps_mode.
var fpsModeFlag = sync.OnceValue(func() string {
	out, _ := exec.Command("ffmpeg", "-hide_banner", "-h", "full").Output()
	if strings.Contains(string(out), "-fps_mode") {
		return "-fps_mode"
	}

	return "-vsync"
})

// ffprobeCodecs are ffprobe's names for the codecs checkDecodes takes.
var ffprobeCodecs = map[string]string{oracle.CodecH264: "h264", oracle.CodecVP9: "vp9", oracle.CodecAV1: "av1"}

// checkDecodes checks the recording at path, H.264, VP9 or AV1, with ffmpeg.
// The decode must print no error, conceal no frame and give as many pictures
// as frames. The file must also remux with -c copy to its own format, as
// BBB's archive step does, with a duration within interval of span.
//
// A decode with no error does not show that a VP9 or AV1 block holds its
// frame unchanged. A test of either must also call checkClipPictures, or
// compare the blocks with the frames read.
func checkDecodes(t *testing.T, path string, frames int, span, interval time.Duration) {
	t.Helper()

	sum, err := oracle.SummarizeWebM(path)
	require.NoError(t, err)

	var codec string
	for _, tr := range sum.Tracks {
		require.Contains(t, ffprobeCodecs, tr.Codec)
		codec = tr.Codec
	}
	decoder := requireDecoder(t, codec)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	// ffmpeg conceals a slice it cannot decode, and logs that below the
	// error level. -xerror makes it exit on such a frame, and -err_detect
	// explode on a minor bitstream error as well.
	//
	// At a layer switch, two layers' key frames for one captured frame can
	// share a ms PTS. The null muxer reports that as a dts error. vfr drops
	// the repeat from the null output, and every frame is still decoded.
	args := slices.Concat([]string{"-nostdin", "-v", "error", "-xerror", "-err_detect", "explode"}, decoder,
		[]string{"-i", path, fpsModeFlag(), "vfr", "-f", "null", "-"})
	out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput()
	require.NoError(t, err, "ffmpeg decode: %s", out)
	assert.Empty(t, strings.TrimSpace(string(out)), "ffmpeg decode errors")

	var probe struct {
		Streams []struct {
			CodecName    string `json:"codec_name"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			NbReadFrames string `json:"nb_read_frames"`
		} `json:"streams"`
	}
	args = []string{"-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,width,height,nb_read_frames", "-of", "json"}
	if decoder == nil {
		args = append(args, "-count_frames")
	}
	out, err = exec.CommandContext(ctx, "ffprobe", append(args, path)...).Output()
	require.NoError(t, err, "ffprobe")
	require.NoError(t, json.Unmarshal(out, &probe))
	require.Len(t, probe.Streams, 1, "ffprobe: video streams")

	st := probe.Streams[0]
	decoded := st.NbReadFrames
	// ffprobe before 8.1 has no option that picks the decoder, so ffmpeg
	// counts.
	if decoder != nil {
		decoded = strconv.Itoa(len(pictureHashes(ctx, t, path, decoder)))
	}
	t.Logf("ffprobe: %s %dx%d; %s frames decoded", st.CodecName, st.Width, st.Height, decoded)
	assert.Equal(t, ffprobeCodecs[codec], st.CodecName)
	assert.Equal(t, strconv.Itoa(frames), decoded, "frames decoded")

	ext := filepath.Ext(path)
	archived := strings.TrimSuffix(path, ext) + ".archive" + ext
	out, err = exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", path, "-c", "copy", "-y", archived).CombinedOutput()
	require.NoError(t, err, "ffmpeg -c copy: %s", out)

	out, err = exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", archived).Output()
	require.NoError(t, err, "ffprobe duration")

	duration, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	require.NoError(t, err, "ffprobe duration %q", out)
	t.Logf("remuxed to %s: duration %.3f s, media span %v", filepath.Base(archived), duration, span)
	// ffmpeg may leave the last frame's duration out. PTS are whole ms.
	assert.InDelta(t, span.Seconds(), duration, (interval + time.Millisecond).Seconds(), "the remuxed file's duration")
}

// checkClipPictures checks that each picture decoded from the recording at
// path is the clip's next one. Each block of tr, its track, must give one.
// The first may be any of the clip's, and the clip loops.
func checkClipPictures(t *testing.T, path, clip string, tr *oracle.Track) {
	t.Helper()
	decoder := requireDecoder(t, tr.Codec)

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	src := pictureHashes(ctx, t, clip, decoder)
	got := pictureHashes(ctx, t, path, decoder)
	require.Len(t, src, clipFrames, "pictures decoded from the clip")
	require.NotEmpty(t, got, "pictures decoded from the recording")
	assert.Len(t, got, tr.Blocks, "pictures decoded from the recording")

	first := slices.Index(src, got[0])
	require.GreaterOrEqual(t, first, 0, "the recording's first picture is not one of the clip's")

	var wrong []int
	for i, h := range got {
		if h != src[(first+i)%len(src)] {
			wrong = append(wrong, i)
		}
	}

	t.Logf("pictures: %d decoded, from the clip's picture %d; %d not the clip's next", len(got), first, len(wrong))
	assert.Empty(t, wrong, "decoded pictures that are not the clip's next")
}

// pictureHashes decodes the video at path with requireDecoder's options, and
// returns the MD5 of each picture, in output order.
func pictureHashes(ctx context.Context, t *testing.T, path string, decoder []string) []string {
	t.Helper()

	// passthrough keeps pictures that share a PTS.
	args := slices.Concat([]string{"-nostdin", "-v", "error"}, decoder,
		[]string{"-i", path, fpsModeFlag(), "passthrough", "-f", "framemd5", "-"})
	out, err := exec.CommandContext(ctx, "ffmpeg", args...).Output()
	require.NoError(t, err, "ffmpeg framemd5 %s", path)

	var hashes []string
	for line := range strings.Lines(string(out)) {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		fields := strings.Split(line, ",")
		hashes = append(hashes, strings.TrimSpace(fields[len(fields)-1]))
	}

	return hashes
}

// pictureSize prints as 640x480.
type pictureSize struct{ Width, Height int }

func (s pictureSize) String() string { return fmt.Sprintf("%dx%d", s.Width, s.Height) }

// showinfoSize finds the size in the line that ffmpeg's showinfo filter logs
// for each picture.
var showinfoSize = regexp.MustCompile(`showinfo.* n: *\d+ .* s:(\d+)x(\d+) `)

// pictureSizes is pictureHashes for the size of each picture. A layer switch
// can change it, and the track entry keeps the first key frame's.
func pictureSizes(ctx context.Context, t *testing.T, path string, decoder []string) []pictureSize {
	t.Helper()

	args := slices.Concat([]string{"-nostdin", "-hide_banner", "-nostats"}, decoder,
		[]string{"-i", path, "-vf", "showinfo", "-f", "null", "-"})
	out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput()
	require.NoError(t, err, "ffmpeg showinfo %s: %s", path, out)

	var sizes []pictureSize
	for _, m := range showinfoSize.FindAllSubmatch(out, -1) {
		w, err := strconv.Atoi(string(m[1]))
		require.NoError(t, err)
		h, err := strconv.Atoi(string(m[2]))
		require.NoError(t, err)
		sizes = append(sizes, pictureSize{w, h})
	}

	return sizes
}
