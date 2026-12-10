package oracle_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/at-wat/ebml-go/webm"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1AsRead is the trace of o at 25 fps. Its payloads are whole and tagged, as
// replay reads them.
func av1AsRead(t testing.TB, o corpus.AV1Options) *corpus.Trace {
	o.FPS, o.StartSeq, o.StartTS = 25, 65530, 90000
	tr, err := corpus.GenerateAV1(o)
	require.NoError(t, err)

	for i, r := range tr.Records {
		p := r.Packet().Payload
		// The zeros that follow r.Pay can still be in an extension header or a
		// frame header. None of them reaches further than AV1TagSkip.
		for k := len(r.Pay) + corpus.AV1TagSkip; k < len(p); k++ {
			p[k] = 0x80 | byte(i+k)
		}
		corpus.TagAV1Frame(p, r.TS)
		tr.Records[i].Pay, tr.Records[i].PLen = p, len(p)
	}

	return tr
}

// av1UnitsOf is the OBUs of each temporal unit of tr.
func av1UnitsOf(t testing.TB, tr *corpus.Trace) [][]corpus.AV1OBU {
	var units [][]corpus.AV1OBU
	var obu []byte
	start := true
	for _, r := range tr.Records {
		if start {
			units = append(units, nil)
		}
		start = r.M

		p, err := corpus.ParseAV1Packet(r.Packet().Payload)
		require.NoError(t, err)
		for i, e := range p.Elements {
			obu = append(obu, e...)
			if i == len(p.Elements)-1 && p.Y {
				break
			}
			o, err := corpus.ParseAV1OBU(obu)
			require.NoError(t, err)
			units[len(units)-1] = append(units[len(units)-1], o)
			obu = nil
		}
	}

	return units
}

// av1UnitsFor is the units of the stream GenerateAV1 makes for o.
func av1UnitsFor(t testing.TB, o corpus.AV1Options) [][]corpus.AV1OBU {
	return av1UnitsOf(t, av1AsRead(t, o))
}

// av1Sized writes an OBU with its obu_size in width bytes, or in as few as it
// takes when width is 0.
func av1Sized(o corpus.AV1OBU, width int) []byte {
	b := []byte{byte(o.Type<<3) | 0x02}
	if o.Extension {
		b[0] |= 0x04
		b = append(b, byte(o.TemporalID<<5|o.SpatialID<<3))
	}
	size := binary.AppendUvarint(nil, uint64(len(o.Payload)))
	for len(size) < width {
		size[len(size)-1] |= 0x80
		size = append(size, 0)
	}

	return slices.Concat(b, size, o.Payload)
}

// av1Joined is OBUs as the recorder writes them in a block.
func av1Joined(obus ...corpus.AV1OBU) []byte {
	var b []byte
	for _, o := range obus {
		b = append(b, av1Sized(o, 0)...)
	}

	return b
}

// av1OBU is an OBU without an extension header.
func av1OBU(typ int, payload ...byte) corpus.AV1OBU {
	return corpus.AV1OBU{AV1OBUHeader: corpus.AV1OBUHeader{Type: typ}, Payload: payload}
}

// av1Layer is o with an extension header.
func av1Layer(o corpus.AV1OBU, tid, sid int) corpus.AV1OBU {
	o.Extension, o.TemporalID, o.SpatialID = true, tid, sid

	return o
}

// av1Bits is the bytes of a bit string, with zeros to the end of the last
// one. Spaces separate fields.
func av1Bits(bits string) []byte {
	bits = strings.ReplaceAll(bits, " ", "")
	b := make([]byte, (len(bits)+7)/8)
	for i, c := range bits {
		if c == '1' {
			b[i/8] |= 0x80 >> (i % 8)
		}
	}

	return b
}

// av1Private is the CodecPrivate ffmpeg writes for an 8-bit 4:2:0 stream of
// level, in the main tier, whose sequence header is seq.
func av1Private(level byte, seq corpus.AV1OBU) []byte {
	return append([]byte{0x81, level, 0x0c, 0}, av1Sized(seq, 0)...)
}

type av1Block struct {
	key  bool
	data []byte
}

func writeAV1(t testing.TB, dir string, private []byte, width, height uint64, blocks ...av1Block) *oracle.Track {
	file := writeRawIn(t, dir, []webm.TrackEntry{{
		Name: "Video", TrackNumber: 1, TrackUID: 1, CodecID: oracle.CodecAV1, TrackType: 1, CodecPrivate: private,
		Video: &webm.Video{PixelWidth: width, PixelHeight: height},
	}}, func(ws []webm.BlockWriteCloser) {
		for i, b := range blocks {
			_, err := ws[0].Write(b.key, int64(i*40), b.data)
			require.NoError(t, err)
		}
	})

	s, err := oracle.SummarizeWebM(file)
	require.NoError(t, err)
	vt := s.Track(oracle.CodecAV1)
	require.NotNil(t, vt)

	return vt
}

func TestSummarizeWebMAV1(t *testing.T) {
	for _, c := range []struct {
		name  string
		o     corpus.AV1Options
		level byte
	}{
		{"one layer", corpus.AV1Options{}, 1},
		{"three temporal layers", corpus.AV1Options{TemporalLayers: 3}, 1},
		{"three spatial layers", corpus.AV1Options{SpatialLayers: 3, TemporalLayers: 3}, 1},
		{"the top layer alone in delta units", corpus.AV1Options{SpatialLayers: 3, TopLayerOnly: true}, 1},
		{"a layer named but not sent", corpus.AV1Options{SpatialLayers: 2, SentLayers: 1}, 1},
		{"tile groups", corpus.AV1Options{SpatialLayers: 2, TileGroups: 3}, 1},
		{"hidden frames shown later", corpus.AV1Options{AltRefInterval: 2}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.o.Frames, c.o.KeyInterval, c.o.KeyPackets = 6, 3, 3
			tr := av1AsRead(t, c.o)
			units := av1UnitsOf(t, tr)
			var blocks []av1Block
			for i, u := range units {
				blocks = append(blocks, av1Block{i%3 == 0, av1Joined(u...)})
			}
			require.Len(t, blocks, 6)

			vt := writeAV1(t, t.TempDir(), av1Private(c.level, units[0][0]), 640, 360, blocks...)
			assert.Equal(t, 6, vt.Blocks)
			assert.Equal(t, 2, vt.KeyBlocks)
			assert.Equal(t, 2, vt.AV1Keyframes)
			assert.Equal(t, []bool{true, false, false, true, false, false}, vt.Keyframes)
			assert.Zero(t, vt.VP8Keyframes)
			assert.Zero(t, vt.H264Keyframes)
			assert.Zero(t, vt.VP9Keyframes)
			assert.Equal(t, []uint32{90000, 93600, 97200, 100800, 104400, 108000}, vt.Tags)
			assert.Equal(t, []bool{true, true, true, true, true, true}, vt.TagOK)
			assert.Empty(t, vt.AV1Errors)
			require.NoError(t, vt.CheckAV1())
			require.NoError(t, oracle.CheckAV1Blocks(vt, tr))

			p, err := oracle.VideoPlacement(vt, tr)
			require.NoError(t, err)
			assert.Equal(t, 6, p.Placed)
			assert.Zero(t, p.Dropped)
		})
	}
}

// av1FFmpegPrivate holds the size of each stream in the corpus's testdata/av1,
// and the CodecPrivate that ffmpeg 6.1.1 writes for it. The command is
// ffmpeg -i <name>.ivf -c copy -f matroska <name>.mkv.
var av1FFmpegPrivate = []struct {
	name, private string
	width, height uint64
	// profile is the seq_profile the recorder refuses, if any.
	profile string
}{
	{"libaom-altref", "81000c000a0a00000002afff9b5f3008", 64, 64, ""},
	{"libaom-decoder-model", "81000c000a1d040000000400000079780000000a530000035f915f90baafff9b5f2008", 64, 64, ""},
	{"libaom-error-resilient", "81000c000a0b00000002affff036be4010", 64, 64, ""},
	{"libaom-gray", "81001c000a0a00000002afff9b5f2540", 64, 64, ""},
	{"libaom-srgb", "812000000a0d20000002afff9b5f2404340080", 64, 64, "1"},
	{"libaom-still", "81000c000a0618157ffdb008", 64, 64, ""},
	{"libaom-yuv420p10", "81004c000a0a00000002afff9b5f2808", 64, 64, ""},
	{"libaom-yuv422p", "814008000a0a40000002afff9b5f2020", 64, 64, "2"},
	{"libaom-yuv444p12", "814060000a0a40000002afff9b5f2c08", 64, 64, "2"},
	{"libaom-yuv444p", "812000000a0a20000002afff9b5f2040", 64, 64, "1"},
	{"rav1e-switch", "811f0c000a0d000000f957ffc4215102020214", 64, 64, ""},
	{"svt-intra-only", "81000c000a0a00000002afff8d5f2008", 64, 64, ""},
	{"svt-resize", "81000c000a0a00000003b4ff71abe401", 160, 120, ""},
	{"svt-superres", "81000c000a0a00000002afff8d5f6008", 64, 64, ""},
}

// av1Stream is the units of a testdata stream, without their temporal
// delimiters.
func av1Stream(t testing.TB, name string) [][]corpus.AV1OBU {
	data, err := os.ReadFile(filepath.Join("..", "testdata", "av1", name+".ivf"))
	require.NoError(t, err)
	r, _, err := ivfreader.NewWith(bytes.NewReader(data))
	require.NoError(t, err)

	var units [][]corpus.AV1OBU
	for {
		unit, _, err := r.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return units
		}
		require.NoError(t, err)
		obus, err := corpus.SplitAV1OBUs(unit)
		require.NoError(t, err)
		require.Equal(t, corpus.AV1OBUTemporalDelimiter, obus[0].Type)
		units = append(units, obus[1:])
	}
}

// The streams of libaom, SVT-AV1 and rav1e hold hidden, intra-only, switch,
// resized and superres frames, and frames shown again.
func TestSummarizeWebMAV1OfEncoders(t *testing.T) {
	for _, c := range av1FFmpegPrivate {
		t.Run(c.name, func(t *testing.T) {
			private, err := hex.DecodeString(c.private)
			require.NoError(t, err)
			var blocks []av1Block
			for i, u := range av1Stream(t, c.name) {
				blocks = append(blocks, av1Block{i == 0, av1Joined(u...)})
			}

			vt := writeAV1(t, t.TempDir(), private, c.width, c.height, blocks...)
			assert.Equal(t, len(blocks), vt.Blocks)
			if c.profile != "" {
				require.NotEmpty(t, vt.AV1Errors)
				assert.Equal(t, "block 0 (PTS 0 ms): OBU 0: seq_profile "+c.profile+", want 0", vt.AV1Errors[0])

				return
			}
			assert.NoError(t, vt.CheckAV1())
			assert.Equal(t, 1, vt.AV1Keyframes)
		})
	}
}

// Frame headers under the sequence header of a 640x360 stream with one layer.
var (
	av1HiddenKey = av1OBU(corpus.AV1OBUFrame, av1Bits("0 00 0 1 1 0 0 0 11111111 0")...)
	av1IntraOnly = av1OBU(corpus.AV1OBUFrame, av1Bits("0 10 1 0 0 0 0 00000001 0")...)
	av1IntraAll  = av1OBU(corpus.AV1OBUFrame, av1Bits("0 10 1 0 0 0 0 11111111 0")...)
	av1Hidden    = av1OBU(corpus.AV1OBUFrame, av1Bits("0 01 0 1 0 0 0 0 000 00000001 000000000000000000000 0")...)
	av1Existing  = av1OBU(corpus.AV1OBUFrameHeader, av1Bits("1 110 1")...)
)

func TestSummarizeWebMAV1Checks(t *testing.T) {
	one := av1UnitsFor(t, corpus.AV1Options{Frames: 2})
	seq, key, inter := one[0][0], one[0][1], one[1][0]
	two := av1UnitsFor(t, corpus.AV1Options{Frames: 2, SpatialLayers: 2})
	seq2, low, high := two[0][0], two[0][1], two[0][2] // a key unit's layers
	low1, high1 := two[1][0], two[1][1]
	three := av1UnitsFor(t, corpus.AV1Options{Frames: 2, SpatialLayers: 3})
	bottom1, middle1, top1 := three[1][0], three[1][1], three[1][2]
	tiles := av1UnitsFor(t, corpus.AV1Options{Frames: 2, TileGroups: 1})
	tiles2 := av1UnitsFor(t, corpus.AV1Options{Frames: 2, SpatialLayers: 2, TileGroups: 1})
	header, group := tiles[1][0], tiles[1][1]
	other := av1UnitsFor(t, corpus.AV1Options{Frames: 1, Width: 320, Height: 180})

	block := func(isKey bool, obus ...corpus.AV1OBU) av1Block { return av1Block{isKey, av1Joined(obus...)} }
	first := block(true, seq, key)
	svc := block(true, seq2, low, high)
	svc3 := block(true, three[0]...)
	private, private2, private3 := av1Private(1, seq), av1Private(1, seq2), av1Private(1, three[0][0])
	hiddenLow := av1Layer(av1Hidden, 0, 0)
	hiddenHeader := av1OBU(corpus.AV1OBUFrameHeader, av1Hidden.Payload...)
	existing := func(sid int) corpus.AV1OBU { return av1Layer(av1Existing, 0, sid) }
	metadata := func(payload ...byte) corpus.AV1OBU { return av1OBU(corpus.AV1OBUMetadata, payload...) }
	damaged := func(p []byte, at int, v byte) []byte {
		p = slices.Clone(p)
		p[at] = v

		return p
	}
	// grainSeq is seq with film_grain_params_present, its last bit, flipped.
	parsed, err := corpus.ParseAV1SequenceHeader(seq.Payload)
	require.NoError(t, err)
	last := parsed.Bits - 1
	grainSeq := av1OBU(corpus.AV1OBUSequenceHeader, damaged(seq.Payload, last/8, seq.Payload[last/8]^0x80>>(last%8))...)
	// longType is the payload of a metadata OBU whose metadata_type, 4, takes n
	// bytes.
	longType := func(n int) []byte { return slices.Concat([]byte{0x84}, bytes.Repeat([]byte{0x80}, n-2), []byte{0, 2}) }
	// model is a key unit whose sequence header has a decoder model. In
	// modelSeq, only decoder_buffer_delay differs.
	model := av1Stream(t, "libaom-decoder-model")[0]
	modelSeq := av1OBU(corpus.AV1OBUSequenceHeader, damaged(model[0].Payload, 18, 0x5e)...)
	// baseSeq is seq2 with operating_point_idc 0 for its last operating point.
	baseSeq := av1OBU(corpus.AV1OBUSequenceHeader, damaged(damaged(seq2.Payload, 4, 0), 5, seq2.Payload[5]&0x7f)...)
	base, err := corpus.ParseAV1SequenceHeader(baseSeq.Payload)
	require.NoError(t, err)
	require.Len(t, base.OperatingPoints, 2)
	require.NotZero(t, base.OperatingPoints[0].IDC)
	require.Zero(t, base.OperatingPoints[1].IDC)
	// seqWith is seq with the n bits at bit at replaced by others.
	seqWith := func(at, n int, with string) corpus.AV1OBU {
		var bits strings.Builder
		for _, b := range seq.Payload {
			fmt.Fprintf(&bits, "%08b", b)
		}
		s := bits.String()[:parsed.Bits+1] // with trailing_one_bit

		return av1OBU(corpus.AV1OBUSequenceHeader, av1Bits(s[:at]+strings.ReplaceAll(with, " ", "")+s[at+n:])...)
	}
	// The first operating point of seq starts at bit 12: operating_point_idc,
	// then seq_level_idx. frame_id_numbers_present_flag follows the size, and
	// color_description_present_flag comes 5 bits before the header's end.
	const point = 12
	ids := point + 12 + 5 + 4 + 4 + parsed.FrameWidthBits + parsed.FrameHeightBits
	zeroTiming := seqWith(5, 1, "1 "+strings.Repeat("0", 64)+" 0 0")
	sameIdc := seqWith(point-5, 5+12+5, "00001 000000000000 00001 000000000000 00001")
	identity := seqWith(parsed.Bits-6, 1, "1 00000001 00000001 00000000")
	longIDs := seqWith(ids, 1, "1 1111 111")
	temporal := seqWith(point, 12, "000000000001")
	spatial := seqWith(point-5, 5+12+5, "00001 000100000001 00001 000100000000 00001")
	// idKey is a key frame header with a 25-bit current_frame_id.
	idKey := av1OBU(corpus.AV1OBUFrame, av1Bits("0 00 1 0 0 "+strings.Repeat("1", 25)+" 0 0")...)
	// capped is 8 hidden frames and a shown one in each of 4 spatial layers, and
	// more hidden ones in the first.
	capped := func(hidden int) []corpus.AV1OBU {
		var obus []corpus.AV1OBU
		for sid := range 4 {
			obus = append(obus, slices.Repeat([]corpus.AV1OBU{av1Layer(av1Hidden, 0, sid)}, 8)...)
			if sid == 0 {
				obus = append(obus, slices.Repeat([]corpus.AV1OBU{hiddenLow}, hidden)...)
			}
			obus = append(obus, existing(sid))
		}

		return obus
	}
	groups := func(n int) []corpus.AV1OBU {
		return append([]corpus.AV1OBU{header}, slices.Repeat([]corpus.AV1OBU{av1OBU(corpus.AV1OBUTileGroup, 1)}, n)...)
	}

	tests := []struct {
		name    string
		private []byte // by default that of the 640x360 stream
		blocks  []av1Block
		size    [2]uint64 // the track's, by default 640x360
		want    []string  // one per problem
	}{
		{name: "valid", blocks: []av1Block{first, block(false, inter), first}},
		{name: "valid layers", private: private2, blocks: []av1Block{svc, block(false, low1, high1), block(false, high1)}},

		// CodecPrivate.
		{
			name: "no CodecPrivate", private: []byte{}, blocks: []av1Block{first},
			want: []string{"CodecPrivate: 0 bytes, too short for an av1C and a sequence header"},
		},
		{
			name: "an av1C alone", private: private[:4], blocks: []av1Block{first},
			want: []string{"CodecPrivate: 4 bytes, too short for an av1C and a sequence header"},
		},
		{
			name: "av1C without its marker", private: damaged(private, 0, 0x01), blocks: []av1Block{first},
			want: []string{"CodecPrivate: av1C 01010c00, its sequence header gives 81010c00"},
		},
		{
			name: "av1C of another version", private: damaged(private, 0, 0x82), blocks: []av1Block{first},
			want: []string{"CodecPrivate: av1C 82010c00, its sequence header gives 81010c00"},
		},
		{
			name: "av1C of another level", private: damaged(private, 1, 0x00), blocks: []av1Block{first},
			want: []string{"CodecPrivate: av1C 81000c00, its sequence header gives 81010c00"},
		},
		{
			name: "av1C of another pixel format", private: damaged(private, 2, 0x4c), blocks: []av1Block{first},
			want: []string{"CodecPrivate: av1C 81014c00, its sequence header gives 81010c00"},
		},
		{
			name: "av1C with a presentation delay", private: damaged(private, 3, 0x10), blocks: []av1Block{first},
			want: []string{"CodecPrivate: av1C 81010c10, its sequence header gives 81010c00"},
		},
		{
			name: "a CodecPrivate OBU that is no sequence header", private: append(slices.Clone(private[:4]), av1Joined(metadata(4, 1))...),
			blocks: []av1Block{first},
			want:   []string{"CodecPrivate: an OBU of type 5, want a sequence header"},
		},
		{
			name: "two OBUs in CodecPrivate", private: slices.Concat(private, av1Joined(metadata(4, 1))),
			blocks: []av1Block{first},
			want:   []string{"CodecPrivate: 2 OBUs, want a sequence header alone"},
		},
		{
			name: "a CodecPrivate OBU without obu_size", private: slices.Concat(private[:4], []byte{0x08}, seq.Payload),
			blocks: []av1Block{first},
			want:   []string{"CodecPrivate: OBU 0: no obu_size"},
		},
		{
			name: "a CodecPrivate sequence header cut short", private: append(slices.Clone(private[:4]), av1Joined(av1OBU(1, seq.Payload[:4]...))...),
			blocks: []av1Block{first},
			want:   []string{"CodecPrivate: an AV1 header cut short"},
		},
		{
			name: "another sequence header than CodecPrivate's", private: av1Private(0, other[0][0]),
			blocks: []av1Block{first, first},
			want:   []string{"block 0 (PTS 0 ms): the first key block's sequence header is not CodecPrivate's"},
		},
		{name: "a later key block of another sequence header", blocks: []av1Block{first, block(true, other[0]...)}},

		// Sequence headers that AV1 forbids, but dav1d plays.
		{name: "zero timing info", private: av1Private(1, zeroTiming), blocks: []av1Block{block(true, zeroTiming, key)}},
		{name: "a repeated operating_point_idc", private: av1Private(1, sameIdc), blocks: []av1Block{block(true, sameIdc, key)}},
		{name: "an identity matrix with 4:2:0", private: av1Private(1, identity), blocks: []av1Block{block(true, identity, key)}},
		{name: "frame ids of 25 bits", private: av1Private(1, longIDs), blocks: []av1Block{block(true, longIDs, idKey)}},
		// Sequence headers that dav1d refuses. The recorder refuses them too.
		{
			name: "an operating point with temporal layers only", private: av1Private(1, temporal), blocks: []av1Block{block(true, temporal, key)},
			want: []string{
				"CodecPrivate: operating point 0 has operating_point_idc 0x1",
				"block 0 (PTS 0 ms): OBU 0: operating point 0 has operating_point_idc 0x1",
			},
		},
		{
			name: "a second operating point with spatial layers only", blocks: []av1Block{first, block(true, spatial, key)},
			want: []string{"block 1 (PTS 40 ms): OBU 0: operating point 1 has operating_point_idc 0x100"},
		},

		// The track's size.
		{
			name: "another width", size: [2]uint64{320, 360}, blocks: []av1Block{first, first},
			want: []string{"block 0 (PTS 0 ms): the first key block's sequence header gives 640x360, the track 320x360"},
		},
		{
			name: "another height", size: [2]uint64{640, 180}, blocks: []av1Block{first},
			want: []string{"block 0 (PTS 0 ms): the first key block's sequence header gives 640x360, the track 640x180"},
		},

		// The low overhead format.
		{
			name: "an empty block", blocks: []av1Block{first, {false, nil}},
			want: []string{"block 1 (PTS 40 ms): no OBU"},
		},
		{
			name: "an OBU without obu_size", blocks: []av1Block{first, {false, append([]byte{0x30}, inter.Payload...)}},
			want: []string{"block 1 (PTS 40 ms): OBU 0: no obu_size"},
		},
		{
			name: "a last OBU without obu_size", blocks: []av1Block{first, {true, slices.Concat(av1Joined(seq), []byte{0x30}, key.Payload)}},
			want: []string{"block 1 (PTS 40 ms): OBU 1: no obu_size"},
		},
		{
			name: "an obu_size longer than it needs", blocks: []av1Block{first, {false, av1Sized(inter, 3)}},
			want: []string{"block 1 (PTS 40 ms): OBU 0: an obu_size of 3 bytes, not its shortest form"},
		},
		{
			name: "an obu_size past the block", blocks: []av1Block{first, {false, av1Joined(inter)[:100]}},
			want: []string{"block 1 (PTS 40 ms): OBU 0: obu_size "},
		},
		{
			name: "the forbidden bit", blocks: []av1Block{first, {false, damaged(av1Joined(inter), 0, 0xb2)}},
			want: []string{"block 1 (PTS 40 ms): OBU 0: OBU forbidden bit set"},
		},

		// The OBU types a block holds.
		{
			name: "a temporal delimiter", blocks: []av1Block{first, block(true, av1OBU(corpus.AV1OBUTemporalDelimiter), seq, key)},
			want: []string{"block 1 (PTS 40 ms): OBU 0: a temporal delimiter"},
		},
		{
			name: "padding", blocks: []av1Block{first, block(false, inter, av1OBU(corpus.AV1OBUPadding, 1, 0x80))},
			want: []string{"block 1 (PTS 40 ms): OBU 1: padding"},
		},
		{
			name: "a tile list", blocks: []av1Block{first, block(false, inter, av1OBU(corpus.AV1OBUTileList, 1))},
			want: []string{"block 1 (PTS 40 ms): OBU 1: a tile list"},
		},
		{
			name: "a redundant frame header", blocks: []av1Block{first, block(false, header, group, av1OBU(corpus.AV1OBURedundantFrameHeader, header.Payload...), group)},
			want: []string{"block 1 (PTS 40 ms): OBU 2: a redundant frame header"},
		},
		{
			name: "reserved OBU types", blocks: []av1Block{first, block(false, inter, av1OBU(0, 1)), block(false, inter, av1OBU(9, 1)), block(false, inter, av1OBU(14, 1))},
			want: []string{
				"block 1 (PTS 40 ms): OBU 1: a reserved OBU type 0", "block 2 (PTS 80 ms): OBU 1: a reserved OBU type 9",
				"block 3 (PTS 120 ms): OBU 1: a reserved OBU type 14",
			},
		},
		{name: "metadata", blocks: []av1Block{first, block(false, metadata(1, 2), metadata(31, 2), inter, metadata(0x84, 0, 2), metadata(longType(8)...))}},
		{
			name: "reserved metadata", blocks: []av1Block{first, block(false, inter, metadata(0, 2)), block(false, inter, metadata(32, 2))},
			want: []string{
				"block 1 (PTS 40 ms): OBU 1: metadata of reserved type 0", "block 2 (PTS 80 ms): OBU 1: metadata of reserved type 32",
			},
		},
		{
			name: "metadata without its type", blocks: []av1Block{first, block(false, inter, metadata()), block(false, inter, metadata(0x80))},
			want: []string{
				"block 1 (PTS 40 ms): OBU 1: metadata_type: leb128: an AV1 header cut short",
				"block 2 (PTS 80 ms): OBU 1: metadata_type: leb128: an AV1 header cut short",
			},
		},
		{
			name: "a metadata_type of 9 bytes", blocks: []av1Block{first, block(false, inter, metadata(longType(9)...))},
			want: []string{"block 1 (PTS 40 ms): OBU 1: metadata_type: leb128 longer than 8 bytes"},
		},

		// The key-frame rule.
		{
			name: "the first block is not key", blocks: []av1Block{block(false, inter), first},
			want: []string{"block 0 (PTS 0 ms): the first block is not a key block"},
		},
		{
			name: "key flag without a sequence header", blocks: []av1Block{first, block(true, key)},
			want: []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{
			name: "a key unit without the key flag", blocks: []av1Block{first, block(false, seq, key)},
			want: []string{"block 1 (PTS 40 ms): a key unit without the key flag"},
		},
		{name: "a key frame without a sequence header", blocks: []av1Block{first, block(false, key)}},
		{name: "a hidden key frame", blocks: []av1Block{first, block(false, seq, av1HiddenKey, inter)}},
		{
			name: "key flag on a hidden key frame", blocks: []av1Block{first, block(true, seq, av1HiddenKey, inter)},
			want: []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{name: "an intra-only frame", blocks: []av1Block{first, block(false, seq, av1IntraOnly)}},
		{name: "an intra-only frame that refreshes every slot", blocks: []av1Block{first, block(false, seq, av1IntraAll)}},
		{
			name: "key flag on an intra-only frame", blocks: []av1Block{first, block(true, seq, av1IntraOnly)},
			want: []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{
			name: "key flag on a frame shown again", blocks: []av1Block{first, block(true, seq, av1Existing)},
			want: []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{
			name: "a key frame that is not the first", blocks: []av1Block{first, block(true, seq, av1Hidden, key)},
			want: []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{
			name: "key flag on a key frame of temporal layer 1", private: private2, blocks: []av1Block{svc, block(true, seq2, av1Layer(low, 1, 0))},
			want: []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{
			name: "key flag on a frame shown again before a key frame of the upper layer", private: private2,
			blocks: []av1Block{svc, block(true, seq2, existing(0), av1Layer(low, 0, 1))},
			want:   []string{"block 1 (PTS 40 ms): key flag set on a unit that is not a key unit"},
		},
		{name: "a key unit of the upper layer alone", private: private2, blocks: []av1Block{svc, block(true, seq2, av1Layer(low, 0, 1))}},

		// The order of OBUs and the shown frames (AV1 7.5).
		{
			name: "no frame header", blocks: []av1Block{first, block(false, seq)},
			want: []string{"block 1 (PTS 40 ms): no frame header"},
		},
		{
			name: "two shown frames", blocks: []av1Block{first, block(false, inter, inter)},
			want: []string{"block 1 (PTS 40 ms): 2 shown frames of 2, want 1"},
		},
		{
			name: "a hidden frame alone", blocks: []av1Block{first, block(false, av1Hidden)},
			want: []string{"block 1 (PTS 40 ms): 0 shown frames of 1, want 1"},
		},
		{
			name: "a shown frame and a frame shown again", blocks: []av1Block{first, block(false, inter, av1Existing)},
			want: []string{"block 1 (PTS 40 ms): 2 shown frames of 2, want 1"},
		},
		{name: "hidden frames before and after the shown one", blocks: []av1Block{first, block(false, av1Hidden, inter, av1Hidden), block(false, av1Existing)}},
		{name: "a hidden frame in the low layer", private: private2, blocks: []av1Block{svc, block(false, hiddenLow, low1, high1)}},
		{
			name: "two shown frames in spatial layer 1", private: private2, blocks: []av1Block{svc, block(false, low1, high1, high1)},
			want: []string{"block 1 (PTS 40 ms): spatial layer 1: 2 shown frames of 2, want 1"},
		},
		{
			name: "a hidden low layer", private: private2, blocks: []av1Block{svc, block(false, hiddenLow, high1)},
			want: []string{"block 1 (PTS 40 ms): spatial layer 0: 0 shown frames of 1, want 1"},
		},
		{
			name: "a hidden frame alone in spatial layer 2", private: private3, blocks: []av1Block{svc3, block(false, av1Layer(av1Hidden, 0, 2))},
			want: []string{"block 1 (PTS 40 ms): spatial layer 2: 0 shown frames of 1, want 1"},
		},
		{
			name: "a shown frame and a frame shown again in a layer", private: private2, blocks: []av1Block{svc, block(false, low1, existing(0), high1)},
			want: []string{"block 1 (PTS 40 ms): spatial layer 0: 2 shown frames of 2, want 1"},
		},
		{
			name: "a hidden frame after the shown one of its layer", private: private2, blocks: []av1Block{svc, block(false, low1, hiddenLow, high1)},
			want: []string{"block 1 (PTS 40 ms): spatial layer 0: its last frame is hidden"},
		},
		{name: "a frame shown again in each layer", private: private2, blocks: []av1Block{svc, block(false, existing(0), existing(1))}},
		{name: "frames shown again, and no coded frame in the layer", private: private2, blocks: []av1Block{svc, block(false, existing(0), existing(0), high1)}},
		{
			name: "show_existing_frame in a frame OBU", blocks: []av1Block{first, block(false, av1OBU(corpus.AV1OBUFrame, av1Existing.Payload...))},
			want: []string{"block 1 (PTS 40 ms): OBU 0: show_existing_frame in a frame OBU"},
		},
		{name: "a tile group of each layer", private: private2, blocks: []av1Block{svc, block(false, tiles2[1]...)}},
		{
			name: "a tile group before its frame header", blocks: []av1Block{first, block(false, group, header)},
			want: []string{"block 1 (PTS 40 ms): OBU 0: a tile group before a frame header of its layer"},
		},
		{
			name: "a tile group of another layer", private: private2, blocks: []av1Block{svc, block(false, tiles2[1][0], tiles2[1][1], tiles2[1][3])},
			want: []string{"block 1 (PTS 40 ms): OBU 2: a tile group before a frame header of its layer"},
		},
		{
			name: "a tile group of a frame shown again", blocks: []av1Block{first, block(false, av1Existing, group)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: a tile group after a frame OBU or a show_existing_frame header"},
		},
		{
			name: "a tile group after a hidden frame and a frame shown again", blocks: []av1Block{first, block(false, hiddenHeader, group, av1Existing, group)},
			want: []string{"block 1 (PTS 40 ms): OBU 3: a tile group after a frame OBU or a show_existing_frame header"},
		},
		{
			name: "a tile group after a frame OBU", blocks: []av1Block{first, block(false, av1Hidden, group, inter)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: a tile group after a frame OBU or a show_existing_frame header"},
		},
		{
			name: "a tile group after a frame OBU that follows a frame header", blocks: []av1Block{first, block(false, hiddenHeader, group, inter, group)},
			want: []string{"block 1 (PTS 40 ms): OBU 3: a tile group after a frame OBU or a show_existing_frame header"},
		},
		{name: "a tile group of a hidden frame after a frame shown again", blocks: []av1Block{first, block(false, av1Existing, hiddenHeader, group)}},
		{name: "a tile group of a frame header after a frame OBU", blocks: []av1Block{first, block(false, av1Hidden, header, group)}},
		{
			name: "a tile group of a layer after a frame shown again in the one below", private: private2,
			blocks: []av1Block{svc, block(false, existing(0), tiles2[1][2], tiles2[1][3])},
		},
		{
			name: "a tile group after a frame shown again in another layer", private: private2,
			blocks: []av1Block{svc, block(false, existing(0), tiles2[1][3], tiles2[1][2], tiles2[1][3])},
			want:   []string{"block 1 (PTS 40 ms): OBU 1: a tile group before a frame header of its layer"},
		},
		{
			name: "the upper layer first", private: private2, blocks: []av1Block{svc, block(false, high1, low1)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: spatial layer 0 after spatial layer 1"},
		},
		{
			name: "two temporal ids in a spatial layer", private: private2, blocks: []av1Block{svc, block(false, hiddenLow, av1Layer(low1, 1, 0), high1)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: temporal ids 0 and 1 in spatial layer 0"},
		},
		{
			name: "the middle layer last", private: private3, blocks: []av1Block{svc3, block(false, bottom1, top1, middle1)},
			want: []string{"block 1 (PTS 40 ms): OBU 2: spatial layer 1 after spatial layer 2"},
		},
		{
			name: "two temporal ids in the middle layer", private: private3,
			blocks: []av1Block{svc3, block(false, bottom1, av1Layer(av1Hidden, 0, 1), av1Layer(middle1, 1, 1))},
			want:   []string{"block 1 (PTS 40 ms): OBU 2: temporal ids 0 and 1 in spatial layer 1"},
		},
		{
			name: "metadata of the upper layer first", private: private2, blocks: []av1Block{svc, block(false, av1Layer(metadata(4, 1), 0, 1), low1, high1)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: spatial layer 0 after spatial layer 1"},
		},
		{
			name: "a sequence header of the upper layer first", private: private2, blocks: []av1Block{svc, block(true, av1Layer(seq2, 0, 1), low, high)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: spatial layer 0 after spatial layer 1"},
		},
		{
			name: "metadata of another temporal id in its layer", private: private2, blocks: []av1Block{svc, block(false, low1, av1Layer(metadata(4, 1), 1, 0), high1)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: temporal ids 0 and 1 in spatial layer 0"},
		},
		{name: "two temporal ids in two spatial layers", private: private2, blocks: []av1Block{svc, block(false, low1, av1Layer(high1, 1, 1))}},
		{
			name: "an extension header on a layer's frame alone", private: private2,
			blocks: []av1Block{svc, block(false, av1OBU(corpus.AV1OBUFrame, low1.Payload...), high1)},
			want:   []string{"block 1 (PTS 40 ms): OBU 1: an extension header on some of the unit's frames and tile groups only"},
		},
		{
			name: "a tile group without its frame header's extension", private: private2,
			blocks: []av1Block{svc, block(false, tiles2[1][0], group)},
			want:   []string{"block 1 (PTS 40 ms): OBU 1: an extension header on some of the unit's frames and tile groups only"},
		},
		{
			name: "a sequence header after the first frame header only", blocks: []av1Block{first, block(false, inter, seq)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: the first sequence header comes after a frame header"},
		},
		{name: "the sequence header again after a frame header", blocks: []av1Block{first, block(true, seq, key, seq)}},
		{
			name: "two sequence headers that differ in size", blocks: []av1Block{first, block(true, seq, other[0][0], key)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: a sequence header unlike the unit's first"},
		},
		{
			name: "two sequence headers that differ in film_grain_params_present", blocks: []av1Block{first, block(true, seq, grainSeq, key)},
			want: []string{"block 1 (PTS 40 ms): OBU 1: a sequence header unlike the unit's first"},
		},
		{
			name: "two sequence headers that differ in operating_parameters_info", private: av1Private(0, model[0]), size: [2]uint64{64, 64},
			blocks: []av1Block{block(true, slices.Insert(slices.Clone(model), 1, modelSeq)...)},
		},
		{name: "layers in the first operating point only", private: av1Private(1, baseSeq), blocks: []av1Block{block(true, baseSeq, low, high)}},
		{
			name: "a frame without a sequence header", private: []byte{}, blocks: []av1Block{{true, av1Joined(key)}},
			want: []string{
				"CodecPrivate: 0 bytes",
				"block 0 (PTS 0 ms): OBU 0: a frame without a sequence header before it",
			},
		},
		{
			name: "a sequence header cut short", blocks: []av1Block{first, block(true, av1OBU(1, seq.Payload[:4]...), key)},
			want: []string{"block 1 (PTS 40 ms): OBU 0: an AV1 header cut short"},
		},
		{
			name: "a frame header cut short", blocks: []av1Block{first, block(false, av1OBU(corpus.AV1OBUFrame, inter.Payload[:2]...))},
			want: []string{"block 1 (PTS 40 ms): OBU 0: an AV1 header cut short"},
		},
		{
			// Two shown frames are valid only under a sequence header with layers.
			name:   "a frame under the last sequence header",
			blocks: []av1Block{first, block(true, two[0]...), block(false, low1, high1), first, block(false, low1, high1)},
			want:   []string{"block 4 (PTS 160 ms): 2 shown frames of 2, want 1"},
		},

		// The recorder's limits on a unit.
		{name: "36 frames", private: private2, blocks: []av1Block{svc, block(false, capped(0)...)}},
		{
			name: "37 frames", private: private2, blocks: []av1Block{svc, block(false, capped(1)...)},
			want: []string{"block 1 (PTS 40 ms): OBU 36: more than 36 frames"},
		},
		{name: "4096 OBUs", blocks: []av1Block{first, block(false, groups(4095)...)}},
		{
			name: "4097 OBUs", blocks: []av1Block{first, block(false, groups(4096)...)},
			want: []string{"block 1 (PTS 40 ms): 4097 OBUs, more than 4096"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.size == [2]uint64{} {
				tt.size = [2]uint64{640, 360}
			}
			if tt.private == nil {
				tt.private = private
			}
			vt := writeAV1(t, t.TempDir(), tt.private, tt.size[0], tt.size[1], tt.blocks...)

			require.Len(t, vt.AV1Errors, len(tt.want), "%v", vt.AV1Errors)
			for i, want := range tt.want {
				assert.Contains(t, vt.AV1Errors[i], want)
			}
			assert.Len(t, vt.Keyframes, vt.Blocks)
			keys := slices.DeleteFunc(slices.Clone(vt.Keyframes), func(key bool) bool { return !key })
			assert.Len(t, keys, vt.AV1Keyframes)
			if tt.want == nil {
				assert.NoError(t, vt.CheckAV1())
			} else {
				assert.ErrorContains(t, vt.CheckAV1(), tt.want[0])
			}
		})
	}
}

func TestSummarizeWebMAV1Sizes(t *testing.T) {
	for _, c := range []struct {
		name  string
		o     corpus.AV1Options
		level byte
		want  string // empty if the block passes
	}{
		{name: "16 a side", o: corpus.AV1Options{Width: 16, Height: 16}},
		{name: "15 wide", o: corpus.AV1Options{Width: 15, Height: 16}, want: "OBU 0: a sequence header of 15x16, want at least 16 a side"},
		{name: "15 high", o: corpus.AV1Options{Width: 16, Height: 15}, want: "OBU 0: a sequence header of 16x15, want at least 16 a side"},
		{name: "16384 wide", o: corpus.AV1Options{Width: 16384, Height: 16}, level: 16},
		{name: "16385 wide", o: corpus.AV1Options{Width: 16385, Height: 16}, level: 31, want: "OBU 0: a sequence header of 16385x16, over AV1 level 6.3"},
		{name: "8704 high", o: corpus.AV1Options{Width: 16, Height: 8704}, level: 16},
		{name: "8705 high", o: corpus.AV1Options{Width: 16, Height: 8705}, level: 31, want: "OBU 0: a sequence header of 16x8705, over AV1 level 6.3"},
		{name: "35651584 samples", o: corpus.AV1Options{Width: 16384, Height: 2176}, level: 16},
		{name: "more samples", o: corpus.AV1Options{Width: 16384, Height: 2177}, level: 31, want: "OBU 1: a frame of 16384x2177, over AV1 level 6.3"},
		// The pixel limit applies to each frame, not to the sequence header's
		// maximum.
		{name: "a frame of 16384x8704", o: corpus.AV1Options{Width: 16384, Height: 8704}, level: 31, want: "OBU 1: a frame of 16384x8704, over AV1 level 6.3"},
		{name: "a layer of 8192x4352 under a 16384x8704 maximum", o: corpus.AV1Options{Width: 16384, Height: 8704, SpatialLayers: 2, SentLayers: 1}, level: 31},
		{name: "a layer of 16 a side", o: corpus.AV1Options{Width: 32, Height: 32, SpatialLayers: 2}},
		{name: "a layer 15 wide", o: corpus.AV1Options{Width: 30, Height: 32, SpatialLayers: 2}, want: "OBU 1: a frame of 15x16, coded 15 wide, want at least 16 a side"},
		{name: "a layer 15 high", o: corpus.AV1Options{Width: 32, Height: 30, SpatialLayers: 2}, want: "OBU 1: a frame of 16x15, coded 16 wide, want at least 16 a side"},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.o.Frames = 2
			units := av1UnitsFor(t, c.o)
			private := av1Private(c.level, units[0][0])
			vt := writeAV1(t, t.TempDir(), private, uint64(c.o.Width), uint64(c.o.Height), av1Block{true, av1Joined(units[0]...)})
			if c.want == "" {
				assert.NoError(t, vt.CheckAV1())

				return
			}
			assert.Equal(t, []string{"block 0 (PTS 0 ms): " + c.want}, vt.AV1Errors)
		})
	}
}

// The pixel limit applies to inter frames too. The key unit holds the lower
// layer of a 16384x8704 stream, and the inter frame states its own size.
func TestSummarizeWebMAV1InterFrameSamples(t *testing.T) {
	for _, c := range []struct {
		name   string
		height int
		want   string // empty if the blocks pass
	}{
		{"35651584 samples", 2176, ""},
		{"more samples", 2176 + 1, "block 1 (PTS 40 ms): OBU 0: a frame of 16384x2177, over AV1 level 6.3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			units := av1UnitsFor(t, corpus.AV1Options{Frames: 1, Width: 16384, Height: 8704, SpatialLayers: 2, SentLayers: 1})
			// An inter frame of layer 0. It refreshes slot 0, refers to it, and
			// states a width of 16384 and c.height, in 14 bits each.
			inter := av1Layer(av1OBU(corpus.AV1OBUFrame, av1Bits(fmt.Sprintf("0 01 1 0 0 0 1 000 00000001 %s 0000000 %014b %014b 0",
				strings.Repeat("000", 7), 16384-1, c.height-1))...), 0, 0)
			s, err := corpus.ParseAV1SequenceHeader(units[0][0].Payload)
			require.NoError(t, err)
			h, err := corpus.ParseAV1FrameHeader(inter.Payload, s, 0, 0)
			require.NoError(t, err)
			require.Equal(t, corpus.AV1InterFrame, h.FrameType)
			require.Equal(t, [2]int{16384, c.height}, [2]int{h.UpscaledWidth, h.FrameHeight})

			vt := writeAV1(t, t.TempDir(), av1Private(31, units[0][0]), 16384, 8704,
				av1Block{true, av1Joined(units[0]...)}, av1Block{false, av1Joined(inter)})
			if c.want == "" {
				assert.NoError(t, vt.CheckAV1())
			} else {
				assert.Equal(t, []string{c.want}, vt.AV1Errors)
			}
		})
	}
}

// With superres, the frame is decoded narrower than the size it states.
func TestSummarizeWebMAV1SuperresSizes(t *testing.T) {
	// size is frame_width_bits_minus_1, frame_height_bits_minus_1,
	// max_frame_width_minus_1 and max_frame_height_minus_1.
	for _, c := range []struct{ name, size, want string }{
		{"coded 16 wide", "0100 0100 11110 11111", ""}, // 31 x 8 / 16, rounded
		{"coded 15 wide", "0100 0100 11101 11111", "block 0 (PTS 0 ms): OBU 1: a frame of 30x32, coded 15 wide, want at least 16 a side"},
		{
			"16384x2177, coded 8192 wide", "1101 1011 11111111111111 100010000000",
			"block 0 (PTS 0 ms): OBU 1: a frame of 16384x2177, over AV1 level 6.3",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A reduced still picture header with enable_superres.
			seq := av1OBU(corpus.AV1OBUSequenceHeader, av1Bits("000 1 1 00000 "+c.size+" 0 0 0 1 0 0 0 0 0 0 00 0 0 1")...)
			s, err := corpus.ParseAV1SequenceHeader(seq.Payload)
			require.NoError(t, err)
			key := av1OBU(corpus.AV1OBUFrame, av1Bits("0 0 1 111 0")...)

			vt := writeAV1(t, t.TempDir(), av1Private(0, seq), uint64(s.MaxFrameWidth), uint64(s.MaxFrameHeight), av1Block{true, av1Joined(seq, key)})
			if c.want == "" {
				assert.NoError(t, vt.CheckAV1())
			} else {
				assert.Equal(t, []string{c.want}, vt.AV1Errors)
			}
		})
	}
}

// No stream in testdata has the high tier or a chroma sample position.
func TestSummarizeWebMAV1TierAndChromaPosition(t *testing.T) {
	// 64x64 at level 4.0 in the high tier, with chroma_sample_position 2.
	seq := av1OBU(corpus.AV1OBUSequenceHeader, av1Bits("000 0 0 0 0 00000 000000000000 01000 1 0101 0101 111111 111111 0 0 0 0 "+
		"0 0 0 0 0 1 1 0 0 0 0 0 0 0 10 0 0 1")...)
	key := av1OBU(corpus.AV1OBUFrame, av1Bits("0 00 1 0 0 0 0")...)
	private := append([]byte{0x81, 0x08, 0x8e, 0}, av1Sized(seq, 0)...)
	vt := writeAV1(t, t.TempDir(), private, 64, 64, av1Block{true, av1Joined(seq, key)})
	assert.NoError(t, vt.CheckAV1())
}

// A frame too short for a tag, such as a show_existing_frame header, does not
// hide the tag of the one after it.
func TestSummarizeWebMAV1ReadsTheFirstTag(t *testing.T) {
	units := av1UnitsFor(t, corpus.AV1Options{Frames: 2})
	vt := writeAV1(t, t.TempDir(), av1Private(1, units[0][0]), 640, 360, av1Block{true, av1Joined(units[0]...)},
		av1Block{false, av1Joined(av1Hidden, units[1][0])}, av1Block{false, av1Joined(av1Existing)})
	require.NoError(t, vt.CheckAV1())
	assert.Equal(t, []uint32{90000, 93600, 0}, vt.Tags)
	assert.Equal(t, []bool{true, true, false}, vt.TagOK)
}

func TestSplitAV1Block(t *testing.T) {
	unit := av1UnitsFor(t, corpus.AV1Options{Frames: 1, SpatialLayers: 2})[0]
	obus, err := oracle.SplitAV1Block(av1Joined(unit...))
	require.NoError(t, err)
	require.Len(t, obus, 3)
	for i, o := range obus {
		assert.Equal(t, unit[i].Type, o.Type)
		assert.Equal(t, unit[i].Extension, o.Extension)
		assert.Equal(t, unit[i].SpatialID, o.SpatialID)
		assert.Equal(t, unit[i].Payload, o.Payload)
	}

	// The OBUs before the one that fails are returned.
	for _, bad := range [][]byte{{0x30, 1}, {0x32, 0x81, 0, 1}, {0x32, 9}} {
		obus, err := oracle.SplitAV1Block(append(av1Joined(unit[0]), bad...))
		assert.ErrorContains(t, err, "OBU 1: ")
		assert.Len(t, obus, 1)
	}
}

func TestCheckAV1BlocksAgainstTheUnitsRead(t *testing.T) {
	tr := av1AsRead(t, corpus.AV1Options{Frames: 2, SpatialLayers: 3, TileGroups: 1})
	units := av1UnitsOf(t, tr)
	private := av1Private(1, units[0][0])
	changed := func(o corpus.AV1OBU) corpus.AV1OBU {
		o.Payload = slices.Clone(o.Payload)
		o.Payload[len(o.Payload)-1] ^= 1

		return o
	}

	for _, c := range []struct {
		name  string
		block func(u []corpus.AV1OBU) []corpus.AV1OBU // of unit 1: a frame header and a tile group a layer
		want  string
	}{
		{"the top layer alone", func(u []corpus.AV1OBU) []corpus.AV1OBU { return u[4:] }, "2 OBUs, 6 read"},
		{"a tile group left out", func(u []corpus.AV1OBU) []corpus.AV1OBU { return slices.Delete(u, 1, 2) }, "5 OBUs, 6 read"},
		{"a metadata OBU more", func(u []corpus.AV1OBU) []corpus.AV1OBU { return append(u, av1OBU(corpus.AV1OBUMetadata, 4)) }, "7 OBUs, 6 read"},
		{"a frame header for another", func(u []corpus.AV1OBU) []corpus.AV1OBU { u[2] = av1Layer(u[0], 0, 1); return u }, "OBU 2 is not the one read"},
		{"a tile group's data changed", func(u []corpus.AV1OBU) []corpus.AV1OBU { u[3] = changed(u[3]); return u }, "OBU 3 is not the one read"},
		{"a tile group's data cut", func(u []corpus.AV1OBU) []corpus.AV1OBU {
			u[5].Payload = u[5].Payload[:len(u[5].Payload)-1]
			return u
		}, "OBU 5 is not the one read"},
		{"another temporal id", func(u []corpus.AV1OBU) []corpus.AV1OBU {
			u[4], u[5] = av1Layer(u[4], 1, 2), av1Layer(u[5], 1, 2)
			return u
		}, "OBU 4 is not the one read"},
		{"another spatial id", func(u []corpus.AV1OBU) []corpus.AV1OBU {
			u[4], u[5] = av1Layer(u[4], 0, 3), av1Layer(u[5], 0, 3)
			return u
		}, "OBU 4 is not the one read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			vt := writeAV1(t, t.TempDir(), private, 640, 360, av1Block{true, av1Joined(units[0]...)},
				av1Block{false, av1Joined(c.block(slices.Clone(units[1]))...)})
			require.Equal(t, []uint32{90000, 93600}, vt.Tags)
			assert.NoError(t, vt.CheckAV1(), "the block is valid by itself")
			assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, tr), "block 1 (PTS 40 ms): unit 93600: "+c.want)
		})
	}

	// Without their extension headers, the layers' frames are two shown frames
	// of one layer, so only a unit of one layer passes CheckAV1.
	tr = av1AsRead(t, corpus.AV1Options{Frames: 2, TemporalLayers: 2})
	units = av1UnitsOf(t, tr)
	bare := av1OBU(corpus.AV1OBUFrame, units[0][1].Payload...)
	vt := writeAV1(t, t.TempDir(), av1Private(1, units[0][0]), 640, 360, av1Block{true, av1Joined(units[0][0], bare)})
	require.NoError(t, vt.CheckAV1())
	assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, tr), "block 0 (PTS 0 ms): unit 90000: OBU 1 is not the one read")

	// A type of the same payload.
	header := units[1][0]
	header.Type = corpus.AV1OBUFrameHeader
	vt = writeAV1(t, t.TempDir(), av1Private(1, units[0][0]), 640, 360, av1Block{true, av1Joined(units[0]...)}, av1Block{false, av1Joined(header)})
	require.NoError(t, vt.CheckAV1())
	assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, tr), "block 1 (PTS 40 ms): unit 93600: OBU 0 is not the one read")
}

func TestCheckAV1BlocksSkipsABlockOfNoUnit(t *testing.T) {
	tr := av1AsRead(t, corpus.AV1Options{Frames: 2})
	units := av1UnitsOf(t, tr)
	for i := range tr.Records {
		tr.Records[i].TS -= 90000
	}

	// The first block's tag names no unit. The second has no tag, and the
	// trace has a unit at 0.
	vt := writeAV1(t, t.TempDir(), av1Private(1, units[0][0]), 640, 360, av1Block{true, av1Joined(units[0]...)}, av1Block{false, av1Joined(av1Existing)})
	require.Equal(t, []bool{true, false}, vt.TagOK)
	assert.NoError(t, oracle.CheckAV1Blocks(vt, tr))

	vt.AV1Data = nil
	assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, tr), "2 blocks, 0 with data read")
}

// The recorder drops the OBUs a block must not hold. A sender may also keep
// obu_size, and send every element with its length.
func TestCheckAV1BlocksSkipsWhatTheRecorderDrops(t *testing.T) {
	tr := av1AsRead(t, corpus.AV1Options{Frames: 2, SizeFields: true, AllLengths: true})
	units := av1UnitsOf(t, tr)
	vt := writeAV1(t, t.TempDir(), av1Private(1, units[0][0]), 640, 360, av1Block{true, av1Joined(units[0]...)}, av1Block{false, av1Joined(units[1]...)})
	require.NoError(t, oracle.CheckAV1Blocks(vt, tr))

	// Unit 1's first packet, seq 65534, gets an OBU before its frame.
	at := slices.IndexFunc(tr.Records, func(r corpus.Record) bool { return r.TS == 93600 })
	pay := tr.Records[at].Pay
	with := func(obu ...byte) *corpus.Trace {
		out := &corpus.Trace{Header: tr.Header, Records: slices.Clone(tr.Records)}
		r := &out.Records[at]
		r.Pay = slices.Concat(pay[:1], []byte{byte(len(obu))}, obu, pay[1:])
		r.PLen = len(r.Pay)

		return out
	}
	for name, obu := range map[string][]byte{
		"a temporal delimiter":     {0x10},
		"padding":                  {0x78, 1, 0x80},
		"a tile list":              {0x40, 1},
		"a redundant frame header": {0x38, 1},
		"reserved OBU type 0":      {0x00, 1},
		"reserved OBU type 9":      {0x48, 1},
		"reserved metadata 0":      {0x28, 0, 1},
		"reserved metadata 32":     {0x28, 32, 1},
	} {
		assert.NoError(t, oracle.CheckAV1Blocks(vt, with(obu...)), name)
	}
	assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, with(0x28, 4, 1)), "unit 93600: 1 OBUs, 2 read", "metadata the recorder keeps")
	assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, with(0x28)), "unit 93600 was not read whole: sequence number 65534: metadata_type: leb128: an AV1 header cut short")
	assert.ErrorContains(t, oracle.CheckAV1Blocks(vt, with(0x28, 0x80, 0x80, 0x80, 0x80, 0x10, 1)),
		"unit 93600 was not read whole: sequence number 65534: metadata_type: leb128 over 2^32 - 1")
}

func TestCheckAV1BlocksNeedsTheUnitWhole(t *testing.T) {
	// Unit 1 has three frames of two packets each, seqs 3 to 8.
	tr := av1AsRead(t, corpus.AV1Options{Frames: 3, KeyPackets: 3, SpatialLayers: 3})
	units := av1UnitsOf(t, tr)
	vt := writeAV1(t, t.TempDir(), av1Private(1, units[0][0]), 640, 360, av1Block{true, av1Joined(units[0]...)}, av1Block{false, av1Joined(units[1]...)})
	require.Equal(t, uint16(3), tr.Records[9].Seq)
	require.Equal(t, uint16(8), tr.Records[14].Seq)

	for _, c := range []struct {
		name   string
		change func([]corpus.Record) []corpus.Record
		want   string
	}{
		{"a layer lost", func(r []corpus.Record) []corpus.Record {
			return slices.Delete(r, 11, 13)
		}, "sequence number 5 not read"},
		{"the first packet lost", func(r []corpus.Record) []corpus.Record {
			return slices.Delete(r, 9, 10)
		}, "sequence number 4: a fragment without its start"},
		{"the last packet lost", func(r []corpus.Record) []corpus.Record {
			return slices.Delete(r, 14, 15)
		}, "a fragment not ended"},
		{"a fragment without its end", func(r []corpus.Record) []corpus.Record {
			r[10].Pad = true

			return r
		}, "sequence number 5: an OBU start inside a fragment"},
		{"a fragment without its start", func(r []corpus.Record) []corpus.Record {
			r[11].Pad = true

			return r
		}, "sequence number 6: a fragment without its start"},
		{"no marker", func(r []corpus.Record) []corpus.Record {
			r[14].M = false

			return r
		}, "no marker"},
		{"a payload without an element", func(r []corpus.Record) []corpus.Record {
			r[10].Pay, r[10].PLen = r[10].Pay[:1], 1

			return r
		}, "sequence number 4: "},
		{"the forbidden bit", func(r []corpus.Record) []corpus.Record {
			r[11].Pay[1] |= 0x80

			return r
		}, "sequence number 6: OBU forbidden bit set"},
		{"padding in the unit", func(r []corpus.Record) []corpus.Record {
			recs, err := corpus.Apply(r, corpus.Padding(r[10].Seq, 2, 255))
			require.NoError(t, err)

			return recs
		}, ""},
		{"packets read again, and out of order", func(r []corpus.Record) []corpus.Record {
			r[10], r[11] = r[11], r[10]

			return slices.Insert(r, 13, r[12])
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			changed := &corpus.Trace{Header: tr.Header}
			for _, r := range tr.Records {
				r.Pay = slices.Clone(r.Pay)
				changed.Records = append(changed.Records, r)
			}
			changed.Records = c.change(changed.Records)

			err := oracle.CheckAV1Blocks(vt, changed)
			if c.want == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "block 1 (PTS 40 ms): unit 93600 was not read whole: "+c.want)
			}
		})
	}
}

// A file holds whatever the recorder wrote, so the checks must not panic on
// any of it. A block that passes is its OBUs, each written the one way
// av1Sized writes it, but for reserved header bits.
func FuzzCheckAV1(f *testing.F) {
	for _, o := range []corpus.AV1Options{{}, {SpatialLayers: 2, TemporalLayers: 2}, {AltRefInterval: 2}, {TileGroups: 2}} {
		o.Frames, o.KeyPackets, o.DeltaPackets, o.KeyPLen, o.DeltaPLen = 4, 1, 1, 200, 128
		units := av1UnitsFor(f, o)
		for _, u := range units {
			f.Add(av1Private(1, units[0][0]), av1Joined(units[0]...), av1Joined(u...))
		}
	}
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, private, first, second []byte) {
		vt := writeAV1(t, dir, private, 640, 360, av1Block{true, first}, av1Block{false, second})
		if vt.CheckAV1() != nil {
			return
		}
		assert.Equal(t, []bool{true, false}, vt.Keyframes)
		for _, data := range vt.AV1Data {
			obus, err := oracle.SplitAV1Block(data)
			require.NoError(t, err)
			assert.Len(t, av1Joined(obus...), len(data))
		}
	})
}
