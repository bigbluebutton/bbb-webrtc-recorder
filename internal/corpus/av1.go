package corpus

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"time"
)

const (
	av1ClockRate = 90000
	// defaultAV1PT is the payload type LiveKit gave AV1 in every capture.
	defaultAV1PT = 35
	// av1MaxSpatialLayers: spatial_id has 2 bits (AV1 OBU extension header).
	av1MaxSpatialLayers = 4
	// av1MaxTemporalLayers: the temporal patterns written here are Chrome's
	// L1T2 and L1T3.
	av1MaxTemporalLayers = 3
	// av1MaxFrameSide: frame_width_bits_minus_1 and render_width_minus_1
	// give a width at most 16 bits; the same holds for the height.
	av1MaxFrameSide = 1 << 16
	// av1MaxTileGroups: AV1's tile info semantics allow at most
	// MAX_TILE_COLS x MAX_TILE_ROWS tiles in a frame, and a tile group holds
	// at least one.
	av1MaxTileGroups = 64 * 64
	// av1MinPLen has room for the longest sequence header written here, a
	// frame's OBU header, extension and obu_size, and the tag.
	av1MinPLen = 128
	// av1AltRefSlot is the reference slot of libaom's alternate reference
	// frame (ALTREF_FRAME - LAST_FRAME).
	av1AltRefSlot = 6
	// av1MaxUnsizedElements is libwebrtc's kMaxNumObusToOmitSize: W counts
	// at most 3 elements (AV1 RTP 4.4), the last of them without a length.
	av1MaxUnsizedElements = 3
	// av1LevelMax is seq_level_idx 31, a stream above every level.
	av1LevelMax = 31
)

// av1Levels are the AV1 levels with distinct picture size limits (Annex
// A.3): seq_level_idx, MaxPicSize, MaxHSize and MaxVSize.
var av1Levels = []struct{ idx, pic, width, height int }{
	{0, 147456, 2048, 1152},
	{1, 278784, 2816, 1584},
	{4, 665856, 4352, 2448},
	{5, 1065024, 5504, 3096},
	{8, 2359296, 6144, 3456},
	{12, 8912896, 8192, 4352},
	{16, 35651584, 16384, 8704},
}

// AV1Options configures GenerateAV1; zero values select the defaults noted.
type AV1Options struct {
	FPS      float64       // temporal units per second, required
	Frames   int           // temporal unit count; set this or Duration
	Duration time.Duration // stream length; set this or Frames

	// SpatialLayers is 1 to 4 (default 1). Each layer is half as wide and
	// high as the next one. The sequence header names them all.
	SpatialLayers int
	// SentLayers is how many layers the units hold, from the lowest
	// (default SpatialLayers). BBB's medium camera names two and sends one.
	SentLayers int
	// TemporalLayers is 1 to 3 (default 1). From each key unit the temporal
	// ids follow 0, 1 or 0, 2, 1, 2, as in Chrome's L1T2 and L1T3.
	TemporalLayers int
	// TopLayerOnly sends every layer in key units only, and the top sent
	// layer alone in the others. LiveKit forwards Chrome's L3T3_KEY so.
	TopLayerOnly bool
	KeyInterval  int   // a key unit every KeyInterval units; 0 means unit 0 only
	KeyPackets   int   // packets per layer of a key unit (default 4)
	DeltaPackets int   // packets per layer of another unit (default 2)
	KeyPLen      int   // payload bytes per key unit packet (default 1000, min 128)
	DeltaPLen    int   // payload bytes per packet of another unit (default 400, min 128)
	SpreadUs     int64 // a unit's packets are read evenly over this span
	Width        int   // the top layer's (default 640), at most 65536
	Height       int   // the top layer's (default 360), at most 65536

	// The options below make packets and frames that Chrome does not send. AV1
	// RTP allows W = 0 with any number of elements, and OBUs that keep obu_size.

	// AllLengths writes W = 0 and a length before every OBU element.
	AllLengths bool
	// SizeFields keeps obu_size in every OBU.
	SizeFields bool
	// AltRefInterval, 2 or more, is libaom's good usage. Every
	// AltRefInterval-th unit after a key unit holds a hidden frame, then its
	// shown frame. The next unit shows the hidden frame again with
	// show_existing_frame. It needs one spatial and one temporal layer.
	AltRefInterval int
	// TileGroups sends each frame as a frame header OBU and this many tile
	// group OBUs, as libaom does with num-tile-groups.
	TileGroups int

	StartSeq uint16
	StartTS  uint32
	SSRC     uint32
	PT       uint8 // default 35
}

// av1Frame is a frame that GenerateAV1 writes.
type av1Frame struct {
	sid, tid int
	key      bool
	hidden   bool
	// existing shows the frame in av1AltRefSlot again.
	existing bool
	refresh  int
	// ref is the slot that every ref_frame_idx names.
	ref int
	// foundRef: the reference has the frame's size.
	foundRef    bool
	primaryNone bool
}

// GenerateAV1 returns a synthetic AV1 sent schedule, packetized as
// libwebrtc's rtp_packetizer_av1.cc does. Each spatial layer of a unit
// takes its own packets; Chrome sends one frame per layer. Key units start
// with the sequence header Chrome writes, and each frame with a real frame
// header, as far as the recorder reads it. The rest of each payload is
// zero.
func GenerateAV1(o AV1Options) (*Trace, error) {
	units, err := frameCount(o.Frames, o.Duration, o.FPS)
	if err != nil {
		return nil, err
	}
	if err := o.setDefaults(); err != nil {
		return nil, err
	}

	seq := AV1SequenceHeaderOBU(o.Width, o.Height, o.SpatialLayers, o.TemporalLayers)[1:]
	var recs []Record
	seqNum := o.StartSeq
	var prevAt int64
	lastKey := 0

	for f := range units {
		key := f == 0 || (o.KeyInterval > 0 && f%o.KeyInterval == 0)
		if key {
			lastKey = f
		}
		n, plen := o.DeltaPackets, o.DeltaPLen
		if key {
			n, plen = o.KeyPackets, o.KeyPLen
		}

		var payloads [][]byte
		for i, layer := range o.unitFrames(f - lastKey) {
			var withSeq []byte
			if key && i == 0 {
				withSeq = seq
			}
			p, err := o.packetize(withSeq, layer, n, plen)
			if err != nil {
				return nil, fmt.Errorf("unit %d: %w", f, err)
			}
			payloads = append(payloads, p...)
		}

		ts := o.StartTS + uint32(math.Round(float64(f)*av1ClockRate/o.FPS))
		unitAt := int64(math.Round(float64(f) * 1e6 / o.FPS))
		for k, pay := range payloads {
			at := unitAt
			if len(payloads) > 1 {
				at += int64(k) * o.SpreadUs / int64(len(payloads)-1)
			}
			at = max(at, prevAt)
			prevAt = at

			recs = append(recs, Record{
				T: RecordRTP, AtUs: at, Seq: seqNum, TS: ts, M: k == len(payloads)-1,
				PT: o.PT, PLen: len(pay), Pay: bytes.TrimRight(pay, "\x00"),
			})
			seqNum++
		}
	}

	h := NewSyntheticHeader(KindVideo, o.SSRC, "corpus.GenerateAV1")
	h.Codec, h.ClockRate = CodecAV1, av1ClockRate

	return &Trace{Header: h, Records: recs}, nil
}

func (o *AV1Options) setDefaults() error {
	o.SpatialLayers = withDefault(o.SpatialLayers, 1)
	o.SentLayers = withDefault(o.SentLayers, o.SpatialLayers)
	o.TemporalLayers = withDefault(o.TemporalLayers, 1)
	o.KeyPackets = withDefault(o.KeyPackets, 4)
	o.DeltaPackets = withDefault(o.DeltaPackets, 2)
	o.KeyPLen = withDefault(o.KeyPLen, defaultKeyPLen)
	o.DeltaPLen = withDefault(o.DeltaPLen, defaultDelPLen)
	o.Width = withDefault(o.Width, 640)
	o.Height = withDefault(o.Height, 360)
	o.PT = uint8(withDefault(int(o.PT), defaultAV1PT))

	switch {
	case o.SpatialLayers < 1 || o.SpatialLayers > av1MaxSpatialLayers:
		return fmt.Errorf("%d spatial layers, want 1 to %d", o.SpatialLayers, av1MaxSpatialLayers)
	case o.SentLayers < 1 || o.SentLayers > o.SpatialLayers:
		return fmt.Errorf("%d sent layers of %d", o.SentLayers, o.SpatialLayers)
	case o.TemporalLayers < 1 || o.TemporalLayers > av1MaxTemporalLayers:
		return fmt.Errorf("%d temporal layers, want 1 to %d", o.TemporalLayers, av1MaxTemporalLayers)
	case o.KeyPackets < 1 || o.DeltaPackets < 1:
		return errors.New("a layer frame takes at least one packet")
	case o.KeyPLen < av1MinPLen || o.DeltaPLen < av1MinPLen:
		return fmt.Errorf("payload length must be at least %d", av1MinPLen)
	case o.Width < 1 || o.Height < 1 || o.Width > av1MaxFrameSide || o.Height > av1MaxFrameSide:
		return fmt.Errorf("size %dx%d, want 1 to %d a side", o.Width, o.Height, av1MaxFrameSide)
	case o.Width>>(o.SpatialLayers-1) < 1 || o.Height>>(o.SpatialLayers-1) < 1:
		return fmt.Errorf("size %dx%d has no room for %d spatial layers", o.Width, o.Height, o.SpatialLayers)
	case o.AltRefInterval == 1 || o.AltRefInterval < 0:
		return fmt.Errorf("alternate reference interval %d, want 0 or at least 2", o.AltRefInterval)
	case o.AltRefInterval > 0 && (o.SpatialLayers > 1 || o.TemporalLayers > 1):
		return errors.New("hidden frames need one spatial and one temporal layer")
	case o.TileGroups < 0 || o.TileGroups > av1MaxTileGroups:
		return fmt.Errorf("%d tile groups, want 0 to %d", o.TileGroups, av1MaxTileGroups)
	}

	return nil
}

func (o *AV1Options) layerSize(sid int) (width, height int) {
	below := o.SpatialLayers - 1 - sid

	return o.Width >> below, o.Height >> below
}

// unitFrames returns the frames of the unit pos units after the last key
// unit, one list per spatial layer sent. Reference slots follow Chrome's
// L3T3_KEY. Temporal layer 0 frames refresh slot sid, and temporal layer 1
// frames slot SpatialLayers + sid. Frames of the top temporal layer refresh
// none.
func (o *AV1Options) unitFrames(pos int) [][]av1Frame {
	pattern := [][]int{{0}, {0, 1}, {0, 2, 1, 2}}[o.TemporalLayers-1]
	tid := pattern[pos%len(pattern)]
	top := o.SentLayers - 1
	first := 0
	if o.TopLayerOnly && pos > 0 {
		first = top
	}

	var out [][]av1Frame
	for sid := first; sid <= top; sid++ {
		f := av1Frame{sid: sid, tid: tid, ref: sid, foundRef: true}
		switch {
		case pos == 0 && sid == 0:
			out = append(out, []av1Frame{{key: true, refresh: av1AllFrames}})

			continue
		case pos == 0:
			// The upper layers of a key unit refer to the layer below.
			f.refresh, f.ref, f.foundRef, f.primaryNone = 1<<sid, sid-1, false, true
		case o.AltRefInterval > 0 && pos%o.AltRefInterval == 0:
			hidden := av1Frame{hidden: true, refresh: 1 << av1AltRefSlot, foundRef: true}
			f.refresh = 1
			out = append(out, []av1Frame{hidden, f})

			continue
		case o.AltRefInterval > 0 && pos%o.AltRefInterval == 1 && pos > 1:
			out = append(out, []av1Frame{{existing: true}})

			continue
		case tid == o.TemporalLayers-1 && tid > 0:
			// No frame refers to the top temporal layer. In L1T3 the second
			// frame of temporal layer 2 refers to the one of layer 1.
			if len(pattern) == 4 && pos%4 == 3 {
				f.ref = o.SpatialLayers + sid
			}
		case tid == 0:
			f.refresh = 1 << sid
		default:
			f.refresh = 1 << (o.SpatialLayers + sid)
		}
		out = append(out, []av1Frame{f})
	}

	return out
}

// frameHeader writes f's uncompressed header (AV1 5.9.2) as far as
// ParseAV1FrameHeader reads it, under the sequence header that
// AV1SequenceHeaderOBU writes, with the values Chrome sets. A layer below
// the top states its size, with the top layer's as its render size. Outside
// key units it takes its size from a reference of its own layer instead.
func (o *AV1Options) frameHeader(f av1Frame) []byte {
	var w bitWriter
	w.flag(f.existing)
	if f.existing {
		w.u(3, av1AltRefSlot) // frame_to_show_map_idx
		// The header ends here, so the OBU's trailing bits start
		// (AV1 5.3.1).
		w.u(1, 1) // trailing_one_bit

		return w.b
	}

	width, height := o.layerSize(f.sid)
	override := width != o.Width || height != o.Height
	if f.key {
		w.u(2, AV1KeyFrame)
	} else {
		w.u(2, AV1InterFrame)
	}
	w.flag(!f.hidden) // show_frame
	if f.hidden {
		w.u(1, 1) // showable_frame
	}
	if !f.key {
		w.u(1, 0) // error_resilient_mode
	}
	w.flag(f.refresh == 0) // disable_cdf_update, on frames no frame refers to
	w.u(1, 0)              // allow_screen_content_tools
	w.flag(override)       // frame_size_override_flag

	if !f.key {
		primary := 0
		if f.primaryNone {
			primary = av1PrimaryRefNone
		}
		w.u(3, uint64(primary))
		w.u(8, uint64(f.refresh))
		for range av1RefsPerFrame {
			w.u(3, uint64(f.ref))
		}
		if override && f.foundRef {
			w.u(1, 1) // found_ref of the first reference

			return w.b
		}
		if override {
			w.u(av1RefsPerFrame, 0) // found_ref
		}
	}

	if override {
		w.u(av1BitsFor(o.Width-1), uint64(width-1))
		w.u(av1BitsFor(o.Height-1), uint64(height-1))
	}
	w.flag(override) // render_and_frame_size_different
	if override {
		w.u(16, uint64(o.Width-1))
		w.u(16, uint64(o.Height-1))
	}

	return w.b
}

// av1OBUSpec is an OBU before it is written: its payload is data, then
// zeros up to n bytes.
type av1OBUSpec struct {
	typ  int
	f    av1Frame
	data []byte
	n    int
}

// frameOBUs returns the OBUs of frame f. Past the bits the recorder
// reads, they are zeros, with room for the tag. Only a show_existing_frame
// header is whole, and the tag breaks its trailing bits (AV1 5.3.1).
func (o *AV1Options) frameOBUs(f av1Frame) []av1OBUSpec {
	header := o.frameHeader(f)
	n := max(len(header), AV1TagSkip+len(frameTag)+4)
	if o.TileGroups == 0 && !f.existing {
		return []av1OBUSpec{{AV1OBUFrame, f, header, n}}
	}

	out := []av1OBUSpec{{AV1OBUFrameHeader, f, header, n}}
	if f.existing {
		return out
	}
	for range o.TileGroups {
		out = append(out, av1OBUSpec{AV1OBUTileGroup, f, nil, 1})
	}

	return out
}

// extension reports whether the OBU s carries an extension header. With
// one spatial and one temporal layer the sequence header's
// operating_point_idc is 0, and AV1 6.4.1 then forbids the extension on
// every OBU. With more layers, AV1 RTP 6.2 requires it on frame, frame
// header and tile group OBUs, and forbids it on the sequence header.
func (o *AV1Options) extension(s av1OBUSpec) bool {
	return (o.SpatialLayers > 1 || o.TemporalLayers > 1) && s.typ != AV1OBUSequenceHeader
}

// obuLen is the length of the OBU s, header included.
func (o *AV1Options) obuLen(s av1OBUSpec) int {
	n := 1 + s.n
	if o.extension(s) {
		n++
	}
	if o.SizeFields {
		n += av1Leb128Len(s.n)
	}

	return n
}

func (o *AV1Options) obuBytes(s av1OBUSpec) []byte {
	h := byte(s.typ << 3)
	ext := o.extension(s)
	if ext {
		h |= av1OBUExtensionFlag
	}
	if o.SizeFields {
		h |= av1OBUHasSizeField
	}

	b := []byte{h}
	if ext {
		b = append(b, byte(s.f.tid<<av1TemporalIDShift|s.f.sid<<av1SpatialIDShift))
	}
	if o.SizeFields {
		b = binary.AppendUvarint(b, uint64(s.n))
	}
	b = append(b, s.data...)

	return append(b, make([]byte, s.n-len(s.data))...)
}

// packetize writes the OBUs of one layer of a unit into count packets of
// at most plen bytes. A key unit's first layer starts with seq. The last
// OBU grows until the packets are full, so libwebrtc's even spread of
// packet sizes would change nothing. A frame shown again takes the packets
// it needs.
func (o *AV1Options) packetize(seq []byte, frames []av1Frame, count, plen int) ([][]byte, error) {
	var specs []av1OBUSpec
	if seq != nil {
		specs = append(specs, av1OBUSpec{AV1OBUSequenceHeader, av1Frame{}, seq, len(seq)})
	}
	for _, f := range frames {
		specs = append(specs, o.frameOBUs(f)...)
	}

	sizes := make([]int, len(specs))
	for i, s := range specs {
		sizes[i] = o.obuLen(s)
	}
	last := len(specs) - 1
	packets := func(n int) int {
		s := specs[last]
		s.n = n
		sizes[last] = o.obuLen(s)

		return len(av1Packetize(sizes, plen, o.AllLengths))
	}

	if !frames[len(frames)-1].existing {
		lo := specs[last].n
		if packets(lo) > count {
			return nil, fmt.Errorf("its OBUs take more than %d packets of %d bytes", count, plen)
		}
		// The largest last OBU that still fits in count packets fills them.
		hi := count * plen
		for lo < hi {
			mid := lo + (hi-lo+1)/2
			if packets(mid) <= count {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		if packets(lo) != count {
			return nil, fmt.Errorf("its OBUs cannot fill exactly %d packets of %d bytes", count, plen)
		}
		specs[last].n = lo
		sizes[last] = o.obuLen(specs[last])
	}

	obus := make([][]byte, len(specs))
	for i, s := range specs {
		obus[i] = o.obuBytes(s)
	}

	return av1PacketBytes(av1Packetize(sizes, plen, o.AllLengths), obus, o.AllLengths, seq != nil), nil
}

// av1Element is an OBU element of a packet: n bytes of OBU obu, from off.
type av1Element struct {
	obu, off, n int
}

// av1PacketPlan is a packet's elements, and its payload length after the
// aggregation header.
type av1PacketPlan struct {
	elems []av1Element
	size  int
}

// av1Packetize splits OBUs of the given lengths into packets of at most
// limit bytes, as libwebrtc's RtpPacketizerAv1::PacketizeInternal does. It
// fills each packet before it starts the next. While W can count the
// elements, every element but the last has a length. With lengths, every
// element has one and W is 0.
func av1Packetize(sizes []int, limit int, lengths bool) []av1PacketPlan {
	if len(sizes) == 0 {
		return nil
	}
	unsized := av1MaxUnsizedElements
	if lengths {
		unsized = 0
	}
	room := limit - 1 // past the aggregation header
	// A packet that holds one fragment alone: with lengths, it has one.
	full := room
	if lengths {
		full = av1MaxFragment(room)
	}
	withLen := func(n int, sized bool) int {
		if sized {
			return n + av1Leb128Len(n)
		}

		return n
	}

	plan := []av1PacketPlan{{}}
	left := room
	for i, size := range sizes {
		p := &plan[len(plan)-1]
		// The last element so far needs a length once another follows.
		extra := 0
		if k := len(p.elems); k > 0 && k <= unsized {
			extra = av1Leb128Len(p.elems[k-1].n)
		}
		if left <= extra {
			plan = append(plan, av1PacketPlan{})
			p = &plan[len(plan)-1]
			left, extra = room, 0
		}
		p.size += extra
		left -= extra

		sized := len(p.elems)+1 > unsized
		if withLen(size, sized) <= left {
			p.elems = append(p.elems, av1Element{i, 0, size})
			p.size += withLen(size, sized)
			left -= withLen(size, sized)

			continue
		}

		// Fragment the OBU: the rest of this packet, then full packets,
		// then what is left. With no room for a fragment and its length,
		// the OBU starts in the next packet.
		first := left
		if sized {
			first = av1MaxFragment(left)
		}
		if first > 0 {
			p.elems = append(p.elems, av1Element{i, 0, first})
			p.size += withLen(first, sized)
		} else {
			p.size -= extra
		}
		off := first
		for ; off+full < size; off += full {
			plan = append(plan, av1PacketPlan{[]av1Element{{i, off, full}}, withLen(full, lengths)})
		}
		rest := withLen(size-off, lengths)
		plan = append(plan, av1PacketPlan{[]av1Element{{i, off, size - off}}, rest})
		left = room - rest
	}

	return plan
}

// av1MaxFragment is libwebrtc's MaxFragmentSize: the longest fragment that
// fits in left bytes with its length.
func av1MaxFragment(left int) int {
	if left <= 1 {
		return 0
	}
	for i := 1; ; i++ {
		if left < 1<<(7*i)+i {
			return left - i
		}
	}
}

// av1PacketBytes writes the payloads plan describes from obus. n sets N on
// the first packet, as libwebrtc does for a key frame whose first OBU is a
// sequence header.
func av1PacketBytes(plan []av1PacketPlan, obus [][]byte, lengths, n bool) [][]byte {
	out := make([][]byte, len(plan))
	for i, p := range plan {
		first, last := p.elems[0], p.elems[len(p.elems)-1]
		var h byte
		if first.off > 0 {
			h |= av1AggregationZ
		}
		if last.off+last.n < len(obus[last.obu]) {
			h |= av1AggregationY
		}
		w := 0
		if !lengths && len(p.elems) <= av1MaxUnsizedElements {
			w = len(p.elems)
		}
		h |= byte(w) << av1AggregationWShift
		if n && i == 0 {
			h |= av1AggregationN
		}

		b := make([]byte, 0, 1+p.size)
		b = append(b, h)
		for k, e := range p.elems {
			if w == 0 || k < len(p.elems)-1 {
				b = binary.AppendUvarint(b, uint64(e.n))
			}
			b = append(b, obus[e.obu][e.off:e.off+e.n]...)
		}
		out[i] = b
	}

	return out
}

// AV1SequenceHeaderOBU returns a sequence header OBU, without obu_size, as
// Chrome's libaom writes it for a stream of the given top layer size and
// layers. It names an operating point per spatial and temporal layer pair,
// from the top, or a single one with operating_point_idc 0 without
// scalability. The level is the lowest whose picture size limits hold the
// maximum frame size; Chrome uses 128x128 superblocks above 720 lines.
func AV1SequenceHeaderOBU(width, height, spatialLayers, temporalLayers int) []byte {
	level := av1LevelMax
	for _, l := range av1Levels {
		if width*height <= l.pic && width <= l.width && height <= l.height {
			level = l.idx

			break
		}
	}

	ops := []AV1OperatingPoint{{SeqLevelIdx: level}}
	if spatialLayers > 1 || temporalLayers > 1 {
		ops = nil
		for s := spatialLayers; s > 0; s-- {
			for t := temporalLayers; t > 0; t-- {
				ops = append(ops, AV1OperatingPoint{IDC: (1<<s-1)<<8 | (1<<t - 1), SeqLevelIdx: level})
			}
		}
	}

	s := AV1SequenceHeader{
		OperatingPoints:            ops,
		FrameWidthBits:             av1BitsFor(width - 1),
		FrameHeightBits:            av1BitsFor(height - 1),
		MaxFrameWidth:              width,
		MaxFrameHeight:             height,
		Use128x128Superblock:       min(width, height) > 720,
		SeqForceScreenContentTools: av1SelectScreenContent,
		SeqForceIntegerMV:          av1SelectIntegerMV,
		EnableCdef:                 true,
		BitDepth:                   8,
		ColorPrimaries:             av1ColorUnspecified,
		TransferCharacteristics:    av1ColorUnspecified,
		MatrixCoefficients:         av1ColorUnspecified,
		SubsamplingX:               1,
		SubsamplingY:               1,
	}

	return append([]byte{AV1OBUSequenceHeader << 3}, writeAV1SequenceHeader(s)...)
}

// av1BitsFor is the bit count that holds v, at least 1.
func av1BitsFor(v int) int {
	return max(1, bits.Len(uint(v)))
}

// av1Leb128Len is the length of v in its shortest leb128 form.
func av1Leb128Len(v int) int {
	return max(1, (bits.Len(uint(v))+6)/7)
}

// writeAV1SequenceHeader writes the sequence header s describes. Decoder
// model fields that AV1SequenceHeader does not keep are written as zero.
func writeAV1SequenceHeader(s AV1SequenceHeader) []byte {
	var w bitWriter
	w.u(3, uint64(s.SeqProfile))
	w.flag(s.StillPicture)
	w.flag(s.ReducedStillPictureHeader)
	if s.ReducedStillPictureHeader {
		w.u(5, uint64(s.OperatingPoints[0].SeqLevelIdx))
	} else {
		w.flag(s.TimingInfoPresent)
		if s.TimingInfoPresent {
			w.u(32, uint64(s.NumUnitsInDisplayTick))
			w.u(32, uint64(s.TimeScale))
			w.flag(s.EqualPictureInterval)
			if s.EqualPictureInterval {
				writeAV1UVLC(&w, uint64(s.NumTicksPerPictureMinus1))
			}
			w.flag(s.DecoderModelInfoPresent)
			if s.DecoderModelInfoPresent {
				w.u(5, uint64(s.BufferDelayLen-1))
				w.u(32, uint64(s.NumUnitsInDecodingTick))
				w.u(5, uint64(s.BufferRemovalTimeLen-1))
				w.u(5, uint64(s.FramePresentationTimeLen-1))
			}
		}
		w.flag(s.InitialDisplayDelayPresent)
		w.u(5, uint64(len(s.OperatingPoints)-1))
		for _, op := range s.OperatingPoints {
			w.u(12, uint64(op.IDC))
			w.u(5, uint64(op.SeqLevelIdx))
			if op.SeqLevelIdx > 7 {
				w.u(1, uint64(op.SeqTier))
			}
			if s.DecoderModelInfoPresent {
				w.flag(op.DecoderModelPresent)
				if op.DecoderModelPresent {
					w.u(2*s.BufferDelayLen+1, 0) // decoder and encoder buffer delays, low_delay_mode_flag
				}
			}
			if s.InitialDisplayDelayPresent {
				w.flag(op.InitialDisplayDelayPresent)
				if op.InitialDisplayDelayPresent {
					w.u(4, uint64(op.InitialDisplayDelayMinus1))
				}
			}
		}
	}
	w.u(4, uint64(s.FrameWidthBits-1))
	w.u(4, uint64(s.FrameHeightBits-1))
	w.u(s.FrameWidthBits, uint64(s.MaxFrameWidth-1))
	w.u(s.FrameHeightBits, uint64(s.MaxFrameHeight-1))
	if !s.ReducedStillPictureHeader {
		w.flag(s.FrameIDNumbersPresent)
	}
	if s.FrameIDNumbersPresent {
		w.u(4, uint64(s.DeltaFrameIDLen-2))
		w.u(3, uint64(s.AdditionalFrameIDLen-1))
	}
	w.flag(s.Use128x128Superblock)
	w.flag(s.EnableFilterIntra)
	w.flag(s.EnableIntraEdgeFilter)
	if !s.ReducedStillPictureHeader {
		w.flag(s.EnableInterintraCompound)
		w.flag(s.EnableMaskedCompound)
		w.flag(s.EnableWarpedMotion)
		w.flag(s.EnableDualFilter)
		w.flag(s.EnableOrderHint)
		if s.EnableOrderHint {
			w.flag(s.EnableJntComp)
			w.flag(s.EnableRefFrameMVs)
		}
		w.flag(s.SeqForceScreenContentTools == 2)
		if s.SeqForceScreenContentTools != 2 {
			w.u(1, uint64(s.SeqForceScreenContentTools))
		}
		if s.SeqForceScreenContentTools > 0 {
			w.flag(s.SeqForceIntegerMV == 2)
			if s.SeqForceIntegerMV != 2 {
				w.u(1, uint64(s.SeqForceIntegerMV))
			}
		}
		if s.EnableOrderHint {
			w.u(3, uint64(s.OrderHintBits-1))
		}
	}
	w.flag(s.EnableSuperres)
	w.flag(s.EnableCdef)
	w.flag(s.EnableRestoration)
	w.flag(s.BitDepth > 8)
	if s.SeqProfile == 2 && s.BitDepth > 8 {
		w.flag(s.BitDepth == 12)
	}
	if s.SeqProfile != 1 {
		w.flag(s.MonoChrome)
	}
	w.flag(s.ColorDescriptionPresent)
	if s.ColorDescriptionPresent {
		w.u(8, uint64(s.ColorPrimaries))
		w.u(8, uint64(s.TransferCharacteristics))
		w.u(8, uint64(s.MatrixCoefficients))
	}
	switch {
	case s.MonoChrome:
		w.u(1, uint64(s.ColorRange))
	case s.ColorPrimaries == 1 && s.TransferCharacteristics == 13 && s.MatrixCoefficients == 0:
		w.flag(s.SeparateUVDeltaQ)
	default:
		w.u(1, uint64(s.ColorRange))
		if s.SeqProfile == 2 && s.BitDepth == 12 {
			w.u(1, uint64(s.SubsamplingX))
			if s.SubsamplingX == 1 {
				w.u(1, uint64(s.SubsamplingY))
			}
		}
		if s.SubsamplingX == 1 && s.SubsamplingY == 1 {
			w.u(2, uint64(s.ChromaSamplePosition))
		}
		w.flag(s.SeparateUVDeltaQ)
	}
	w.flag(s.FilmGrainParamsPresent)

	return w.trailing()
}

// writeAV1UVLC writes v as uvlc (AV1 4.10.3). From 32 leading zeros the
// value is 2^32 - 1, with no value bits.
func writeAV1UVLC(w *bitWriter, v uint64) {
	if v >= 1<<32-1 {
		w.u(32, 0)
		w.u(1, 1)

		return
	}
	w.ue(v)
}
