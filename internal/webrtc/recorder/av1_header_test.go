package recorder

import (
	"slices"
	"testing"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1TestHeaders hold frame headers of real streams, each the start of an
// OBU_FRAME or OBU_FRAME_HEADER payload.
//
// The encoder streams were made with Ubuntu 24.04's ffmpeg 6.1.1 (libaom
// 3.8.2, SVT-AV1 1.7.0 and rav1e 0.7.1) by
//
//	ffmpeg -f lavfi -i testsrc2=s=320x240:r=30:d=3 -frames:v <n> <args> -f ivf x.ivf
//
// with <n> and <args> on each stream. Chrome's come from captures through
// LiveKit 1.13.10.
//
// The expected values are what ffmpeg's trace_headers filter reads.
var av1TestHeaders = []struct {
	name string
	// seq is the sequence header OBU, with obu_size.
	seq    string
	frames []av1TestHeader
}{
	{
		// 30 frames; -c:v libaom-av1 -threads 1 -row-mt 0 -usage good
		// -cpu-used 6 -b:v 300k -lag-in-frames 35 -auto-alt-ref 1 -g 300
		"libaom", "0a0b000000043cffbcdaf98040",
		[]av1TestHeader{
			{"key", 0, 0, "140020a03000", 15, av1FrameHeader{shown: true, width: 320, height: 240}},
			{"hidden inter", 0, 0, "210ef020000011a2c03041", 50, av1FrameHeader{frameType: av1.FrameTypeInter, width: 320, height: 240}},
			{"inter", 0, 0, "3201e400108c8348600820", 49, av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 320, height: 240}},
			{"show_existing_frame", 0, 0, "c8", 1, av1FrameHeader{showExisting: true, shown: true}},
		},
	},
	{
		// 5 frames; -c:v libaom-av1 -threads 1 -row-mt 0 -usage realtime
		// -cpu-used 8 -lag-in-frames 0 -b:v 300k -g 60
		// -error-resilience default
		"libaom error resilient", "0a0c000000043cffbf81b5f20080",
		[]av1TestHeader{
			{"key with a frame id", 0, 0, "1252500100400001", 29, av1FrameHeader{shown: true, width: 320, height: 240}},
			{
				"inter with error_resilient_mode, frame ids and ref_order_hint", 0, 0,
				"39292c04080000000000000000002000700030001c000e00000000d2900492", 214,
				av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 320, height: 240},
			},
		},
	},
	{
		// 3 frames; as error resilient, with -aom-params timing-info=model
		// in place of -error-resilience
		"libaom decoder model", "0a1e040000000400000079780000000a530000035f915f90bc3cffbcdaf90040",
		[]av1TestHeader{
			{"key with a buffer_removal_time", 0, 0, "100000800401000004", 35, av1FrameHeader{shown: true, width: 320, height: 240}},
			{
				"inter with a buffer_removal_time", 0, 0, "300400e8020407efc1d2900492", 69,
				av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 320, height: 240},
			},
		},
	},
	{
		// 1 frame; as libaom, with -crf 30 -still-picture 1 in place of
		// -b:v and the options after it
		"libaom still picture", "0a071821e7fded8040",
		[]av1TestHeader{
			{"reduced still picture header", 0, 0, "44780071c9", 3, av1FrameHeader{shown: true, width: 320, height: 240}},
		},
	},
	{
		// 30 frames; -c:v libsvtav1 -preset 10 -crf 40 -g 60
		// -svtav1-params lp=1:resize-mode=2
		"SVT-AV1 resize", "0a0b000000043cffbc6af90040",
		[]av1TestHeader{
			{"key of another size", 0, 0, "1500d49f806a004f", 32, av1FrameHeader{shown: true, width: 213, height: 160}},
			{
				"hidden inter of another size", 0, 0, "294800124924802a9fe015400ffa", 74,
				av1FrameHeader{frameType: av1.FrameTypeInter, width: 171, height: 128},
			},
			{"hidden inter, found_ref", 0, 0, "2882880492b6d527000000", 50, av1FrameHeader{frameType: av1.FrameTypeInter}},
			{"inter, found_ref", 0, 0, "311e001b6c000aa5000000", 53, av1FrameHeader{frameType: av1.FrameTypeInter, shown: true}},
			{
				"inter of another size", 0, 0, "3103000925b600aa7f8055003f", 72,
				av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 171, height: 128},
			},
		},
	},
	{
		// 10 frames; as resize, with -svtav1-params
		// lp=1:scm=0:superres-mode=1:superres-denom=16:superres-kf-denom=16
		"SVT-AV1 superres", "0a0b000000043cffbc6afb0040",
		[]av1TestHeader{
			{"key", 0, 0, "1003c886006182", 18, av1FrameHeader{shown: true, width: 320, height: 240}},
			{"hidden inter", 0, 0, "2808002492497b51a40145", 53, av1FrameHeader{frameType: av1.FrameTypeInter, width: 320, height: 240}},
			{"inter", 0, 0, "30030009255df2a5000492", 52, av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 320, height: 240}},
		},
	},
	{
		// 64 frames; -c:v libsvtav1 -preset 10 -crf 40 -g 30
		// -svtav1-params irefresh-type=1:lp=1
		"SVT-AV1 open GOP", "0a0b000000043cffbc6af90040",
		[]av1TestHeader{
			{"hidden intra-only", 0, 0, "490f00a8b60900cf", 25, av1FrameHeader{frameType: av1.FrameTypeIntraOnly, width: 320, height: 240}},
		},
	},
	{
		// 12 frames of the "SVT-AV1 switch frames" stream of av1TestStreams.
		"SVT-AV1 switch frames", "0a0c000000a377fff87fc6af9004",
		[]av1TestHeader{
			{"key", 0, 0, "150001f807e2f201", 43, av1FrameHeader{shown: true, width: 64, height: 64}},
			{"inter, size of a reference", 0, 0, "310200092492a3900228", 49, av1FrameHeader{frameType: av1.FrameTypeInter, shown: true}},
			{"inter", 0, 0, "3106000db6db0001f807e46e", 83, av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 64, height: 64}},
			{
				"switch", 0, 0, "7020000001000000012492401f807e4cb804", 119,
				av1FrameHeader{frameType: av1.FrameTypeSwitch, shown: true, width: 64, height: 64},
			},
		},
	},
	{
		// 25 frames; -c:v librav1e -speed 10 -qp 120 -g 60
		// -rav1e-params switch_frame_interval=20:low_latency=true
		"rav1e", "0a0e000000fa1e7fde210a88101010a0",
		[]av1TestHeader{
			{"key", 0, 0, "100231c660bd", 12, av1FrameHeader{shown: true, width: 320, height: 240}},
			{"inter", 0, 0, "300a0200000004788eff", 46, av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 320, height: 240}},
			{
				"switch", 0, 0, "7288229260000006db6dcffbc04788efff", 98,
				av1FrameHeader{frameType: av1.FrameTypeSwitch, shown: true, width: 320, height: 240},
			},
		},
	},
	{
		// a camera at 1280x720, three spatial and three temporal layers
		"Chrome L3T3", "0a1c0087072b8195c04a60e530329809441ca20651012d4cffb3c01a0080",
		[]av1TestHeader{
			{"key, layer 0", 0, 0, "124fcb3827f8167b", 28, av1FrameHeader{shown: true, width: 320, height: 180}},
			{
				"inter, layer 1", 0, 1, "31e0400000009fd67827f81678", 68,
				av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 640, height: 360},
			},
			{
				"inter, layer 2", 0, 2, "30e08492492686d005", 40,
				av1FrameHeader{frameType: av1.FrameTypeInter, shown: true, width: 1280, height: 720},
			},
		},
	},
}

type av1TestHeader struct {
	name     string
	tid, sid byte
	payload  string
	// end is the bit after the last one the recorder reads.
	end    int
	header av1FrameHeader
}

// av1TestFrameOBU is a frame OBU of temporal layer tid and spatial layer sid.
func av1TestFrameOBU(tid, sid byte, payload []byte) av1.OBU {
	return av1.OBU{
		Header:  av1.OBUHeader{Type: av1.OBUFrame, ExtensionFlag: tid+sid > 0, TemporalID: tid, SpatialID: sid},
		Payload: payload,
	}
}

// av1TestCheckHeader checks that payload reads as want, and that it needs
// its first end bits.
func av1TestCheckHeader(t *testing.T, seq *av1.SequenceHeader, obu av1.OBU, end int, want av1FrameHeader) {
	t.Helper()
	h, err := parseAV1FrameHeader(seq, obu)
	require.NoError(t, err)
	assert.Equal(t, want, h)
	av1TestCheckAgainstMP4FF(t, seq, obu, h)

	for n := range obu.Payload {
		cut := obu
		cut.Payload = obu.Payload[:n]
		h, err := parseAV1FrameHeader(seq, cut)
		if n*8 < end {
			assert.Error(t, err, "%d bytes", n)
			assert.Nil(t, refusedKeyFrame(err), "%d bytes", n)

			continue
		}
		require.NoError(t, err, "%d bytes", n)
		assert.Equal(t, want, h, "%d bytes", n)
	}
}

// av1TestCheckAgainstMP4FF checks that mp4ff's decoder reads h from the same
// frame header. A frame that takes a reference's size is not compared, since
// the decoder has not read the reference.
func av1TestCheckAgainstMP4FF(t *testing.T, seq *av1.SequenceHeader, obu av1.OBU, h av1FrameHeader) {
	t.Helper()
	if h.width == 0 && !h.showExisting {
		return
	}
	d, err := av1.NewFrameHeaderDecoder(seq)
	require.NoError(t, err)
	// mp4ff reads the whole header. The zeros stand for the rest of it.
	payload := append(slices.Clone(obu.Payload), make([]byte, 512)...)
	fh, err := d.ParseFrameHeader(obu.Header.TemporalID, obu.Header.SpatialID, payload)
	require.NoError(t, err)
	assert.Equal(t, h.showExisting, fh.ShowExistingFrame)
	if h.showExisting {
		return
	}
	assert.Equal(t, h.frameType, fh.FrameType)
	assert.Equal(t, h.shown, fh.ShowFrame)
	assert.EqualValues(t, h.width, fh.UpscaledWidth)
	assert.EqualValues(t, h.height, fh.FrameHeight)
	assert.GreaterOrEqual(t, fh.FrameWidth, uint32(16))
}

func TestParseAV1FrameHeader(t *testing.T) {
	for _, s := range av1TestHeaders {
		seq, err := av1CheckSequenceHeader(av1TestOBUFromHex(t, s.seq).Payload)
		require.NoError(t, err)
		for _, f := range s.frames {
			t.Run(s.name+" "+f.name, func(t *testing.T) {
				av1TestCheckHeader(t, seq, av1TestFrameOBU(f.tid, f.sid, mustHex(t, f.payload)), f.end, f.header)
			})
		}
	}
}

// av1TestFrame writes a frame header (AV1 spec 5.9.2) up to its size. Fields
// the recorder skips are written as ones, so a field read at the wrong place
// changes the size. The zero value is a key frame that is shown.
type av1TestFrame struct {
	frameType                        av1.FrameType
	tid, sid                         byte
	hidden, errorResilient, override bool
	// refresh is refresh_frame_flags where it is written.
	refresh uint64
	// shortRefs is frame_refs_short_signaling.
	shortRefs bool
	// foundRef is the number of found_ref flags up to the one set, 0 for
	// none.
	foundRef int
	// width and height are written with override.
	width, height int
	// denom is SuperresDenom, 0 for no superres.
	denom int
	// removalTimes is the number of buffer_removal_time fields.
	removalTimes int
}

// payload returns the header and its length in bits.
func (f av1TestFrame) payload(seq *av1.SequenceHeader) ([]byte, int) {
	w := &h264BitWriter{}
	ones := func(n int) { w.u(n, 1<<n-1) }
	key, intra := f.frameType == av1.FrameTypeKey, f.frameType == av1.FrameTypeKey || f.frameType == av1.FrameTypeIntraOnly
	resets := f.frameType == av1.FrameTypeSwitch || key && !f.hidden
	errorResilient := f.errorResilient || resets
	idLen := int(seq.AdditionalFrameIDLengthMinus1) + int(seq.DeltaFrameIDLengthMinus2) + 3

	if !seq.ReducedStillPictureHeader {
		w.u(1, 0) // show_existing_frame
		w.u(2, uint64(f.frameType))
		w.flag(!f.hidden)
		if !f.hidden && seq.DecoderModelInfoPresent && !seq.EqualPictureInterval {
			ones(int(seq.FramePresentationTimeLengthMinus1) + 1)
		}
		if f.hidden {
			ones(1) // showable_frame
		}
		if !resets {
			w.flag(f.errorResilient)
		}
	}
	ones(1) // disable_cdf_update
	tools := seq.SeqForceScreenContentTools != 0
	if seq.SeqForceScreenContentTools == 2 {
		ones(1)
	}
	if tools && seq.SeqForceIntegerMV == 2 {
		ones(1)
	}
	if seq.FrameIDNumbersPresent {
		ones(idLen)
	}
	if f.frameType != av1.FrameTypeSwitch && !seq.ReducedStillPictureHeader {
		w.flag(f.override)
	}
	ones(int(seq.OrderHintBits))
	if !intra && !errorResilient {
		ones(3) // primary_ref_frame
	}
	if seq.DecoderModelInfoPresent {
		w.flag(f.removalTimes > 0)
		ones(f.removalTimes * (int(seq.BufferRemovalTimeLengthMinus1) + 1))
	}
	if !resets {
		w.u(8, f.refresh)
	}
	if errorResilient && (!intra || !resets && f.refresh != 0xff) {
		ones(8 * int(seq.OrderHintBits))
	}
	if !intra {
		if seq.EnableOrderHint {
			w.flag(f.shortRefs)
		}
		if f.shortRefs {
			ones(6)
		}
		for range 7 {
			if !f.shortRefs {
				ones(3)
			}
			if seq.FrameIDNumbersPresent {
				ones(int(seq.DeltaFrameIDLengthMinus2) + 2)
			}
		}
		if (f.override || f.frameType == av1.FrameTypeSwitch) && !errorResilient {
			if f.foundRef > 0 {
				w.u(f.foundRef, 1)

				return w.rbsp(), len(w.bits)
			}
			w.u(7, 0)
		}
	}
	if f.override || f.frameType == av1.FrameTypeSwitch {
		w.u(int(seq.FrameWidthBitsMinus1)+1, uint64(f.width-1))
		w.u(int(seq.FrameHeightBitsMinus1)+1, uint64(f.height-1))
	}
	if seq.EnableSuperres {
		w.flag(f.denom > 0)
		if f.denom > 0 {
			w.u(3, uint64(f.denom-9))
		}
	}

	return w.rbsp(), len(w.bits)
}

// av1TestFrameSeq returns a 1280x720 sequence header for av1TestFrame, with
// the changes the functions make.
func av1TestFrameSeq(with ...func(*av1.SequenceHeader)) *av1.SequenceHeader {
	seq := &av1.SequenceHeader{
		MaxFrameWidthMinus1: 1279, MaxFrameHeightMinus1: 719,
		FrameWidthBitsMinus1: 10, FrameHeightBitsMinus1: 9,
		BitDepth: 8, SubsamplingX: 1, SubsamplingY: 1,
		SeqForceScreenContentTools: 2, SeqForceIntegerMV: 2,
		OperatingPointIdc: []uint16{0}, DecoderModelPresentForOp: []bool{false},
	}
	for _, f := range with {
		f(seq)
	}

	return seq
}

// Changes for av1TestFrameSeq.
func av1TestOrderHints(s *av1.SequenceHeader) { s.EnableOrderHint, s.OrderHintBits = true, 7 }

func av1TestSuperres(s *av1.SequenceHeader) { s.EnableSuperres = true }

// av1TestMaxSize sets the maximum frame size, with 16 bits a side in the
// frame headers.
func av1TestMaxSize(width, height uint32) func(*av1.SequenceHeader) {
	return func(s *av1.SequenceHeader) {
		s.MaxFrameWidthMinus1, s.MaxFrameHeightMinus1 = width-1, height-1
		s.FrameWidthBitsMinus1, s.FrameHeightBitsMinus1 = 15, 15
	}
}

func av1TestFrameIDs(s *av1.SequenceHeader) {
	// The longest ids AV1 allows: 16 bits, with 14-bit deltas.
	s.FrameIDNumbersPresent, s.DeltaFrameIDLengthMinus2, s.AdditionalFrameIDLengthMinus1 = true, 12, 1
}

func av1TestDecoderModel(s *av1.SequenceHeader) {
	s.TimingInfoPresent, s.DecoderModelInfoPresent = true, true
	s.FramePresentationTimeLengthMinus1, s.BufferRemovalTimeLengthMinus1 = 31, 31
	s.DecoderModelPresentForOp = []bool{true}
}

// av1TestLayers adds four operating points with a decoder model, and one
// without. Each layer tested is in a different number of the four.
func av1TestLayers(s *av1.SequenceHeader) {
	av1TestDecoderModel(s)
	s.OperatingPointIdc = []uint16{
		0x303, // spatial 0 and 1, temporal 0 and 1
		0x101, // spatial 0, temporal 0
		0x201, // spatial 1, temporal 0
		0x203, // spatial 1, temporal 0 and 1
		0xf03, // spatial 0 to 3, temporal 0 and 1
	}
	s.DecoderModelPresentForOp = []bool{true, true, true, true, false}
}

func TestParseAV1FrameHeaderFields(t *testing.T) {
	const inter, intraOnly, switchFrame = av1.FrameTypeInter, av1.FrameTypeIntraOnly, av1.FrameTypeSwitch
	type change = func(*av1.SequenceHeader)
	all := []change{av1TestOrderHints, av1TestSuperres, av1TestFrameIDs, av1TestDecoderModel}
	for _, tt := range []struct {
		name  string
		seq   []change
		frame av1TestFrame
	}{
		{"key", nil, av1TestFrame{}},
		{"key of another size", all, av1TestFrame{override: true, width: 99, height: 35}},
		{"hidden key", all, av1TestFrame{hidden: true, override: true, width: 99, height: 35, refresh: 1}},
		// ref_order_hint is there only when a slot is left alone.
		{"hidden key, ref_order_hint", all, av1TestFrame{hidden: true, errorResilient: true, refresh: 1, override: true, width: 99, height: 35}},
		{"hidden key, every slot", all, av1TestFrame{hidden: true, errorResilient: true, refresh: 0xff, override: true, width: 99, height: 35}},
		{"intra-only", all, av1TestFrame{frameType: intraOnly, refresh: 0xfe, override: true, width: 99, height: 35}},
		{"intra-only, ref_order_hint", all, av1TestFrame{frameType: intraOnly, errorResilient: true, refresh: 1, override: true, width: 99, height: 35}},
		// AV1 forbids this frame (spec 6.8.2), but dav1d plays it. It has no
		// ref_order_hint, as no slot is left alone.
		{"intra-only, every slot", all, av1TestFrame{frameType: intraOnly, refresh: 0xff, override: true, width: 99, height: 35}},
		{"intra-only, every slot, error_resilient_mode", all, av1TestFrame{frameType: intraOnly, errorResilient: true, refresh: 0xff, override: true, width: 99, height: 35}},
		{"switch", all, av1TestFrame{frameType: switchFrame, width: 99, height: 35}},
		{"hidden switch", all, av1TestFrame{frameType: switchFrame, hidden: true, width: 99, height: 35}},
		{"inter", all, av1TestFrame{frameType: inter}},
		{"inter of another size", all, av1TestFrame{frameType: inter, override: true, width: 99, height: 35}},
		{"inter of another size, no order hints", nil, av1TestFrame{frameType: inter, override: true, width: 99, height: 35}},
		{"inter, every slot", all, av1TestFrame{frameType: inter, errorResilient: true, refresh: 0xff, override: true, width: 99, height: 35}},
		{"inter, error_resilient_mode", all, av1TestFrame{frameType: inter, errorResilient: true, override: true, width: 99, height: 35}},
		{"inter, frame_refs_short_signaling", all, av1TestFrame{frameType: inter, shortRefs: true, override: true, width: 99, height: 35}},
		{"inter, first found_ref", all, av1TestFrame{frameType: inter, override: true, foundRef: 1}},
		{"inter, last found_ref", all, av1TestFrame{frameType: inter, override: true, foundRef: 7}},
		{"superres", all, av1TestFrame{frameType: inter, override: true, width: 99, height: 35, denom: 13}},
		// The longest ids a sequence header can state: 25 bits, with 17-bit
		// deltas. dav1d plays ids over AV1's limit of 16 bits.
		{"25-bit frame ids", []change{av1TestFrameIDs, func(s *av1.SequenceHeader) {
			s.DeltaFrameIDLengthMinus2, s.AdditionalFrameIDLengthMinus1 = 15, 7
		}}, av1TestFrame{frameType: inter, override: true, width: 99, height: 35}},
		{
			"equal_picture_interval", []change{av1TestDecoderModel, func(s *av1.SequenceHeader) { s.EqualPictureInterval = true }},
			av1TestFrame{override: true, width: 99, height: 35},
		},
		{"buffer_removal_time", all, av1TestFrame{override: true, width: 99, height: 35, removalTimes: 1}},
		{
			"buffer_removal_time, temporal 0, spatial 0", []change{av1TestLayers},
			av1TestFrame{override: true, width: 99, height: 35, removalTimes: 2},
		},
		{
			"buffer_removal_time, temporal 0, spatial 1", []change{av1TestLayers},
			av1TestFrame{sid: 1, override: true, width: 99, height: 35, removalTimes: 3},
		},
		{
			"buffer_removal_time, temporal 1, spatial 0", []change{av1TestLayers},
			av1TestFrame{tid: 1, override: true, width: 99, height: 35, removalTimes: 1},
		},
		{
			"no screen content tools", []change{func(s *av1.SequenceHeader) { s.SeqForceScreenContentTools = 0 }},
			av1TestFrame{override: true, width: 99, height: 35},
		},
		{
			"screen content tools forced", []change{func(s *av1.SequenceHeader) { s.SeqForceScreenContentTools = 1 }},
			av1TestFrame{override: true, width: 99, height: 35},
		},
		{
			"integer motion vectors forced", []change{func(s *av1.SequenceHeader) { s.SeqForceIntegerMV = 1 }},
			av1TestFrame{override: true, width: 99, height: 35},
		},
		{
			"reduced still picture header", []change{av1TestSuperres, func(s *av1.SequenceHeader) {
				s.StillPicture, s.ReducedStillPictureHeader = true, true
			}},
			av1TestFrame{denom: 16},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			seq := av1TestFrameSeq(tt.seq...)
			payload, end := tt.frame.payload(seq)
			want := av1FrameHeader{frameType: tt.frame.frameType, shown: !tt.frame.hidden}
			switch {
			case tt.frame.foundRef > 0:
			case tt.frame.width > 0:
				want.width, want.height = tt.frame.width, tt.frame.height
			default:
				want.width, want.height = 1280, 720
			}
			av1TestCheckHeader(t, seq, av1TestFrameOBU(tt.frame.tid, tt.frame.sid, payload), end, want)
		})
	}
}

func TestParseAV1FrameHeaderRefuses(t *testing.T) {
	inter := av1.FrameTypeInter
	large := av1TestFrameSeq(av1TestMaxSize(1<<16, 1<<16))
	for _, tt := range []struct {
		name  string
		seq   *av1.SequenceHeader
		frame av1TestFrame
		// kind is errAV1TestMalformed, the error kind the frame is refused
		// with, or nil when it is accepted.
		kind error
	}{
		{"smallest", av1TestFrameSeq(), av1TestFrame{override: true, width: 16, height: 16}, nil},
		{"15 wide", av1TestFrameSeq(), av1TestFrame{override: true, width: 15, height: 16}, errUnsupportedFrame},
		{"15 high", av1TestFrameSeq(), av1TestFrame{override: true, width: 16, height: 15}, errUnsupportedFrame},
		{"15 wide, inter", av1TestFrameSeq(), av1TestFrame{frameType: inter, override: true, width: 15, height: 16}, errUnsupportedFrame},
		{"largest", av1TestFrameSeq(), av1TestFrame{override: true, width: 1280, height: 720}, nil},
		{"wider than the sequence header", av1TestFrameSeq(), av1TestFrame{override: true, width: 1281, height: 720}, errAV1TestMalformed},
		{"wider than the sequence header before superres", av1TestFrameSeq(av1TestSuperres), av1TestFrame{override: true, width: 1281, height: 720, denom: 16}, errAV1TestMalformed},
		{"higher than the sequence header", av1TestFrameSeq(), av1TestFrame{override: true, width: 1280, height: 721}, errAV1TestMalformed},
		// A frame over its sequence header's maximum is malformed, even when
		// it is over level 6.x too.
		{
			"higher than the sequence header and over level 6.x", av1TestFrameSeq(av1TestMaxSize(16384, 2176)),
			av1TestFrame{override: true, width: 16384, height: 2176 + 1}, errAV1TestMalformed,
		},
		// The coded width of a frame with superres is
		// (width * 8 + SuperresDenom / 2) / SuperresDenom.
		{"coded 16 wide", av1TestFrameSeq(av1TestSuperres), av1TestFrame{override: true, width: 31, height: 16, denom: 16}, nil},
		{"coded 15 wide", av1TestFrameSeq(av1TestSuperres), av1TestFrame{override: true, width: 30, height: 16, denom: 16}, errUnsupportedFrame},
		{"coded 16 wide, least superres", av1TestFrameSeq(av1TestSuperres), av1TestFrame{override: true, width: 18, height: 16, denom: 9}, nil},
		{"coded 15 wide, least superres", av1TestFrameSeq(av1TestSuperres), av1TestFrame{override: true, width: 17, height: 16, denom: 9}, errUnsupportedFrame},
		{
			"coded 15 wide, the sequence header's size",
			av1TestFrameSeq(av1TestSuperres, func(s *av1.SequenceHeader) { s.MaxFrameWidthMinus1 = 29 }),
			av1TestFrame{denom: 16}, errUnsupportedFrame,
		},

		// The sequence header's maximum is over level 6.x, so only the
		// frame's limits apply. Each row passes or exceeds exactly one limit.
		{"widest", large, av1TestFrame{override: true, width: 16384, height: 16}, nil},
		{"too wide", large, av1TestFrame{override: true, width: 16384 + 1, height: 16}, errOversizedKeyFrame},
		{"too wide, inter", large, av1TestFrame{frameType: inter, override: true, width: 16384 + 1, height: 16}, errOversizedKeyFrame},
		{"highest", large, av1TestFrame{override: true, width: 16, height: 8704}, nil},
		{"too high", large, av1TestFrame{override: true, width: 16, height: 8704 + 1}, errOversizedKeyFrame},
		{"most samples, widest", large, av1TestFrame{override: true, width: 16384, height: 2176}, nil},
		{"too many samples, widest", large, av1TestFrame{override: true, width: 16384, height: 2176 + 1}, errOversizedKeyFrame},
		{"most samples, highest", large, av1TestFrame{override: true, width: 4096, height: 8704}, nil},
		{"too many samples, highest", large, av1TestFrame{override: true, width: 4096 + 1, height: 8704}, errOversizedKeyFrame},
		{"most samples", large, av1TestFrame{override: true, width: 8192, height: 4352}, nil},
		{"one sample too many", large, av1TestFrame{override: true, width: 10295, height: 3463}, errOversizedKeyFrame},
		// The limits are on the width after upscaling.
		{
			"too wide, coded narrower", av1TestFrameSeq(av1TestSuperres, av1TestMaxSize(1<<16, 1<<16)),
			av1TestFrame{override: true, width: 16384 + 1, height: 16, denom: 16}, errOversizedKeyFrame,
		},
		{
			"too many samples, coded narrower", av1TestFrameSeq(av1TestSuperres, av1TestMaxSize(1<<16, 1<<16)),
			av1TestFrame{override: true, width: 16384, height: 2176 + 1, denom: 16}, errOversizedKeyFrame,
		},
		{"too wide, the sequence header's size", av1TestFrameSeq(av1TestMaxSize(16384+1, 16)), av1TestFrame{}, errOversizedKeyFrame},
		{"too many samples, the sequence header's size", av1TestFrameSeq(av1TestMaxSize(16384, 8704)), av1TestFrame{}, errOversizedKeyFrame},
	} {
		t.Run(tt.name, func(t *testing.T) {
			payload, _ := tt.frame.payload(tt.seq)
			h, err := parseAV1FrameHeader(tt.seq, av1TestFrameOBU(0, 0, payload))
			if tt.kind == nil {
				require.NoError(t, err)
				assert.Equal(t, tt.frame.width, h.width)
				assert.Equal(t, tt.frame.height, h.height)

				return
			}
			assert.Zero(t, h)
			av1TestCheckKind(t, tt.kind, err)
		})
	}
}

func FuzzParseAV1FrameHeader(f *testing.F) {
	for _, s := range av1TestHeaders {
		seq := av1TestOBUFromHex(f, s.seq).Payload
		for _, h := range s.frames {
			f.Add(seq, h.tid, h.sid, mustHex(f, h.payload))
		}
	}
	// libaom streams with rewritten headers: an inter frame with 24-bit
	// frame ids, and an intra-only frame that refreshes every slot.
	f.Add(mustHex(f, "00000002affffbb6be4010"), byte(0), byte(0), mustHex(f, "300000cc0380800000800070000c0001c000380000000006"))
	f.Add(mustHex(f, "00000005d01f83f36be401"), byte(0), byte(0), mustHex(f, "5101fe07e0fc8200000200"))
	f.Fuzz(func(t *testing.T, seqPayload []byte, tid, sid byte, payload []byte) {
		seq, err := av1CheckSequenceHeader(seqPayload)
		if err != nil {
			t.Skip()
		}
		obu := av1TestFrameOBU(tid&7, sid&3, payload)
		h, err := parseAV1FrameHeader(seq, obu)
		if err != nil {
			assert.Zero(t, h)
			switch kind := refusedKeyFrame(err); kind {
			case nil:
				assert.Equal(t, types.DiscardMalformed, discardReason(err), "%v", err)
			default:
				assert.Contains(t, []error{errUnsupportedFrame, errOversizedKeyFrame}, kind, "%v", err)
			}

			return
		}
		switch {
		case h.showExisting:
			assert.Equal(t, av1FrameHeader{showExisting: true, shown: true}, h)
		case h.width == 0:
			assert.Equal(t, av1.FrameTypeInter, h.frameType)
			assert.Zero(t, h.height)
		default:
			assert.GreaterOrEqual(t, min(h.width, h.height), 16)
			assert.LessOrEqual(t, h.width, int(seq.Width()))
			assert.LessOrEqual(t, h.height, int(seq.Height()))
			assert.LessOrEqual(t, h.width, 16384)
			assert.LessOrEqual(t, h.height, 8704)
			assert.LessOrEqual(t, h.width*h.height, 35651584)
		}
		av1TestCheckAgainstMP4FF(t, seq, obu, h)

		// A cut header fails, or reads the same.
		for n := range min(len(payload), 64) {
			obu.Payload = payload[:n]
			if cut, err := parseAV1FrameHeader(seq, obu); err == nil {
				assert.Equal(t, h, cut, "%d bytes", n)
			}
		}
	})
}
