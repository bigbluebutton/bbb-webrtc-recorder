package recorder

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
	"testing"

	"github.com/Eyevinn/mp4ff/av1"
	mp4bits "github.com/Eyevinn/mp4ff/bits"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1TestStreams hold the first sequence header OBU of real streams, as the
// stream carries it.
//
// The encoder streams were made with Ubuntu 24.04's ffmpeg 6.1.1 (libaom
// 3.8.2, SVT-AV1 1.7.0 and rav1e 0.7.1) by
//
//	ffmpeg -f lavfi -i testsrc2=s=320x240:r=30:d=1 -frames:v <n> <args> -f ivf x.ivf
//	ffmpeg -i x.ivf -c copy -frames:v 1 x.webm
//
// with the arguments on each stream, and <n> 3, or 1 for the still picture.
// obu is the first sequence header OBU of x.ivf. codecPrivate is the
// CodecPrivate ffmpeg wrote into x.webm.
//
// The identity matrix streams are libaom 8-bit and monochrome, rewritten by
//
//	ffmpeg -i x.ivf -c copy -bsf:v av1_metadata=color_primaries=5:transfer_characteristics=1:matrix_coefficients=0 y.ivf
//
// and obu and codecPrivate come from y.ivf in the same way.
//
// The timing, operating point and frame id streams are libaom 8-bit, with
// the sequence header fields in the row's comment rewritten. Unless the row
// says otherwise, timing_info has num_units_in_display_tick 1, time_scale 30,
// equal_picture_interval 1 and no decoder model. The timing streams have no
// codecPrivate.
//
// libdav1d 1.4.1 decodes each rewritten stream that the recorder accepts to
// the frames of the stream it was rewritten from.
//
// Chrome's (158 and 159, through LiveKit 1.13.10) were taken from the first
// element of RTP packets with N set. They carry no obu_size, and have no
// codecPrivate.
var av1TestStreams = []struct {
	name         string
	obu          string
	codecPrivate string
	profile      int
	bitDepth     int
	mono         bool
	width        int
	height       int
	// kind is the error kind the recorder refuses the header with, or nil.
	kind error
}{
	{
		// -c:v libaom-av1 -threads 1 -row-mt 0 -usage realtime -cpu-used 8
		// -lag-in-frames 0 -b:v 300k -g 60
		name: "libaom 8-bit", obu: "0a0b000000043cffbcdaf90040",
		codecPrivate: "81000c000a0b000000043cffbcdaf90040",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// as libaom 8-bit, with -pix_fmt yuv420p10le
		name: "libaom 10-bit", obu: "0a0b000000043cffbcdaf94040",
		codecPrivate: "81004c000a0b000000043cffbcdaf94040",
		profile:      0, bitDepth: 10, width: 320, height: 240,
	},
	{
		// as libaom 8-bit, with -pix_fmt gray
		name: "libaom monochrome", obu: "0a0a000000043cffbcdaf92a",
		codecPrivate: "81001c000a0a000000043cffbcdaf92a",
		profile:      0, bitDepth: 8, mono: true, width: 320, height: 240,
	},
	{
		// -c:v libaom-av1 -threads 1 -row-mt 0 -usage good -cpu-used 6 -crf 30
		// -still-picture 1: a reduced still picture header
		name: "libaom still picture", obu: "0a071821e7fded8040",
		codecPrivate: "81000c000a071821e7fded8040",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// as libaom 8-bit, with -aom-params timing-info=model: timing and
		// decoder model info
		name:         "libaom decoder model",
		obu:          "0a1e040000000400000079780000000a530000035f915f90bc3cffbcdaf90040",
		codecPrivate: "81000c000a1e040000000400000079780000000a530000035f915f90bc3cffbcdaf90040",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// as libaom 8-bit, with -pix_fmt yuv444p
		name: "libaom profile 1", obu: "0a0a200000043cffbcdaf902",
		codecPrivate: "812000000a0a200000043cffbcdaf902",
		profile:      1, bitDepth: 8, width: 320, height: 240, kind: errPixelFormat,
	},
	{
		// as libaom 8-bit, with -pix_fmt yuv422p
		name: "libaom profile 2 4:2:2", obu: "0a0a400000043cffbcdaf901",
		codecPrivate: "814008000a0a400000043cffbcdaf901",
		profile:      2, bitDepth: 8, width: 320, height: 240, kind: errPixelFormat,
	},
	{
		// as libaom 8-bit, with -pix_fmt yuv420p12le
		name: "libaom profile 2 12-bit", obu: "0a0b400000043cffbcdaf96308",
		codecPrivate: "81406c000a0b400000043cffbcdaf96308",
		profile:      2, bitDepth: 12, width: 320, height: 240, kind: errPixelFormat,
	},
	{
		// 64x64: -c:v libsvtav1 -preset 10 -crf 50 -g 6
		// -svtav1-params lp=1:pred-struct=1:sframe-dist=2:sframe-mode=1
		name: "SVT-AV1 switch frames", obu: "0a0c000000a377fff87fc6af9004",
		codecPrivate: "81140c000a0c000000a377fff87fc6af9004",
		profile:      0, bitDepth: 8, width: 16384, height: 8704,
	},
	{
		// -c:v libsvtav1 -preset 10 -crf 40 -g 60 -svtav1-params lp=1
		name: "SVT-AV1 8-bit", obu: "0a0b000000043cffbc6af90040",
		codecPrivate: "81000c000a0b000000043cffbc6af90040",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// as SVT-AV1 8-bit, with -pix_fmt yuv420p10le
		name: "SVT-AV1 10-bit", obu: "0a0b000000043cffbc6af94040",
		codecPrivate: "81004c000a0b000000043cffbc6af94040",
		profile:      0, bitDepth: 10, width: 320, height: 240,
	},
	{
		// as SVT-AV1 8-bit, with -svtav1-params
		// lp=1:superres-mode=1:superres-denom=16:superres-kf-denom=16
		name: "SVT-AV1 superres", obu: "0a0b000000043cffbc6afb0040",
		codecPrivate: "81000c000a0b000000043cffbc6afb0040",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// -c:v librav1e -speed 10 -qp 120 -g 60
		name: "rav1e 8-bit", obu: "0a0e000000fa1e7fde210a88101010a0",
		codecPrivate: "811f0c000a0e000000fa1e7fde210a88101010a0",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// as rav1e 8-bit, with -pix_fmt yuv420p10le
		name: "rav1e 10-bit", obu: "0a0e000000fa1e7fde210aa8101010a0",
		codecPrivate: "811f4c000a0e000000fa1e7fde210aa8101010a0",
		profile:      0, bitDepth: 10, width: 320, height: 240,
	},
	{
		// BT.470 BG primaries, BT.709 transfer and identity matrix
		// coefficients, with 4:2:0
		name: "libaom identity matrix", obu: "0a0e000000043cffbcdaf91050100040",
		codecPrivate: "81000c000a0e000000043cffbcdaf91050100040",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// as libaom identity matrix, with monochrome
		name: "libaom monochrome identity matrix", obu: "0a0d000000043cffbcdaf93050100a",
		codecPrivate: "81001c000a0d000000043cffbcdaf93050100a",
		profile:      0, bitDepth: 8, mono: true, width: 320, height: 240,
	},
	{
		// num_ticks_per_picture_minus_1 2^32 - 2
		name:    "libaom timing, most ticks per picture",
		obu:     "0a1b04000000040000007a00000003fffffffc0000021e7fde6d7c8020",
		profile: 0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// num_ticks_per_picture_minus_1 coded as 32 leading zeros, which reads
		// back as 2^32 - 1
		name:    "libaom timing, too many ticks per picture",
		obu:     "0a1704000000040000007a00000001000000879ff79b5f2008",
		profile: 0, bitDepth: 8, width: 320, height: 240, kind: errAV1TestMalformed,
	},
	{
		// no equal_picture_interval
		name: "libaom timing, zero time_scale", obu: "0a130400000004000000000000010f3fef36be4010",
		profile: 0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// time_scale 30, no equal_picture_interval
		name: "libaom timing, zero display tick", obu: "0a130400000000000000780000010f3fef36be4010",
		profile: 0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// operating_points_cnt_minus_1 1: two operating points, both with
		// operating_point_idc 0 and seq_level_idx 0
		name: "libaom same operating_point_idc twice", obu: "0a0d0010000000021e7fde6d7c8020",
		codecPrivate: "81000c000a0d0010000000021e7fde6d7c8020",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// frame_id_numbers_present_flag 1, delta_frame_id_length_minus_2 14 and
		// additional_frame_id_length_minus_1 7
		name: "libaom 24-bit frame ids", obu: "0a0c000000043cffbfddb5f20080",
		codecPrivate: "81000c000a0c000000043cffbfddb5f20080",
		profile:      0, bitDepth: 8, width: 320, height: 240,
	},
	{
		// a camera in L1T3: three operating points
		name: "Chrome L1T3", obu: "08002107288194404b533fecf0068020",
		profile: 0, bitDepth: 8, width: 1280, height: 720,
	},
	{
		// a camera in L3T3: nine operating points
		name: "Chrome L3T3", obu: "080087072b8195c04a60e530329809441ca20651012d4cffb3c01a0080",
		profile: 0, bitDepth: 8, width: 1280, height: 720,
	},
	{
		// a 3840x2160 screen, which Chrome scales down
		name: "Chrome screen", obu: "080021076040d810162eabff17a03401",
		profile: 0, bitDepth: 8, width: 2816, height: 1584,
	},
}

// av1TestOBUFromHex returns the one OBU in s.
func av1TestOBUFromHex(t testing.TB, s string) av1.OBU {
	t.Helper()
	obus, err := av1.SplitOBUs(mustHex(t, s))
	require.NoError(t, err)
	require.Len(t, obus, 1)
	require.Equal(t, av1.OBUSequenceHeader, obus[0].Header.Type)

	return obus[0]
}

// av1TestSeq writes a sequence header (AV1 spec 5.5) with the fields the
// recorder checks. The others take the smallest form: no timing info, one
// operating point, no frame ids and no order hints.
type av1TestSeq struct {
	// timing, when set, is written as timing_info, without a decoder model.
	timing *av1TestTiming
	// opIdcs are the operating_point_idc values; nil means one, 0.
	opIdcs []uint16

	profile        uint
	still, reduced bool
	width, height  int
	highBitDepth   bool
	twelveBit      bool
	mono           bool
	// srgb codes BT.709 primaries, sRGB transfer and identity matrix
	// coefficients, which mean 4:4:4.
	srgb bool
	// identity codes BT.470 BG primaries, BT.709 transfer and identity
	// matrix coefficients, so the subsampling follows the profile.
	identity bool
	// subX and subY are read for profile 2 at 12 bits only.
	subX, subY uint
	superres   bool
}

// av1TestTiming holds the timing_info fields (AV1 spec 5.5.3).
type av1TestTiming struct {
	displayTick, timeScale uint32
	// ticksMinus1 is num_ticks_per_picture_minus_1, written when
	// equalInterval is set.
	equalInterval bool
	ticksMinus1   uint64
}

// av1TestSeq420 is a valid profile 0 header, 8-bit 4:2:0.
func av1TestSeq420(width, height int) av1TestSeq {
	return av1TestSeq{width: width, height: height}
}

func (s av1TestSeq) payload() []byte {
	var b bytes.Buffer
	w := mp4bits.NewWriter(&b)
	flag := func(f bool) {
		if f {
			w.Write(1, 1)
		} else {
			w.Write(0, 1)
		}
	}
	w.Write(s.profile, 3)
	flag(s.still)
	flag(s.reduced)
	if s.reduced {
		w.Write(31, 5) // seq_level_idx[0]
	} else {
		flag(s.timing != nil) // timing_info_present_flag
		if t := s.timing; t != nil {
			w.Write(uint(t.displayTick), 32)
			w.Write(uint(t.timeScale), 32)
			flag(t.equalInterval)
			if t.equalInterval {
				av1TestWriteUVLC(w, t.ticksMinus1)
			}
			flag(false) // decoder_model_info_present_flag
		}
		flag(false) // initial_display_delay_present_flag
		opIdcs := s.opIdcs
		if opIdcs == nil {
			opIdcs = []uint16{0}
		}
		w.Write(uint(len(opIdcs)-1), 5) // operating_points_cnt_minus_1
		for _, idc := range opIdcs {
			w.Write(uint(idc), 12) // operating_point_idc[i]
			w.Write(8, 5)          // seq_level_idx[i]
			w.Write(0, 1)          // seq_tier[i]
		}
	}
	widthBits := max(1, bits.Len(uint(s.width-1)))
	heightBits := max(1, bits.Len(uint(s.height-1)))
	w.Write(uint(widthBits-1), 4)
	w.Write(uint(heightBits-1), 4)
	w.Write(uint(s.width-1), widthBits)
	w.Write(uint(s.height-1), heightBits)
	if !s.reduced {
		flag(false) // frame_id_numbers_present_flag
	}
	w.Write(0, 3) // use_128x128_superblock, enable_filter_intra, enable_intra_edge_filter
	if !s.reduced {
		// enable_interintra_compound, enable_masked_compound,
		// enable_warped_motion, enable_dual_filter, enable_order_hint
		w.Write(0, 5)
		flag(true) // seq_choose_screen_content_tools
		flag(true) // seq_choose_integer_mv
	}
	flag(s.superres)
	w.Write(0, 2) // enable_cdef, enable_restoration

	// color_config()
	flag(s.highBitDepth)
	if s.profile == 2 && s.highBitDepth {
		flag(s.twelveBit)
	}
	if s.profile != 1 {
		flag(s.mono)
	}
	flag(s.srgb || s.identity) // color_description_present_flag
	switch {
	case s.srgb:
		w.Write(1, 8)  // color_primaries: BT.709
		w.Write(13, 8) // transfer_characteristics: sRGB
		w.Write(0, 8)  // matrix_coefficients: identity
	case s.identity:
		w.Write(5, 8) // color_primaries: BT.470 BG
		w.Write(1, 8) // transfer_characteristics: BT.709
		w.Write(0, 8) // matrix_coefficients: identity
	}
	switch {
	case s.mono:
		w.Write(0, 1) // color_range
	case s.srgb:
		w.Write(0, 1) // separate_uv_delta_q
	default:
		w.Write(0, 1) // color_range
		var subX, subY uint
		switch {
		case s.profile == 0:
			subX, subY = 1, 1
		case s.profile == 1:
			subX, subY = 0, 0
		case s.twelveBit:
			subX, subY = s.subX, s.subY
			w.Write(subX, 1)
			if subX == 1 {
				w.Write(subY, 1)
			}
		default:
			subX, subY = 1, 0
		}
		if subX == 1 && subY == 1 {
			w.Write(0, 2) // chroma_sample_position
		}
		w.Write(0, 1) // separate_uv_delta_q
	}
	flag(false) // film_grain_params_present

	// trailing_bits()
	w.Write(1, 1)
	w.Flush()

	return b.Bytes()
}

// av1TestWriteUVLC writes v as uvlc() (AV1 spec 4.10.3). 2^32 - 1 and above
// take 32 leading zeros and no value bits, which reads back as 2^32 - 1.
func av1TestWriteUVLC(w *mp4bits.Writer, v uint64) {
	if v >= 1<<32-1 {
		w.Write(0, 32)
		w.Write(1, 1)

		return
	}
	n := bits.Len64(v+1) - 1
	w.Write(0, n)
	w.Write(1, 1)
	w.Write(uint(v+1-1<<n), n)
}

// errAV1TestMalformed marks a row whose header is invalid: it has no
// refused kind and counts as malformed.
var errAV1TestMalformed = errors.New("malformed")

// av1TestCheckKind checks that err is of kind, or nil when kind is.
func av1TestCheckKind(t *testing.T, kind, err error) {
	t.Helper()
	switch kind {
	case nil:
		require.NoError(t, err)
	case errAV1TestMalformed:
		require.Error(t, err)
		assert.Equal(t, types.DiscardMalformed, discardReason(err), "%v", err)
	case errCutFrame:
		require.ErrorIs(t, err, kind)
		assert.Equal(t, types.DiscardRoutine, discardReason(err), "%v", err)
	default:
		require.ErrorIs(t, err, kind)
		assert.Equal(t, kind, refusedKeyFrame(err), "%v", err)
	}
}

func TestAV1CheckSequenceHeader(t *testing.T) {
	t.Run("real streams", func(t *testing.T) {
		for _, s := range av1TestStreams {
			t.Run(s.name, func(t *testing.T) {
				obu := av1TestOBUFromHex(t, s.obu)
				sh, err := av1CheckSequenceHeader(obu.Payload)
				av1TestCheckKind(t, s.kind, err)
				if s.kind != nil {
					assert.Nil(t, sh)

					return
				}
				assert.EqualValues(t, s.profile, sh.SeqProfile)
				assert.EqualValues(t, s.bitDepth, sh.BitDepth)
				assert.Equal(t, s.mono, sh.MonoChrome)
				assert.EqualValues(t, s.width, sh.Width())
				assert.EqualValues(t, s.height, sh.Height())
			})
		}
	})

	still := av1TestSeq420(320, 240)
	still.still = true
	reduced := still
	reduced.reduced = true
	superres := av1TestSeq420(320, 240)
	superres.superres = true
	tenBit := av1TestSeq420(320, 240)
	tenBit.highBitDepth = true
	mono := av1TestSeq420(320, 240)
	mono.mono = true
	withProfile := func(profile uint) av1TestSeq {
		s := av1TestSeq420(320, 240)
		s.profile = profile
		return s
	}
	srgb := av1TestSeq420(320, 240)
	srgb.srgb = true
	profile1SRGB := withProfile(1)
	profile1SRGB.srgb = true
	profile2Mono := withProfile(2)
	profile2Mono.mono = true
	profile2Twelve420 := withProfile(2)
	profile2Twelve420.highBitDepth, profile2Twelve420.twelveBit = true, true
	profile2Twelve420.subX, profile2Twelve420.subY = 1, 1
	reducedNotStill := av1TestSeq420(320, 240)
	reducedNotStill.reduced = true
	identity := av1TestSeq420(320, 240)
	identity.identity = true
	monoIdentity := identity
	monoIdentity.mono = true
	profile2Identity := withProfile(2)
	profile2Identity.identity = true
	profile1Identity := withProfile(1)
	profile1Identity.identity = true
	withTiming := func(t av1TestTiming) av1TestSeq {
		s := av1TestSeq420(320, 240)
		s.timing = &t
		return s
	}
	withOps := func(idcs ...uint16) av1TestSeq {
		s := av1TestSeq420(320, 240)
		s.opIdcs = idcs
		return s
	}

	tests := []struct {
		name string
		seq  av1TestSeq
		kind error
	}{
		{"8-bit 4:2:0", av1TestSeq420(320, 240), nil},
		{"10-bit", tenBit, nil},
		{"monochrome", mono, nil},
		{"still picture", still, nil},
		{"reduced still picture header", reduced, nil},
		{"superres", superres, nil},

		{"reserved profile 3", withProfile(3), errAV1TestMalformed},
		{"reserved profile 7", withProfile(7), errAV1TestMalformed},
		{"reduced still picture header, not a still picture", reducedNotStill, errAV1TestMalformed},
		// Profile 0 holds 4:2:0 and monochrome only.
		{"4:4:4 under profile 0", srgb, errAV1TestMalformed},
		// Identity matrix coefficients need 4:4:4.
		// dav1d plays 4:2:0 and monochrome too, so they are written.
		{"identity matrix 4:2:0", identity, nil},
		{"identity matrix monochrome", monoIdentity, nil},
		{"identity matrix 4:2:2", profile2Identity, errPixelFormat},

		// Timing info needs num_units_in_display_tick and time_scale above 0,
		// and num_ticks_per_picture_minus_1 at most 2^32 - 2.
		{"timing", withTiming(av1TestTiming{displayTick: 1, timeScale: 90000}), nil},
		// dav1d plays a zero one too, so it is written.
		{"zero display tick", withTiming(av1TestTiming{timeScale: 90000}), nil},
		{"zero time_scale", withTiming(av1TestTiming{displayTick: 1}), nil},
		{"one tick per picture", withTiming(av1TestTiming{
			displayTick: 1, timeScale: 90000, equalInterval: true,
		}), nil},
		{"most ticks per picture", withTiming(av1TestTiming{
			displayTick: 1, timeScale: 90000, equalInterval: true, ticksMinus1: 1<<32 - 2,
		}), nil},
		{"too many ticks per picture", withTiming(av1TestTiming{
			displayTick: 1, timeScale: 90000, equalInterval: true, ticksMinus1: 1<<32 - 1,
		}), errAV1TestMalformed},
		{"two operating points", withOps(0x103, 0x101), nil},
		{"same operating_point_idc twice", withOps(0x103, 0x101, 0x103), nil},
		{"operating_point_idc 0 twice", withOps(0, 0), nil},
		// An operating_point_idc has bits 0 to 7 for temporal layers, and 8 to
		// 11 for spatial layers. dav1d refuses one with bits on one side only.
		{"last temporal and spatial layers", withOps(0x880), nil},
		{"last temporal and spatial layers, second", withOps(0x101, 0x880), nil},
		{"operating_point_idc 0 second", withOps(0x101, 0), nil},
		{"temporal layers only", withOps(0xff), errAV1TestMalformed},
		{"temporal layers only, second", withOps(0x101, 0x001), errAV1TestMalformed},
		{"temporal layers only, first of two", withOps(0x001, 0x101), errAV1TestMalformed},
		{"spatial layers only", withOps(0xf00), errAV1TestMalformed},
		{"spatial layers only, second", withOps(0x101, 0x100), errAV1TestMalformed},
		{"spatial layers only, first of two", withOps(0x100, 0x101), errAV1TestMalformed},

		{"profile 1", withProfile(1), errPixelFormat},
		{"profile 1 4:4:4 identity", profile1SRGB, errPixelFormat},
		{"profile 1 identity matrix", profile1Identity, errPixelFormat},
		{"profile 2 4:2:2", withProfile(2), errPixelFormat},
		{"profile 2 monochrome", profile2Mono, errPixelFormat},
		{"profile 2 12-bit 4:2:0", profile2Twelve420, errPixelFormat},

		// Each size row passes or exceeds exactly one limit.
		{"16x16", av1TestSeq420(16, 16), nil},
		{"15 wide", av1TestSeq420(15, 16), errUnsupportedFrame},
		{"15 high", av1TestSeq420(16, 15), errUnsupportedFrame},
		{"widest", av1TestSeq420(16384, 16), nil},
		{"too wide", av1TestSeq420(16384+1, 16), errOversizedKeyFrame},
		{"highest", av1TestSeq420(16, 8704), nil},
		{"too high", av1TestSeq420(16, 8704+1), errOversizedKeyFrame},
		// Over the pixel limit of level 6.x, which applies to each frame.
		{"widest and highest", av1TestSeq420(16384, 8704), nil},
		{"largest stated width", av1TestSeq420(1<<16, 16), errOversizedKeyFrame},
		{"largest stated height", av1TestSeq420(16, 1<<16), errOversizedKeyFrame},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sh, err := av1CheckSequenceHeader(tt.seq.payload())
			av1TestCheckKind(t, tt.kind, err)
			if tt.kind != nil {
				assert.Nil(t, sh)

				return
			}
			// The writer above and mp4ff agree on the fields.
			assert.EqualValues(t, tt.seq.width, sh.Width())
			assert.EqualValues(t, tt.seq.height, sh.Height())
			assert.Equal(t, tt.seq.still, sh.StillPicture)
			assert.Equal(t, tt.seq.reduced, sh.ReducedStillPictureHeader)
			assert.Equal(t, tt.seq.superres, sh.EnableSuperres)
			assert.Equal(t, tt.seq.mono, sh.MonoChrome)
			if tm := tt.seq.timing; tm != nil {
				assert.True(t, sh.TimingInfoPresent)
				assert.Equal(t, tm.displayTick, sh.NumUnitsInDisplayTick)
				assert.Equal(t, tm.timeScale, sh.TimeScale)
				assert.Equal(t, tm.equalInterval, sh.EqualPictureInterval)
				assert.Equal(t, tm.ticksMinus1, sh.NumTicksPerPictureMinus1)
			}
			if tt.seq.opIdcs != nil {
				assert.Equal(t, tt.seq.opIdcs, sh.OperatingPointIdc)
			}
		})
	}

	t.Run("unreadable", func(t *testing.T) {
		whole := av1TestOBUFromHex(t, av1TestStreams[0].obu).Payload
		for _, payload := range [][]byte{nil, {}, whole[:1], whole[:5]} {
			sh, err := av1CheckSequenceHeader(payload)
			av1TestCheckKind(t, errAV1TestMalformed, err)
			assert.Nil(t, sh)
		}
	})

	t.Run("trailing bytes are not checked", func(t *testing.T) {
		payload := append(av1TestSeq420(320, 240).payload(), 0, 0, 0xff)
		_, err := av1CheckSequenceHeader(payload)
		require.NoError(t, err)
	})
}

// av1TestCheckCodecPrivate checks that codecPrivate is the av1C of sh
// followed by the sequence header OBU payload, with obu_size.
func av1TestCheckCodecPrivate(t *testing.T, sh *av1.SequenceHeader, header av1.OBUHeader, payload, codecPrivate []byte) {
	t.Helper()
	rec, err := av1.DecodeAV1CodecConfRec(codecPrivate)
	require.NoError(t, err)
	assert.Equal(t, sh.SeqProfile, rec.SeqProfile)
	assert.Equal(t, sh.SeqLevelIdx0, rec.SeqLevelIdx0)
	assert.Equal(t, sh.SeqTier0, rec.SeqTier0)
	assert.Equal(t, sh.BitDepth > 8, rec.HighBitdepth == 1)
	assert.Equal(t, sh.BitDepth == 12, rec.TwelveBit == 1)
	assert.Equal(t, sh.MonoChrome, rec.MonoChrome == 1)
	assert.Equal(t, sh.SubsamplingX, rec.ChromaSubsamplingX)
	assert.Equal(t, sh.SubsamplingY, rec.ChromaSubsamplingY)
	assert.Equal(t, sh.ChromaSamplePosition, rec.ChromaSamplePosition)
	assert.Zero(t, rec.InitialPresentationDelayPresent)

	obus, err := av1.SplitOBUs(rec.ConfigOBUs)
	require.NoError(t, err)
	require.Len(t, obus, 1)
	assert.Equal(t, av1.OBUSequenceHeader, obus[0].Header.Type)
	assert.True(t, obus[0].Header.HasSizeField)
	assert.Equal(t, header.ExtensionFlag, obus[0].Header.ExtensionFlag)
	assert.Equal(t, header.TemporalID, obus[0].Header.TemporalID)
	assert.Equal(t, header.SpatialID, obus[0].Header.SpatialID)
	assert.Equal(t, payload, obus[0].Payload)

	got, err := rec.SequenceHeader()
	require.NoError(t, err)
	assert.Equal(t, sh, got)
}

func TestAV1CodecPrivateMatchesFFmpeg(t *testing.T) {
	for _, s := range av1TestStreams {
		if s.codecPrivate == "" {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			obu := av1TestOBUFromHex(t, s.obu)
			sh, err := av1.ParseSequenceHeader(obu.Payload)
			require.NoError(t, err)
			cp, err := av1CodecPrivate(sh, obu)
			require.NoError(t, err)
			assert.Equal(t, s.codecPrivate, fmt.Sprintf("%x", cp))

			// RTP carries the OBU without obu_size; the CodecPrivate is
			// the same.
			obu.Header.HasSizeField = false
			cp, err = av1CodecPrivate(sh, obu)
			require.NoError(t, err)
			assert.Equal(t, s.codecPrivate, fmt.Sprintf("%x", cp))
		})
	}
}

func TestAV1CodecPrivateRoundTrips(t *testing.T) {
	check := func(t *testing.T, obu av1.OBU) {
		sh, err := av1.ParseSequenceHeader(obu.Payload)
		require.NoError(t, err)
		cp, err := av1CodecPrivate(sh, obu)
		require.NoError(t, err)
		av1TestCheckCodecPrivate(t, sh, obu.Header, obu.Payload, cp)
	}
	for _, s := range av1TestStreams {
		t.Run(s.name, func(t *testing.T) {
			check(t, av1TestOBUFromHex(t, s.obu))
		})
	}
	profile2Twelve444 := av1TestSeq{profile: 2, width: 64, height: 64, highBitDepth: true, twelveBit: true}
	reduced := av1TestSeq{still: true, reduced: true, width: 64, height: 64}
	for name, seq := range map[string]av1TestSeq{
		"profile 2 12-bit 4:4:4": profile2Twelve444,
		"reduced still picture":  reduced,
	} {
		t.Run(name, func(t *testing.T) {
			check(t, av1.OBU{Header: av1.OBUHeader{Type: av1.OBUSequenceHeader, HeaderSize: 1}, Payload: seq.payload()})
		})
	}
	// ffmpeg keeps the OBU header as found, an extension header included.
	t.Run("extension header", func(t *testing.T) {
		check(t, av1.OBU{
			Header: av1.OBUHeader{
				Type: av1.OBUSequenceHeader, ExtensionFlag: true, TemporalID: 1, SpatialID: 2, HeaderSize: 2,
			},
			Payload: av1TestSeq420(320, 240).payload(),
		})
	})
}

func FuzzAV1CheckSequenceHeader(f *testing.F) {
	for _, s := range av1TestStreams {
		f.Add(av1TestOBUFromHex(f, s.obu).Payload)
	}
	for _, seq := range []av1TestSeq{
		av1TestSeq420(16, 16), av1TestSeq420(16384, 8704), av1TestSeq420(16384+1, 8704+1),
		{profile: 2, width: 64, height: 64, highBitDepth: true, twelveBit: true, subX: 1},
		{still: true, reduced: true, width: 640, height: 360, mono: true},
		{width: 1280, height: 720, superres: true, srgb: true},
		{reduced: true, width: 640, height: 360},
		{width: 640, height: 360, identity: true},
		{width: 640, height: 360, timing: &av1TestTiming{
			displayTick: 1, timeScale: 90000, equalInterval: true, ticksMinus1: 1<<32 - 2,
		}},
		{width: 640, height: 360, timing: &av1TestTiming{
			displayTick: 1, timeScale: 90000, equalInterval: true, ticksMinus1: 1<<32 - 1,
		}},
		{width: 640, height: 360, timing: &av1TestTiming{timeScale: 90000}},
		{width: 640, height: 360, opIdcs: []uint16{0x103, 0x101, 0x103}},
		{width: 640, height: 360, opIdcs: []uint16{0x103, 0x001, 0x100}},
	} {
		f.Add(seq.payload())
	}
	f.Fuzz(func(t *testing.T, payload []byte) {
		sh, err := av1CheckSequenceHeader(payload)
		if err != nil {
			assert.Nil(t, sh)
			switch kind := refusedKeyFrame(err); kind {
			case nil:
				assert.Equal(t, types.DiscardMalformed, discardReason(err), "%v", err)
			default:
				assert.Contains(t, []error{errPixelFormat, errUnsupportedFrame, errOversizedKeyFrame}, kind, "%v", err)
			}

			return
		}
		assert.Zero(t, sh.SeqProfile)
		assert.False(t, sh.ReducedStillPictureHeader && !sh.StillPicture)
		assert.LessOrEqual(t, sh.NumTicksPerPictureMinus1, uint64(1<<32-2))
		for _, idc := range sh.OperatingPointIdc {
			temporal, spatial := idc&0xff, idc>>8
			assert.Equal(t, temporal == 0, spatial == 0, "operating_point_idc %#x", idc)
		}
		assert.Contains(t, []byte{8, 10}, sh.BitDepth)
		assert.EqualValues(t, 1, sh.SubsamplingX)
		assert.EqualValues(t, 1, sh.SubsamplingY)
		w, h := int(sh.Width()), int(sh.Height())
		assert.GreaterOrEqual(t, min(w, h), 16)
		assert.LessOrEqual(t, w, 16384)
		assert.LessOrEqual(t, h, 8704)

		header := av1.OBUHeader{Type: av1.OBUSequenceHeader, HeaderSize: 1}
		cp, err := av1CodecPrivate(sh, av1.OBU{Header: header, Payload: payload})
		require.NoError(t, err)
		av1TestCheckCodecPrivate(t, sh, header, payload, cp)
	})
}
