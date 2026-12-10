package recorder

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/Eyevinn/mp4ff/av1"
)

// Limits on a picture's size. The largest are those of AV1's highest
// defined level, 6.x (Annex A.3: MaxHSize and MaxVSize). The level a stream
// declares is not used: the AV1 RTP spec lets a sender declare one its
// stream does not keep to (section 5).
const (
	// Annex A.3 asks for at least this much a side at every defined level.
	// VP9 and H.264 key frames have the same limit.
	av1MinSize   = 16
	av1MaxWidth  = 16384
	av1MaxHeight = 8704
)

// av1CheckSequenceHeader parses the payload of a sequence header OBU (AV1
// spec 5.5). It returns an error unless the recorder writes the stream the
// header describes. That is profile 0 at 8 or 10 bits, 4:2:0 or monochrome,
// with a maximum frame size within the limits above. Still pictures,
// reduced still picture headers and superres are written.
//
// Trailing bits are not checked, since mp4ff does not report where the
// header ends.
func av1CheckSequenceHeader(payload []byte) (*av1.SequenceHeader, error) {
	sh, err := av1.ParseSequenceHeader(payload)
	if err != nil {
		return nil, fmt.Errorf("sequence header: %w", err)
	}
	// mp4ff accepts these headers, so they are checked here:
	// - a reserved profile, 4:4:4 under profile 0, or a reduced still
	//   picture header without still_picture (section 6.4.1). The profile 0
	//   case reads the subsampling alone, since color_config sets 4:2:0
	//   subsampling for monochrome (section 5.5.2).
	// - an operating_point_idc with only temporal or only spatial layers.
	//   The AV1 spec has no rule on it, but dav1d, ffmpeg's default AV1
	//   decoder, refuses it.
	// - num_ticks_per_picture_minus_1 above 2^32 - 2 (section 6.4.3).
	// dav1d plays streams with other values that the AV1 spec forbids, so
	// these are not checked:
	// - a repeated operating_point_idc (section 6.4.1).
	// - identity matrix coefficients without 4:4:4 (section 6.4.2).
	// - a zero num_units_in_display_tick, time_scale or
	//   num_units_in_decoding_tick (sections 6.4.3 and 6.4.4).
	switch {
	case sh.SeqProfile > 2:
		return nil, fmt.Errorf("sequence header: seq_profile %d is reserved", sh.SeqProfile)
	case sh.SeqProfile == 0 && (sh.SubsamplingX != 1 || sh.SubsamplingY != 1):
		return nil, errors.New("sequence header: 4:4:4 under seq_profile 0")
	case sh.ReducedStillPictureHeader && !sh.StillPicture:
		return nil, errors.New("sequence header: reduced_still_picture_header without still_picture")
	case slices.ContainsFunc(sh.OperatingPointIdc, av1HalfIdc):
		return nil, errors.New("sequence header: operating_point_idc with only temporal or only spatial layers")
	case sh.EqualPictureInterval && sh.NumTicksPerPictureMinus1 > 1<<32-2:
		return nil, errors.New("sequence header: num_ticks_per_picture_minus_1 out of range")
	case sh.SeqProfile != 0:
		// LiveKit offers AV1 with no fmtp, and a missing profile
		// parameter means profile 0 (AV1 RTP spec, section 7.2). A
		// publisher that sends another profile breaks that offer.
		return nil, fmt.Errorf("%w: seq_profile %d", errPixelFormat, sh.SeqProfile)
	}
	// Level 6.x also limits the pixels (MaxPicSize), but only frames are
	// held to that. SVT-AV1 states 16384x8704 in streams with switch frames.
	switch w, h := sh.Width(), sh.Height(); {
	case min(w, h) < av1MinSize:
		return nil, fmt.Errorf("%w: %dx%d", errUnsupportedFrame, w, h)
	case w > av1MaxWidth || h > av1MaxHeight:
		return nil, fmt.Errorf("%w: %dx%d", errOversizedKeyFrame, w, h)
	}

	return sh, nil
}

// av1HalfIdc reports whether idc, an operating_point_idc, names only temporal
// layers (bits 0 to 7) or only spatial layers (bits 8 to 11).
func av1HalfIdc(idc uint16) bool {
	return (idc&0xff == 0) != (idc&0xf00 == 0)
}

// av1CodecPrivate returns the CodecPrivate for the sequence header OBU seq,
// whose parsed payload is sh. It is the av1C record (AV1 ISOBMFF binding,
// section 2.3), followed by seq with obu_size, as ffmpeg's Matroska muxer
// writes it.
func av1CodecPrivate(sh *av1.SequenceHeader, seq av1.OBU) ([]byte, error) {
	rec := av1.CodecConfRecFromSequenceHeader(sh, seq.Encode())
	var b bytes.Buffer
	if err := rec.Encode(&b); err != nil {
		return nil, fmt.Errorf("av1C: %w", err)
	}

	return b.Bytes(), nil
}
