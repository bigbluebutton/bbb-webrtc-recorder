package recorder

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/types"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1TestOBU is an OBU as a test sends it.
type av1TestOBU struct {
	typ      av1.OBUType
	ext      bool
	tid, sid byte
	payload  []byte
	// sized writes obu_has_size_field and obu_size, in sizeWidth bytes when
	// sizeWidth is not 0.
	sized     bool
	sizeWidth int
}

// av1TestBytes returns n bytes that differ with seed.
func av1TestBytes(seed, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(seed*31 + i*7 + i/251)
	}
	return b
}

func av1TestOBUOf(typ av1.OBUType, size int) av1TestOBU {
	return av1TestOBU{typ: typ, payload: av1TestBytes(int(typ)+size, size)}
}

// av1TestMetadata is a metadata OBU of metadata_type mtype.
func av1TestMetadata(mtype uint64, size int) av1TestOBU {
	return av1TestOBU{typ: av1.OBUMetadata, payload: append(av1TestLEB128(mtype, 0), av1TestBytes(int(mtype), size)...)}
}

func (o av1TestOBU) layer(tid, sid byte) av1TestOBU {
	o.ext, o.tid, o.sid = true, tid, sid
	return o
}

func (o av1TestOBU) withSize(width int) av1TestOBU {
	o.sized, o.sizeWidth = true, width
	return o
}

// bytes returns the OBU as it is sent.
func (o av1TestOBU) bytes() []byte {
	h := byte(o.typ) << 3
	if o.ext {
		h |= 0x04
	}
	if o.sized {
		h |= 0x02
	}
	b := []byte{h}
	if o.ext {
		b = append(b, o.tid<<5|o.sid<<3)
	}
	if o.sized {
		b = append(b, av1TestLEB128(uint64(len(o.payload)), o.sizeWidth)...)
	}
	return append(b, o.payload...)
}

// want returns the OBU in the low overhead format, with a minimal obu_size.
func (o av1TestOBU) want() []byte {
	return av1.OBU{
		Header:  av1.OBUHeader{Type: o.typ, ExtensionFlag: o.ext, TemporalID: o.tid, SpatialID: o.sid},
		Payload: o.payload,
	}.Encode()
}

// av1TestLEB128 writes v as leb128 in width bytes, or in as few as it takes
// when width is 0.
func av1TestLEB128(v uint64, width int) []byte {
	var b []byte
	for {
		b = append(b, byte(v&0x7f))
		v >>= 7
		if v == 0 && len(b) >= width {
			break
		}
	}
	for i := range len(b) - 1 {
		b[i] |= 0x80
	}
	return b
}

func av1TestRaw(obus []av1TestOBU) [][]byte {
	raw := make([][]byte, len(obus))
	for i, o := range obus {
		raw[i] = o.bytes()
	}
	return raw
}

// av1TestWant returns the OBUs of obus that av1TemporalUnits keeps.
func av1TestWant(obus []av1TestOBU) [][]byte {
	var want [][]byte
	for _, o := range obus {
		if !av1TestDropped(o) {
			want = append(want, o.want())
		}
	}
	return want
}

// av1TestDropped reports whether av1TemporalUnits drops o, a list kept
// apart from the code under test.
func av1TestDropped(o av1TestOBU) bool {
	switch o.typ {
	case av1.OBUSequenceHeader, av1.OBUFrameHeader, av1.OBUTileGroup, av1.OBUFrame:
		return false
	case av1.OBUMetadata:
		mtype, _, err := av1.ReadLEB128(o.payload)
		return err != nil || mtype == 0 || mtype >= 32
	}
	return true
}

// av1TestPacketizer writes OBUs into RTP payloads as libwebrtc does, unless
// an option says otherwise. Elements fill each payload up to mtu bytes. The
// last of at most 3 elements has no length field. An OBU that does not fit
// is fragmented.
type av1TestPacketizer struct {
	mtu int
	// w0 writes W = 0, a length on every element, whatever their number.
	w0 bool
	// lengthWidth writes every element length in this many bytes.
	lengthWidth int
	// n lists the payloads that carry N.
	n []int
}

func (pk av1TestPacketizer) packetize(obus ...[]byte) [][]byte {
	width := func(n int) int { return len(av1TestLEB128(uint64(n), pk.lengthWidth)) }
	var (
		out   [][]byte
		elems [][]byte
		z, y  bool
		room  = pk.mtu - 1
	)
	flush := func() {
		w := len(elems)
		if w > 3 || pk.w0 {
			w = 0
		}
		p := []byte{byte(w) << 4}
		if z {
			p[0] |= 0x80
		}
		if y {
			p[0] |= 0x40
		}
		if slices.Contains(pk.n, len(out)) {
			p[0] |= 0x08
		}
		for i, e := range elems {
			if w == 0 || i < len(elems)-1 {
				p = append(p, av1TestLEB128(uint64(len(e)), pk.lengthWidth)...)
			}
			p = append(p, e...)
		}
		out = append(out, p)
		elems, z, y, room = nil, false, false, pk.mtu-1
	}
	for _, obu := range obus {
		for rest := obu; len(rest) > 0; {
			n := min(len(rest), room-1)
			for n > 0 && n+width(n) > room {
				n--
			}
			if n <= 0 {
				flush()
				continue
			}
			elems = append(elems, rest[:n])
			room -= n + width(n)
			rest = rest[n:]
			if len(rest) > 0 {
				y = true
				flush()
				z = true
			}
		}
	}
	if len(elems) > 0 {
		flush()
	}
	return out
}

// av1Got returns the OBUs of each unit in the low overhead format. No unit
// may be lost.
func av1Got(t *testing.T, units []av1TemporalUnit) map[uint32][][]byte {
	t.Helper()
	got := map[uint32][][]byte{}
	for _, u := range units {
		require.False(t, u.lost, "unit lost: %v", u.err)
		obus := [][]byte{}
		for _, o := range u.obus {
			obus = append(obus, o.Encode())
		}
		got[u.timestamp] = obus
	}
	return got
}

// Temporal units packetized as their senders send them.
var (
	av1TestSH = av1TestOBUOf(av1.OBUSequenceHeader, 12)
	// av1TestUnits are the OBUs of temporal units. Each inner list is sent
	// by one packetizer call, as libwebrtc sends the frame of each layer.
	av1TestUnits = map[string][][]av1TestOBU{
		"key frame":      {{av1TestSH, av1TestOBUOf(av1.OBUFrame, 3000)}},
		"delta frame":    {{av1TestOBUOf(av1.OBUFrame, 800)}},
		"one-byte frame": {{av1TestOBUOf(av1.OBUFrame, 1)}},
		"metadata":       {{av1TestSH, av1TestMetadata(4, 30), av1TestOBUOf(av1.OBUFrame, 1500)}},
		"frame header and tile groups": {{
			av1TestSH, av1TestMetadata(1, 4), av1TestOBUOf(av1.OBUFrameHeader, 20),
			av1TestOBUOf(av1.OBUTileGroup, 700), av1TestOBUOf(av1.OBUTileGroup, 701),
		}},
		// A sequence header before a frame that is not a key frame, as
		// libaom writes it before an intra-only frame.
		"sequence header in a delta unit": {{av1TestSH, av1TestOBUOf(av1.OBUFrame, 400)}},
		"spatial layers": {
			{av1TestSH, av1TestOBUOf(av1.OBUFrame, 900).layer(0, 0)},
			{av1TestOBUOf(av1.OBUFrame, 1800).layer(0, 1)},
			{av1TestOBUOf(av1.OBUFrame, 2500).layer(0, 2)},
		},
	}
)

func av1TestUnitNames() []string {
	names := make([]string, 0, len(av1TestUnits))
	for name := range av1TestUnits {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestAV1TemporalUnitsPacketizations(t *testing.T) {
	sized := func(width int) func([]av1TestOBU) []av1TestOBU {
		return func(obus []av1TestOBU) []av1TestOBU {
			out := slices.Clone(obus)
			for i := range out {
				out[i] = out[i].withSize(width)
			}
			return out
		}
	}
	tests := []struct {
		name string
		pk   av1TestPacketizer
		// obus changes the OBUs before they are sent.
		obus func([]av1TestOBU) []av1TestOBU
		mtus []int
	}{
		{name: "libwebrtc", pk: av1TestPacketizer{n: []int{0}}, mtus: []int{1200, 300, 64, 12, 3}},
		{name: "W = 0 with few elements", pk: av1TestPacketizer{w0: true}, mtus: []int{1200, 300, 12, 3}},
		{name: "non-minimal element lengths", pk: av1TestPacketizer{w0: true, lengthWidth: 4}, mtus: []int{1200, 64, 12}},
		{name: "element lengths of 8 bytes", pk: av1TestPacketizer{lengthWidth: 8}, mtus: []int{1200, 64, 12}},
		{name: "N on a later packet", pk: av1TestPacketizer{n: []int{1, 2}}, mtus: []int{1200, 64}},
		{name: "OBUs that keep obu_size", pk: av1TestPacketizer{}, obus: sized(0), mtus: []int{1200, 64, 3}},
		{name: "non-minimal obu_size", pk: av1TestPacketizer{w0: true}, obus: sized(8), mtus: []int{1200, 12}},
	}
	for _, tt := range tests {
		for _, mtu := range tt.mtus {
			pk := tt.pk
			pk.mtu = mtu
			s := &h264TestSample{seq: 65530}
			ts := uint32(1<<32 - 6000)
			want := map[uint32][][]byte{}
			for _, name := range av1TestUnitNames() {
				var payloads [][]byte
				var obus []av1TestOBU
				for _, call := range av1TestUnits[name] {
					if tt.obus != nil {
						call = tt.obus(call)
					}
					payloads = append(payloads, pk.packetize(av1TestRaw(call)...)...)
					obus = append(obus, call...)
				}
				s.add(ts, payloads...)
				want[ts] = av1TestWant(obus)
				ts += 3000
			}

			units, err := av1TemporalUnits(s.packets)
			require.NoError(t, err, "%s, MTU %d", tt.name, mtu)
			assert.Equal(t, want, av1Got(t, units), "%s, MTU %d", tt.name, mtu)
			assert.Len(t, units, len(want))
		}
	}

	// W above the number of elements, which libwebrtc accepts: the payload
	// ends before element W - 1.
	s := (&h264TestSample{seq: 1}).add(1000, []byte{0x30, 0x02, 0x30, 0xaa}, []byte{0x20, 0x02, 0x30, 0xbb})
	units, err := av1TemporalUnits(s.packets)
	require.NoError(t, err)
	frame := func(b byte) []byte { return av1TestOBU{typ: av1.OBUFrame, payload: []byte{b}}.want() }
	assert.Equal(t, map[uint32][][]byte{1000: {frame(0xaa), frame(0xbb)}}, av1Got(t, units))
}

func TestAV1TemporalUnitsOfPionsPayloader(t *testing.T) {
	units := [][]av1TestOBU{
		{av1TestOBUOf(av1.OBUTemporalDelimiter, 0), av1TestSH, av1TestOBUOf(av1.OBUFrame, 3000)},
		{av1TestOBUOf(av1.OBUTemporalDelimiter, 0), av1TestOBUOf(av1.OBUFrame, 500)},
		{
			av1TestOBUOf(av1.OBUTemporalDelimiter, 0), av1TestSH, av1TestMetadata(5, 9),
			av1TestOBUOf(av1.OBUFrameHeader, 18), av1TestOBUOf(av1.OBUTileGroup, 300),
			av1TestOBUOf(av1.OBUTileGroup, 301), av1TestOBUOf(av1.OBUPadding, 40),
		},
		{
			av1TestOBUOf(av1.OBUTemporalDelimiter, 0), av1TestSH,
			av1TestOBUOf(av1.OBUFrame, 700).layer(0, 0), av1TestOBUOf(av1.OBUFrame, 1400).layer(0, 1),
		},
	}
	for _, mtu := range []uint16{1200, 100, 10, 2} {
		s := &h264TestSample{seq: 100}
		want := map[uint32][][]byte{}
		for i, obus := range units {
			var tu []byte
			for _, o := range obus {
				tu = append(tu, o.withSize(0).bytes()...)
			}
			ts := uint32(9000 + 3000*i)
			payloads := (&codecs.AV1Payloader{}).Payload(mtu, tu)
			require.NotEmpty(t, payloads)
			s.add(ts, payloads...)
			want[ts] = av1TestWant(obus)
		}

		got, err := av1TemporalUnits(s.packets)
		require.NoError(t, err, "MTU %d", mtu)
		assert.Equal(t, want, av1Got(t, got), "MTU %d", mtu)
	}
}

func TestAV1TemporalUnitsDropsOBUs(t *testing.T) {
	dropped := []av1TestOBU{
		av1TestOBUOf(av1.OBUTemporalDelimiter, 0),
		av1TestOBUOf(av1.OBUPadding, 30),
		av1TestOBUOf(av1.OBUTileList, 25),
		av1TestOBUOf(av1.OBURedundantFrameHeader, 12),
		av1TestOBUOf(0, 5),
		av1TestMetadata(0, 6),
		av1TestMetadata(32, 7),
		av1TestMetadata(1<<31, 3),
		av1TestMetadata(math.MaxUint32, 3),
	}
	for typ := av1.OBUType(9); typ <= 14; typ++ {
		dropped = append(dropped, av1TestOBUOf(typ, int(typ)))
	}
	kept := []av1TestOBU{
		av1TestSH,
		av1TestOBUOf(av1.OBUFrameHeader, 15),
		av1TestOBUOf(av1.OBUTileGroup, 40),
		av1TestOBUOf(av1.OBUFrame, 60),
		av1TestOBUOf(av1.OBUFrame, 30).layer(2, 1),
	}
	for mtype := uint64(1); mtype <= 31; mtype++ {
		kept = append(kept, av1TestMetadata(mtype, 4))
	}

	var all []av1TestOBU
	for i := range max(len(dropped), len(kept)) {
		if i < len(dropped) {
			all = append(all, dropped[i])
		}
		if i < len(kept) {
			all = append(all, kept[i])
		}
	}
	for _, mtu := range []int{1200, 10} {
		for _, pk := range []av1TestPacketizer{{mtu: mtu}, {mtu: mtu, w0: true}} {
			s := (&h264TestSample{seq: 1}).add(3000, pk.packetize(av1TestRaw(all)...)...)
			units, err := av1TemporalUnits(s.packets)
			require.NoError(t, err)
			assert.Equal(t, map[uint32][][]byte{3000: av1TestWant(kept)}, av1Got(t, units), "MTU %d", mtu)
		}
	}

	// A dropped OBU as the last element with W set, and a unit that keeps
	// no OBU.
	for _, o := range dropped {
		frame := av1TestOBUOf(av1.OBUFrame, 10)
		s := (&h264TestSample{seq: 1}).add(3000, av1TestPacketizer{mtu: 1200}.packetize(frame.bytes(), o.bytes())...)
		s.add(6000, av1TestPacketizer{mtu: 1200}.packetize(o.bytes())...)
		units, err := av1TemporalUnits(s.packets)
		require.NoError(t, err)
		assert.Equal(t, map[uint32][][]byte{3000: {frame.want()}, 6000: {}}, av1Got(t, units), "type %d", o.typ)
	}
}

// Receivers must ignore temporal delimiters and tile lists (AV1 RTP payload
// format, section 5), so a bad obu_size in one does not lose the unit.
func TestAV1TemporalUnitsIgnoresTemporalDelimitersAndTileLists(t *testing.T) {
	frame := av1TestOBUOf(av1.OBUFrame, 20)
	for _, tt := range []struct {
		name string
		obu  []byte
	}{
		{"temporal delimiter, obu_size cut short", []byte{0x12, 0x80}},
		{"temporal delimiter, obu_size above its OBU's length", []byte{0x12, 0x05}},
		{"tile list, obu_size cut short", []byte{0x42, 0xd9}},
		{"tile list, obu_size below its OBU's length", []byte{0x42, 0x00, 0xaa}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			payload := slices.Concat([]byte{0x00, byte(len(tt.obu))}, tt.obu, []byte{byte(len(frame.bytes()))}, frame.bytes())
			s := (&h264TestSample{seq: 10}).add(1000, payload)
			units, err := av1TemporalUnits(s.packets)
			require.NoError(t, err)
			assert.Equal(t, map[uint32][][]byte{1000: {frame.want()}}, av1Got(t, units))
		})
	}
}

// av1MalformedRows are units that break a rule of the AV1 RTP payload
// format or the AV1 bitstream.
var av1MalformedRows = []struct {
	name     string
	payloads [][]byte
	want     string
}{
	{"empty payload", [][]byte{{}}, "empty payload"},
	{"aggregation header alone, W = 0", [][]byte{{0x00}}, "no OBU element"},
	{"aggregation header alone, W = 1", [][]byte{{0x10}}, "no OBU element"},
	{"empty element, W = 0", [][]byte{{0x00, 0x00, 0x01, 0x30}}, "empty OBU element"},
	{"empty element, W = 2", [][]byte{{0x20, 0x00, 0x30}}, "empty OBU element"},
	{"empty fragment", [][]byte{{0x50, 0x30}, {0xc0, 0x00, 0x01, 0xaa}, {0x90, 0xbb}}, "empty OBU element"},
	{
		"element length over 8 bytes",
		[][]byte{{0x00, 0x81, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00, 0x30}},
		"OBU element length",
	},
	{"element length above 2^32 - 1", [][]byte{{0x00, 0x80, 0x80, 0x80, 0x80, 0x10, 0x30}}, "OBU element length"},
	{"element length cut short", [][]byte{{0x00, 0x81}}, "OBU element length"},
	{"element longer than its packet", [][]byte{{0x00, 0x05, 0x30, 0x01}}, "overruns"},
	{"forbidden bit", [][]byte{{0x10, 0xb0, 0x01}}, "obu_forbidden_bit"},
	{"forbidden bit on a padding OBU", [][]byte{{0x20, 0x01, 0xf8, 0x30}}, "obu_forbidden_bit"},
	{"forbidden bit on a temporal delimiter", [][]byte{{0x10, 0x90}}, "obu_forbidden_bit"},
	{"forbidden bit on a tile list", [][]byte{{0x10, 0xc0}}, "obu_forbidden_bit"},
	{"extension flag without the extension byte", [][]byte{{0x10, 0x34}}, "truncated"},
	{"temporal delimiter without its extension byte", [][]byte{{0x10, 0x14}}, "truncated"},
	{"tile list without its extension byte", [][]byte{{0x10, 0x44}}, "truncated"},
	{"obu_size below the OBU's length", [][]byte{{0x10, 0x32, 0x01, 0xaa, 0xbb}}, "obu_size"},
	{"obu_size above the OBU's length", [][]byte{{0x10, 0x32, 0x05, 0xaa}}, "obu_size"},
	{"two sized OBUs in one element", [][]byte{{0x10, 0x0a, 0x01, 0xaa, 0x32, 0x01, 0xbb}}, "obu_size"},
	{
		"obu_size over 8 bytes",
		[][]byte{{0x10, 0x32, 0x81, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00, 0xaa}},
		"obu_size",
	},
	{"obu_size above 2^32 - 1", [][]byte{{0x10, 0x32, 0x80, 0x80, 0x80, 0x80, 0x10}}, "obu_size"},
	{"obu_size cut short", [][]byte{{0x10, 0x32, 0x80}}, "obu_size"},
	{"obu_size cut short on a padding OBU", [][]byte{{0x10, 0x7a, 0x80}}, "obu_size"},
	{"obu_size cut short on a redundant frame header", [][]byte{{0x10, 0x3a, 0x80}}, "obu_size"},
	{"obu_size cut short on a reserved OBU type", [][]byte{{0x10, 0x4a, 0x80}}, "obu_size"},
	{"obu_size that differs from the joined OBU", [][]byte{{0x50, 0x32, 0x05, 0xaa}, {0x90, 0xbb}}, "obu_size"},
	{"metadata OBU without metadata_type", [][]byte{{0x10, 0x28}}, "metadata_type"},
	{"metadata_type cut short", [][]byte{{0x10, 0x28, 0x80}}, "metadata_type"},
	{
		"metadata_type over 8 bytes",
		[][]byte{{0x10, 0x28, 0x81, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}},
		"metadata_type",
	},
}

func TestAV1TemporalUnitsMalformed(t *testing.T) {
	frame := av1TestOBUOf(av1.OBUFrame, 20)
	for _, tt := range av1MalformedRows {
		// A whole packet after the bad one is skipped with it.
		s := (&h264TestSample{seq: 10}).add(1000, append(slices.Clone(tt.payloads), []byte{0x10, 0x30, 0xcc})...)
		s.add(4000, av1TestPacketizer{mtu: 1200}.packetize(frame.bytes())...)

		units, err := av1TemporalUnits(s.packets)
		require.ErrorContains(t, err, tt.want, tt.name)
		assert.Equal(t, types.DiscardMalformed, discardReason(err), tt.name)
		require.Len(t, units, 2, tt.name)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0], tt.name)
		assert.Equal(t, map[uint32][][]byte{4000: {frame.want()}}, av1Got(t, units[1:]), tt.name)
	}
}

func TestAV1TemporalUnitsCutUnits(t *testing.T) {
	frame := av1TestOBUOf(av1.OBUFrame, 20)
	whole := av1TestPacketizer{mtu: 1200}.packetize(frame.bytes())
	tests := []struct {
		name     string
		payloads [][]byte
		// markFirst sets the first packet's marker.
		unmark, markFirst bool
		want              string
	}{
		{"Z on the first packet", [][]byte{{0x90, 0xaa}, {0x10, 0x30, 0xbb}}, false, false, "without its start"},
		{"Y on the last packet", [][]byte{{0x10, 0x30, 0xaa}, {0x50, 0x30, 0xbb}}, false, false, "not ended"},
		{"no marker", [][]byte{{0x10, 0x30, 0xaa}}, true, false, "no marker"},
		// Only the last packet's marker ends the unit. LiveKit can set it
		// inside a temporal unit when it adds a spatial layer back.
		{"marker on an earlier packet", [][]byte{{0x10, 0x30, 0xaa}, {0x10, 0x30, 0xbb}}, true, true, "no marker"},
		{"fragment without its end", [][]byte{{0x50, 0x30, 0xaa}, {0x10, 0x30, 0xbb}}, false, false, "without its end"},
		{"fragment without its start", [][]byte{{0x10, 0x30, 0xaa}, {0x90, 0xbb}}, false, false, "without its start"},
	}
	for _, tt := range tests {
		cut := func() *h264TestSample {
			s := (&h264TestSample{seq: 10}).add(1000, tt.payloads...)
			if tt.unmark {
				s.unmark()
			}
			if tt.markFirst {
				s.packets[0].Marker = true
			}
			return s
		}
		s := cut().add(4000, whole...)

		units, err := av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errCutFrame, tt.name)
		assert.ErrorContains(t, err, tt.want, tt.name)
		assert.Equal(t, types.DiscardRoutine, discardReason(err), tt.name)
		require.Len(t, units, 2, tt.name)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0], tt.name)
		assert.Equal(t, map[uint32][][]byte{4000: {frame.want()}}, av1Got(t, units[1:]), tt.name)

		// At the end of the sample too.
		units, err = av1TemporalUnits(cut().packets)
		require.ErrorIs(t, err, errCutFrame, tt.name)
		assert.Equal(t, []av1TemporalUnit{{lost: true, err: err}}, units, tt.name)
	}

	// A cut unit next to a malformed one is one loss, reported as malformed,
	// even with a sequence gap after its marker.
	s := (&h264TestSample{seq: 10}).add(1000, []byte{0x90, 0xaa}).add(4000, []byte{0x10, 0xb0}).skip(1).add(7000, whole...)
	units, err := av1TemporalUnits(s.packets)
	require.ErrorContains(t, err, "obu_forbidden_bit")
	assert.Equal(t, types.DiscardMalformed, discardReason(err))
	require.Len(t, units, 2)
	assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0])

	// Also when the malformed one comes first. It has no marker, since the
	// jitter buffer ends a sample at a marker. The gap is padding the buffer
	// left out.
	for name, gap := range map[string]int{"malformed, then cut": 0, "malformed, then a sequence gap, then cut": 1} {
		t.Run(name, func(t *testing.T) {
			s := (&h264TestSample{seq: 10}).add(1000, []byte{0x10, 0xb0}).unmark().skip(gap)
			s.add(4000, []byte{0x10, 0x30, 0xaa}).unmark().add(7000, whole...)

			units, err := av1TemporalUnits(s.packets)
			require.ErrorContains(t, err, "obu_forbidden_bit")
			assert.Equal(t, types.DiscardMalformed, discardReason(err))
			require.Len(t, units, 2)
			assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0])
			assert.Equal(t, map[uint32][][]byte{7000: {frame.want()}}, av1Got(t, units[1:]))
		})
	}
}

func TestAV1TemporalUnitsSequenceGap(t *testing.T) {
	frame := func(n int) []byte { return av1TestOBUOf(av1.OBUFrame, n).bytes() }
	want := func(n int) [][]byte { return [][]byte{av1TestOBUOf(av1.OBUFrame, n).want()} }
	pk := av1TestPacketizer{mtu: 100}

	t.Run("inside a unit", func(t *testing.T) {
		p := pk.packetize(frame(300))
		s := (&h264TestSample{seq: 1}).add(1000, pk.packetize(frame(10))...)
		s.add(4000, p[:1]...).unmark().skip(1).add(4000, p[2:]...)
		s.add(7000, pk.packetize(frame(30))...)

		units, err := av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errSequenceGap)
		assert.Equal(t, types.DiscardRoutine, discardReason(err))
		require.Len(t, units, 3)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[1])
		assert.Equal(t, map[uint32][][]byte{1000: want(10), 7000: want(30)}, av1Got(t, slices.Delete(units, 1, 2)))
	})

	t.Run("after a unit's marker", func(t *testing.T) {
		// 65535 and 0 are lost.
		s := (&h264TestSample{seq: 65534}).add(1000, pk.packetize(frame(10))...).skip(2)
		s.add(4000, pk.packetize(frame(30))...)

		units, err := av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errSequenceGap)
		require.Len(t, units, 3)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[1])
		assert.Equal(t, map[uint32][][]byte{1000: want(10), 4000: want(30)}, av1Got(t, slices.Delete(units, 1, 2)))
	})

	t.Run("after a marker, at the same timestamp", func(t *testing.T) {
		// The marker may come inside a temporal unit (see
		// TestAV1TemporalUnitsCutUnits), so packets of its timestamp after a
		// gap belong to the lost unit.
		s := (&h264TestSample{seq: 1}).add(1000, pk.packetize(frame(10))...).skip(1)
		s.add(1000, pk.packetize(frame(20))...)
		s.add(4000, pk.packetize(frame(30))...)

		units, err := av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errSequenceGap)
		require.Len(t, units, 2)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0])
		assert.Equal(t, map[uint32][][]byte{4000: want(30)}, av1Got(t, units[1:]))
	})

	t.Run("at a timestamp change without a marker", func(t *testing.T) {
		s := (&h264TestSample{seq: 1}).add(1000, pk.packetize(frame(10))...).unmark().skip(1)
		s.add(4000, pk.packetize(frame(30))...)

		units, err := av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errSequenceGap)
		require.Len(t, units, 2)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0])
		assert.Equal(t, map[uint32][][]byte{4000: want(30)}, av1Got(t, units[1:]))
	})

	t.Run("wrap-around is no gap", func(t *testing.T) {
		s := (&h264TestSample{seq: 65534}).add(1000, pk.packetize(frame(300))...)
		require.Less(t, s.seq, uint16(100))
		units, err := av1TemporalUnits(s.packets)
		require.NoError(t, err)
		assert.Equal(t, map[uint32][][]byte{1000: want(300)}, av1Got(t, units))
	})
}

func TestAV1TemporalUnitsSkipsPadding(t *testing.T) {
	frame := av1TestOBUOf(av1.OBUFrame, 300)
	p := av1TestPacketizer{mtu: 100}.packetize(frame.bytes())
	s := (&h264TestSample{seq: 1}).padding(1000).add(1000, p[:2]...).unmark().padding(1000).add(1000, p[2:]...)
	// LiveKit 1.13.10 and later send padding with no payload.
	s.packets = append(s.packets, &rtp.Packet{Header: rtp.Header{SequenceNumber: s.seq, Timestamp: 1000, Padding: true}})

	units, err := av1TemporalUnits(s.packets)
	require.NoError(t, err)
	assert.Equal(t, map[uint32][][]byte{1000: {frame.want()}}, av1Got(t, units))
}

func TestAV1TemporalUnitsDoesNotAliasPackets(t *testing.T) {
	obus := []av1TestOBU{av1TestSH, av1TestOBUOf(av1.OBUFrame, 500)}
	s := (&h264TestSample{seq: 1}).add(10, av1TestPacketizer{mtu: 1200}.packetize(av1TestRaw(obus)...)...)
	s.add(20, av1TestPacketizer{mtu: 100}.packetize(av1TestRaw(obus)...)...)
	units, err := av1TemporalUnits(s.packets)
	require.NoError(t, err)

	for _, p := range s.packets {
		clear(p.Payload)
	}
	assert.Equal(t, map[uint32][][]byte{10: av1TestWant(obus), 20: av1TestWant(obus)}, av1Got(t, units))

	// rtp.Packet.Unmarshal leaves the padding bytes after a payload, in its
	// capacity. Joining a fragment must not write there.
	raw := []byte{0x50, 0x30, 0xaa, 0xee, 0xee, 0xee}
	packets := []*rtp.Packet{
		{Header: rtp.Header{SequenceNumber: 1, Timestamp: 30}, Payload: raw[:3]},
		{Header: rtp.Header{SequenceNumber: 2, Timestamp: 30, Marker: true}, Payload: []byte{0x90, 0xbb}},
	}
	units, err = av1TemporalUnits(packets)
	require.NoError(t, err)
	assert.Equal(t, []byte{0xee, 0xee, 0xee}, raw[3:])
	clear(raw)
	frame := av1TestOBU{typ: av1.OBUFrame, payload: []byte{0xaa, 0xbb}}
	assert.Equal(t, map[uint32][][]byte{30: {frame.want()}}, av1Got(t, units))
}

func TestAV1TemporalUnitsNilPacket(t *testing.T) {
	s := (&h264TestSample{seq: 1}).add(1000, []byte{0x10, 0x30, 0xaa})
	packets := append(s.packets, nil)
	assert.NotPanics(t, func() {
		units, err := av1TemporalUnits(packets)
		assert.Error(t, err)
		assert.Equal(t, []av1TemporalUnit{{lost: true, err: err}}, units)
	})
}

func TestAV1TemporalUnitsCaps(t *testing.T) {
	t.Run("kept OBUs", func(t *testing.T) {
		// Frame header OBUs, each an element of its own. Every second one has
		// a padding OBU after it, which does not count.
		unit := func(kept int) ([][]byte, [][]byte) {
			var elems, want [][]byte
			for i := range kept {
				o := av1TestOBUOf(av1.OBUFrameHeader, 1)
				elems = append(elems, o.bytes())
				want = append(want, o.want())
				if i%2 == 1 {
					elems = append(elems, av1TestOBUOf(av1.OBUPadding, 1).bytes())
				}
			}
			return av1TestPacketizer{mtu: 1200}.packetize(elems...), want
		}

		// MAX_TILE_COLS x MAX_TILE_ROWS, the most tiles a frame has.
		payloads, want := unit(64 * 64)
		s := (&h264TestSample{seq: 1}).add(1000, payloads...)
		units, err := av1TemporalUnits(s.packets)
		require.NoError(t, err)
		assert.Equal(t, map[uint32][][]byte{1000: want}, av1Got(t, units))

		payloads, _ = unit(64*64 + 1)
		s = (&h264TestSample{seq: 1}).add(1000, payloads...)
		units, err = av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errUnsupportedFrame)
		assert.Equal(t, types.DiscardInvalid, discardReason(err))
		assert.Equal(t, []av1TemporalUnit{{lost: true, err: err}}, units)
	})

	t.Run("payload bytes", func(t *testing.T) {
		// One frame OBU in fragments of 1200 bytes, the last one making the
		// unit's payload bytes total.
		unit := func(total int) [][]byte {
			payloads := [][]byte{append([]byte{0x50, 0x30}, av1TestBytes(0, 1198)...)}
			total -= 1200
			for total > 1200 {
				payloads = append(payloads, append([]byte{0xd0}, av1TestBytes(len(payloads), 1199)...))
				total -= 1200
			}
			return append(payloads, append([]byte{0x90}, av1TestBytes(len(payloads), total-1)...))
		}

		payloads := unit(maxVideoFrameSize)
		s := (&h264TestSample{seq: 1}).add(1000, payloads...)
		units, err := av1TemporalUnits(s.packets)
		require.NoError(t, err)
		require.Len(t, units, 1)
		require.Len(t, units[0].obus, 1)
		assert.Equal(t, av1.OBUFrame, units[0].obus[0].Header.Type)
		assert.Len(t, units[0].obus[0].Payload, maxVideoFrameSize-len(payloads)-1)

		// The packet that passes the limit is refused before it is read:
		// its bad element does not make the unit malformed.
		payloads = unit(maxVideoFrameSize + 1)
		copy(payloads[len(payloads)-1], []byte{0x80, 0x00}) // W = 0 and an empty element
		s = (&h264TestSample{seq: 1}).add(1000, payloads...).add(4000, []byte{0x10, 0x30, 0xaa})
		units, err = av1TemporalUnits(s.packets)
		require.ErrorIs(t, err, errFrameTooLarge)
		assert.Equal(t, types.DiscardTooLarge, discardReason(err))
		require.Len(t, units, 2)
		assert.Equal(t, av1TemporalUnit{lost: true, err: err}, units[0])
	})
}

// av1FuzzSeeds returns the payloads of every test unit, packetized at
// several MTUs and by pion's payloader.
func av1FuzzSeeds() [][][]byte {
	var seeds [][][]byte
	for _, name := range av1TestUnitNames() {
		var obus []av1TestOBU
		for _, call := range av1TestUnits[name] {
			obus = append(obus, call...)
		}
		for _, pk := range []av1TestPacketizer{{mtu: 200}, {mtu: 12, w0: true}, {mtu: 12, lengthWidth: 3}} {
			seeds = append(seeds, pk.packetize(av1TestRaw(obus)...))
		}
		var tu []byte
		for _, o := range obus {
			tu = append(tu, o.withSize(0).bytes()...)
		}
		seeds = append(seeds, (&codecs.AV1Payloader{}).Payload(100, tu))
	}
	for _, tt := range av1MalformedRows {
		seeds = append(seeds, tt.payloads)
	}
	return seeds
}

// FuzzAV1TemporalUnits reads its input as records of [flags, length,
// payload]. The flags start a new timestamp (bit 0), set the marker (bit 1),
// mark padding (bit 2) and skip a sequence number (bit 3).
func FuzzAV1TemporalUnits(f *testing.F) {
	for _, payloads := range av1FuzzSeeds() {
		var in []byte
		for i, p := range payloads {
			flags := byte(0)
			if i == 0 {
				flags |= 1
			}
			if i == len(payloads)-1 {
				flags |= 2
			}
			in = append(in, flags, byte(min(len(p), 255)))
			in = append(in, p[:min(len(p), 255)]...)
		}
		f.Add(in)
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		var packets []*rtp.Packet
		seq, ts := uint16(65530), uint32(1<<32-6000)
		for len(in) >= 2 {
			flags, n := in[0], min(int(in[1]), len(in)-2)
			payload := slices.Clone(in[2 : 2+n])
			in = in[2+n:]
			if flags&1 != 0 {
				ts += 3000
			}
			if flags&8 != 0 {
				seq++
			}
			packets = append(packets, &rtp.Packet{
				Header:  rtp.Header{SequenceNumber: seq, Timestamp: ts, Marker: flags&2 != 0, Padding: flags&4 != 0},
				Payload: payload,
			})
			seq++
		}

		units, err := av1TemporalUnits(packets)
		var losses []error
		var written [][]byte
		for i, u := range units {
			if u.lost {
				require.Error(t, u.err)
				assert.Equal(t, av1TemporalUnit{lost: true, err: u.err}, u, "a lost unit holds only its error")
				assert.False(t, i > 0 && units[i-1].lost, "two lost units in a row")
				losses = append(losses, u.err)

				continue
			}
			assert.LessOrEqual(t, len(u.obus), av1MaxOBUs)
			for _, o := range u.obus {
				typ := o.Header.Type
				assert.Contains(t, []av1.OBUType{av1.OBUSequenceHeader, av1.OBUFrameHeader, av1.OBUTileGroup,
					av1.OBUMetadata, av1.OBUFrame}, typ)
				if typ == av1.OBUMetadata {
					mtype, _, err := av1.ReadLEB128(o.Payload)
					require.NoError(t, err)
					assert.True(t, mtype >= 1 && mtype <= 31, "metadata_type %d", mtype)
				}
				// mp4ff reads the OBU back as written.
				data := o.Encode()
				split, err := av1.SplitOBUs(data)
				require.NoError(t, err)
				require.Len(t, split, 1)
				assert.Equal(t, typ, split[0].Header.Type)
				assert.Equal(t, o.Payload, split[0].Payload)
				written = append(written, data)
			}
		}

		// The units do not share memory with the packets.
		for _, p := range packets {
			clear(p.Payload)
		}
		var again [][]byte
		for _, u := range units {
			for _, o := range u.obus {
				again = append(again, o.Encode())
			}
		}
		assert.Equal(t, written, again)

		// The error is one of the losses: one that is not routine, if any is.
		if len(losses) == 0 {
			require.NoError(t, err)

			return
		}
		assert.True(t, slices.ContainsFunc(losses, func(l error) bool { return errors.Is(err, l) }))
		if routineFrameError(err) {
			for _, l := range losses {
				assert.True(t, routineFrameError(l))
			}
		}
	})
}

// av1PionDifference returns why pion's AV1Depacketizer reads payloads, the
// packets of one unit, otherwise than av1TemporalUnits does, or "" when
// both read it alike. It reads the payloads on its own, without the code
// under test.
func av1PionDifference(payloads [][]byte) string {
	// leb reads a leb128 value. long is true for one that the AV1 spec does
	// not allow: over 8 bytes, or above 2^32 - 1.
	leb := func(b []byte) (v uint64, n int, long, ok bool) {
		for i, c := range b {
			if i < 9 {
				v |= uint64(c&0x7f) << (7 * i)
			}
			if c&0x80 == 0 {
				return v, i + 1, i >= 8 || v > math.MaxUint32, true
			}
		}
		return 0, 0, false, false
	}
	var frag []byte
	for _, p := range payloads {
		if len(p) < 2 {
			// Both refuse the unit.
			return ""
		}
		z, y, w := p[0]&0x80 != 0, p[0]&0x40 != 0, int(p[0]>>4&3)
		if p[0]&0x08 != 0 && z {
			// pion drops the open fragment at N and skips its end.
			// av1TemporalUnits does not read N.
			return "N on a packet that continues a fragment"
		}
		rest, count := p[1:], 0
		for i := 0; len(rest) > 0; i++ {
			var e []byte
			if w == 0 || i < w-1 {
				v, n, long, ok := leb(rest)
				if !ok || !long && v > uint64(len(rest)-n) {
					return "" // both refuse the unit
				}
				if long {
					// av1TemporalUnits refuses this leb128 (AV1 spec 4.10.5).
					return "a leb128 length over 8 bytes or above 2^32 - 1"
				}
				e, rest = rest[n:n+int(v)], rest[n+int(v):]
			} else {
				e, rest = rest, nil
			}
			count++
			if len(e) == 0 {
				// pion skips an empty element.
				return "an empty OBU element"
			}
			first, last := i == 0, len(rest) == 0
			var obu []byte
			switch {
			case first && z && last && y:
				frag = append(frag, e...)
				continue
			case first && z:
				obu, frag = append(frag, e...), nil
			case last && y:
				frag = slices.Clone(e)
				continue
			default:
				obu = e
			}
			if obu[0]&0x80 != 0 || obu[0]&0x04 != 0 && len(obu) < 2 {
				return "" // both refuse the unit
			}
			typ, at := av1.OBUType(obu[0]>>3&0x0f), 1+int(obu[0]>>2&1)
			if (typ == av1.OBUTemporalDelimiter || typ == av1.OBUTileList) && w != 0 && last {
				// pion refuses the packet, though receivers must ignore
				// these OBUs.
				return "a temporal delimiter or tile list as the last element, with W set"
			}
			if typ == av1.OBUTemporalDelimiter || typ == av1.OBUTileList {
				// Both skip these without reading obu_size.
				continue
			}
			if obu[0]&0x02 != 0 {
				v, n, long, ok := leb(obu[at:])
				switch {
				case !ok:
					return "" // both refuse the unit
				case long:
					return "a leb128 length over 8 bytes or above 2^32 - 1"
				case v != uint64(len(obu)-at-n):
					// pion keeps the OBU and writes the element's length
					// as its obu_size.
					return "an obu_size that differs from its OBU"
				}
				at += n
			}
			if typ == av1.OBUMetadata {
				if _, _, long, ok := leb(obu[at:]); !ok || long {
					// pion does not read metadata_type.
					return "a metadata OBU without a valid metadata_type"
				}
			}
		}
		if w != 0 && count < w {
			// pion refuses W above the count by 2 or more. Above it by 1,
			// it applies Y to no element.
			return "W above the number of OBU elements"
		}
	}
	return ""
}

// FuzzAV1TemporalUnitsAgainstPion reads its input as records of [length,
// payload], the packets of one unit. It sets Z and Y so that each fragment
// continues in the next packet. A fresh AV1Depacketizer per unit cannot
// tell a cut unit, which the recorder checks before reading OBUs.
func FuzzAV1TemporalUnitsAgainstPion(f *testing.F) {
	for _, payloads := range av1FuzzSeeds() {
		var in []byte
		for _, p := range payloads {
			in = append(in, byte(min(len(p), 255)))
			in = append(in, p[:min(len(p), 255)]...)
		}
		f.Add(in)
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		var payloads [][]byte
		for len(in) >= 1 {
			n := min(int(in[0]), len(in)-1)
			payloads = append(payloads, slices.Clone(in[1:1+n]))
			in = in[1+n:]
		}
		if len(payloads) == 0 {
			return
		}
		y := false
		for i, p := range payloads {
			if len(p) == 0 {
				continue
			}
			p[0] &^= 0x80
			if y {
				p[0] |= 0x80
			}
			if i == len(payloads)-1 {
				p[0] &^= 0x40
			}
			y = p[0]&0x40 != 0
		}
		reason := av1PionDifference(payloads)

		s := (&h264TestSample{seq: 1}).add(1000, payloads...)
		units, err := av1TemporalUnits(s.packets)
		if errors.Is(err, errUnsupportedFrame) || errors.Is(err, errFrameTooLarge) {
			// The comparison covers only units within the recorder's limits.
			return
		}
		require.Len(t, units, 1)

		d := &codecs.AV1Depacketizer{}
		var pionOut []byte
		var pionErr error
		for _, p := range payloads {
			out, err := d.Unmarshal(p)
			if err != nil {
				pionErr = err

				break
			}
			pionOut = append(pionOut, out...)
		}
		if reason != "" {
			t.Skip(reason)
		}
		if units[0].lost {
			assert.Error(t, pionErr, "the recorder refuses what pion reads: %v", units[0].err)

			return
		}
		require.NoError(t, pionErr, "pion refuses what the recorder reads")

		// pion keeps padding OBUs, redundant frame headers, reserved OBU
		// types and metadata of reserved types; the recorder drops them.
		split, err := av1.SplitOBUs(pionOut)
		require.NoError(t, err)
		want := [][]byte{}
		for _, o := range split {
			if !av1TestDropped(av1TestOBU{typ: o.Header.Type, payload: o.Payload}) {
				want = append(want, o.Encode())
			}
		}
		got := [][]byte{}
		for _, o := range units[0].obus {
			got = append(got, o.Encode())
		}
		assert.Equal(t, want, got)
		assert.True(t, bytes.Equal(bytes.Join(want, nil), bytes.Join(got, nil)))
	})
}
