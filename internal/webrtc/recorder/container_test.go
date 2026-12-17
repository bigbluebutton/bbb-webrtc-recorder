package recorder

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/webm"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type containerDoc struct {
	Header  webm.EBMLHeader `ebml:"EBML"`
	Segment webm.Segment    `ebml:"Segment"`
}

func readContainer(t *testing.T, file string) containerDoc {
	t.Helper()

	f, err := os.Open(file)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	var doc containerDoc
	require.NoError(t, ebml.Unmarshal(f, &doc))

	return doc
}

func readBlocks(t *testing.T, file string) [][]int64 {
	t.Helper()

	entries, blocks, err := oracle.ReadBlocks(file)
	require.NoError(t, err)

	index := make(map[uint64]int, len(entries))
	for i, e := range entries {
		index[e.TrackNumber] = i
	}
	tracks := make([][]int64, len(entries))
	for _, b := range blocks {
		i, ok := index[b.Track]
		require.True(t, ok, "a block of track %d, which has no TrackEntry", b.Track)
		tracks[i] = append(tracks[i], b.PTS)
	}

	return tracks
}

func TestOpenContainerWritesWebMTracks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "av.webm")
	writers, err := openContainer(file, 0o600, FormatWebM, []trackConfig{
		{codec: CodecVP8, width: 320, height: 240},
		{codec: CodecOpus},
	}, 32, func(error) {})
	require.NoError(t, err)
	require.Len(t, writers, 2)

	_, err = writers[0].Write(true, 0, []byte{1})
	require.NoError(t, err)
	_, err = writers[1].Write(true, 0, []byte{2})
	require.NoError(t, err)
	_, err = writers[0].Write(false, 33, []byte{3})
	require.NoError(t, err)
	for _, w := range writers {
		require.NoError(t, w.Close())
	}

	doc := readContainer(t, file)
	assert.Equal(t, "webm", doc.Header.DocType)

	tracks := doc.Segment.Tracks.TrackEntry
	require.Len(t, tracks, 2)

	assert.Equal(t, webm.TrackEntry{
		Name: "Video", TrackNumber: 1, TrackUID: 12345, CodecID: "V_VP8", TrackType: 1,
		Video: &webm.Video{PixelWidth: 320, PixelHeight: 240},
	}, tracks[0])
	assert.Equal(t, webm.TrackEntry{
		Name: "Audio", TrackNumber: 2, TrackUID: 54321, CodecID: "A_OPUS", TrackType: 2,
		CodecPrivate: []byte{'O', 'p', 'u', 's', 'H', 'e', 'a', 'd', 1, 2, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0},
		SeekPreRoll:  80_000_000,
		Audio:        &webm.Audio{SamplingFrequency: 48000, Channels: 2},
	}, tracks[1])

	assert.Equal(t, [][]int64{{0, 33}, {0}}, readBlocks(t, file))
}

// MP4 holds Opus only with its identification header, so a stream copy
// fails on a track entry without one.
func TestOpenContainerOpusTrackCopiesToMP4(t *testing.T) {
	requireFFmpeg(t)

	for _, f := range []Format{FormatWebM, FormatMKV} {
		file := filepath.Join(t.TempDir(), "audio"+f.Extension())
		writers, err := openContainer(file, 0o600, f, []trackConfig{{codec: CodecOpus}}, 32, func(error) {})
		require.NoError(t, err)
		for i := range 10 {
			_, err := writers[0].Write(true, int64(i*20), []byte{0xFC, 0xFF, 0xFE})
			require.NoError(t, err)
		}
		require.NoError(t, writers[0].Close())

		// The test reads the copy back, because ffmpeg's exit status and
		// messages vary by version. ffmpeg 4.2 exits 0 when it refuses the
		// track, and 8.0 reports a parser error at the end of every Opus copy
		// from Matroska. -strict -2 lets ffmpeg 4.2 write Opus in MP4 at all.
		mp4 := filepath.Join(t.TempDir(), "audio.mp4")
		out, err := exec.Command("ffmpeg", "-v", "error", "-i", file, "-c", "copy", "-strict", "-2", mp4).CombinedOutput()
		require.NoError(t, err, "%s: %s", f, out)

		probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", mp4).CombinedOutput()
		require.NoError(t, err, "%s: %s%s", f, out, probe)
		assert.Equal(t, "opus", strings.TrimSpace(string(probe)), "%s: %s", f, out)
	}
}

func TestOpenContainerWritesMatroskaWithCodecPrivate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "video.mkv")
	private := []byte{0x01, 0x42, 0xC0, 0x1E, 0xFF, 0xE1}
	writers, err := openContainer(file, 0o600, FormatMKV, []trackConfig{
		{codec: CodecVP8, width: 640, height: 360, codecPrivate: private},
	}, 32, func(error) {})
	require.NoError(t, err)
	require.Len(t, writers, 1)

	_, err = writers[0].Write(true, 0, []byte{1})
	require.NoError(t, err)
	require.NoError(t, writers[0].Close())

	doc := readContainer(t, file)
	assert.Equal(t, "matroska", doc.Header.DocType)
	require.Len(t, doc.Segment.Tracks.TrackEntry, 1)
	assert.Equal(t, private, doc.Segment.Tracks.TrackEntry[0].CodecPrivate)
	assert.Equal(t, uint64(640), doc.Segment.Tracks.TrackEntry[0].Video.PixelWidth)
	assert.Equal(t, uint64(360), doc.Segment.Tracks.TrackEntry[0].Video.PixelHeight)
}

func TestOpenContainerFailsOnAMissingDirectory(t *testing.T) {
	_, err := openContainer(filepath.Join(t.TempDir(), "missing", "x.webm"), 0o600, FormatWebM,
		[]trackConfig{{codec: CodecOpus}}, 32, func(error) {})
	assert.Error(t, err)
}

type failSecondWriter struct {
	bytes.Buffer
	writes int
}

func (w *failSecondWriter) Write(b []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		return 0, errors.New("disk full")
	}
	return w.Buffer.Write(b)
}

func (w *failSecondWriter) Close() error { return nil }

func TestErrorWriterReportsOneErrorAndWritesNothingAfterIt(t *testing.T) {
	inner := &failSecondWriter{}
	var errs []error
	w := &errorWriter{WriteCloser: inner, onError: func(err error) { errs = append(errs, err) }}

	for _, b := range []string{"ab", "cd", "ef"} {
		n, err := w.Write([]byte(b))
		require.NoError(t, err)
		assert.Equal(t, len(b), n)
	}
	require.Len(t, errs, 1)
	assert.EqualError(t, errs[0], "disk full")
	assert.Equal(t, "ab", inner.String())
}

func TestOpenContainerFailsOnAHeaderWriteError(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	_, err := openContainer("/dev/full", 0o600, FormatWebM, []trackConfig{{codec: CodecOpus}}, 32,
		func(error) { assert.Fail(t, "onError called for the header") })
	assert.ErrorIs(t, err, syscall.ENOSPC)
}

func TestFormatExtension(t *testing.T) {
	assert.Equal(t, ".webm", FormatWebM.Extension())
	assert.Equal(t, ".mkv", FormatMKV.Extension())
}
