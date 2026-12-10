package corpus

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustHex(t testing.TB, s string) []byte {
	t.Helper()

	b, err := hex.DecodeString(s)
	require.NoError(t, err)

	return b
}

// Sequence headers Chrome sent, OBU header first (camera in L3T3_KEY, BBB's
// medium camera, L1T3 cameras, screen shares).
const (
	chromeAV1SeqL3T3       = "080087072b8195c04a60e530329809441ca20651012d4cffb3c01a0080"
	chromeAV1SeqMedium     = "08005307218190c04820e4103208092627fef8034010"
	chromeAV1SeqL1T3Small  = "08002107088184404311bfa7803401"
	chromeAV1SeqL1T3       = "080021072081904049313ff7c01a0080"
	chromeAV1SeqScreen1080 = "080021074040d010142abbfc37406802"
	chromeAV1SeqScreen1440 = "080021076040d810162ea7fecfa03401"
)

// The start of frame OBUs Chrome sent in L3T3_KEY, OBU header first.
const (
	chromeAV1KeyS0      = "3400124fcb3827f8167b43a00618"
	chromeAV1InterS1    = "340831e0400000009fd67827f816781a1b702db6db45"
	chromeAV1InterS2    = "341030e08492492686d005d75d71"
	chromeAV1InterS1Ref = "34283102049249c1a1280071c71c"
	chromeAV1FoundRef   = "34483500049249c3425000e38e388000200000cd055b91"
)

// av1OBUNames are the short names the .want files use.
var av1OBUNames = map[int]string{
	AV1OBUSequenceHeader: "SEQ", AV1OBUTemporalDelimiter: "TD", AV1OBUFrameHeader: "FH", AV1OBUTileGroup: "TG",
	AV1OBUMetadata: "META", AV1OBUFrame: "FRAME", AV1OBURedundantFrameHeader: "RFH", AV1OBUTileList: "TL",
	AV1OBUPadding: "PAD",
}

func b2i(b bool) int {
	if b {
		return 1
	}

	return 0
}

// av1SeqLine prints s as the .want files do.
func av1SeqLine(s AV1SequenceHeader) string {
	model := "-"
	if s.DecoderModelInfoPresent {
		model = fmt.Sprintf("%d:%d:%d", s.BufferDelayLen, s.BufferRemovalTimeLen, s.FramePresentationTimeLen)
	}
	var ops []string
	for _, op := range s.OperatingPoints {
		delay := 0
		if op.InitialDisplayDelayPresent {
			delay = op.InitialDisplayDelayMinus1 + 1
		}
		ops = append(ops, fmt.Sprintf("%d:%d:%d:%d:%d", op.IDC, op.SeqLevelIdx, op.SeqTier,
			b2i(op.DecoderModelPresent), delay))
	}
	ids := "-"
	if s.FrameIDNumbersPresent {
		ids = fmt.Sprintf("%d:%d", s.DeltaFrameIDLen, s.AdditionalFrameIDLen)
	}

	return fmt.Sprintf("profile=%d still=%d reduced=%d timing=%d equal=%d model=%s ops=%s wbits=%d hbits=%d "+
		"max=%dx%d ids=%s sb128=%d order=%d sct=%d imv=%d superres=%d depth=%d mono=%d sub=%d,%d csp=%d "+
		"color=%d/%d/%d range=%d sepuv=%d grain=%d bits=%d",
		s.SeqProfile, b2i(s.StillPicture), b2i(s.ReducedStillPictureHeader), b2i(s.TimingInfoPresent),
		b2i(s.EqualPictureInterval), model, strings.Join(ops, ","), s.FrameWidthBits, s.FrameHeightBits,
		s.MaxFrameWidth, s.MaxFrameHeight, ids, b2i(s.Use128x128Superblock), s.OrderHintBits,
		s.SeqForceScreenContentTools, s.SeqForceIntegerMV, b2i(s.EnableSuperres), s.BitDepth, b2i(s.MonoChrome),
		s.SubsamplingX, s.SubsamplingY, s.ChromaSamplePosition, s.ColorPrimaries, s.TransferCharacteristics,
		s.MatrixCoefficients, s.ColorRange, b2i(s.SeparateUVDeltaQ), b2i(s.FilmGrainParamsPresent), s.Bits)
}

// av1FrameLine prints h as the .want files do.
func av1FrameLine(h AV1FrameHeader, s AV1SequenceHeader) string {
	if h.ShowExistingFrame {
		return fmt.Sprintf("existing=%d bits=%d", h.FrameToShowMapIdx, h.Bits)
	}
	size, coded, render := "ref", "ref", "ref"
	if h.FoundRef < 0 {
		size = fmt.Sprintf("%dx%d", h.UpscaledWidth, h.FrameHeight)
		coded = fmt.Sprint(h.FrameWidth)
		render = fmt.Sprintf("%dx%d", h.RenderWidth, h.RenderHeight)
	}
	id := "-"
	if s.FrameIDNumbersPresent {
		id = fmt.Sprint(h.CurrentFrameID)
	}

	return fmt.Sprintf("type=%d show=%d showable=%d er=%d override=%d refresh=%d short=%d foundref=%d size=%s "+
		"coded=%s denom=%d render=%s id=%s intrabc=%d bits=%d",
		h.FrameType, b2i(h.ShowFrame), b2i(h.ShowableFrame), b2i(h.ErrorResilientMode), b2i(h.FrameSizeOverride),
		h.RefreshFrameFlags, b2i(h.FrameRefsShortSignaling), h.FoundRef, size, coded, h.SuperresDenom, render, id,
		b2i(h.AllowIntrabc), h.Bits)
}

// av1Units reads the temporal units of a testdata IVF.
func av1Units(t *testing.T, name string) [][]byte {
	t.Helper()

	file, err := os.Open(filepath.Join("testdata", "av1", name))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	r, _, err := ivfreader.NewWith(file)
	require.NoError(t, err)

	var units [][]byte
	for {
		data, _, err := r.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return units
		}
		require.NoError(t, err)
		units = append(units, data)
	}
}

// The streams in testdata/av1 are from the encoders of ffmpeg 6.1.1 (libaom
// 3.8.2, SVT-AV1 1.7.0, rav1e 0.7.1), on a 64x64 test source (160x120 for
// svt-resize):
//
//	ffmpeg -f lavfi -i testsrc2=s=64x64:r=30:d=2 -frames:v <n> <options> -f ivf <name>.ivf
//
// libaom runs with -c:v libaom-av1 -threads 1 -row-mt 0. Good usage adds
// -usage good -cpu-used 6 -b:v 100k. Realtime usage adds -usage realtime
// -cpu-used 8 -lag-in-frames 0 -b:v 100k. Each row gives <name>, <n> and
// the options:
//
//	libaom-still            1, -usage good -cpu-used 6 -crf 30 -still-picture 1
//	libaom-altref           12, good, -lag-in-frames 35 -auto-alt-ref 1 -g 300
//	libaom-error-resilient  6, realtime, -g 60 -error-resilience default
//	libaom-decoder-model    6, realtime, -g 60 -aom-params timing-info=model
//	libaom-<pixel format>   1, realtime, -pix_fmt <pixel format>
//	libaom-srgb             1, realtime, -pix_fmt gbrp -colorspace rgb -color_primaries bt709 -color_trc iec61966-2-1
//	rav1e-switch            10, -c:v librav1e -speed 10 -qp 120 -g 60 -rav1e-params switch_frame_interval=4:low_latency=true
//	svt-intra-only          20, -c:v libsvtav1 -preset 10 -crf 40 -g 8 -svtav1-params irefresh-type=1:lp=1
//	svt-superres            6, -c:v libsvtav1 -preset 10 -crf 40 -g 60 -svtav1-params lp=1:superres-mode=1:superres-denom=16:superres-kf-denom=16
//	svt-resize              16, -c:v libsvtav1 -preset 10 -crf 40 -g 60 -svtav1-params lp=1:resize-mode=2
//
// Each <name>.want has a line per OBU, which testdata/av1/golden.py writes
// from what ffmpeg's trace_headers bitstream filter prints. golden.py holds
// the commands and says what a line holds. bits is the header's Bits. A frame
// that takes its size from a reference has no size in the line.
func TestParseAV1MatchesFFmpeg(t *testing.T) {
	names, err := filepath.Glob(filepath.Join("testdata", "av1", "*.want"))
	require.NoError(t, err)
	require.Len(t, names, 14)

	for _, name := range names {
		base := strings.TrimSuffix(filepath.Base(name), ".want")
		t.Run(base, func(t *testing.T) {
			file, err := os.Open(name)
			require.NoError(t, err)
			defer func() { _ = file.Close() }()
			var want []string
			for sc := bufio.NewScanner(file); sc.Scan(); {
				want = append(want, sc.Text())
			}

			var got []string
			var seq AV1SequenceHeader
			for u, unit := range av1Units(t, base+".ivf") {
				obus, err := SplitAV1OBUs(unit)
				require.NoError(t, err, "unit %d", u)
				for i, o := range obus {
					line := fmt.Sprintf("unit %d obu %d %s", u, i, av1OBUNames[o.Type])
					if o.Extension {
						line += fmt.Sprintf(" tid=%d sid=%d", o.TemporalID, o.SpatialID)
					}
					switch o.Type {
					case AV1OBUSequenceHeader:
						seq, err = ParseAV1SequenceHeader(o.Payload)
						require.NoError(t, err, line)
						line += " " + av1SeqLine(seq)
					case AV1OBUFrameHeader, AV1OBUFrame:
						h, err := ParseAV1FrameHeader(o.Payload, seq, o.TemporalID, o.SpatialID)
						require.NoError(t, err, line)
						line += " " + av1FrameLine(h, seq)
					}
					got = append(got, line)
				}
			}
			assert.Equal(t, want, got)
		})
	}
}

// The values are those ffmpeg's trace_headers reads from the same bytes.
func TestParseAV1SequenceHeader(t *testing.T) {
	const l3t3Ops = "1799:5:0:0:0,1795:5:0:0:0,1793:5:0:0:0,775:5:0:0:0,771:5:0:0:0,769:5:0:0:0," +
		"263:5:0:0:0,259:5:0:0:0,257:5:0:0:0"
	const rest = "ids=- sb128=%d order=0 sct=2 imv=2 superres=0 depth=8 mono=0 sub=1,1 csp=0 color=2/2/2 range=0 " +
		"sepuv=0 grain=0 bits=%d"
	for _, c := range []struct {
		name, obu, want string
	}{
		{"L3T3_KEY", chromeAV1SeqL3T3, "ops=" + l3t3Ops + " wbits=11 hbits=10 max=1280x720 " + fmt.Sprintf(rest, 0, 216)},
		{"BBB medium", chromeAV1SeqMedium, "ops=775:4:0:0:0,771:4:0:0:0,769:4:0:0:0,263:4:0:0:0,259:4:0:0:0," +
			"257:4:0:0:0 wbits=10 hbits=9 max=640x480 " + fmt.Sprintf(rest, 0, 163)},
		{"L1T3 448x336", chromeAV1SeqL1T3Small, "ops=263:1:0:0:0,259:1:0:0:0,257:1:0:0:0 wbits=9 hbits=9 max=448x336 " +
			fmt.Sprintf(rest, 0, 111)},
		{"L1T3 640x480", chromeAV1SeqL1T3, "ops=263:4:0:0:0,259:4:0:0:0,257:4:0:0:0 wbits=10 hbits=9 max=640x480 " +
			fmt.Sprintf(rest, 0, 112)},
		{"a screen share at level 4.0", chromeAV1SeqScreen1080, "ops=263:8:0:0:0,259:8:0:0:0,257:8:0:0:0 wbits=11 " +
			"hbits=11 max=1920x1080 " + fmt.Sprintf(rest, 1, 118)},
		{"a screen share at level 5.0", chromeAV1SeqScreen1440, "ops=263:12:0:0:0,259:12:0:0:0,257:12:0:0:0 " +
			"wbits=12 hbits=11 max=2560x1440 " + fmt.Sprintf(rest, 1, 119)},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, err := ParseAV1OBU(mustHex(t, c.obu))
			require.NoError(t, err)
			require.Equal(t, AV1OBUSequenceHeader, o.Type)

			s, err := ParseAV1SequenceHeader(o.Payload)
			require.NoError(t, err)
			assert.Equal(t, "profile=0 still=0 reduced=0 timing=0 equal=0 model=- "+c.want, av1SeqLine(s))
			assert.True(t, s.EnableCdef)
			assert.False(t, s.EnableRestoration)
			for _, op := range s.OperatingPoints {
				assert.Equal(t, 9, op.InitialDisplayDelayMinus1, "BUFFER_POOL_MAX_SIZE - 1 when not signaled")
			}

			for n := range (s.Bits + 7) / 8 {
				_, err := ParseAV1SequenceHeader(o.Payload[:n])
				assert.ErrorIs(t, err, errAV1HeaderCut, "%d of %d bytes", n, len(o.Payload))
			}
		})
	}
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

func chromeAV1Seq(t testing.TB) AV1SequenceHeader {
	t.Helper()

	o, err := ParseAV1OBU(mustHex(t, chromeAV1SeqL3T3))
	require.NoError(t, err)
	s, err := ParseAV1SequenceHeader(o.Payload)
	require.NoError(t, err)

	return s
}

// writeAV1SequenceHeader writes Chrome's header back byte for byte, and
// every testdata header as it reads.
func TestWriteAV1SequenceHeader(t *testing.T) {
	o, err := ParseAV1OBU(mustHex(t, chromeAV1SeqL3T3))
	require.NoError(t, err)
	assert.Equal(t, o.Payload, writeAV1SequenceHeader(chromeAV1Seq(t)))

	names, err := filepath.Glob(filepath.Join("testdata", "av1", "*.ivf"))
	require.NoError(t, err)
	for _, name := range names {
		obus, err := SplitAV1OBUs(av1Units(t, filepath.Base(name))[0])
		require.NoError(t, err)
		require.Equal(t, AV1OBUSequenceHeader, obus[1].Type, name)
		s, err := ParseAV1SequenceHeader(obus[1].Payload)
		require.NoError(t, err)
		got, err := ParseAV1SequenceHeader(writeAV1SequenceHeader(s))
		require.NoError(t, err)
		assert.Equal(t, s, got, name)
	}
}

func TestParseAV1SequenceHeaderSyntax(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(*AV1SequenceHeader)
		want   string // empty when the header parses
	}{
		{"profile 2", func(s *AV1SequenceHeader) { s.SeqProfile = 2; s.SubsamplingY = 0 }, ""},
		{"a reserved profile", func(s *AV1SequenceHeader) { s.SeqProfile = 3 }, "reserved seq_profile 3"},
		{"4:4:4 in profile 0", func(s *AV1SequenceHeader) {
			s.ColorDescriptionPresent = true
			s.ColorPrimaries, s.TransferCharacteristics, s.MatrixCoefficients = 1, 13, 0
		}, "profile 0 at 8 bits with 4:4:4"},
		{"4:4:4 in profile 2 at 12 bits", func(s *AV1SequenceHeader) {
			s.SeqProfile, s.BitDepth, s.SubsamplingX, s.SubsamplingY = 2, 12, 0, 0
		}, ""},
		{"4:4:4 in profile 2 at 10 bits", func(s *AV1SequenceHeader) {
			s.SeqProfile, s.BitDepth = 2, 10
			s.ColorDescriptionPresent = true
			s.ColorPrimaries, s.TransferCharacteristics, s.MatrixCoefficients = 1, 13, 0
		}, "profile 2 at 10 bits with 4:4:4"},
		{"4:4:4 in profile 2 at 8 bits", func(s *AV1SequenceHeader) {
			s.SeqProfile = 2
			s.ColorDescriptionPresent = true
			s.ColorPrimaries, s.TransferCharacteristics, s.MatrixCoefficients = 1, 13, 0
		}, "profile 2 at 8 bits with 4:4:4"},
		{"MC_IDENTITY with 4:4:4", func(s *AV1SequenceHeader) {
			s.SeqProfile, s.SubsamplingX, s.SubsamplingY = 1, 0, 0
			s.ColorDescriptionPresent, s.MatrixCoefficients = true, 0
		}, ""},
		{"MC_IDENTITY with 4:2:0", func(s *AV1SequenceHeader) {
			s.ColorDescriptionPresent, s.MatrixCoefficients = true, 0
		}, ""},
		{"MC_IDENTITY with 4:2:2", func(s *AV1SequenceHeader) {
			s.SeqProfile, s.SubsamplingY = 2, 0
			s.ColorDescriptionPresent, s.MatrixCoefficients = true, 0
		}, ""},
		{"MC_IDENTITY in monochrome", func(s *AV1SequenceHeader) {
			s.MonoChrome = true
			s.ColorDescriptionPresent, s.MatrixCoefficients = true, 0
		}, ""},
		{"a reduced still picture header", func(s *AV1SequenceHeader) {
			s.StillPicture, s.ReducedStillPictureHeader = true, true
			s.OperatingPoints = s.OperatingPoints[:1]
		}, ""},
		{"a reduced header of a sequence", func(s *AV1SequenceHeader) {
			s.ReducedStillPictureHeader = true
			s.OperatingPoints = s.OperatingPoints[:1]
		}, "reduced_still_picture_header without still_picture"},
		{"frame ids of 16 bits", func(s *AV1SequenceHeader) {
			s.FrameIDNumbersPresent, s.DeltaFrameIDLen, s.AdditionalFrameIDLen = true, 15, 1
		}, ""},
		{"frame ids of 25 bits", func(s *AV1SequenceHeader) {
			s.FrameIDNumbersPresent, s.DeltaFrameIDLen, s.AdditionalFrameIDLen = true, 17, 8
		}, ""},
		{"level 3.3, without seq_tier", func(s *AV1SequenceHeader) { s.OperatingPoints[0].SeqLevelIdx = 7 }, ""},
		{"level 4.0 in the high tier", func(s *AV1SequenceHeader) {
			s.OperatingPoints[0].SeqLevelIdx, s.OperatingPoints[0].SeqTier = 8, 1
		}, ""},
		{"timing info with an equal picture interval", func(s *AV1SequenceHeader) {
			s.TimingInfoPresent, s.NumUnitsInDisplayTick, s.TimeScale = true, 1, 1
			s.EqualPictureInterval, s.NumTicksPerPictureMinus1 = true, 1<<32-2
		}, ""},
		{"num_ticks_per_picture_minus_1 of 2^32 - 1", func(s *AV1SequenceHeader) {
			s.TimingInfoPresent, s.NumUnitsInDisplayTick, s.TimeScale = true, 1, 1
			s.EqualPictureInterval, s.NumTicksPerPictureMinus1 = true, 1<<32-1
		}, "num_ticks_per_picture_minus_1 of 4294967295"},
		{"a time_scale of 0", func(s *AV1SequenceHeader) {
			s.TimingInfoPresent, s.NumUnitsInDisplayTick = true, 1
		}, ""},
		{"a num_units_in_display_tick of 0", func(s *AV1SequenceHeader) {
			s.TimingInfoPresent, s.TimeScale = true, 1
		}, ""},
		{"a decoder model", func(s *AV1SequenceHeader) {
			s.TimingInfoPresent, s.NumUnitsInDisplayTick, s.TimeScale = true, 1, 1
			s.DecoderModelInfoPresent, s.NumUnitsInDecodingTick = true, 1
			s.BufferDelayLen, s.BufferRemovalTimeLen, s.FramePresentationTimeLen = 10, 6, 7
		}, ""},
		{"a num_units_in_decoding_tick of 0", func(s *AV1SequenceHeader) {
			s.TimingInfoPresent, s.NumUnitsInDisplayTick, s.TimeScale = true, 1, 1
			s.DecoderModelInfoPresent = true
			s.BufferDelayLen, s.BufferRemovalTimeLen, s.FramePresentationTimeLen = 10, 6, 7
		}, ""},
		{"operating points one bit apart", func(s *AV1SequenceHeader) {
			s.OperatingPoints = s.OperatingPoints[:2]
			s.OperatingPoints[0].IDC, s.OperatingPoints[1].IDC = 0x103, 0x101
		}, ""},
		{"two operating points with the same idc", func(s *AV1SequenceHeader) {
			s.OperatingPoints[1].IDC = s.OperatingPoints[0].IDC
		}, ""},
		{"operating points with idc 0", func(s *AV1SequenceHeader) {
			s.OperatingPoints[0].IDC, s.OperatingPoints[8].IDC = 0, 0
		}, ""},
		{"operating points with the last temporal and spatial layers", func(s *AV1SequenceHeader) {
			s.OperatingPoints[0].IDC, s.OperatingPoints[8].IDC = 0x880, 0x880
		}, ""},
		{"a first operating point with temporal layers only", func(s *AV1SequenceHeader) {
			s.OperatingPoints[0].IDC = 0xff
		}, "operating point 0 has operating_point_idc 0xff"},
		{"a last operating point with temporal layers only", func(s *AV1SequenceHeader) {
			s.OperatingPoints[8].IDC = 0x001
		}, "operating point 8 has operating_point_idc 0x1"},
		{"a first operating point with spatial layers only", func(s *AV1SequenceHeader) {
			s.OperatingPoints[0].IDC = 0xf00
		}, "operating point 0 has operating_point_idc 0xf00"},
		{"a last operating point with spatial layers only", func(s *AV1SequenceHeader) {
			s.OperatingPoints[8].IDC = 0x100
		}, "operating point 8 has operating_point_idc 0x100"},
		{"screen content tools off", func(s *AV1SequenceHeader) { s.SeqForceScreenContentTools = 0 }, ""},
		{"screen content tools on, integer MVs chosen per frame", func(s *AV1SequenceHeader) {
			s.SeqForceScreenContentTools = 1
		}, ""},
		{"screen content tools on, integer MVs off", func(s *AV1SequenceHeader) {
			s.SeqForceScreenContentTools, s.SeqForceIntegerMV = 1, 0
		}, ""},
		{"screen content tools on, integer MVs on", func(s *AV1SequenceHeader) {
			s.SeqForceScreenContentTools, s.SeqForceIntegerMV = 1, 1
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := chromeAV1Seq(t)
			c.change(&s)
			b := writeAV1SequenceHeader(s)
			got, err := ParseAV1SequenceHeader(b)
			if c.want != "" {
				assert.ErrorContains(t, err, c.want)

				return
			}
			require.NoError(t, err)
			if s.ReducedStillPictureHeader {
				s.OperatingPoints[0].IDC = 0
				s.FrameIDNumbersPresent, s.EnableOrderHint, s.OrderHintBits = false, false, 0
				s.EnableInterintraCompound, s.EnableMaskedCompound, s.EnableWarpedMotion = false, false, false
				s.EnableDualFilter, s.EnableJntComp, s.EnableRefFrameMVs = false, false, false
				s.SeqForceScreenContentTools, s.SeqForceIntegerMV = 2, 2
			}
			s.Bits = got.Bits
			assert.Equal(t, s, got)
		})
	}
}

// uvlc reads any number of leading zeros, and gives 2^32 - 1 for 32 or more
// (AV1 4.10.3).
func TestAV1UVLC(t *testing.T) {
	for _, c := range []struct {
		zeros int
		value uint64 // the value bits after the leading zeros and the 1
		want  int
	}{
		{0, 0, 0},
		{1, 1, 2},
		{31, 1<<31 - 1, 1<<32 - 2},
		{32, 0, 1<<32 - 1},
		{40, 0, 1<<32 - 1},
	} {
		var w bitWriter
		w.u(c.zeros, 0)
		w.u(1, 1)
		bits := 0
		if c.zeros < 32 {
			bits = c.zeros
		}
		w.u(bits, c.value)
		w.u(8, 0xa5)
		r := av1BitReader{b: w.b}
		assert.Equal(t, c.want, r.uvlc(), "%d zeros", c.zeros)
		assert.Equal(t, c.zeros+1+bits, r.pos, "%d zeros", c.zeros)
		assert.Equal(t, 0xa5, r.f(8), "%d zeros", c.zeros)
		assert.False(t, r.cut, "%d zeros", c.zeros)
	}

	r := av1BitReader{b: []byte{0, 0}}
	r.uvlc()
	assert.True(t, r.cut)
}

func TestParseAV1FrameHeader(t *testing.T) {
	s := chromeAV1Seq(t)
	for _, c := range []struct {
		name, obu, want string
	}{
		{"a Chrome key frame", chromeAV1KeyS0, "type=0 show=1 showable=0 er=1 override=1 refresh=255 short=0 " +
			"foundref=-1 size=320x180 coded=320 denom=8 render=1280x720 id=- intrabc=0 bits=61"},
		{"a size and a render size", chromeAV1InterS1, "type=1 show=1 showable=1 er=0 override=1 refresh=2 " +
			"short=0 foundref=-1 size=640x360 coded=640 denom=8 render=1280x720 id=- intrabc=0 bits=101"},
		{"the sequence header's size", chromeAV1InterS2, "type=1 show=1 showable=1 er=0 override=0 refresh=4 " +
			"short=0 foundref=-1 size=1280x720 coded=1280 denom=8 render=1280x720 id=- intrabc=0 bits=41"},
		{"the size of a reference", chromeAV1InterS1Ref, "type=1 show=1 showable=1 er=0 override=1 refresh=16 " +
			"short=0 foundref=0 size=ref coded=ref denom=8 render=ref id=- intrabc=0 bits=41"},
		{"the size of a reference in temporal layer 2", chromeAV1FoundRef, "type=1 show=1 showable=1 er=0 " +
			"override=1 refresh=0 short=0 foundref=0 size=ref coded=ref denom=8 render=ref id=- intrabc=0 bits=41"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, err := ParseAV1OBU(mustHex(t, c.obu))
			require.NoError(t, err)
			require.Equal(t, AV1OBUFrame, o.Type)

			h, err := ParseAV1FrameHeader(o.Payload, s, o.TemporalID, o.SpatialID)
			require.NoError(t, err)
			assert.Equal(t, c.want, av1FrameLine(h, s))

			for n := range (h.Bits + 7) / 8 {
				_, err := ParseAV1FrameHeader(o.Payload[:n], s, o.TemporalID, o.SpatialID)
				assert.ErrorIs(t, err, errAV1HeaderCut, "%d of %d bytes", n, len(o.Payload))
			}
		})
	}
}

// Rows the encoders do not make: each header is written bit by bit.
func TestParseAV1FrameHeaderSyntax(t *testing.T) {
	seq := chromeAV1Seq(t) // no order hint, screen content tools chosen per frame
	ids := seq
	ids.FrameIDNumbersPresent, ids.DeltaFrameIDLen, ids.AdditionalFrameIDLen = true, 5, 3
	ids.EnableOrderHint, ids.OrderHintBits = true, 4
	model := seq
	model.TimingInfoPresent, model.DecoderModelInfoPresent = true, true
	model.BufferDelayLen, model.BufferRemovalTimeLen, model.FramePresentationTimeLen = 10, 6, 7
	for i := range model.OperatingPoints {
		model.OperatingPoints[i].DecoderModelPresent = i%2 == 0
	}
	equal := model // its frames have no frame_presentation_time
	equal.EqualPictureInterval = true
	superres := seq
	superres.EnableSuperres = true
	screen := seq
	screen.SeqForceScreenContentTools, screen.SeqForceIntegerMV = 1, 1
	screenIMV := screen
	screenIMV.SeqForceIntegerMV = 2
	noScreen := seq
	noScreen.SeqForceScreenContentTools = 0
	hints := seq
	hints.EnableOrderHint, hints.OrderHintBits = true, 4

	for _, c := range []struct {
		name  string
		s     AV1SequenceHeader
		tid   int
		sid   int
		write func(w *bitWriter)
		want  string // av1FrameLine, or the error
	}{
		{"short signaling with frame ids", ids, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1, 0b0_01_1_0) // show_existing_frame, INTER_FRAME, show_frame, error_resilient_mode
			w.u(2, 0)                // disable_cdf_update, allow_screen_content_tools
			w.u(8, 0x5a)             // current_frame_id
			w.u(1, 0)                // frame_size_override_flag
			w.u(4, 3)                // order_hint
			w.u(3, 0)                // primary_ref_frame
			w.u(8, 0x10)             // refresh_frame_flags
			w.u(1, 1)                // frame_refs_short_signaling
			w.u(6, 0b001_010)        // last_frame_idx, gold_frame_idx
			for range 7 {
				w.u(5, 1) // delta_frame_id_minus_1
			}
			w.u(1, 0) // render_and_frame_size_different
		}, "type=1 show=1 showable=1 er=0 override=0 refresh=16 short=1 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=90 intrabc=0 bits=74"},
		{"show_existing_frame with frame ids and a decoder model", func() AV1SequenceHeader {
			s := model
			s.FrameIDNumbersPresent, s.DeltaFrameIDLen, s.AdditionalFrameIDLen = true, 5, 3

			return s
		}(), 0, 0, func(w *bitWriter) {
			w.u(1+3, 0b1_101) // show_existing_frame, frame_to_show_map_idx
			w.u(7, 0)         // frame_presentation_time
			w.u(8, 0xff)      // display_frame_id
		}, "existing=5 bits=19"},
		{"buffer removal times for operating points with the frame's layers", model, 1, 1, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1) // show_existing_frame, KEY_FRAME, show_frame
			w.u(7, 0)            // frame_presentation_time
			w.u(3, 0b0_00)       // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
			w.u(1, 1)            // buffer_removal_time_present_flag
			// Operating points 0, 2, 4, 6 and 8 have a decoder model. Of
			// them, 0 (0x707) and 4 (0x303) decode temporal layer 1 of
			// spatial layer 1.
			w.u(2*6, 0)
			w.u(1, 0) // render_and_frame_size_different
		}, "type=0 show=1 showable=0 er=1 override=0 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=28"},
		{"a shown frame with equal_picture_interval", equal, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1) // show_existing_frame, KEY_FRAME, show_frame
			w.u(3, 0)            // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
			w.u(1, 0)            // buffer_removal_time_present_flag
			w.u(1, 0)            // render_and_frame_size_different
		}, "type=0 show=1 showable=0 er=1 override=0 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=9"},
		{"show_existing_frame with equal_picture_interval", equal, 0, 0, func(w *bitWriter) {
			w.u(1+3, 0b1_101) // show_existing_frame, frame_to_show_map_idx
		}, "existing=5 bits=4"},
		{"superres on an intra-only frame", superres, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1+1, 0b0_10_0_1_0) // INTRA_ONLY_FRAME, hidden, showable, not error resilient
			w.u(2, 0b0_1)                // disable_cdf_update, allow_screen_content_tools
			w.u(1, 0)                    // force_integer_mv
			w.u(1, 1)                    // frame_size_override_flag
			w.u(8, 0x01)                 // refresh_frame_flags
			w.u(11, 639)                 // frame_width_minus_1
			w.u(10, 359)                 // frame_height_minus_1
			w.u(1+3, 0b1_000)            // use_superres, coded_denom
			w.u(1, 0)                    // render_and_frame_size_different; no allow_intrabc
		}, "type=2 show=0 showable=1 er=0 override=1 refresh=1 short=0 foundref=-1 size=640x360 coded=569 denom=9 " +
			"render=640x360 id=- intrabc=0 bits=44"},
		{"superres on a frame with the size of a reference", superres, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1, 0b0_01_1_0) // INTER_FRAME, shown, not error resilient
			w.u(2, 0)                // disable_cdf_update, allow_screen_content_tools
			w.u(1, 1)                // frame_size_override_flag
			w.u(3, 0)                // primary_ref_frame
			w.u(8, 0)                // refresh_frame_flags
			w.u(21, 0)               // ref_frame_idx
			w.u(3, 0b001)            // found_ref
			w.u(1+3, 0b1_000)        // use_superres, coded_denom
		}, "type=1 show=1 showable=1 er=0 override=1 refresh=0 short=0 foundref=2 size=ref coded=ref denom=9 " +
			"render=ref id=- intrabc=0 bits=47"},
		{"a switch frame", seq, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_11_1) // SWITCH_FRAME, shown
			w.u(2, 0)            // disable_cdf_update, allow_screen_content_tools
			w.u(21, 0)           // ref_frame_idx
			w.u(11, 1279)        // frame_width_minus_1
			w.u(10, 719)         // frame_height_minus_1
			w.u(1, 0)            // render_and_frame_size_different
		}, "type=3 show=1 showable=1 er=1 override=1 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=49"},
		{"error resilient with order hints", ids, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1, 0b0_01_1_1) // INTER_FRAME, shown, error_resilient_mode
			w.u(2, 0)                // disable_cdf_update, allow_screen_content_tools
			w.u(8, 0x5a)             // current_frame_id
			w.u(1, 0)                // frame_size_override_flag
			w.u(4, 3)                // order_hint
			w.u(8, 0x10)             // refresh_frame_flags
			w.u(8*4, 0)              // ref_order_hint
			w.u(1, 0)                // frame_refs_short_signaling
			for i := range 7 {
				w.u(3, uint64(i)) // ref_frame_idx
				w.u(5, 1)         // delta_frame_id_minus_1
			}
			w.u(1, 1) // render_and_frame_size_different
			w.u(32, 0x00ff00ff)
		}, "type=1 show=1 showable=1 er=1 override=0 refresh=16 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=256x256 id=90 intrabc=0 bits=150"},
		{"a hidden intra-only frame, error resilient, with order hints", hints, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1+1, 0b0_10_0_1_1) // INTRA_ONLY_FRAME, hidden, showable, error_resilient_mode
			w.u(3, 0)                    // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
			w.u(4, 5)                    // order_hint
			w.u(8, 0x01)                 // refresh_frame_flags
			w.u(8*4, 0)                  // ref_order_hint, as the frame keeps a slot
			w.u(1, 0)                    // render_and_frame_size_different
		}, "type=2 show=0 showable=1 er=1 override=0 refresh=1 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=54"},
		{"a hidden frame under a decoder model", model, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1+1, 0b0_01_0_1_0) // INTER_FRAME, hidden, showable, not error resilient; no frame_presentation_time
			w.u(3, 0)                    // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
			w.u(3, 0)                    // primary_ref_frame
			w.u(1, 0)                    // buffer_removal_time_present_flag
			w.u(8, 0x02)                 // refresh_frame_flags
			w.u(21, 0)                   // ref_frame_idx
			w.u(1, 0)                    // render_and_frame_size_different
		}, "type=1 show=0 showable=1 er=0 override=0 refresh=2 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=43"},
		{"the sequence header's maximum, stated", seq, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1) // KEY_FRAME, shown
			w.u(3, 0b001)        // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
			w.u(11, 1279)        // frame_width_minus_1
			w.u(10, 719)         // frame_height_minus_1
			w.u(1, 0)            // render_and_frame_size_different
		}, "type=0 show=1 showable=0 er=1 override=1 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=29"},
		{"a width over the sequence header's", seq, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1)
			w.u(3, 0b001)
			w.u(11, 1280)
			w.u(10, 719)
			w.u(1, 0)
		}, "frame size 1281x720 over the sequence header's 1280x720"},
		{"a height over the sequence header's", seq, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1)
			w.u(3, 0b001)
			w.u(11, 1279)
			w.u(10, 720)
			w.u(1, 0)
		}, "frame size 1280x721 over the sequence header's 1280x720"},
		{"screen content tools and integer MVs on", screen, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1, 0b0_01_1_0) // INTER_FRAME, shown, not error resilient
			w.u(2, 0)                // disable_cdf_update, frame_size_override_flag
			w.u(3, 0)                // primary_ref_frame
			w.u(8, 0)                // refresh_frame_flags
			w.u(21, 0)               // ref_frame_idx
			w.u(1, 0)                // render_and_frame_size_different
		}, "type=1 show=1 showable=1 er=0 override=0 refresh=0 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=40"},
		{"screen content tools on, integer MVs chosen per frame", screenIMV, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1, 0b0_01_1_0)
			w.u(1, 0) // disable_cdf_update
			w.u(1, 1) // force_integer_mv
			w.u(1, 0) // frame_size_override_flag
			w.u(3+8+21+1, 0)
		}, "type=1 show=1 showable=1 er=0 override=0 refresh=0 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=41"},
		{"a key frame with screen content tools on", screen, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1) // KEY_FRAME, shown
			w.u(2, 0)            // disable_cdf_update, frame_size_override_flag
			w.u(1, 0)            // render_and_frame_size_different
			w.u(1, 1)            // allow_intrabc
		}, "type=0 show=1 showable=0 er=1 override=0 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=1 bits=8"},
		{"a key frame with screen content tools off", noScreen, 0, 0, func(w *bitWriter) {
			w.u(1+2+1, 0b0_00_1)
			w.u(2, 0) // disable_cdf_update, frame_size_override_flag
			w.u(1, 0) // render_and_frame_size_different
		}, "type=0 show=1 showable=0 er=1 override=0 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=7"},
		{"an intra-only frame that refreshes every slot, with order hints", hints, 0, 0, func(w *bitWriter) {
			w.u(1+2+1+1+1, 0b0_10_0_1_1) // INTRA_ONLY_FRAME, hidden, showable, error_resilient_mode
			w.u(3, 0)                    // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
			w.u(4, 5)                    // order_hint
			w.u(8, 0xff)                 // refresh_frame_flags; no ref_order_hint
			w.u(1, 0)                    // render_and_frame_size_different
		}, "type=2 show=0 showable=1 er=1 override=0 refresh=255 short=0 foundref=-1 size=1280x720 coded=1280 " +
			"denom=8 render=1280x720 id=- intrabc=0 bits=22"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var w bitWriter
			c.write(&w)
			written := w.n
			b := w.fill()
			h, err := ParseAV1FrameHeader(b, c.s, c.tid, c.sid)
			if !strings.Contains(c.want, "=") {
				assert.ErrorContains(t, err, c.want)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, av1FrameLine(h, c.s))
			assert.Equal(t, written, h.Bits, "every bit written is read")

			for n := range (h.Bits + 7) / 8 {
				_, err := ParseAV1FrameHeader(b[:n], c.s, c.tid, c.sid)
				assert.ErrorIs(t, err, errAV1HeaderCut, "%d of %d bytes", n, len(b))
			}
		})
	}
}

func TestParseAV1FrameHeaderKeepsTheReferences(t *testing.T) {
	var w bitWriter
	w.u(1+2+1+1, 0b0_01_1_0) // INTER_FRAME, shown, not error resilient
	w.u(3, 0)                // disable_cdf_update, allow_screen_content_tools, frame_size_override_flag
	w.u(3, 3)                // primary_ref_frame
	w.u(8, 0)                // refresh_frame_flags
	for i := range 7 {
		w.u(3, uint64(7-i)) // ref_frame_idx
	}
	w.u(1, 0) // render_and_frame_size_different
	h, err := ParseAV1FrameHeader(w.fill(), chromeAV1Seq(t), 0, 0)
	require.NoError(t, err)
	assert.Equal(t, [7]int{7, 6, 5, 4, 3, 2, 1}, h.RefFrameIdx)
	assert.Equal(t, 3, h.PrimaryRefFrame)
}

func TestReadAV1Leb128(t *testing.T) {
	for _, c := range []struct {
		name, b string
		v       uint32
		n       int
		err     string
	}{
		{"one byte", "05ff", 5, 1, ""},
		{"two bytes", "ac02", 300, 2, ""},
		{"the most a value may be", "ffffffff0f", 1<<32 - 1, 5, ""},
		{"a value of 2^32", "8080808010", 0, 0, "over 2^32 - 1"},
		{"eight bytes, not minimal", "8180808080808000", 1, 8, ""},
		{"nine bytes", "818080808080808000", 0, 0, "longer than 8 bytes"},
		{"cut", "8080", 0, 0, "cut"},
		{"empty", "", 0, 0, "cut"},
	} {
		v, n, err := readAV1Leb128(mustHex(t, c.b))
		if c.err != "" {
			assert.ErrorContains(t, err, c.err, c.name)

			continue
		}
		require.NoError(t, err, c.name)
		assert.Equal(t, c.v, v, c.name)
		assert.Equal(t, c.n, n, c.name)
	}
}

func TestParseAV1Packet(t *testing.T) {
	for _, c := range []struct {
		name, payload string
		z, y          bool
		w             int
		n             bool
		elements      []string
	}{
		// The first 48 bytes of packets Chrome sent.
		{"a key unit's first packet", "281d080087072b8195c04a60e530329809441ca20651012d4cffb3c01a0080" +
			"3400124fcb3827f8167b43a006186180b2", false, false, 2, true,
			[]string{chromeAV1SeqL3T3, "3400124fcb3827f8167b43a006186180b2"}},
		{"a frame's first fragment", "50340831e0400000009fd67827f816781a1b702db6db452688001000004d02d0",
			false, true, 1, false, []string{"340831e0400000009fd67827f816781a1b702db6db452688001000004d02d0"}},
		{"a middle fragment", "d09fe76affb2208f24afb517f005608d", true, true, 1, false,
			[]string{"9fe76affb2208f24afb517f005608d"}},
		{"a last fragment", "905adea9e05de1b065be671ed0d5716d", true, false, 1, false,
			[]string{"5adea9e05de1b065be671ed0d5716d"}},
		{"a whole frame", "103450340009249203439807fffff8b512000200003302c0", false, false, 1, false,
			[]string{"3450340009249203439807fffff8b512000200003302c0"}},
		// AV1 RTP 4.4 and 4.5 allow these.
		{"W = 0 with four elements", "0001aa02bbbb01cc03dddddd", false, false, 0, false,
			[]string{"aa", "bbbb", "cc", "dddddd"}},
		{"W = 3", "3001aa01bbccdd", false, false, 3, false, []string{"aa", "bb", "ccdd"}},
		{"a length of eight bytes", "008180808080808000aa", false, false, 0, false, []string{"aa"}},
		// AV1 RTP 4.4 does not allow this.
		{"N with Z", "98aabb", true, false, 1, true, []string{"aabb"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := ParseAV1Packet(mustHex(t, c.payload))
			require.NoError(t, err)
			var elements []string
			for _, e := range p.Elements {
				elements = append(elements, hex.EncodeToString(e))
			}
			assert.Equal(t, c.elements, elements)
			assert.Equal(t, [4]any{c.z, c.y, c.w, c.n}, [4]any{p.Z, p.Y, p.W, p.N})
		})
	}

	for _, c := range []struct {
		name, payload, want string
	}{
		{"an empty payload", "", "empty payload"},
		{"no element", "00", "no OBU element"},
		{"an empty element", "0000", "an empty OBU element"},
		{"an empty last element", "2001aa", "an empty OBU element"},
		{"W = 1 alone", "10", "an empty OBU element"},
		{"a length past the packet", "0005aabb", "longer than its packet"},
		{"a length one past the packet", "0003aabb", "longer than its packet"},
		{"a length over the value cap", "008080808010aa", "over 2^32 - 1"},
		{"a length of nine bytes", "00818080808080808000aa", "longer than 8 bytes"},
		{"a length cut", "0080", "cut"},
	} {
		_, err := ParseAV1Packet(mustHex(t, c.payload))
		assert.ErrorContains(t, err, c.want, c.name)
	}
}

func TestParseAV1OBU(t *testing.T) {
	o, err := ParseAV1OBU(mustHex(t, "1e48026677"))
	require.NoError(t, err)
	assert.Equal(t, AV1OBU{
		AV1OBUHeader: AV1OBUHeader{Type: AV1OBUFrameHeader, Extension: true, HasSize: true, TemporalID: 2, SpatialID: 1, Len: 2},
		Payload:      []byte{0x66, 0x77},
	}, o)

	// temporal_id is the top 3 bits of the extension, spatial_id the next 2;
	// the last 3 bits are reserved.
	for _, c := range []struct {
		ext      byte
		tid, sid int
	}{
		{0x20, 1, 0},
		{0x28, 1, 1},
		{0x2f, 1, 1},
		{0x18, 0, 3},
		{0xf8, 7, 3},
		{0x07, 0, 0},
	} {
		h, err := ParseAV1OBUHeader([]byte{0x34, c.ext})
		require.NoError(t, err)
		assert.Equal(t, [2]int{c.tid, c.sid}, [2]int{h.TemporalID, h.SpatialID}, "extension %#02x", c.ext)
	}

	o, err = ParseAV1OBU(mustHex(t, "306677"))
	require.NoError(t, err)
	assert.Equal(t, AV1OBU{AV1OBUHeader: AV1OBUHeader{Type: AV1OBUFrame, Len: 1}, Payload: []byte{0x66, 0x77}}, o)

	for _, c := range []struct {
		name, obu, want string
	}{
		{"empty", "", "cut"},
		{"an extension cut", "34", "cut"},
		{"the forbidden bit", "b06677", "forbidden bit"},
		{"obu_size short of the OBU", "32016677", "obu_size 1 of a 2-byte payload"},
		{"obu_size past the OBU", "32036677", "obu_size 3 of a 2-byte payload"},
		{"obu_size cut", "3280", "cut"},
	} {
		_, err := ParseAV1OBU(mustHex(t, c.obu))
		assert.ErrorContains(t, err, c.want, c.name)
	}
}

func TestSplitAV1OBUs(t *testing.T) {
	obus, err := SplitAV1OBUs(av1Units(t, "libaom-altref.ivf")[1])
	require.NoError(t, err)
	var types []int
	for _, o := range obus {
		types = append(types, o.Type)
		assert.True(t, o.HasSize)
	}
	assert.Equal(t, []int{AV1OBUTemporalDelimiter, AV1OBUFrame, AV1OBUFrame, AV1OBUFrame, AV1OBUFrame}, types)

	// Matroska lets the last OBU of a block go without obu_size.
	obus, err = SplitAV1OBUs(mustHex(t, "0a01aa30bbcc"))
	require.NoError(t, err)
	require.Len(t, obus, 2)
	assert.Equal(t, []byte{0xaa}, obus[0].Payload)
	assert.Equal(t, AV1OBUHeader{Type: AV1OBUFrame, Len: 1}, obus[1].AV1OBUHeader)
	assert.Equal(t, []byte{0xbb, 0xcc}, obus[1].Payload)

	obus, err = SplitAV1OBUs(nil)
	require.NoError(t, err)
	assert.Empty(t, obus)

	for _, c := range []struct {
		name, data, want string
	}{
		{"obu_size past the data", "0a01aa0a05bb", "obu_size 5 past the data"},
		{"the forbidden bit", "0a01aa8a01bb", "forbidden bit"},
		{"obu_size cut", "0a01aa0a", "cut"},
	} {
		_, err := SplitAV1OBUs(mustHex(t, c.data))
		assert.ErrorContains(t, err, c.want, c.name)
	}
}

// av1FuzzSeeds are real packets and headers.
func av1FuzzSeeds(t testing.TB) (packets [][]byte, obus [][]byte) {
	packets = [][]byte{
		mustHex(t, "281d080087072b8195c04a60e530329809441ca20651012d4cffb3c01a00803400124fcb3827f8167b43a006186180b2"),
		mustHex(t, "50340831e0400000009fd67827f816781a1b702db6db452688001000004d02d0"),
		mustHex(t, "d09fe76affb2208f24afb517f005608d"),
		mustHex(t, "0001aa02bbbb01cc03dddddd"),
		mustHex(t, "3001aa01bbccdd"),
	}
	for _, h := range []string{
		chromeAV1SeqL3T3, chromeAV1SeqMedium, chromeAV1SeqScreen1440, chromeAV1KeyS0, chromeAV1InterS1,
		chromeAV1FoundRef,
	} {
		obus = append(obus, mustHex(t, h))
	}

	return packets, obus
}

// FuzzParseAV1Packet runs every reader on what a packet holds. A replayed
// trace reaches them with any payload.
func FuzzParseAV1Packet(f *testing.F) {
	packets, obus := av1FuzzSeeds(f)
	for _, p := range packets {
		f.Add(p)
	}
	for _, o := range obus {
		f.Add(append([]byte{0x10}, o...))
	}
	chromeSeq := chromeAV1Seq(f)

	f.Fuzz(func(t *testing.T, payload []byte) {
		// Each input starts from the same sequence header, so that a
		// failure reproduces from the input alone.
		seq := chromeSeq
		p, err := ParseAV1Packet(payload)
		if err != nil {
			return
		}
		require.NotEmpty(t, p.Elements)
		if p.W != 0 {
			require.Len(t, p.Elements, p.W)
		}
		// The same elements, each with a minimal length field, read back.
		again := []byte{payload[0] &^ 0x30}
		for _, e := range p.Elements {
			require.NotEmpty(t, e)
			again = binary.AppendUvarint(again, uint64(len(e)))
			again = append(again, e...)
		}
		q, err := ParseAV1Packet(again)
		require.NoError(t, err)
		require.Equal(t, p.Elements, q.Elements)

		for i, e := range p.Elements {
			if (i == 0 && p.Z) || (i == len(p.Elements)-1 && p.Y) {
				continue
			}
			o, err := ParseAV1OBU(e)
			if err != nil {
				continue
			}
			switch o.Type {
			case AV1OBUSequenceHeader:
				s, err := ParseAV1SequenceHeader(o.Payload)
				if err == nil {
					require.LessOrEqual(t, s.Bits, 8*len(o.Payload))
					seq = s
				}
			case AV1OBUFrameHeader, AV1OBUFrame:
				checkAV1FrameHeader(t, o.Payload, seq, o.TemporalID, o.SpatialID)
			}
		}
	})
}

// FuzzParseAV1Headers reads a frame header with any sequence header.
func FuzzParseAV1Headers(f *testing.F) {
	_, obus := av1FuzzSeeds(f)
	for _, o := range obus[3:] {
		f.Add(mustHex(f, chromeAV1SeqL3T3)[1:], o[2:], uint8(0x09))
	}
	f.Add(writeAV1SequenceHeader(func() AV1SequenceHeader {
		s := chromeAV1Seq(f)
		s.FrameIDNumbersPresent, s.DeltaFrameIDLen, s.AdditionalFrameIDLen = true, 5, 3
		s.EnableOrderHint, s.OrderHintBits, s.EnableSuperres = true, 4, true

		return s
	}()), []byte{0x31, 0x02, 0x04, 0x92, 0x49, 0xc1, 0xa1, 0x28}, uint8(0))

	f.Fuzz(func(t *testing.T, seqPayload, frame []byte, layers uint8) {
		s, err := ParseAV1SequenceHeader(seqPayload)
		if err != nil {
			return
		}
		require.LessOrEqual(t, s.Bits, 8*len(seqPayload))
		require.NotEmpty(t, s.OperatingPoints)
		checkAV1FrameHeader(t, frame, s, int(layers>>2&7), int(layers&3))
	})
}

// checkAV1FrameHeader reads frame and checks what a header that parses
// states.
func checkAV1FrameHeader(t *testing.T, frame []byte, s AV1SequenceHeader, tid, sid int) {
	t.Helper()

	h, err := ParseAV1FrameHeader(frame, s, tid, sid)
	if err != nil {
		return
	}
	require.LessOrEqual(t, h.Bits, 8*len(frame))
	if h.ShowExistingFrame || h.FoundRef >= 0 {
		return
	}
	require.GreaterOrEqual(t, h.FrameWidth, 1)
	require.GreaterOrEqual(t, h.FrameHeight, 1)
	require.LessOrEqual(t, h.UpscaledWidth, s.MaxFrameWidth)
	require.LessOrEqual(t, h.FrameHeight, s.MaxFrameHeight)
	require.LessOrEqual(t, h.FrameWidth, h.UpscaledWidth)
}
