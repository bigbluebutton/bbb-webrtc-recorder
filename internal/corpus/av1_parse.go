package corpus

import (
	"errors"
	"fmt"
)

// The corpus reads AV1 with its own code, apart from the recorder's: an
// oracle that shared the recorder's reader would share its bugs. Sections
// cited are the AV1 bitstream specification's, and the AV1 RTP payload
// specification's where they say RTP.

// OBU types (AV1 6.2.2).
const (
	AV1OBUSequenceHeader       = 1
	AV1OBUTemporalDelimiter    = 2
	AV1OBUFrameHeader          = 3
	AV1OBUTileGroup            = 4
	AV1OBUMetadata             = 5
	AV1OBUFrame                = 6
	AV1OBURedundantFrameHeader = 7
	AV1OBUTileList             = 8
	AV1OBUPadding              = 15
)

// Frame types (AV1 6.8.2).
const (
	AV1KeyFrame       = 0
	AV1InterFrame     = 1
	AV1IntraOnlyFrame = 2
	AV1SwitchFrame    = 3
)

const (
	av1RefsPerFrame        = 7
	av1PrimaryRefNone      = 7
	av1AllFrames           = 0xff
	av1BufferPoolMaxSize   = 10
	av1SelectScreenContent = 2
	av1SelectIntegerMV     = 2
	av1SuperresNum         = 8
	av1SuperresDenomMin    = 9
	av1SuperresDenomBits   = 3
	av1ColorPrimariesBT709 = 1
	av1TransferSRGB        = 13
	av1MatrixIdentity      = 0
	av1ColorUnspecified    = 2
	av1MaxSeqProfile       = 2
	av1MaxLeb128Bytes      = 8
	av1MaxLeb128Value      = 1<<32 - 1
	av1UVLCMaxLeadingZeros = 32
	// AV1 6.4.3 limits num_ticks_per_picture_minus_1 to 2^32 - 2.
	av1MaxTicksPerPictureMinus1 = 1<<32 - 2
	av1OBUExtensionFlag         = 0x04
	av1OBUHasSizeField          = 0x02
	av1OBUForbiddenBit          = 0x80
	av1AggregationZ             = 0x80
	av1AggregationY             = 0x40
	av1AggregationN             = 0x08
	av1AggregationWShift        = 4
	av1AggregationWMask         = 3
	av1TemporalIDShift          = 5
	av1SpatialIDShift           = 3
)

var errAV1HeaderCut = errors.New("an AV1 header cut short")

// ReadAV1Leb128 reads a leb128 value of n bytes (AV1 4.10.5).
func ReadAV1Leb128(b []byte) (v uint32, n int, err error) {
	var x uint64
	// The specification reads at most 8 bytes, and the eighth must end the
	// value.
	for i := range av1MaxLeb128Bytes {
		if i >= len(b) {
			return 0, 0, fmt.Errorf("leb128: %w", errAV1HeaderCut)
		}
		x |= uint64(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			// The specification limits the value to 32 bits.
			if x > av1MaxLeb128Value {
				return 0, 0, errors.New("leb128 over 2^32 - 1")
			}

			return uint32(x), i + 1, nil
		}
	}

	return 0, 0, errors.New("leb128 longer than 8 bytes")
}

// AV1Packet is an AV1 RTP payload: its aggregation header (RTP 4.4) and its
// OBU elements. An element is a whole OBU, or a fragment of one when it is
// the first with Z or the last with Y.
type AV1Packet struct {
	Z, Y bool
	W    int
	N    bool
	// Elements are slices of the payload.
	Elements [][]byte
}

// ParseAV1Packet reads an AV1 RTP payload (RTP 4.4 and 4.5). It accepts
// W = 0 with any number of elements and lengths that are not minimal, as the
// payload specification allows. It does not check N.
func ParseAV1Packet(payload []byte) (AV1Packet, error) {
	if len(payload) == 0 {
		return AV1Packet{}, errors.New("empty payload")
	}
	h := payload[0]
	p := AV1Packet{
		Z: h&av1AggregationZ != 0,
		Y: h&av1AggregationY != 0,
		W: int(h>>av1AggregationWShift) & av1AggregationWMask,
		N: h&av1AggregationN != 0,
	}
	// Each element takes at least one byte, so the payload length bounds the
	// element count.
	for off := 1; off < len(payload) || (p.W != 0 && len(p.Elements) < p.W); {
		var e []byte
		if p.W == 0 || len(p.Elements) < p.W-1 {
			n, k, err := ReadAV1Leb128(payload[off:])
			if err != nil {
				return p, fmt.Errorf("OBU element %d length: %w", len(p.Elements), err)
			}
			off += k
			if uint64(n) > uint64(len(payload)-off) {
				return p, fmt.Errorf("OBU element %d of %d bytes is longer than its packet", len(p.Elements), n)
			}
			e = payload[off : off+int(n)]
			off += int(n)
		} else {
			e = payload[off:]
			off = len(payload)
		}
		// An element holds an OBU or a fragment of one, so it is never
		// empty.
		if len(e) == 0 {
			return p, fmt.Errorf("an empty OBU element %d", len(p.Elements))
		}
		p.Elements = append(p.Elements, e)
	}
	if len(p.Elements) == 0 {
		return p, errors.New("no OBU element")
	}

	return p, nil
}

// AV1OBUHeader is an OBU header and its extension (AV1 5.3.2, 5.3.3).
type AV1OBUHeader struct {
	Type       int
	Extension  bool
	HasSize    bool
	TemporalID int
	SpatialID  int
	// Len is the header's length in bytes, its extension included.
	Len int
}

// ParseAV1OBUHeader reads the OBU header at the start of b.
func ParseAV1OBUHeader(b []byte) (AV1OBUHeader, error) {
	if len(b) == 0 {
		return AV1OBUHeader{}, fmt.Errorf("OBU header: %w", errAV1HeaderCut)
	}
	if b[0]&av1OBUForbiddenBit != 0 {
		return AV1OBUHeader{}, errors.New("OBU forbidden bit set")
	}
	h := AV1OBUHeader{
		Type:      int(b[0]>>3) & 0xf,
		Extension: b[0]&av1OBUExtensionFlag != 0,
		HasSize:   b[0]&av1OBUHasSizeField != 0,
		Len:       1,
	}
	if h.Extension {
		if len(b) < 2 {
			return h, fmt.Errorf("OBU extension header: %w", errAV1HeaderCut)
		}
		h.TemporalID = int(b[1] >> av1TemporalIDShift)
		h.SpatialID = int(b[1]>>av1SpatialIDShift) & 3
		h.Len = 2
	}

	return h, nil
}

// AV1OBU is an OBU's header and payload.
type AV1OBU struct {
	AV1OBUHeader
	// Payload is the OBU after its header and obu_size; it is a slice of
	// the bytes read.
	Payload []byte
}

// ParseAV1OBU reads one whole OBU, as joined from RTP elements. An obu_size
// must equal the length of the payload after it.
func ParseAV1OBU(obu []byte) (AV1OBU, error) {
	o, n, err := readAV1OBU(obu, true)
	if err != nil {
		return o, err
	}
	if n != len(obu) {
		return o, fmt.Errorf("obu_size %d of a %d-byte payload", len(o.Payload), len(obu)-(n-len(o.Payload)))
	}

	return o, nil
}

// SplitAV1OBUs splits OBUs in the low overhead format (AV1 5.2), as a
// Matroska block or CodecPrivate holds them. As Matroska allows, the last
// OBU may have no obu_size and take the rest of data.
func SplitAV1OBUs(data []byte) ([]AV1OBU, error) {
	var obus []AV1OBU
	// Each OBU takes at least its header byte, so the data length bounds the
	// OBU count.
	for off := 0; off < len(data); {
		o, n, err := readAV1OBU(data[off:], false)
		if err != nil {
			return obus, fmt.Errorf("OBU %d: %w", len(obus), err)
		}
		obus = append(obus, o)
		off += n
	}

	return obus, nil
}

// readAV1OBU reads the OBU at the start of b, and returns the bytes it
// takes. Without obu_size, it takes the rest of b. With whole, an obu_size
// that does not reach the end of b is left for the caller to report.
func readAV1OBU(b []byte, whole bool) (AV1OBU, int, error) {
	h, err := ParseAV1OBUHeader(b)
	if err != nil {
		return AV1OBU{}, 0, err
	}
	o := AV1OBU{AV1OBUHeader: h}
	rest := b[h.Len:]
	if !h.HasSize {
		o.Payload = rest

		return o, len(b), nil
	}
	size, k, err := ReadAV1Leb128(rest)
	if err != nil {
		return o, 0, fmt.Errorf("obu_size: %w", err)
	}
	rest = rest[k:]
	if uint64(size) > uint64(len(rest)) {
		if whole {
			return o, 0, fmt.Errorf("obu_size %d of a %d-byte payload", size, len(rest))
		}

		return o, 0, fmt.Errorf("obu_size %d past the data", size)
	}
	o.Payload = rest[:size]

	return o, h.Len + k + int(size), nil
}

// av1BitReader reads fields most significant bit first (AV1 4.10.2).
type av1BitReader struct {
	b   []byte
	pos int // bits read
	cut bool
}

// f reads an n-bit field; n is at most 32.
func (r *av1BitReader) f(n int) int {
	v := 0
	for range n {
		if r.pos >= 8*len(r.b) {
			r.cut = true

			return 0
		}
		v = v<<1 | int(r.b[r.pos/8]>>(7-r.pos%8))&1
		r.pos++
	}

	return v
}

func (r *av1BitReader) flag() bool { return r.f(1) == 1 }

// uvlc reads a variable length code (AV1 4.10.3). The input bounds the
// leading zeros; from 32 on, the value is 2^32 - 1 and no value bits follow.
func (r *av1BitReader) uvlc() int {
	zeros := 0
	for !r.flag() {
		if r.cut {
			return 0
		}
		zeros++
	}
	if zeros >= av1UVLCMaxLeadingZeros {
		return 1<<32 - 1
	}

	return r.f(zeros) + 1<<zeros - 1
}

// AV1OperatingPoint is one operating point of a sequence header.
type AV1OperatingPoint struct {
	IDC                        int
	SeqLevelIdx                int
	SeqTier                    int
	DecoderModelPresent        bool
	InitialDisplayDelayPresent bool
	InitialDisplayDelayMinus1  int
}

// AV1SequenceHeader is a sequence header OBU (AV1 5.5), with the values the
// specification infers for the fields a header leaves out.
type AV1SequenceHeader struct {
	SeqProfile                 int
	StillPicture               bool
	ReducedStillPictureHeader  bool
	TimingInfoPresent          bool
	NumUnitsInDisplayTick      int
	TimeScale                  int
	EqualPictureInterval       bool
	NumTicksPerPictureMinus1   int
	DecoderModelInfoPresent    bool
	NumUnitsInDecodingTick     int
	BufferDelayLen             int
	BufferRemovalTimeLen       int
	FramePresentationTimeLen   int
	InitialDisplayDelayPresent bool
	OperatingPoints            []AV1OperatingPoint
	FrameWidthBits             int
	FrameHeightBits            int
	MaxFrameWidth              int
	MaxFrameHeight             int
	FrameIDNumbersPresent      bool
	DeltaFrameIDLen            int
	AdditionalFrameIDLen       int
	Use128x128Superblock       bool
	EnableFilterIntra          bool
	EnableIntraEdgeFilter      bool
	EnableInterintraCompound   bool
	EnableMaskedCompound       bool
	EnableWarpedMotion         bool
	EnableDualFilter           bool
	EnableOrderHint            bool
	EnableJntComp              bool
	EnableRefFrameMVs          bool
	// SeqForceScreenContentTools and SeqForceIntegerMV are 2 where each
	// frame header chooses (SELECT_SCREEN_CONTENT_TOOLS, SELECT_INTEGER_MV).
	SeqForceScreenContentTools int
	SeqForceIntegerMV          int
	OrderHintBits              int
	EnableSuperres             bool
	EnableCdef                 bool
	EnableRestoration          bool
	BitDepth                   int
	MonoChrome                 bool
	ColorDescriptionPresent    bool
	ColorPrimaries             int
	TransferCharacteristics    int
	MatrixCoefficients         int
	ColorRange                 int
	SubsamplingX               int
	SubsamplingY               int
	ChromaSamplePosition       int
	SeparateUVDeltaQ           bool
	FilmGrainParamsPresent     bool
	// Bits is the header's length in bits, without its trailing bits.
	Bits int
}

// ParseAV1SequenceHeader reads a sequence header OBU's payload. It refuses
// what AV1 6.4 makes invalid in one header. It also refuses an operating
// point with only temporal or only spatial layers, as dav1d does.
// Reserved levels and chroma sample positions are kept: the specification
// sets no rule on them.
//
// It also keeps these values, which AV1 forbids but dav1d plays:
//   - a repeated operating_point_idc (6.4.1);
//   - MC_IDENTITY without 4:4:4 (6.4.2);
//   - a zero num_units_in_display_tick or time_scale (6.4.3), or
//     num_units_in_decoding_tick (6.4.4);
//   - frame ids of more than 16 bits (6.8.2).
func ParseAV1SequenceHeader(payload []byte) (AV1SequenceHeader, error) {
	r := &av1BitReader{b: payload}
	s := AV1SequenceHeader{}
	s.SeqProfile = r.f(3)
	s.StillPicture = r.flag()
	s.ReducedStillPictureHeader = r.flag()
	// Values 3 to 7 are reserved (AV1 6.4.1), and color_config gives them
	// no bit depth.
	if !r.cut && s.SeqProfile > av1MaxSeqProfile {
		return s, fmt.Errorf("reserved seq_profile %d", s.SeqProfile)
	}
	if !r.cut && s.ReducedStillPictureHeader && !s.StillPicture {
		return s, errors.New("reduced_still_picture_header without still_picture")
	}
	if s.ReducedStillPictureHeader {
		s.OperatingPoints = []AV1OperatingPoint{{SeqLevelIdx: r.f(5), InitialDisplayDelayMinus1: av1BufferPoolMaxSize - 1}}
	} else {
		s.readTimingAndOperatingPoints(r)
	}
	s.FrameWidthBits = r.f(4) + 1
	s.FrameHeightBits = r.f(4) + 1
	s.MaxFrameWidth = r.f(s.FrameWidthBits) + 1
	s.MaxFrameHeight = r.f(s.FrameHeightBits) + 1
	if !s.ReducedStillPictureHeader {
		s.FrameIDNumbersPresent = r.flag()
	}
	if s.FrameIDNumbersPresent {
		s.DeltaFrameIDLen = r.f(4) + 2
		s.AdditionalFrameIDLen = r.f(3) + 1
	}
	s.Use128x128Superblock = r.flag()
	s.EnableFilterIntra = r.flag()
	s.EnableIntraEdgeFilter = r.flag()
	s.SeqForceScreenContentTools, s.SeqForceIntegerMV = av1SelectScreenContent, av1SelectIntegerMV
	if !s.ReducedStillPictureHeader {
		s.readTools(r)
	}
	s.EnableSuperres = r.flag()
	s.EnableCdef = r.flag()
	s.EnableRestoration = r.flag()
	s.readColorConfig(r)
	s.FilmGrainParamsPresent = r.flag()
	if r.cut {
		return s, errAV1HeaderCut
	}
	if err := s.check(); err != nil {
		return s, err
	}
	s.Bits = r.pos

	return s, nil
}

// check refuses values that ParseAV1SequenceHeader does not keep, once the
// whole header is read.
func (s *AV1SequenceHeader) check() error {
	// Bits 0 to 7 of operating_point_idc name temporal layers, bits 8 to 11
	// spatial ones (AV1 spec 6.4.1).
	for i, op := range s.OperatingPoints {
		temporal, spatial := op.IDC&0xff, op.IDC>>8
		if op.IDC != 0 && (temporal == 0 || spatial == 0) {
			return fmt.Errorf("operating point %d has operating_point_idc %#x", i, op.IDC)
		}
	}
	// A picture lasts at most 2^32 - 1 ticks (6.4.3). uvlc gives 2^32 - 1 only
	// from 32 or more leading zeros.
	if s.NumTicksPerPictureMinus1 > av1MaxTicksPerPictureMinus1 {
		return fmt.Errorf("num_ticks_per_picture_minus_1 of %d", s.NumTicksPerPictureMinus1)
	}
	// The profile table of AV1 6.4.1 gives 4:4:4 to profile 1, and to
	// profile 2 at 12 bits. color_config reads 4:4:4 for sRGB in any
	// profile.
	is444 := s.SubsamplingX == 0 && s.SubsamplingY == 0
	if is444 && (s.SeqProfile == 0 || (s.SeqProfile == 2 && s.BitDepth < 12)) {
		return fmt.Errorf("profile %d at %d bits with 4:4:4", s.SeqProfile, s.BitDepth)
	}

	return nil
}

// readTimingAndOperatingPoints reads timing_info, decoder_model_info and
// the operating points (AV1 5.5.1 to 5.5.5).
func (s *AV1SequenceHeader) readTimingAndOperatingPoints(r *av1BitReader) {
	s.TimingInfoPresent = r.flag()
	if s.TimingInfoPresent {
		s.NumUnitsInDisplayTick = r.f(32)
		s.TimeScale = r.f(32)
		s.EqualPictureInterval = r.flag()
		if s.EqualPictureInterval {
			s.NumTicksPerPictureMinus1 = r.uvlc()
		}
		s.DecoderModelInfoPresent = r.flag()
		if s.DecoderModelInfoPresent {
			s.BufferDelayLen = r.f(5) + 1
			s.NumUnitsInDecodingTick = r.f(32)
			s.BufferRemovalTimeLen = r.f(5) + 1
			s.FramePresentationTimeLen = r.f(5) + 1
		}
	}
	s.InitialDisplayDelayPresent = r.flag()
	// operating_points_cnt_minus_1 is 5 bits: at most 32 points.
	n := r.f(5) + 1
	for range n {
		op := AV1OperatingPoint{IDC: r.f(12), SeqLevelIdx: r.f(5), InitialDisplayDelayMinus1: av1BufferPoolMaxSize - 1}
		if op.SeqLevelIdx > 7 {
			op.SeqTier = r.f(1)
		}
		if s.DecoderModelInfoPresent {
			op.DecoderModelPresent = r.flag()
			if op.DecoderModelPresent {
				r.f(s.BufferDelayLen) // decoder_buffer_delay
				r.f(s.BufferDelayLen) // encoder_buffer_delay
				r.f(1)                // low_delay_mode_flag
			}
		}
		if s.InitialDisplayDelayPresent {
			op.InitialDisplayDelayPresent = r.flag()
			if op.InitialDisplayDelayPresent {
				op.InitialDisplayDelayMinus1 = r.f(4)
			}
		}
		s.OperatingPoints = append(s.OperatingPoints, op)
	}
}

// readTools reads the coding tools a full sequence header enables.
func (s *AV1SequenceHeader) readTools(r *av1BitReader) {
	s.EnableInterintraCompound = r.flag()
	s.EnableMaskedCompound = r.flag()
	s.EnableWarpedMotion = r.flag()
	s.EnableDualFilter = r.flag()
	s.EnableOrderHint = r.flag()
	if s.EnableOrderHint {
		s.EnableJntComp = r.flag()
		s.EnableRefFrameMVs = r.flag()
	}
	if !r.flag() { // seq_choose_screen_content_tools
		s.SeqForceScreenContentTools = r.f(1)
	}
	if s.SeqForceScreenContentTools > 0 {
		if !r.flag() { // seq_choose_integer_mv
			s.SeqForceIntegerMV = r.f(1)
		}
	}
	if s.EnableOrderHint {
		s.OrderHintBits = r.f(3) + 1
	}
}

// readColorConfig reads color_config (AV1 5.5.2).
func (s *AV1SequenceHeader) readColorConfig(r *av1BitReader) {
	high := r.flag()
	s.BitDepth = 8
	switch {
	case s.SeqProfile == 2 && high && r.flag(): // twelve_bit
		s.BitDepth = 12
	case high:
		s.BitDepth = 10
	}
	if s.SeqProfile != 1 {
		s.MonoChrome = r.flag()
	}
	s.ColorDescriptionPresent = r.flag()
	s.ColorPrimaries, s.TransferCharacteristics, s.MatrixCoefficients =
		av1ColorUnspecified, av1ColorUnspecified, av1ColorUnspecified
	if s.ColorDescriptionPresent {
		s.ColorPrimaries, s.TransferCharacteristics, s.MatrixCoefficients = r.f(8), r.f(8), r.f(8)
	}
	switch {
	case s.MonoChrome:
		s.ColorRange = r.f(1)
		s.SubsamplingX, s.SubsamplingY = 1, 1

		return
	case s.ColorPrimaries == av1ColorPrimariesBT709 && s.TransferCharacteristics == av1TransferSRGB &&
		s.MatrixCoefficients == av1MatrixIdentity:
		s.ColorRange = 1
	default:
		s.ColorRange = r.f(1)
		switch {
		case s.SeqProfile == 0:
			s.SubsamplingX, s.SubsamplingY = 1, 1
		case s.SeqProfile == 1:
		case s.BitDepth == 12:
			s.SubsamplingX = r.f(1)
			if s.SubsamplingX == 1 {
				s.SubsamplingY = r.f(1)
			}
		default:
			s.SubsamplingX = 1
		}
		if s.SubsamplingX == 1 && s.SubsamplingY == 1 {
			s.ChromaSamplePosition = r.f(2)
		}
	}
	s.SeparateUVDeltaQ = r.flag()
}

// AV1FrameHeader is the start of an uncompressed frame header (AV1 5.9.2),
// up to the frame size and render size, and allow_intrabc. It holds what a
// frame states alone; the fields that depend on earlier frames are not
// resolved.
type AV1FrameHeader struct {
	ShowExistingFrame       bool
	FrameToShowMapIdx       int
	FrameType               int
	ShowFrame               bool
	ShowableFrame           bool
	ErrorResilientMode      bool
	DisableCDFUpdate        bool
	AllowScreenContentTools bool
	ForceIntegerMV          bool
	CurrentFrameID          int
	FrameSizeOverride       bool
	OrderHint               int
	PrimaryRefFrame         int
	RefreshFrameFlags       int
	FrameRefsShortSignaling bool
	LastFrameIdx            int
	GoldFrameIdx            int
	// RefFrameIdx is read without frame_refs_short_signaling only.
	RefFrameIdx [av1RefsPerFrame]int
	// FoundRef is i, the index into RefFrameIdx of the reference whose size
	// the frame takes, or -1. With one, the sizes below are zero.
	FoundRef      int
	UpscaledWidth int
	// FrameWidth is the coded width: UpscaledWidth scaled down by superres.
	FrameWidth    int
	FrameHeight   int
	UseSuperres   bool
	SuperresDenom int
	RenderWidth   int
	RenderHeight  int
	AllowIntrabc  bool
	// Bits is the length of what was read, in bits.
	Bits int
}

// Intra reports FrameIsIntra.
func (h *AV1FrameHeader) Intra() bool {
	return h.FrameType == AV1KeyFrame || h.FrameType == AV1IntraOnlyFrame
}

// ParseAV1FrameHeader reads the start of a frame header or frame OBU's
// payload, with s the sequence header in force and the OBU's layer ids. It
// refuses what AV1 6.8 makes invalid in one header, in the fields it reads.
// It keeps an intra-only frame that refreshes every reference slot, which
// 6.8.2 forbids but dav1d plays. It does not check the rules that need
// earlier frames, the Annex A level limits, or show_existing_frame in a frame
// OBU.
func ParseAV1FrameHeader(payload []byte, s AV1SequenceHeader, temporalID, spatialID int) (AV1FrameHeader, error) {
	r := &av1BitReader{b: payload}
	h := AV1FrameHeader{FoundRef: -1, PrimaryRefFrame: av1PrimaryRefNone, SuperresDenom: av1SuperresNum}
	idLen := s.DeltaFrameIDLen + s.AdditionalFrameIDLen
	if s.ReducedStillPictureHeader {
		h.FrameType, h.ShowFrame, h.ErrorResilientMode = AV1KeyFrame, true, true
	} else {
		h.ShowExistingFrame = r.flag()
		if h.ShowExistingFrame {
			h.FrameToShowMapIdx = r.f(3)
			if s.DecoderModelInfoPresent && !s.EqualPictureInterval {
				r.f(s.FramePresentationTimeLen) // temporal_point_info
			}
			if s.FrameIDNumbersPresent {
				r.f(idLen) // display_frame_id
			}

			return h, r.done(&h.Bits)
		}
		h.FrameType = r.f(2)
		h.ShowFrame = r.flag()
		if h.ShowFrame && s.DecoderModelInfoPresent && !s.EqualPictureInterval {
			r.f(s.FramePresentationTimeLen) // temporal_point_info
		}
		if h.ShowFrame {
			h.ShowableFrame = h.FrameType != AV1KeyFrame
		} else {
			h.ShowableFrame = r.flag()
		}
		if h.FrameType == AV1SwitchFrame || (h.FrameType == AV1KeyFrame && h.ShowFrame) {
			h.ErrorResilientMode = true
		} else {
			h.ErrorResilientMode = r.flag()
		}
	}
	h.DisableCDFUpdate = r.flag()
	if s.SeqForceScreenContentTools == av1SelectScreenContent {
		h.AllowScreenContentTools = r.flag()
	} else {
		h.AllowScreenContentTools = s.SeqForceScreenContentTools == 1
	}
	if h.AllowScreenContentTools {
		if s.SeqForceIntegerMV == av1SelectIntegerMV {
			h.ForceIntegerMV = r.flag()
		} else {
			h.ForceIntegerMV = s.SeqForceIntegerMV == 1
		}
	}
	if h.Intra() {
		h.ForceIntegerMV = true
	}
	if s.FrameIDNumbersPresent {
		h.CurrentFrameID = r.f(idLen)
	}
	switch {
	case h.FrameType == AV1SwitchFrame:
		h.FrameSizeOverride = true
	case !s.ReducedStillPictureHeader:
		h.FrameSizeOverride = r.flag()
	}
	h.OrderHint = r.f(s.OrderHintBits)
	if !h.Intra() && !h.ErrorResilientMode {
		h.PrimaryRefFrame = r.f(3)
	}
	if s.DecoderModelInfoPresent && r.flag() { // buffer_removal_time_present_flag
		for _, op := range s.OperatingPoints {
			if !op.DecoderModelPresent {
				continue
			}
			inTemporal := op.IDC>>temporalID&1 == 1
			inSpatial := op.IDC>>(spatialID+8)&1 == 1
			if op.IDC == 0 || (inTemporal && inSpatial) {
				r.f(s.BufferRemovalTimeLen) // buffer_removal_time
			}
		}
	}
	if h.FrameType == AV1SwitchFrame || (h.FrameType == AV1KeyFrame && h.ShowFrame) {
		h.RefreshFrameFlags = av1AllFrames
	} else {
		h.RefreshFrameFlags = r.f(8)
	}
	if (!h.Intra() || h.RefreshFrameFlags != av1AllFrames) && h.ErrorResilientMode && s.EnableOrderHint {
		for range 8 {
			r.f(s.OrderHintBits) // ref_order_hint
		}
	}
	if h.Intra() {
		h.readFrameSize(r, s)
		h.readRenderSize(r)
		if h.AllowScreenContentTools && h.UpscaledWidth == h.FrameWidth {
			h.AllowIntrabc = r.flag()
		}
	} else {
		h.readReferences(r, s)
		if h.FrameSizeOverride && !h.ErrorResilientMode {
			h.readFrameSizeWithRefs(r, s)
		} else {
			h.readFrameSize(r, s)
			h.readRenderSize(r)
		}
	}
	if err := r.done(&h.Bits); err != nil {
		return h, err
	}
	// AV1 6.8.4 keeps a stated size within the sequence header's maximum.
	if h.FoundRef < 0 && (h.UpscaledWidth > s.MaxFrameWidth || h.FrameHeight > s.MaxFrameHeight) {
		return h, fmt.Errorf("frame size %dx%d over the sequence header's %dx%d",
			h.UpscaledWidth, h.FrameHeight, s.MaxFrameWidth, s.MaxFrameHeight)
	}

	return h, nil
}

// done reports a cut header, and otherwise the bits read.
func (r *av1BitReader) done(bits *int) error {
	if r.cut {
		return errAV1HeaderCut
	}
	*bits = r.pos

	return nil
}

// readReferences reads the references of an inter frame.
func (h *AV1FrameHeader) readReferences(r *av1BitReader, s AV1SequenceHeader) {
	if s.EnableOrderHint {
		h.FrameRefsShortSignaling = r.flag()
		if h.FrameRefsShortSignaling {
			h.LastFrameIdx = r.f(3)
			h.GoldFrameIdx = r.f(3)
		}
	}
	for i := range av1RefsPerFrame {
		if !h.FrameRefsShortSignaling {
			h.RefFrameIdx[i] = r.f(3)
		}
		if s.FrameIDNumbersPresent {
			r.f(s.DeltaFrameIDLen) // delta_frame_id_minus_1
		}
	}
}

// readFrameSizeWithRefs is frame_size_with_refs (AV1 5.9.7).
func (h *AV1FrameHeader) readFrameSizeWithRefs(r *av1BitReader, s AV1SequenceHeader) {
	for i := range av1RefsPerFrame {
		if r.flag() {
			h.FoundRef = i

			break
		}
	}
	if h.FoundRef < 0 {
		h.readFrameSize(r, s)
		h.readRenderSize(r)

		return
	}
	h.readSuperres(r, s)
}

// readFrameSize is frame_size (AV1 5.9.5).
func (h *AV1FrameHeader) readFrameSize(r *av1BitReader, s AV1SequenceHeader) {
	if h.FrameSizeOverride {
		h.UpscaledWidth = r.f(s.FrameWidthBits) + 1
		h.FrameHeight = r.f(s.FrameHeightBits) + 1
	} else {
		h.UpscaledWidth, h.FrameHeight = s.MaxFrameWidth, s.MaxFrameHeight
	}
	h.readSuperres(r, s)
	h.FrameWidth = (h.UpscaledWidth*av1SuperresNum + h.SuperresDenom/2) / h.SuperresDenom
}

// readSuperres is superres_params (AV1 5.9.8).
func (h *AV1FrameHeader) readSuperres(r *av1BitReader, s AV1SequenceHeader) {
	if s.EnableSuperres {
		h.UseSuperres = r.flag()
	}
	if h.UseSuperres {
		h.SuperresDenom = r.f(av1SuperresDenomBits) + av1SuperresDenomMin
	}
}

// readRenderSize is render_size (AV1 5.9.6).
func (h *AV1FrameHeader) readRenderSize(r *av1BitReader) {
	if r.flag() { // render_and_frame_size_different
		h.RenderWidth = r.f(16) + 1
		h.RenderHeight = r.f(16) + 1
	} else {
		h.RenderWidth, h.RenderHeight = h.UpscaledWidth, h.FrameHeight
	}
}
