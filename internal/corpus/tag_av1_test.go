package corpus

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1TagSpans returns the offsets in payload where TagAV1Frame should
// write the tag.
func av1TagSpans(t *testing.T, payload []byte) []int {
	t.Helper()

	p, err := ParseAV1Packet(payload)
	require.NoError(t, err)
	var at []int
	for k, e := range p.Elements {
		if k == 0 && p.Z {
			continue
		}
		h, err := ParseAV1OBUHeader(e)
		require.NoError(t, err)
		if h.Type != AV1OBUFrame && h.Type != AV1OBUFrameHeader {
			continue
		}
		off := h.Len
		if h.HasSize {
			_, n, err := readAV1Leb128(e[off:])
			require.NoError(t, err)
			off += n
		}
		at = append(at, cap(payload)-cap(e)+off+AV1TagSkip)
	}

	return at
}

// Each frame takes the tag, in the packet that starts it.
func TestTagAV1Frame(t *testing.T) {
	for _, c := range []struct {
		name string
		o    AV1Options
	}{
		{"one layer", AV1Options{}},
		{"three spatial layers", AV1Options{SpatialLayers: 3, TemporalLayers: 3}},
		{"one packet per frame", AV1Options{SpatialLayers: 2, KeyPackets: 1, DeltaPackets: 1}},
		{"OBUs with obu_size", AV1Options{SizeFields: true}},
		{"one spatial layer, two temporal layers", AV1Options{TemporalLayers: 2}},
		{"every element with its length", AV1Options{AllLengths: true}},
		{"tile groups", AV1Options{TileGroups: 3}},
		{"hidden frames shown later", AV1Options{AltRefInterval: 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := c.o
			o.FPS, o.Frames = 30, 4
			tr, err := GenerateAV1(o)
			require.NoError(t, err)

			frames := 0
			for _, fs := range av1TraceFrames(t, av1TraceUnits(t, tr.Records)) {
				frames += len(fs)
			}

			tags := 0
			for i, r := range tr.Records {
				payload := r.Packet().Payload
				want := bytes.Clone(payload)
				spans := av1TagSpans(t, payload)
				v := 0xDEADBEEF + uint32(i)

				require.Equal(t, len(spans) > 0, TagAV1Frame(payload, v), "record %d", i)
				for _, at := range spans {
					assert.Equal(t, frameTag, payload[at:at+4], "record %d", i)
					assert.Equal(t, v, binary.BigEndian.Uint32(payload[at+4:]), "record %d", i)
					copy(payload[at:at+8], want[at:at+8])
				}
				assert.Equal(t, want, payload, "record %d: nothing else changes", i)
				tags += len(spans)
			}
			assert.Equal(t, frames, tags, "every frame takes a tag")
		})
	}
}

func TestTagAV1FrameRefuses(t *testing.T) {
	frame := func(header string, n int) []byte {
		return append(mustHex(t, header), make([]byte, n)...)
	}
	short := AV1TagSkip + len(frameTag) + 3

	for _, c := range []struct {
		name    string
		payload []byte
		tagged  bool
	}{
		{"a frame one byte short of the tag", frame("103400", short), false},
		{"a frame long enough", frame("103400", short+1), true},
		{"a frame header long enough", frame("101c00", short+1), true},
		{"obu_size counts against the room", frame(fmt.Sprintf("103600%02x", short), short), false},
		{"a frame with obu_size, long enough", frame(fmt.Sprintf("103600%02x", short+1), short+1), true},
		{"a continuation", frame("903400", short+1), false},
		{"a tile group", frame("102400", short+1), false},
		{"a sequence header", frame("1008", short+1), false},
		{"a frame after a sequence header", append(mustHex(t, "20010830"), make([]byte, short+1)...), true},
		{"the forbidden bit", frame("10b400", short+1), false},
		{"an extension cut", mustHex(t, "1034"), false},
		{"obu_size cut", mustHex(t, "103280"), false},
		{"padding", make([]byte, 255), false},
		{"a length past the packet", mustHex(t, "0005aabb"), false},
		{"empty", nil, false},
	} {
		want := bytes.Clone(c.payload)
		assert.Equal(t, c.tagged, TagAV1Frame(c.payload, 1), c.name)
		if !c.tagged {
			assert.Equal(t, want, c.payload, c.name)
		}
	}
}

// Every frame header in Chrome's captures, in the generated schedules and
// in the streams of testdata/av1 ends within AV1TagSkip bytes.
func TestAV1TagSkipCoversFrameHeaders(t *testing.T) {
	longest := map[string]int{}
	check := func(name string, payload []byte, s AV1SequenceHeader, tid, sid int) {
		h, err := ParseAV1FrameHeader(payload, s, tid, sid)
		require.NoError(t, err, name)
		n := (h.Bits + 7) / 8
		assert.LessOrEqual(t, n, AV1TagSkip, name)
		longest[name] = max(longest[name], n)
	}

	for _, obu := range []string{chromeAV1KeyS0, chromeAV1InterS1, chromeAV1InterS2, chromeAV1InterS1Ref, chromeAV1FoundRef} {
		o, err := ParseAV1OBU(mustHex(t, obu))
		require.NoError(t, err)
		check("chrome", o.Payload, chromeAV1Seq(t), o.TemporalID, o.SpatialID)
	}

	tr, err := GenerateAV1(AV1Options{FPS: 30, Frames: 4, SpatialLayers: 4, TemporalLayers: 3, Width: 65536, Height: 65536})
	require.NoError(t, err)
	for _, fs := range av1TraceFrames(t, av1TraceUnits(t, tr.Records)) {
		for _, f := range fs {
			assert.LessOrEqual(t, (f.h.Bits+7)/8, AV1TagSkip, "generated")
		}
	}

	names, err := filepath.Glob(filepath.Join("testdata", "av1", "*.ivf"))
	require.NoError(t, err)
	require.NotEmpty(t, names)
	for _, name := range names {
		var s AV1SequenceHeader
		for _, unit := range av1Units(t, filepath.Base(name)) {
			obus, err := SplitAV1OBUs(unit)
			require.NoError(t, err)
			for _, o := range obus {
				switch o.Type {
				case AV1OBUSequenceHeader:
					s, err = ParseAV1SequenceHeader(o.Payload)
					require.NoError(t, err)
				case AV1OBUFrame, AV1OBUFrameHeader:
					check(filepath.Base(name), o.Payload, s, o.TemporalID, o.SpatialID)
				}
			}
		}
	}
	assert.Equal(t, 27, longest["libaom-error-resilient.ivf"])
	assert.Equal(t, 13, longest["chrome"])
}

// FuzzTagAV1Frame runs TagAV1Frame on any payload, as replay does on every
// packet of a trace, captures included.
func FuzzTagAV1Frame(f *testing.F) {
	packets, _ := av1FuzzSeeds(f)
	for _, p := range packets {
		f.Add(p)
	}
	for _, o := range []AV1Options{
		{SpatialLayers: 2, KeyPackets: 1},
		{SizeFields: true, AllLengths: true},
		{TileGroups: 4, KeyPLen: 128, DeltaPLen: 128},
		{AltRefInterval: 2},
	} {
		o.FPS, o.Frames = 30, 4
		tr, err := GenerateAV1(o)
		require.NoError(f, err)
		for _, r := range tr.Records {
			f.Add(r.Packet().Payload)
		}
	}

	f.Fuzz(func(t *testing.T, payload []byte) {
		got := bytes.Clone(payload)
		tagged := TagAV1Frame(got, 0x01020304)
		if !tagged {
			require.Equal(t, payload, got)

			return
		}
		// Each byte that changed is in a tag.
		tag := append(bytes.Clone(frameTag), 1, 2, 3, 4)
		inTag := make([]bool, len(got))
		for i := range got {
			if bytes.HasPrefix(got[i:], tag) {
				for k := range tag {
					inTag[i+k] = true
				}
			}
		}
		for i := range got {
			require.True(t, got[i] == payload[i] || inTag[i], "byte %d changed outside a tag", i)
		}
	})
}
