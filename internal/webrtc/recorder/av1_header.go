package recorder

import (
	"fmt"

	"github.com/Eyevinn/mp4ff/av1"
)

const (
	// av1Select is the value of seq_force_screen_content_tools and
	// seq_force_integer_mv that leaves the choice to each frame header
	// (SELECT_SCREEN_CONTENT_TOOLS and SELECT_INTEGER_MV, AV1 spec 3).
	av1Select = 2
	// av1AllFrames is the refresh_frame_flags value that replaces every
	// reference slot (allFrames, AV1 spec 5.9.2).
	av1AllFrames = 0xff
	// av1MaxSamples limits a frame's pixels (luma samples), as AV1 level 6.x
	// does (MaxPicSize, Annex A.3).
	av1MaxSamples = 35651584
)

// av1FrameHeader holds the fields the recorder needs of a frame's
// uncompressed header (AV1 spec 5.9.2).
type av1FrameHeader struct {
	// showExisting marks a header that only shows an earlier frame. Of the
	// other fields, it sets only shown.
	showExisting bool
	frameType    av1.FrameType
	shown        bool
	// width and height are the frame's size after superres upscaling. They
	// are 0 when the header states no size: it shows an existing frame, or
	// its frame has the size of a reference.
	width, height int
}

// parseAV1FrameHeader reads the frame header that starts the payload of obu,
// an OBU_FRAME_HEADER or OBU_FRAME, up to the frame size. seq is the sequence
// header in force.
//
// It returns an error when the frame's size is over the sequence header's
// maximum, over av1MaxWidth, av1MaxHeight or av1MaxSamples, or under
// av1MinSize. The size of a reference is not checked: the frame that stated
// it was. Superres can narrow the coded width of a frame with that size, to
// half at the least.
//
// The AV1 spec forbids frame ids of more than 16 bits, and an intra-only
// frame that refreshes every slot (section 6.8.2). dav1d plays both, so they
// are accepted.
//
// mp4ff's FrameHeaderDecoder is not used. It can return a wrong size for a
// reference: it does not update its references when show_existing_frame
// shows a key frame. It does not report whether the header stated the size.
func parseAV1FrameHeader(seq *av1.SequenceHeader, obu av1.OBU) (av1FrameHeader, error) {
	idBits := 0
	if seq.FrameIDNumbersPresent {
		idBits = int(seq.AdditionalFrameIDLengthMinus1) + int(seq.DeltaFrameIDLengthMinus2) + 3
	}

	r := &h264BitReader{b: obu.Payload}
	flag := func() bool { return r.bit() == 1 }

	// What a reduced still picture header stands for.
	h := av1FrameHeader{frameType: av1.FrameTypeKey, shown: true}
	if !seq.ReducedStillPictureHeader {
		if flag() { // show_existing_frame
			return av1FrameHeader{showExisting: true, shown: true}, nil
		}
		h.frameType = av1.FrameType(r.bits(2))
		h.shown = flag()
		if !h.shown {
			r.bit() // showable_frame
		} else if seq.DecoderModelInfoPresent && !seq.EqualPictureInterval {
			r.bits(int(seq.FramePresentationTimeLengthMinus1) + 1)
		}
	}
	intra := h.frameType == av1.FrameTypeKey || h.frameType == av1.FrameTypeIntraOnly
	// These frames have error_resilient_mode 1 and refresh every slot,
	// without stating either.
	resets := h.frameType == av1.FrameTypeSwitch || h.frameType == av1.FrameTypeKey && h.shown
	errorResilient := resets || flag()

	r.bit() // disable_cdf_update
	screenContentTools := seq.SeqForceScreenContentTools != 0
	if seq.SeqForceScreenContentTools == av1Select {
		screenContentTools = flag()
	}
	if screenContentTools && seq.SeqForceIntegerMV == av1Select {
		r.bit() // force_integer_mv
	}
	r.bits(idBits) // current_frame_id
	sizeOverride := h.frameType == av1.FrameTypeSwitch || !seq.ReducedStillPictureHeader && flag()
	r.bits(int(seq.OrderHintBits)) // order_hint, 0 bits without order hints
	if !intra && !errorResilient {
		r.bits(3) // primary_ref_frame
	}
	if seq.DecoderModelInfoPresent && flag() { // buffer_removal_time_present_flag
		for op, idc := range seq.OperatingPointIdc {
			inLayers := idc>>obu.Header.TemporalID&1 == 1 && idc>>(obu.Header.SpatialID+8)&1 == 1
			if seq.DecoderModelPresentForOp[op] && (idc == 0 || inLayers) {
				r.bits(int(seq.BufferRemovalTimeLengthMinus1) + 1)
			}
		}
	}
	refresh := uint32(av1AllFrames)
	if !resets {
		refresh = r.bits(8)
	}
	if errorResilient && (!intra || refresh != av1AllFrames) {
		r.bits(8 * int(seq.OrderHintBits)) // ref_order_hint
	}
	if !intra {
		shortSignaling := seq.EnableOrderHint && flag() // frame_refs_short_signaling
		if shortSignaling {
			r.bits(6) // last_frame_idx, gold_frame_idx
		}
		for range 7 {
			if !shortSignaling {
				r.bits(3) // ref_frame_idx
			}
			if seq.FrameIDNumbersPresent {
				r.bits(int(seq.DeltaFrameIDLengthMinus2) + 2) // delta_frame_id_minus_1
			}
		}
		if sizeOverride && !errorResilient {
			for range 7 {
				if flag() { // found_ref
					return h, nil
				}
			}
		}
	}

	width, height := int(seq.Width()), int(seq.Height())
	if sizeOverride {
		width = int(r.bits(int(seq.FrameWidthBitsMinus1)+1)) + 1
		height = int(r.bits(int(seq.FrameHeightBitsMinus1)+1)) + 1
	}
	codedWidth := width
	if seq.EnableSuperres && flag() { // use_superres
		denom := int(r.bits(3)) + 9
		codedWidth = (width*8 + denom/2) / denom
	}
	if r.err != nil {
		return av1FrameHeader{}, fmt.Errorf("frame header: %w", r.err)
	}
	switch {
	case width > int(seq.Width()) || height > int(seq.Height()):
		// Invalid (AV1 spec 6.8.4).
		return av1FrameHeader{}, fmt.Errorf("frame header: %dx%d, over the sequence header's %dx%d",
			width, height, seq.Width(), seq.Height())
	case width > av1MaxWidth || height > av1MaxHeight || width*height > av1MaxSamples:
		return av1FrameHeader{}, fmt.Errorf("frame header: %w: %dx%d", errOversizedKeyFrame, width, height)
	case min(codedWidth, height) < av1MinSize:
		// The minimum applies to the width before upscaling (Annex A.3).
		return av1FrameHeader{}, fmt.Errorf("frame header: %w: %dx%d", errUnsupportedFrame, codedWidth, height)
	}
	h.width, h.height = width, height

	return h, nil
}
