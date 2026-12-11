package livekit

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/pion/rtp"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1Len is n as a leb128 length.
func av1Len(n int) []byte { return binary.AppendUvarint(nil, uint64(n)) }

func TestAV1HeaderPrefix(t *testing.T) {
	media := bytes.Repeat([]byte{liveMedia}, 60)
	cat := func(parts ...[]byte) []byte { return slices.Concat(parts...) }
	zeros := func(n int) []byte { return make([]byte, n) }
	// elem is an OBU element with its length.
	elem := func(obu []byte) []byte { return cat(av1Len(len(obu)), obu) }
	// cut is an element whose OBU keeps only its first n bytes.
	cut := func(obu []byte, n int) []byte { return cat(av1Len(len(obu)), obu[:n], zeros(len(obu)-n)) }

	const kept = 32 // of a frame header or frame OBU's payload
	seq := corpus.AV1SequenceHeaderOBU(640, 360, 1, 1)
	header := []byte{0x10, 0x00, 0x86}
	frame := cat([]byte{0x30}, header, media)
	layer := cat([]byte{0x34, 0x28}, header, media)
	sized := cat([]byte{0x32}, av1Len(len(header)+len(media)), header, media)
	frameHeader := cat([]byte{0x18}, header, media)
	tiles := cat([]byte{0x20}, media)
	metadata := cat([]byte{0x28, 0x04}, media)
	tooLong := bytes.Repeat([]byte{0x80}, 8)
	// 32 operating points, the most a sequence header can have.
	longSeq := corpus.AV1SequenceHeaderOBU(640, 360, 4, 8)
	require.Greater(t, len(longSeq), 1+kept)

	tests := []struct {
		name string
		pay  []byte
		want []byte
	}{
		{name: "empty", pay: nil, want: nil},
		{name: "aggregation header alone", pay: []byte{0x18}, want: []byte{0x18}},
		{name: "key unit", pay: cat([]byte{0x28}, elem(seq), frame), want: cat([]byte{0x28}, elem(seq), frame[:1+kept])},
		{
			name: "W = 0 with four elements", pay: cat([]byte{0x08}, elem([]byte{0x10}), elem(seq), elem(frame), elem(frame)),
			want: cat([]byte{0x08}, elem([]byte{0x10}), elem(seq), cut(frame, 1+kept), av1Len(len(frame)), frame[:1+kept]),
		},
		{
			name: "W = 3 with metadata first", pay: cat([]byte{0x38}, elem(metadata), elem(seq), frame),
			want: cat([]byte{0x38}, cut(metadata, 2), elem(seq), frame[:1+kept]),
		},
		{name: "W = 3 with one element", pay: cat([]byte{0x30}, elem(frame)), want: cat([]byte{0x30}, av1Len(len(frame)), frame[:1+kept])},
		{name: "start of a fragment", pay: cat([]byte{0x50}, frame), want: cat([]byte{0x50}, frame[:1+kept])},
		{name: "middle of a fragment", pay: cat([]byte{0xd0}, frame), want: []byte{0xd0}},
		{name: "end of a fragment, W = 0", pay: cat([]byte{0x80}, elem(seq)), want: cat([]byte{0x80}, av1Len(len(seq)))},
		{
			name: "end of a fragment, then a frame", pay: cat([]byte{0xa0}, elem(media), frame),
			want: cat([]byte{0xa0}, cut(media, 0), frame[:1+kept]),
		},
		{name: "frame with an extension", pay: cat([]byte{0x10}, layer), want: cat([]byte{0x10}, layer[:2+kept])},
		{name: "frame with obu_size", pay: cat([]byte{0x10}, sized), want: cat([]byte{0x10}, sized[:2+kept])},
		{
			name: "frame with an extension and a long obu_size", pay: cat([]byte{0x10, 0x36, 0x28, 0xbf, 0x80, 0x00}, header, media),
			want: cat([]byte{0x10, 0x36, 0x28, 0xbf, 0x80, 0x00}, header, media[:kept-3]),
		},
		{
			name: "element length longer than it needs", pay: cat([]byte{0x00, 0xc0, 0x80, 0x80, 0x00}, frame),
			want: cat([]byte{0x00, 0xc0, 0x80, 0x80, 0x00}, frame[:1+kept]),
		},
		{
			name: "element length of eight bytes", pay: cat([]byte{0x00, 0xc0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}, frame),
			want: cat([]byte{0x00, 0xc0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}, frame[:1+kept]),
		},
		{
			name: "frame header and tile groups", pay: cat([]byte{0x00}, elem(frameHeader), elem(tiles), elem(tiles)),
			want: cat([]byte{0x00}, cut(frameHeader, 1+kept), cut(tiles, 1), av1Len(len(tiles)), tiles[:1]),
		},
		{name: "frame of 32 bytes", pay: cat([]byte{0x10}, frame[:1+kept]), want: cat([]byte{0x10}, frame[:1+kept])},
		{name: "frame cut short", pay: cat([]byte{0x50}, frame[:3]), want: cat([]byte{0x50}, frame[:3])},
		{name: "sequence header with obu_size", pay: cat([]byte{0x10, 0x0a}, av1Len(len(seq)-1), seq[1:]), want: cat([]byte{0x10, 0x0a}, av1Len(len(seq)-1), seq[1:])},
		{name: "sequence header over 32 bytes", pay: cat([]byte{0x10}, longSeq), want: cat([]byte{0x10}, longSeq)},
		{name: "temporal delimiter", pay: []byte{0x10, 0x10}, want: []byte{0x10, 0x10}},
		{name: "metadata type of two bytes", pay: cat([]byte{0x10, 0x28, 0xa0, 0x01}, media), want: []byte{0x10, 0x28, 0xa0, 0x01}},
		{name: "metadata type that does not end", pay: cat([]byte{0x10, 0x28}, tooLong, media), want: cat([]byte{0x10, 0x28}, tooLong)},
		{name: "metadata without its type", pay: []byte{0x10, 0x28}, want: []byte{0x10, 0x28}},
		{name: "redundant frame header", pay: cat([]byte{0x10, 0x38}, media), want: []byte{0x10, 0x38}},
		{name: "tile list", pay: cat([]byte{0x10, 0x40}, media), want: []byte{0x10, 0x40}},
		{name: "reserved OBU type", pay: cat([]byte{0x10, 0x48}, media), want: []byte{0x10, 0x48}},
		{name: "padding OBU", pay: cat([]byte{0x10, 0x78}, media), want: []byte{0x10, 0x78}},
		{name: "length past the payload", pay: cat([]byte{0x00}, elem(seq), av1Len(90), frame), want: cat([]byte{0x00}, elem(seq), av1Len(90))},
		{
			name: "length one byte past the payload", pay: cat([]byte{0x00}, av1Len(len(frame)+1), frame),
			want: cat([]byte{0x00}, av1Len(len(frame)+1)),
		},
		{name: "zero length", pay: cat([]byte{0x00, 0x00}, frame), want: []byte{0x00, 0x00}},
		{name: "length that does not end", pay: cat([]byte{0x00}, tooLong, frame), want: cat([]byte{0x00}, tooLong)},
		{name: "length cut short", pay: cat([]byte{0x00}, elem(seq), []byte{0x80}), want: cat([]byte{0x00}, elem(seq), []byte{0x80})},
		{name: "obu_size that does not end", pay: cat([]byte{0x10, 0x32}, tooLong, frame), want: cat([]byte{0x10, 0x32}, tooLong)},
		{name: "obu_size cut short", pay: []byte{0x10, 0x32, 0x80}, want: []byte{0x10, 0x32, 0x80}},
		{
			name: "obu_size of 2^32 - 1", pay: cat([]byte{0x50, 0x32, 0xff, 0xff, 0xff, 0xff, 0x0f}, header, media),
			want: cat([]byte{0x50, 0x32, 0xff, 0xff, 0xff, 0xff, 0x0f}, header, media[:kept-3]),
		},
		{
			name: "obu_size over 2^32 - 1", pay: cat([]byte{0x10, 0x32, 0x80, 0x80, 0x80, 0x80, 0x10}, frame),
			want: []byte{0x10, 0x32, 0x80, 0x80, 0x80, 0x80, 0x10},
		},
		{name: "forbidden bit", pay: cat([]byte{0x10, 0xb0}, media), want: []byte{0x10, 0xb0}},
		{name: "extension cut short", pay: []byte{0x50, 0x34}, want: []byte{0x50, 0x34}},
		{name: "LiveKit padding", pay: zeros(255), want: []byte{0x00, 0x00}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertPrefix(t, av1HeaderPrefix, tt.pay, tt.want)
		})
	}
}

// av1Shapes are generated streams with the layers, packets and frames that
// senders use.
// Each has a key unit every 20 units, and no payload byte equal to liveMedia.
var av1Shapes = []struct {
	name string
	o    corpus.AV1Options
}{
	{"three spatial layers", corpus.AV1Options{SpatialLayers: 3}},
	{"L1T3", corpus.AV1Options{TemporalLayers: 3}},
	{"W = 0", corpus.AV1Options{AllLengths: true}},
	{"obu_size", corpus.AV1Options{SpatialLayers: 2, SizeFields: true}},
	{"tile groups", corpus.AV1Options{TileGroups: 4}},
	{"tile groups in two spatial layers", corpus.AV1Options{SpatialLayers: 2, TileGroups: 4}},
	{"hidden frames", corpus.AV1Options{AltRefInterval: 4}},
}

func av1Generate(t testing.TB, o corpus.AV1Options) *corpus.Trace {
	t.Helper()

	o.FPS, o.Frames, o.KeyInterval = 30, 60, 20
	o.KeyPackets, o.DeltaPackets, o.KeyPLen, o.DeltaPLen = 2, 2, 200, 140
	o.SpreadUs, o.StartSeq, o.StartTS, o.SSRC = 2000, 2000, 90000, 4242
	tr, err := corpus.GenerateAV1(o)
	require.NoError(t, err)
	for _, r := range tr.Records {
		require.NotContains(t, r.Pay, byte(liveMedia), "the media byte must tell media apart")
	}

	return tr
}

// withAV1Media is withMedia for an AV1 record. Its media starts
// corpus.AV1TagSkip bytes later, since GenerateAV1 trims the zeros that end a
// frame header from Pay. A capture keeps none of it.
func withAV1Media(r corpus.Record) []byte {
	r.Pay = r.Packet().Payload[:min(r.PLen, len(r.Pay)+corpus.AV1TagSkip)]

	return withMedia(r)
}

// The header prefix of a generated packet, without the zeros that end it, is
// what the generator wrote. So a capture can be compared to its input.
func TestAV1HeaderPrefixMatchesGenerator(t *testing.T) {
	for _, shape := range av1Shapes {
		t.Run(shape.name, func(t *testing.T) {
			for i, r := range av1Generate(t, shape.o).Records {
				assert.Equal(t, r.Pay, bytes.TrimRight(av1HeaderPrefix(withAV1Media(r)), "\x00"), "record %d", i)
			}
		})
	}
}

// av1Live is a camera of 60 units, whose payloads carry media past their
// headers. A padding packet follows unit 8. Unit 30 loses its last packet, so
// the writer resumes at key unit 40.
func av1Live(t *testing.T, o corpus.AV1Options) *corpus.Trace {
	t.Helper()

	tr := av1Generate(t, o)
	if o.SpatialLayers == 3 {
		// In unit 5, the middle layer's frame states its size, as in a key
		// unit, though the unit has no sequence header.
		const perUnit = 3 * 2
		tr.Records[5*perUnit+2].Pay = tr.Records[2].Pay
	}
	first := func(unit uint32) uint16 {
		i := slices.IndexFunc(tr.Records, func(r corpus.Record) bool { return r.TS == 90000+3000*unit })
		require.GreaterOrEqual(t, i, 0)

		return tr.Records[i].Seq
	}
	for i := range tr.Records {
		tr.Records[i].Pay = withAV1Media(tr.Records[i])
	}

	var err error
	tr.Records, err = corpus.Apply(tr.Records,
		corpus.DropSeqs(first(31)-1),
		corpus.Padding(first(9)-1, 1, 255),
		corpus.EOFAt(tr.Records[len(tr.Records)-1].AtUs+50000))
	require.NoError(t, err)
	require.NoError(t, tr.Validate())

	return tr
}

func TestTraceCaptureAV1(t *testing.T) {
	for _, shape := range av1Shapes {
		t.Run(shape.name, func(t *testing.T) {
			testHeaderCapture(t, av1Live(t, shape.o), func([]byte) int { return 0 })
		})
	}
}

// A reader takes its track's capture when it starts. If the track is
// subscribed again before that, two readers write to one capture.
func TestTraceCaptureAV1FromTwoReaders(t *testing.T) {
	out := &bytes.Buffer{}
	c, err := newTrackCapture(discardCloser{out}, corpus.Header{V: corpus.Version, Kind: corpus.KindVideo,
		Codec: corpus.CodecAV1, ClockRate: 90000, SSRC: 4242, Provenance: corpus.ProvenanceCapture},
		false, 0, func() int64 { return 0 }, log.WithField("trackID", "camera"))
	require.NoError(t, err)

	in := av1Generate(t, corpus.AV1Options{SpatialLayers: 3})
	require.Less(t, len(in.Records), captureQueueLen, "no record is dropped")
	var readers sync.WaitGroup
	for reader := range 2 {
		readers.Go(func() {
			for i := reader; i < len(in.Records); i += 2 {
				p := in.Records[i].Packet()
				p.Payload = withAV1Media(in.Records[i])
				c.observe(p, nil, nil)
			}
		})
	}
	readers.Wait()
	c.close()

	got, err := corpus.Read(out)
	require.NoError(t, err)
	captured := recordsOf(got, corpus.RecordRTP)
	slices.SortFunc(captured, func(a, b corpus.Record) int { return int(a.Seq) - int(b.Seq) })
	require.Len(t, captured, len(in.Records))
	for i, r := range captured {
		assert.Equal(t, in.Records[i].Pay, bytes.TrimRight(r.Pay, "\x00"), "packet %d", r.Seq)
	}
}

// av1Elements reads the elements of an AV1 payload with the corpus parser.
// end is where the last one ends in p.
func av1Elements(p []byte) (elems [][]byte, end int, err error) {
	p = slices.Clip(p)
	packet, err := corpus.ParseAV1Packet(p)
	end = min(1, len(p))
	for _, e := range packet.Elements {
		// Elements are slices of p, so their capacity gives their offset.
		end = len(p) - cap(e) + len(e)
	}

	return packet.Elements, end, err
}

// av1Read is what the corpus parser reads of the start of an OBU. payload is
// a sequence header, or the part of a frame header that a capture keeps.
type av1Read struct {
	header      corpus.AV1OBUHeader
	size, mtype uint32
	payload     []byte
	err         string
	// kept is how many bytes of the element hold all that.
	kept int
}

func readAV1Element(e []byte) av1Read {
	h, err := corpus.ParseAV1OBUHeader(e)
	if err != nil {
		return av1Read{err: err.Error(), kept: 1}
	}
	r := av1Read{header: h, kept: h.Len}
	// leb128 reads the next value, of 8 bytes at most.
	leb128 := func() uint32 {
		v, n, err := corpus.ReadAV1Leb128(e[r.kept:])
		if err != nil {
			r.err, n = err.Error(), min(len(e)-r.kept, 8)
		}
		r.kept += n

		return v
	}
	if h.HasSize {
		if r.size = leb128(); r.err != "" {
			return r
		}
	}
	payload := e[r.kept:]
	switch h.Type {
	case corpus.AV1OBUSequenceHeader:
		r.payload = payload
	case corpus.AV1OBUFrame, corpus.AV1OBUFrameHeader:
		r.payload = payload[:min(len(payload), 32)]
	case corpus.AV1OBUMetadata:
		r.mtype = leb128()
	}
	r.kept += len(r.payload)

	return r
}

// av1LongHeader reports whether p has a frame header that a capture cuts, or
// one that the corpus parser cannot tell the length of. seq is the sequence
// header in force before p.
func av1LongHeader(p []byte, seq corpus.AV1SequenceHeader) bool {
	elems, _, _ := av1Elements(p)
	for _, e := range elems {
		o, err := corpus.ParseAV1OBU(e)
		if err != nil {
			continue // the recorder refuses the packet
		}
		switch o.Type {
		case corpus.AV1OBUSequenceHeader:
			if seq, err = corpus.ParseAV1SequenceHeader(o.Payload); err != nil {
				return true
			}
		case corpus.AV1OBUFrame, corpus.AV1OBUFrameHeader:
			h, err := corpus.ParseAV1FrameHeader(o.Payload, seq, o.TemporalID, o.SpatialID)
			if (err != nil || h.Bits > 8*corpus.AV1TagSkip) && len(o.Payload) > corpus.AV1TagSkip {
				return true
			}
		}
	}

	return false
}

// av1Recorded is what the recorder makes of a key unit and then payload, as
// the one packet of the next unit.
type av1Recorded struct {
	discarded map[string]int
	keys      []bool
	// obus are the OBU headers of each block, and sizes their payloads'
	// lengths.
	obus  [][]corpus.AV1OBUHeader
	sizes [][]int
}

func recordAV1(t *testing.T, key, payload []byte) av1Recorded {
	t.Helper()

	rec := recorder.NewWebmRecorder(filepath.Join(t.TempDir(), "camera.webm"), 0o600, 256, 32, true, false)
	rec.WithContext(t.Context())
	rec.SetHasVideo(true)
	require.NoError(t, rec.SetVideoCodec(recorder.CodecAV1))
	for i, p := range [][]byte{key, payload} {
		rec.PushVideoSample(recorder.VideoSample{Follows: i > 0, Packets: []recorder.ArrivedPacket{{
			Packet: &rtp.Packet{
				Header:  rtp.Header{SequenceNumber: uint16(i), Timestamp: uint32(i) * 3000, Marker: true},
				Payload: p,
			},
			At: time.UnixMilli(int64(i) * 33),
		}}})
	}
	rec.Close()

	out := av1Recorded{discarded: maps.Clone(rec.GetStats().Video.DiscardedFrames)}
	_, blocks, err := oracle.ReadBlocks(rec.GetFilePath())
	require.NoError(t, err)
	for _, b := range blocks {
		obus, err := corpus.SplitAV1OBUs(b.Data)
		require.NoError(t, err)
		var headers []corpus.AV1OBUHeader
		var sizes []int
		for _, o := range obus {
			headers, sizes = append(headers, o.AV1OBUHeader), append(sizes, len(o.Payload))
		}
		out.keys, out.obus, out.sizes = append(out.keys, b.Key), append(out.obus, headers), append(out.sizes, sizes)
	}

	return out
}

// av1KeyStartKept is true only when the prefix keeps what IsAV1KeyFrame
// reads from a payload with these elements.
func av1KeyStartKept(elems [][]byte) bool {
	return !slices.ContainsFunc(elems, func(e []byte) bool {
		h, err := corpus.ParseAV1OBUHeader(e)

		return err != nil || h.Type == 11 || h.Type == 14
	})
}

// FuzzAV1HeaderPrefix checks the prefix of any payload. The corpus parser and
// the recorder read the same from the prefix, filled with zeros as replay
// does, as from the payload. Nothing else is kept.
func FuzzAV1HeaderPrefix(f *testing.F) {
	level := log.GetLevel()
	log.SetLevel(log.PanicLevel)
	f.Cleanup(func() { log.SetLevel(level) })

	for _, shape := range av1Shapes {
		recs := av1Generate(f, shape.o).Records
		for _, unit := range []uint32{0, 1, 4, 5} {
			for _, r := range recs {
				if r.TS == 90000+3000*unit {
					f.Add(withAV1Media(r))
				}
			}
		}
	}
	for _, p := range [][]byte{
		{},
		{0x00, 0x00, 0x00},
		{0x80, 0x02, 0xff, 0xff, 0x03, 0x30, 0x10, 0x00},
		{0x10, 0x2a, 0x85, 0x80, 0x00, 0x04, 0xff},
		{0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
		{0x10, 0x36, 0x28, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01},
	} {
		f.Add(p)
	}

	sequence := corpus.AV1SequenceHeaderOBU(640, 360, 1, 1)
	key := slices.Concat([]byte{0x28}, av1Len(len(sequence)), sequence, []byte{0x30, 0x10}, make([]byte, 40))
	o, err := corpus.ParseAV1OBU(sequence)
	require.NoError(f, err)
	seq, err := corpus.ParseAV1SequenceHeader(o.Payload)
	require.NoError(f, err)

	f.Fuzz(func(t *testing.T, pay []byte) {
		in := bytes.Clone(pay)
		prefix := av1HeaderPrefix(in)
		require.Equal(t, pay, in, "the packet is left as it is")
		require.LessOrEqual(t, len(prefix), len(pay))
		filled := make([]byte, len(pay))
		copy(filled, prefix)

		want, end, wantErr := av1Elements(pay)
		got, gotEnd, gotErr := av1Elements(filled)
		require.Equal(t, wantErr, gotErr)
		require.Equal(t, end, gotEnd)
		require.Len(t, got, len(want))
		assert.LessOrEqual(t, len(prefix), end+8, "past the last element, a length at most")
		for i, e := range want {
			require.Len(t, got[i], len(e))
			kept := 0
			if i > 0 || pay[0]&0x80 == 0 {
				r := readAV1Element(e)
				require.Equal(t, r, readAV1Element(got[i]), "element %d", i)
				kept = r.kept
			}
			assert.Equal(t, make([]byte, len(e)-kept), got[i][kept:], "element %d keeps more", i)
		}

		if wantErr == nil && av1KeyStartKept(want) {
			start := func(p []byte) bool {
				return recorder.CodecAV1.KeyFrameStart(&rtp.Packet{Payload: p})
			}
			assert.Equal(t, start(pay), start(filled), "start of a key frame")
		}

		if av1LongHeader(pay, seq) {
			return
		}
		assert.Equal(t, recordAV1(t, key, pay), recordAV1(t, key, filled))
	})
}

// The seeds captured from Chrome hold no more than a capture in header mode
// keeps, which is little or no media. Their frame headers are whole up to
// allow_intrabc, as far as corpus.ParseAV1FrameHeader reads. The recorder
// reads less, so replay tags and fills only what it does not read.
func TestCapturedAV1SeedsHoldHeadersOnly(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(corpusDir, "av1-*.ndjson.gz"))
	require.NoError(t, err)

	captured := 0
	for _, path := range paths {
		tr, err := corpus.ReadFile(path)
		require.NoError(t, err)
		if tr.Header.Provenance != corpus.ProvenanceCapture {
			continue
		}
		captured++

		var seq corpus.AV1SequenceHeader
		for _, r := range recordsOf(tr, corpus.RecordRTP) {
			at := fmt.Sprintf("%s, packet %d", filepath.Base(path), r.Seq)
			payload := r.Packet().Payload
			require.Equal(t, av1HeaderPrefix(payload), r.Pay, at)
			if r.Pad {
				continue
			}

			packet, err := corpus.ParseAV1Packet(payload)
			require.NoError(t, err, at)
			for i, e := range packet.Elements {
				if i == 0 && packet.Z {
					continue
				}
				o, err := corpus.ParseAV1OBU(e)
				require.NoError(t, err, at)
				switch o.Type {
				case corpus.AV1OBUSequenceHeader:
					seq, err = corpus.ParseAV1SequenceHeader(o.Payload)
					require.NoError(t, err, at)
				case corpus.AV1OBUFrame, corpus.AV1OBUFrameHeader:
					h, err := corpus.ParseAV1FrameHeader(o.Payload, seq, o.TemporalID, o.SpatialID)
					require.NoError(t, err, at)
					assert.LessOrEqual(t, h.Bits, 8*corpus.AV1TagSkip, at)
				}
			}
		}
	}
	assert.NotZero(t, captured)
}
