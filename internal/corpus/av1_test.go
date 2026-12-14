package corpus

import (
	"bytes"
	"testing"

	lkcodec "github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1TraceUnit is a temporal unit read back from a trace: its packets and
// the OBUs their elements join into.
type av1TraceUnit struct {
	ts      uint32
	packets []AV1Packet
	obus    []AV1OBU
}

// av1TraceUnits joins the elements of a trace's packets into OBUs, one
// temporal unit per RTP timestamp.
func av1TraceUnits(t *testing.T, recs []Record) []av1TraceUnit {
	t.Helper()

	var units []av1TraceUnit
	var frag []byte
	for i, r := range recs {
		if r.T != RecordRTP || r.Pad {
			continue
		}
		if len(units) == 0 || units[len(units)-1].ts != r.TS {
			require.Nil(t, frag, "record %d: a fragment left open in the previous unit", i)
			units = append(units, av1TraceUnit{ts: r.TS})
		}
		u := &units[len(units)-1]
		p, err := ParseAV1Packet(r.Packet().Payload)
		require.NoError(t, err, "record %d", i)
		u.packets = append(u.packets, p)
		for k, e := range p.Elements {
			if k == 0 && p.Z {
				require.NotNil(t, frag, "record %d: a continuation with no fragment open", i)
				frag = append(frag, e...)
			} else {
				require.Nil(t, frag, "record %d: a fragment left open", i)
				frag = bytes.Clone(e)
			}
			if k == len(p.Elements)-1 && p.Y {
				continue
			}
			o, err := ParseAV1OBU(frag)
			require.NoError(t, err, "record %d", i)
			u.obus = append(u.obus, o)
			frag = nil
		}
	}
	require.Nil(t, frag, "a fragment left open at the end")

	return units
}

// av1TraceFrame is a frame or frame header OBU and its header, read with the
// sequence header in force.
type av1TraceFrame struct {
	obu AV1OBU
	h   AV1FrameHeader
}

func av1TraceFrames(t *testing.T, units []av1TraceUnit) [][]av1TraceFrame {
	t.Helper()

	var seq AV1SequenceHeader
	out := make([][]av1TraceFrame, len(units))
	for i, u := range units {
		for _, o := range u.obus {
			switch o.Type {
			case AV1OBUSequenceHeader:
				var err error
				seq, err = ParseAV1SequenceHeader(o.Payload)
				require.NoError(t, err, "unit %d", i)
			case AV1OBUFrame, AV1OBUFrameHeader:
				h, err := ParseAV1FrameHeader(o.Payload, seq, o.TemporalID, o.SpatialID)
				require.NoError(t, err, "unit %d", i)
				out[i] = append(out[i], av1TraceFrame{o, h})
			}
		}
	}

	return out
}

func av1OBUTypes(obus []AV1OBU) []int {
	types := make([]int, len(obus))
	for i, o := range obus {
		types[i] = o.Type
	}

	return types
}

// assertAV1BitPrefix checks that got starts with the first bits of want.
func assertAV1BitPrefix(t *testing.T, want, got []byte, bits int, msg string) {
	t.Helper()

	n := bits / 8
	require.GreaterOrEqual(t, len(want)*8, bits, msg)
	require.GreaterOrEqual(t, len(got)*8, bits, msg)
	assert.Equal(t, want[:n], got[:n], msg)
	if r := bits % 8; r > 0 {
		mask := byte(0xff) << (8 - r)
		assert.Equal(t, want[n]&mask, got[n]&mask, msg)
	}
}

func TestGenerateAV1Layout(t *testing.T) {
	tr, err := GenerateAV1(AV1Options{
		FPS: 30, Frames: 4, KeyInterval: 3, KeyPackets: 3, DeltaPackets: 2, KeyPLen: 900, DeltaPLen: 300, SpreadUs: 10000,
		Width: 320, Height: 180, StartSeq: 65534, StartTS: 0xFFFFFF00, SSRC: 7,
	})
	require.NoError(t, err)
	require.NoError(t, tr.Validate())

	assert.Equal(t, Header{V: 1, Kind: KindVideo, Codec: CodecAV1, ClockRate: 90000, SSRC: 7,
		Provenance: ProvenanceSynthetic, Generator: "corpus.GenerateAV1"}, tr.Header)
	require.Len(t, tr.Records, 3+2+2+3)

	i, start := 0, uint32(0xFFFFFF00)
	for f, n := range []int{3, 2, 2, 3} {
		key := f%3 == 0
		for j := range n {
			r := tr.Records[i]
			assert.Equal(t, uint16(65534)+uint16(i), r.Seq, "record %d", i)
			assert.Equal(t, start+uint32(f)*3000, r.TS, "record %d", i)
			assert.Equal(t, int64([]int{0, 33333, 66667, 100000}[f]+j*10000/(n-1)), r.AtUs, "record %d", i)
			assert.Equal(t, j == n-1, r.M, "record %d: the marker", i)
			assert.Equal(t, uint8(35), r.PT)
			if key {
				assert.Equal(t, 900, r.PLen, "record %d", i)
			} else {
				assert.Equal(t, 300, r.PLen, "record %d", i)
			}

			payload := r.Packet().Payload
			p, err := ParseAV1Packet(payload)
			require.NoError(t, err, "record %d", i)
			w := 1
			if key && j == 0 {
				w = 2
			}
			assert.Equal(t, [4]any{j > 0, j < n-1, w, key && j == 0}, [4]any{p.Z, p.Y, p.W, p.N}, "record %d: Z, Y, W and N", i)
			assert.Equal(t, key && j == 0, lkcodec.IsAV1KeyFrame(payload), "record %d", i)
			i++
		}
	}

	units := av1TraceUnits(t, tr.Records)
	frames := av1TraceFrames(t, units)
	require.Len(t, units, 4)
	for f, u := range units {
		key := f%3 == 0
		if key {
			assert.Equal(t, []int{AV1OBUSequenceHeader, AV1OBUFrame}, av1OBUTypes(u.obus), "unit %d", f)
		} else {
			assert.Equal(t, []int{AV1OBUFrame}, av1OBUTypes(u.obus), "unit %d", f)
		}
		for _, o := range u.obus {
			assert.False(t, o.HasSize, "unit %d: libwebrtc sends no obu_size", f)
			assert.False(t, o.Extension, "unit %d: one layer, so no OBU carries an extension", f)
		}
		require.Len(t, frames[f], 1)
		h := frames[f][0].h
		assert.Equal(t, key, h.FrameType == AV1KeyFrame, "unit %d", f)
		assert.True(t, h.ShowFrame, "unit %d", f)
		assert.False(t, h.FrameSizeOverride, "unit %d: one layer, at the sequence header's size", f)
		assert.Equal(t, [4]int{320, 180, 320, 180}, [4]int{h.UpscaledWidth, h.FrameHeight, h.RenderWidth, h.RenderHeight})
	}
}

// av1WantFrame is what a test expects of a generated frame header.
type av1WantFrame struct {
	sid, tid int
	typ      int
	refresh  int
	ref      int // ref_frame_idx[0]
	foundRef int
	size     [2]int // zero with found_ref
	render   [2]int
}

func av1Got(f av1TraceFrame) av1WantFrame {
	return av1WantFrame{
		sid: f.obu.SpatialID, tid: f.obu.TemporalID, typ: f.h.FrameType, refresh: f.h.RefreshFrameFlags,
		ref: f.h.RefFrameIdx[0], foundRef: f.h.FoundRef, size: [2]int{f.h.UpscaledWidth, f.h.FrameHeight},
		render: [2]int{f.h.RenderWidth, f.h.RenderHeight},
	}
}

func TestGenerateAV1SpatialLayers(t *testing.T) {
	full := [2]int{1280, 720}
	key := []av1WantFrame{
		{sid: 0, typ: AV1KeyFrame, refresh: 0xff, foundRef: -1, size: [2]int{320, 180}, render: full},
		{sid: 1, typ: AV1InterFrame, refresh: 1 << 1, ref: 0, foundRef: -1, size: [2]int{640, 360}, render: full},
		{sid: 2, typ: AV1InterFrame, refresh: 1 << 2, ref: 1, foundRef: -1, size: full, render: full},
	}
	inter := []av1WantFrame{
		{sid: 0, typ: AV1InterFrame, refresh: 1 << 0, ref: 0, foundRef: 0},
		{sid: 1, typ: AV1InterFrame, refresh: 1 << 1, ref: 1, foundRef: 0},
		{sid: 2, typ: AV1InterFrame, refresh: 1 << 2, ref: 2, foundRef: -1, size: full, render: full},
	}
	medium := [2]int{640, 480}

	for _, c := range []struct {
		name  string
		o     AV1Options
		units [][]av1WantFrame
		ops   []int
	}{
		{"every unit with every layer", AV1Options{SpatialLayers: 3, Width: 1280, Height: 720},
			[][]av1WantFrame{key, inter, key}, []int{0x701, 0x301, 0x101}},
		{"key units with every layer", AV1Options{SpatialLayers: 3, TopLayerOnly: true, Width: 1280, Height: 720},
			[][]av1WantFrame{key, inter[2:], key}, []int{0x701, 0x301, 0x101}},
		// BBB's medium camera: the header names two layers, Chrome sends one.
		{"a layer the header names and no unit sends", AV1Options{SpatialLayers: 2, SentLayers: 1, Width: 640, Height: 480},
			[][]av1WantFrame{
				{{sid: 0, typ: AV1KeyFrame, refresh: 0xff, foundRef: -1, size: [2]int{320, 240}, render: medium}},
				{{sid: 0, typ: AV1InterFrame, refresh: 1, ref: 0, foundRef: 0}},
				{{sid: 0, typ: AV1KeyFrame, refresh: 0xff, foundRef: -1, size: [2]int{320, 240}, render: medium}},
			}, []int{0x301, 0x101}},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := c.o
			o.FPS, o.Frames, o.KeyInterval, o.KeyPackets, o.DeltaPackets = 30, 3, 2, 2, 2
			tr, err := GenerateAV1(o)
			require.NoError(t, err)
			require.NoError(t, tr.Validate())

			units := av1TraceUnits(t, tr.Records)
			frames := av1TraceFrames(t, units)
			require.Len(t, units, len(c.units))
			for f, want := range c.units {
				var got []av1WantFrame
				for _, fr := range frames[f] {
					assert.True(t, fr.h.ShowFrame, "unit %d", f)
					got = append(got, av1Got(fr))
				}
				assert.Equal(t, want, got, "unit %d", f)
				assert.Len(t, units[f].packets, 2*len(want), "unit %d: two packets per layer frame", f)
				assert.Equal(t, uint32(f)*3000, units[f].ts)
			}

			seq, err := ParseAV1SequenceHeader(units[0].obus[0].Payload)
			require.NoError(t, err)
			var ops []int
			for _, op := range seq.OperatingPoints {
				ops = append(ops, op.IDC)
			}
			assert.Equal(t, c.ops, ops)
			assert.Equal(t, [2]int{o.Width, o.Height}, [2]int{seq.MaxFrameWidth, seq.MaxFrameHeight})

			// One packetizer per frame of a layer: a packet holds one layer,
			// and the marker ends the unit.
			for i, r := range tr.Records {
				last := i == len(tr.Records)-1 || tr.Records[i+1].TS != r.TS
				assert.Equal(t, last, r.M, "record %d", i)
			}
		})
	}
}

func TestGenerateAV1TemporalLayers(t *testing.T) {
	for _, c := range []struct {
		layers   int
		tids     []int
		refresh  []int
		refs     []int
		noUpdate []bool // disable_cdf_update
		ops      []int
	}{
		{1, []int{0, 0, 0, 0, 0, 0}, []int{0xff, 1, 1, 1, 1, 0xff}, []int{0, 0, 0, 0, 0, 0},
			[]bool{false, false, false, false, false, false}, []int{0}},
		{2, []int{0, 1, 0, 1, 0, 0}, []int{0xff, 0, 1, 0, 1, 0xff}, []int{0, 0, 0, 0, 0, 0},
			[]bool{false, true, false, true, false, false}, []int{0x103, 0x101}},
		// Chrome's L1T3: 0, 2, 1, 2. The second T2 frame refers to the T1 one.
		{3, []int{0, 2, 1, 2, 0, 0}, []int{0xff, 0, 2, 0, 1, 0xff}, []int{0, 0, 0, 1, 0, 0},
			[]bool{false, true, false, true, false, false}, []int{0x107, 0x103, 0x101}},
	} {
		tr, err := GenerateAV1(AV1Options{FPS: 30, Frames: 6, KeyInterval: 5, TemporalLayers: c.layers, KeyPackets: 1, DeltaPackets: 1})
		require.NoError(t, err)

		units := av1TraceUnits(t, tr.Records)
		frames := av1TraceFrames(t, units)
		var tids, refresh, refs []int
		var noUpdate []bool
		for _, fs := range frames {
			require.Len(t, fs, 1)
			tids = append(tids, fs[0].obu.TemporalID)
			refresh = append(refresh, fs[0].h.RefreshFrameFlags)
			refs = append(refs, fs[0].h.RefFrameIdx[0])
			noUpdate = append(noUpdate, fs[0].h.DisableCDFUpdate)
		}
		assert.Equal(t, c.tids, tids, "%d layers", c.layers)
		assert.Equal(t, c.refresh, refresh, "%d layers", c.layers)
		assert.Equal(t, c.refs, refs, "%d layers", c.layers)
		assert.Equal(t, c.noUpdate, noUpdate, "%d layers", c.layers)

		seq, err := ParseAV1SequenceHeader(units[0].obus[0].Payload)
		require.NoError(t, err)
		var ops []int
		for _, op := range seq.OperatingPoints {
			ops = append(ops, op.IDC)
		}
		assert.Equal(t, c.ops, ops, "%d layers", c.layers)
	}
}

func TestGenerateAV1WritesASequenceHeaderAsChromeDoes(t *testing.T) {
	for _, c := range []struct {
		name                  string
		width, height, sl, tl int
		want                  string
	}{
		{"a camera in L3T3_KEY", 1280, 720, 3, 3, chromeAV1SeqL3T3},
		{"BBB's medium camera", 640, 480, 2, 3, chromeAV1SeqMedium},
		{"a small camera in L1T3", 448, 336, 1, 3, chromeAV1SeqL1T3Small},
		{"a camera in L1T3", 640, 480, 1, 3, chromeAV1SeqL1T3},
		{"a 1080p screen share", 1920, 1080, 1, 3, chromeAV1SeqScreen1080},
		{"a 1440p screen share", 2560, 1440, 1, 3, chromeAV1SeqScreen1440},
	} {
		assert.Equal(t, mustHex(t, c.want), AV1SequenceHeaderOBU(c.width, c.height, c.sl, c.tl), c.name)
	}

	tr, err := GenerateAV1(AV1Options{FPS: 30, Frames: 1, SpatialLayers: 3, TemporalLayers: 3, Width: 1280, Height: 720})
	require.NoError(t, err)
	p, err := ParseAV1Packet(tr.Records[0].Packet().Payload)
	require.NoError(t, err)
	assert.Equal(t, mustHex(t, chromeAV1SeqL3T3), p.Elements[0])
}

// The level is the lowest whose picture size limits (AV1 A.3) hold the
// sequence header's maximum, as in every header Chrome sent.
func TestAV1SequenceHeaderOBU(t *testing.T) {
	for _, c := range []struct {
		width, height int
		level         int
		sb128         bool
	}{
		{8, 8, 0, false},
		{426, 240, 0, false},
		{2048, 72, 0, false},
		{2049, 72, 1, false},
		{72, 1153, 1, false},
		{1280, 720, 5, false},
		{1281, 721, 5, true},
		{3840, 2160, 12, true},
		{7680, 4320, 16, true},
		{16384, 2176, 16, true},
		{16385, 16, 31, false},
		{65536, 65536, 31, true},
	} {
		o, err := ParseAV1OBU(AV1SequenceHeaderOBU(c.width, c.height, 1, 1))
		require.NoError(t, err)
		assert.Equal(t, AV1OBUHeader{Type: AV1OBUSequenceHeader, Len: 1}, o.AV1OBUHeader)
		s, err := ParseAV1SequenceHeader(o.Payload)
		require.NoError(t, err, "%dx%d", c.width, c.height)
		assert.Equal(t, [2]int{c.width, c.height}, [2]int{s.MaxFrameWidth, s.MaxFrameHeight})
		require.Len(t, s.OperatingPoints, 1)
		assert.Equal(t, AV1OperatingPoint{SeqLevelIdx: c.level, InitialDisplayDelayMinus1: 9}, s.OperatingPoints[0],
			"%dx%d: one operating point, without scalability", c.width, c.height)
		assert.Equal(t, c.sb128, s.Use128x128Superblock, "%dx%d", c.width, c.height)
	}
}

// The frame headers are Chrome's in L3T3_KEY at 1280x720. They are those of
// a key unit and of the two units after it, in temporal layers 2 and 1.
func TestGenerateAV1WritesFrameHeadersAsChromeDoes(t *testing.T) {
	tr, err := GenerateAV1(AV1Options{
		FPS: 30, Frames: 3, SpatialLayers: 3, TemporalLayers: 3, KeyPackets: 2, DeltaPackets: 1, Width: 1280, Height: 720,
	})
	require.NoError(t, err)
	frames := av1TraceFrames(t, av1TraceUnits(t, tr.Records))

	for _, c := range []struct {
		name      string
		unit, sid int
		want      string
	}{
		{"the key frame", 0, 0, chromeAV1KeyS0},
		{"spatial layer 1 of a key unit", 0, 1, chromeAV1InterS1},
		{"spatial layer 2 of a key unit", 0, 2, chromeAV1InterS2},
		{"spatial layer 1 in temporal layer 2", 1, 1, chromeAV1FoundRef},
		{"spatial layer 2 in temporal layer 2", 1, 2, "3450340009249203439807fffff8b512000200003302c0"},
		{"spatial layer 1 in temporal layer 1", 2, 1, chromeAV1InterS1Ref},
	} {
		f := frames[c.unit][c.sid]
		want, err := ParseAV1OBU(mustHex(t, c.want))
		require.NoError(t, err)
		require.Equal(t, [2]int{want.TemporalID, want.SpatialID}, [2]int{f.obu.TemporalID, f.obu.SpatialID}, c.name)
		h, err := ParseAV1FrameHeader(want.Payload, chromeAV1Seq(t), want.TemporalID, want.SpatialID)
		require.NoError(t, err)
		assertAV1BitPrefix(t, want.Payload, f.obu.Payload, h.Bits, c.name)
	}
}

// Packets of Chrome's L3T3_KEY stream, at 1280x720: the start of each
// payload, up to the end of its frame header.
func TestGenerateAV1PacketizesAsChrome(t *testing.T) {
	keyFirst := "281d" + chromeAV1SeqL3T3 + chromeAV1KeyS0
	for _, c := range []struct {
		name       string
		keyPackets int
		record     int
		want       string
		bits       int // of the payload
	}{
		{"a key unit's first packet, with the whole key frame", 1, 0, keyFirst, (2+29+2)*8 + 61},
		{"the first fragment of spatial layer 1", 2, 2, "50" + chromeAV1InterS1, 3*8 + 101},
		{"a middle fragment", 3, 1, "d0", 8},
		{"a last fragment", 3, 2, "90", 8},
		{"a whole frame in temporal layer 2", 1, 5, "103450340009249203439807fffff8b512000200003302c0", 3*8 + 41},
	} {
		tr, err := GenerateAV1(AV1Options{
			FPS: 30, Frames: 2, SpatialLayers: 3, TemporalLayers: 3, KeyPackets: c.keyPackets, DeltaPackets: 1,
			Width: 1280, Height: 720,
		})
		require.NoError(t, err)
		assertAV1BitPrefix(t, mustHex(t, c.want), tr.Records[c.record].Packet().Payload, c.bits, c.name)
	}
}

func TestAV1Packetize(t *testing.T) {
	type elem = av1Element
	for _, c := range []struct {
		name    string
		sizes   []int
		limit   int
		lengths bool
		want    [][]elem
		headers []byte // Z, Y and W, without N
	}{
		{"one OBU", []int{10}, 20, false, [][]elem{{{0, 0, 10}}}, []byte{0x10}},
		{"an OBU and a fragment", []int{5, 30}, 20, false,
			[][]elem{{{0, 0, 5}, {1, 0, 13}}, {{1, 13, 17}}}, []byte{0x60, 0x90}},
		{"a fragment across three packets", []int{40}, 20, false,
			[][]elem{{{0, 0, 19}}, {{0, 19, 19}}, {{0, 38, 2}}}, []byte{0x50, 0xd0, 0x90}},
		{"four elements, each with its length", []int{2, 2, 2, 2}, 20, false,
			[][]elem{{{0, 0, 2}, {1, 0, 2}, {2, 0, 2}, {3, 0, 2}}}, []byte{0x00}},
		{"a fragment of one byte", []int{17, 5}, 20, false,
			[][]elem{{{0, 0, 17}, {1, 0, 1}}, {{1, 1, 4}}}, []byte{0x60, 0x90}},
		{"no room for one more element", []int{18, 5}, 20, false,
			[][]elem{{{0, 0, 18}}, {{1, 0, 5}}}, []byte{0x10, 0x10}},
		{"one OBU with its length", []int{10}, 20, true, [][]elem{{{0, 0, 10}}}, []byte{0x00}},
		{"fragments with their lengths", []int{40}, 20, true,
			[][]elem{{{0, 0, 18}}, {{0, 18, 18}}, {{0, 36, 4}}}, []byte{0x40, 0xc0, 0x80}},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan := av1Packetize(c.sizes, c.limit, c.lengths)
			var got [][]elem
			for _, p := range plan {
				got = append(got, p.elems)
			}
			assert.Equal(t, c.want, got)

			obus := make([][]byte, len(c.sizes))
			for i, n := range c.sizes {
				obus[i] = bytes.Repeat([]byte{byte(i + 1)}, n)
			}
			payloads := av1PacketBytes(plan, obus, c.lengths, false)
			var headers []byte
			for i, p := range payloads {
				assert.LessOrEqual(t, len(p), c.limit, "packet %d", i)
				headers = append(headers, p[0])
			}
			assert.Equal(t, c.headers, headers)
			assertAV1PacketsJoin(t, obus, payloads)
		})
	}
}

// assertAV1PacketsJoin checks that payloads hold obus, in order.
func assertAV1PacketsJoin(t *testing.T, obus, payloads [][]byte) {
	t.Helper()

	var got [][]byte
	var frag []byte
	for i, payload := range payloads {
		p, err := ParseAV1Packet(payload)
		require.NoError(t, err, "packet %d", i)
		for k, e := range p.Elements {
			if k == 0 && p.Z {
				require.NotNil(t, frag, "packet %d", i)
				frag = append(frag, e...)
			} else {
				require.Nil(t, frag, "packet %d", i)
				frag = bytes.Clone(e)
			}
			if k < len(p.Elements)-1 || !p.Y {
				got = append(got, frag)
				frag = nil
			}
		}
	}
	require.Nil(t, frag)
	assert.Equal(t, obus, got)
}

// Each case but the default makes packets and frames that senders other than
// Chrome send, which the AV1 specs allow.
func TestGenerateAV1Shapes(t *testing.T) {
	frame, header, group := AV1OBUFrame, AV1OBUFrameHeader, AV1OBUTileGroup
	for _, c := range []struct {
		name  string
		o     AV1Options
		check func(t *testing.T, units []av1TraceUnit, frames [][]av1TraceFrame)
		// LiveKit's IsAV1KeyFrame on the key unit's first packet.
		keyFrame bool
	}{
		{"every element with its length", AV1Options{AllLengths: true}, func(t *testing.T, units []av1TraceUnit, _ [][]av1TraceFrame) {
			for _, u := range units {
				for _, p := range u.packets {
					assert.Zero(t, p.W)
				}
			}
		}, false},
		// IsAV1KeyFrame reads the byte after the OBU header as the frame
		// header's first byte, here the obu_size.
		{"OBUs with obu_size", AV1Options{SizeFields: true}, func(t *testing.T, units []av1TraceUnit, _ [][]av1TraceFrame) {
			for _, u := range units {
				for _, o := range u.obus {
					assert.True(t, o.HasSize)
				}
			}
		}, false},
		{"hidden frames shown later", AV1Options{AltRefInterval: 2, Frames: 6}, func(t *testing.T, units []av1TraceUnit, frames [][]av1TraceFrame) {
			var shapes []string
			for i, fs := range frames {
				shape := ""
				for _, f := range fs {
					switch {
					case f.h.ShowExistingFrame:
						assert.Equal(t, header, f.obu.Type, "unit %d", i)
						assert.Equal(t, av1AltRefSlot, f.h.FrameToShowMapIdx, "unit %d", i)
						// The header is whole, so trailing_bits follow it (AV1 5.3.1).
						b := f.h.Bits
						assert.Equal(t, byte(0x80>>(b%8)), f.obu.Payload[b/8]&(0xff>>(b%8)), "unit %d: trailing_one_bit, then zeros", i)
						rest := f.obu.Payload[b/8+1:]
						assert.Equal(t, make([]byte, len(rest)), rest, "unit %d", i)
						shape += "E"
					case !f.h.ShowFrame:
						assert.Equal(t, 1<<av1AltRefSlot, f.h.RefreshFrameFlags, "unit %d", i)
						assert.True(t, f.h.ShowableFrame, "unit %d", i)
						shape += "H"
					case f.h.FrameType == AV1KeyFrame:
						shape += "K"
					default:
						assert.Equal(t, 1, f.h.RefreshFrameFlags, "unit %d", i)
						shape += "S"
					}
				}
				shapes = append(shapes, shape)
			}
			assert.Equal(t, []string{"K", "S", "HS", "E", "HS", "E"}, shapes)
			assert.Len(t, units[3].packets, 1, "a frame shown again takes one packet")
		}, true},
		{"tile groups", AV1Options{TileGroups: 3}, func(t *testing.T, units []av1TraceUnit, _ [][]av1TraceFrame) {
			assert.Equal(t, []int{AV1OBUSequenceHeader, header, group, group, group}, av1OBUTypes(units[0].obus))
			assert.Equal(t, []int{header, group, group, group}, av1OBUTypes(units[1].obus))
			assert.Zero(t, units[0].packets[0].W, "more than three elements")
		}, false},
		{"one tile group", AV1Options{TileGroups: 1, SpatialLayers: 2}, func(t *testing.T, units []av1TraceUnit, _ [][]av1TraceFrame) {
			assert.Equal(t, []int{AV1OBUSequenceHeader, header, group, header, group}, av1OBUTypes(units[0].obus))
			assert.Equal(t, 3, units[0].packets[0].W)
		}, true},
		{"the default", AV1Options{}, func(t *testing.T, units []av1TraceUnit, _ [][]av1TraceFrame) {
			assert.Equal(t, []int{AV1OBUSequenceHeader, frame}, av1OBUTypes(units[0].obus))
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := c.o
			o.FPS, o.KeyPackets, o.DeltaPackets = 30, 3, 2
			o.Frames = max(o.Frames, 2)
			tr, err := GenerateAV1(o)
			require.NoError(t, err)
			require.NoError(t, tr.Validate())
			for i, r := range tr.Records {
				assert.LessOrEqual(t, r.PLen, defaultKeyPLen, "record %d", i)
			}

			units := av1TraceUnits(t, tr.Records)
			c.check(t, units, av1TraceFrames(t, units))
			assert.Equal(t, c.keyFrame, lkcodec.IsAV1KeyFrame(tr.Records[0].Packet().Payload))
		})
	}
}

// OBUs carry an extension header only when the sequence header names
// layers. The sequence header itself never does (AV1 6.4.1, AV1 RTP 6.2).
func TestGenerateAV1ExtensionOnlyWithLayers(t *testing.T) {
	for _, c := range []struct {
		name string
		o    AV1Options
		ext  bool
	}{
		{"one layer", AV1Options{}, false},
		{"one layer, hidden frames and tile groups", AV1Options{AltRefInterval: 2, TileGroups: 2}, false},
		{"two spatial layers", AV1Options{SpatialLayers: 2}, true},
		{"two spatial layers, one sent", AV1Options{SpatialLayers: 2, SentLayers: 1}, true},
		{"two temporal layers", AV1Options{TemporalLayers: 2}, true},
		{"two spatial layers, obu_size and tile groups", AV1Options{SpatialLayers: 2, TileGroups: 2, SizeFields: true}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := c.o
			o.FPS, o.Frames = 30, 6
			tr, err := GenerateAV1(o)
			require.NoError(t, err)

			units := av1TraceUnits(t, tr.Records)
			seq, err := ParseAV1SequenceHeader(units[0].obus[0].Payload)
			require.NoError(t, err)
			assert.Equal(t, c.ext, seq.OperatingPoints[0].IDC != 0)
			for i, u := range units {
				for _, ob := range u.obus {
					assert.Equal(t, c.ext && ob.Type != AV1OBUSequenceHeader, ob.Extension, "unit %d, OBU type %d", i, ob.Type)
				}
			}
		})
	}
}

func TestGenerateAV1Defaults(t *testing.T) {
	tr, err := GenerateAV1(AV1Options{FPS: 30, Frames: 2})
	require.NoError(t, err)

	plens := make([]int, len(tr.Records))
	for i, r := range tr.Records {
		plens[i] = r.PLen
		assert.Equal(t, uint8(35), r.PT, "LiveKit's payload type for AV1")
	}
	assert.Equal(t, []int{1000, 1000, 1000, 1000, 400, 400}, plens)

	frames := av1TraceFrames(t, av1TraceUnits(t, tr.Records))
	h := frames[0][0].h
	assert.Equal(t, [2]int{640, 360}, [2]int{h.UpscaledWidth, h.FrameHeight})
	assert.Equal(t, 0, frames[1][0].obu.TemporalID)
}

func TestGenerateAV1SpreadQueuesNextUnit(t *testing.T) {
	// The second unit is due at 33 ms.
	tr, err := GenerateAV1(AV1Options{FPS: 30, Frames: 2, KeyPackets: 3, DeltaPackets: 1, SpreadUs: 50000})
	require.NoError(t, err)

	at := make([]int64, len(tr.Records))
	for i, r := range tr.Records {
		at[i] = r.AtUs
	}
	assert.Equal(t, []int64{0, 25000, 50000, 50000}, at)
}

func TestGenerateAV1Rejects(t *testing.T) {
	for _, o := range []AV1Options{
		{FPS: 30, Frames: 1, KeyPLen: 128, DeltaPLen: 128},
		{FPS: 30, Frames: 1, SpatialLayers: 4, Width: 64, Height: 64},
		{FPS: 30, Frames: 1, TemporalLayers: 3},
		{FPS: 30, Frames: 1, Width: 65536, Height: 1},
		{FPS: 30, Frames: 1, SpatialLayers: 3, Width: 4, Height: 4},
		{FPS: 30, Frames: 1, TileGroups: 4096, KeyPackets: 20, KeyPLen: 1200},
		{FPS: 30, Frames: 3, AltRefInterval: 2},
	} {
		_, err := GenerateAV1(o)
		assert.NoError(t, err, "%+v", o)
	}

	for _, c := range []struct {
		o    AV1Options
		want string
	}{
		{AV1Options{FPS: 30}, "no frames"},
		{AV1Options{FPS: 30, Frames: 1, SpatialLayers: 5}, "5 spatial layers"},
		{AV1Options{FPS: 30, Frames: 1, SpatialLayers: -1}, "-1 spatial layers"},
		{AV1Options{FPS: 30, Frames: 1, SpatialLayers: 2, SentLayers: 3}, "3 sent layers of 2"},
		{AV1Options{FPS: 30, Frames: 1, SentLayers: -1}, "-1 sent layers"},
		{AV1Options{FPS: 30, Frames: 1, TemporalLayers: 4}, "4 temporal layers"},
		{AV1Options{FPS: 30, Frames: 1, TemporalLayers: -1}, "-1 temporal layers"},
		{AV1Options{FPS: 30, Frames: 1, KeyPackets: -1}, "at least one packet"},
		{AV1Options{FPS: 30, Frames: 1, DeltaPackets: -1}, "at least one packet"},
		{AV1Options{FPS: 30, Frames: 1, KeyPLen: 127}, "at least 128"},
		{AV1Options{FPS: 30, Frames: 1, DeltaPLen: 127}, "at least 128"},
		{AV1Options{FPS: 30, Frames: 1, Width: 65537}, "size 65537x360"},
		{AV1Options{FPS: 30, Frames: 1, Width: -1}, "size -1x360, want"},
		{AV1Options{FPS: 30, Frames: 1, Height: 65537}, "size 640x65537"},
		{AV1Options{FPS: 30, Frames: 1, Height: -1}, "size 640x-1"},
		{AV1Options{FPS: 30, Frames: 1, SpatialLayers: 3, Width: 3, Height: 4}, "no room for 3 spatial layers"},
		{AV1Options{FPS: 30, Frames: 1, SpatialLayers: 3, Width: 64, Height: 3}, "no room for 3 spatial layers"},
		{AV1Options{FPS: 30, Frames: 1, AltRefInterval: 1}, "interval 1"},
		{AV1Options{FPS: 30, Frames: 1, AltRefInterval: -1}, "interval -1"},
		{AV1Options{FPS: 30, Frames: 1, AltRefInterval: 2, TemporalLayers: 2}, "one spatial and one temporal layer"},
		{AV1Options{FPS: 30, Frames: 1, AltRefInterval: 2, SpatialLayers: 2}, "one spatial and one temporal layer"},
		{AV1Options{FPS: 30, Frames: 1, TileGroups: 4097, KeyPackets: 20, KeyPLen: 1200}, "4097 tile groups"},
		{AV1Options{FPS: 30, Frames: 1, TileGroups: -1}, "-1 tile groups"},
		{AV1Options{FPS: 30, Frames: 1, TileGroups: 4096}, "more than 4 packets of 1000 bytes"},
	} {
		_, err := GenerateAV1(c.o)
		assert.ErrorContains(t, err, c.want, "%+v", c.o)
	}
}

// FuzzAV1Packetize packetizes OBUs of any size into packets of any limit
// GenerateAV1 can ask for, and reads them back.
func FuzzAV1Packetize(f *testing.F) {
	f.Add(uint16(20), false, []byte{5, 30})
	f.Add(uint16(20), true, []byte{40})
	f.Add(uint16(4), false, []byte{1, 1, 1, 1, 200})
	f.Add(uint16(140), true, []byte{0, 255, 3, 7})

	f.Fuzz(func(t *testing.T, limit uint16, lengths bool, sizes []byte) {
		limit = 4 + limit%2000
		if len(sizes) == 0 || len(sizes) > 64 {
			return
		}
		obus := make([][]byte, len(sizes))
		ns := make([]int, len(sizes))
		for i, s := range sizes {
			ns[i] = 1 + int(s)*int(s)/8
			obus[i] = bytes.Repeat([]byte{byte(i + 1)}, ns[i])
		}

		plan := av1Packetize(ns, int(limit), lengths)
		payloads := av1PacketBytes(plan, obus, lengths, false)
		for i, p := range payloads {
			require.LessOrEqual(t, len(p), int(limit), "packet %d", i)
			require.Equal(t, plan[i].size+1, len(p), "packet %d", i)
		}
		assertAV1PacketsJoin(t, obus, payloads)
	})
}
