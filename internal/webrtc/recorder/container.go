package recorder

import (
	"io"
	"os"
	"time"

	"github.com/at-wat/ebml-go/mkv"
	"github.com/at-wat/ebml-go/mkvcore"
	"github.com/at-wat/ebml-go/webm"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal"
)

// A Format is a recording's container. Its extension ends the file name.
type Format string

const (
	FormatWebM Format = "webm"
	FormatMKV  Format = "mkv"
)

// Extension is the file name extension of f, with its dot.
func (f Format) Extension() string {
	return "." + string(f)
}

// Every recording uses these track UIDs. Readers do not compare them
// across files, but GStreamer refuses a track with UID 0.
const (
	videoTrackUID = 12345
	audioTrackUID = 54321
)

// opusHead is the Opus identification header (RFC 7845, section 5.1),
// which the Matroska mapping for A_OPUS requires as CodecPrivate. It holds
// 2 channels as in the track entry, 48 kHz, mapping family 0 and no gain.
// RTP does not carry the sender's pre-skip, so the pre-skip is 0 and the
// file keeps every decoded sample.
var opusHead = []byte{'O', 'p', 'u', 's', 'H', 'e', 'a', 'd', 1, 2, 0, 0, 0x80, 0xbb, 0, 0, 0, 0, 0}

// opusSeekPreRoll is how much Opus a reader decodes before a seek point
// for valid output, as the A_OPUS mapping recommends.
const opusSeekPreRoll = 80 * time.Millisecond

// trackConfig is one track of a recording, as it is known when the file
// is created.
type trackConfig struct {
	codec         *Codec
	width, height int // video only
	codecPrivate  []byte
}

func (t trackConfig) entry(number int) webm.TrackEntry {
	e := webm.TrackEntry{
		TrackNumber:  uint64(number),
		CodecID:      t.codec.MatroskaID,
		CodecPrivate: t.codecPrivate,
	}

	if t.codec.Video {
		e.Name, e.TrackUID, e.TrackType = "Video", videoTrackUID, 1
		e.Video = &webm.Video{PixelWidth: uint64(t.width), PixelHeight: uint64(t.height)}
	} else {
		e.Name, e.TrackUID, e.TrackType = "Audio", audioTrackUID, 2
		e.Audio = &webm.Audio{SamplingFrequency: float64(t.codec.ClockRate), Channels: 2}
		// The A_OPUS mapping requires CodecDelay, the pre-skip as a duration.
		// It is 0 here, its default, which EBML lets a file leave out (RFC
		// 8794, section 11.1.19). webm.TrackEntry cannot write a 0 anyway.
		e.CodecPrivate, e.SeekPreRoll = opusHead, uint64(opusSeekPreRoll)
	}

	return e
}

// errorWriter passes the first write error to onError and drops every later
// write: bytes after a failed one would not parse.
//
// It reports success to ebml-go, which writes blocks on its own goroutine and
// by default panics there when a write fails. Nothing can recover that panic,
// so the process ends. With mkvcore.WithOnFatalHandler, ebml-go closes the
// file instead, and soon every Write to a block writer hangs.
//
// Until onError is set, a write error is returned as is, so that a failed
// file header fails NewSimpleBlockWriter.
type errorWriter struct {
	io.WriteCloser
	onError func(error)
	failed  bool
}

func (w *errorWriter) Write(b []byte) (int, error) {
	if w.failed {
		return len(b), nil
	}
	if n, err := w.WriteCloser.Write(b); err != nil {
		if w.onError == nil {
			return n, err
		}
		w.failed = true
		w.onError(err)
	}

	return len(b), nil
}

// openContainer creates file in format f with tracks and returns a block
// writer for each, in the same order. A block sorter in front of the
// writers keeps up to maxDelayedBlocks blocks to interleave the tracks by
// timestamp. onError gets the first write error after the header.
func openContainer(file string, mode os.FileMode, f Format, tracks []trackConfig, maxDelayedBlocks int, onError func(error)) ([]webm.BlockWriteCloser, error) {
	w, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return nil, err
	}

	entries := make([]webm.TrackEntry, 0, len(tracks))
	for i, t := range tracks {
		entries = append(entries, t.entry(i+1))
	}

	interceptor, err := mkvcore.NewMultiTrackBlockSorter(
		mkvcore.WithMaxDelayedPackets(maxDelayedBlocks),
		mkvcore.WithSortRule(mkvcore.BlockSorterWriteOutdated),
	)
	if err != nil {
		_ = w.Close()

		return nil, err
	}

	opts := []mkvcore.BlockWriterOption{
		mkvcore.WithSegmentInfo(&webm.Info{
			TimecodeScale: 1000000, // 1ms
			MuxingApp:     internal.AppName,
			WritingApp:    internal.AppName,
		}),
		mkvcore.WithBlockInterceptor(interceptor),
	}

	// The webm package writes its own header unless told otherwise. A copy
	// keeps the shared default unchanged.
	if f == FormatMKV {
		header := *mkv.DefaultEBMLHeader
		opts = append(opts, mkvcore.WithEBMLHeader(&header))
	}

	ew := &errorWriter{WriteCloser: w}
	writers, err := webm.NewSimpleBlockWriter(ew, entries, opts...)
	if err != nil {
		_ = w.Close()

		return nil, err
	}
	// The writers' goroutine writes no block before openContainer returns.
	ew.onError = onError

	return writers, nil
}
