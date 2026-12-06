package recorder

import (
	"errors"
	"fmt"

	"github.com/pion/rtp/codecs/vp9"
)

// vp9Header holds the fields the recorder needs of a frame's uncompressed
// header (VP9 spec 6.2).
type vp9Header struct {
	keyFrame, intraOnly bool
	// showExisting marks a frame that only shows an earlier one. Of the
	// other fields, it sets only shown.
	showExisting, shown bool
	errorResilient      bool
	// width and height are 0 when the frame states no size: it shows an
	// existing frame, or has the size of a reference.
	width, height int
	// sizeEnd is the bit after the size.
	sizeEnd int
}

// parseVP9Header reads a frame's uncompressed header up to its size. Only
// profile 0, 4:2:0 with 8-bit samples, is accepted.
func parseVP9Header(frame []byte) (vp9Header, error) {
	var first vp9.Header
	if err := first.Unmarshal(frame); err != nil {
		return vp9Header{}, fmt.Errorf("uncompressed header: %w", err)
	}
	if first.Profile != 0 {
		return vp9Header{}, fmt.Errorf("%w: profile %d", errPixelFormat, first.Profile)
	}
	// pion leaves the fields after this one zero, which reads as a key frame.
	if first.ShowExistingFrame {
		return vp9Header{showExisting: true, shown: true}, nil
	}

	h := vp9Header{
		keyFrame:       !first.NonKeyFrame,
		shown:          first.ShowFrame,
		errorResilient: first.ErrorResilientMode,
	}
	if h.keyFrame {
		// Width and Height return 16 bits, which hold 65536 as 0.
		h.width = int(first.FrameSize.FrameWidthMinus1) + 1
		h.height = int(first.FrameSize.FrameHeightMinus1) + 1
		// frame_sync_code, color_config and frame_size, after byte 0.
		h.sizeEnd = 8 + 24 + 4 + 32

		return h, nil
	}

	// pion reads only byte 0 of other frames.
	r := &h264BitReader{b: frame, pos: 8}
	if !h.shown {
		h.intraOnly = r.bit() == 1
	}
	if !h.errorResilient {
		r.bits(2) // reset_frame_context
	}
	if h.intraOnly && r.bits(24) != 0x498342 {
		return vp9Header{}, errors.New("uncompressed header: no frame_sync_code")
	}
	r.bits(8) // refresh_frame_flags
	foundRef := false
	if !h.intraOnly {
		r.bits(12) // the 3 references
		for i := 0; i < 3 && !foundRef; i++ {
			foundRef = r.bit() == 1
		}
	}
	if !foundRef {
		h.width, h.height = int(r.bits(16))+1, int(r.bits(16))+1
		h.sizeEnd = r.pos
	}
	if r.err != nil {
		return vp9Header{}, fmt.Errorf("uncompressed header: %w", r.err)
	}

	return h, nil
}

// vp9HeaderEnd returns the bit after a frame's uncompressed header, before
// its trailing bits. h is what parseVP9Header read of it. It fails on a frame
// that states no size, since the length of tile_info depends on the width.
func vp9HeaderEnd(frame []byte, h vp9Header) (int, error) {
	if h.width == 0 {
		return 0, errors.New("uncompressed header: no frame size")
	}

	r := &h264BitReader{b: frame, pos: h.sizeEnd}
	flag := func() bool { return r.bit() == 1 }
	// optional skips count fields of n bits, each with a flag for its presence.
	optional := func(count, n int) {
		for range count {
			if flag() {
				r.bits(n)
			}
		}
	}

	optional(1, 32) // render_size
	if !h.keyFrame && !h.intraOnly {
		r.bit()      // allow_high_precision_mv
		if !flag() { // is_filter_switchable
			r.bits(2)
		}
	}
	if !h.errorResilient {
		r.bits(2) // refresh_frame_context, frame_parallel_decoding_mode
	}
	r.bits(2) // frame_context_idx

	r.bits(9)   // loop_filter_level, loop_filter_sharpness
	if flag() { // loop_filter_delta_enabled
		if flag() { // loop_filter_delta_update
			optional(6, 7) // ref and mode deltas
		}
	}

	r.bits(8)      // base_q_idx
	optional(3, 5) // delta_q

	if flag() { // segmentation_enabled
		if flag() { // segmentation_update_map
			optional(7, 8)
			if flag() { // segmentation_temporal_update
				optional(3, 8)
			}
		}
		if flag() { // segmentation_update_data
			r.bit()
			for range 8 {
				for _, n := range []int{9, 7, 2, 0} {
					optional(1, n)
				}
			}
		}
	}

	sb64Cols := (h.width + 63) / 64
	minLog2, maxLog2 := 0, 0
	for 64<<minLog2 < sb64Cols {
		minLog2++
	}
	for sb64Cols>>(maxLog2+1) >= 4 {
		maxLog2++
	}
	// increment_tile_cols_log2, up to the first 0
	for log2 := minLog2; log2 < maxLog2 && flag(); log2++ {
	}
	optional(1, 1) // tile_rows_log2

	r.bits(16) // header_size_in_bytes
	if r.err != nil {
		return 0, fmt.Errorf("uncompressed header: %w", r.err)
	}

	return r.pos, nil
}

// VP9HeaderLen returns the length in bytes of the uncompressed header that
// starts frame. It fails where parseVP9Header or vp9HeaderEnd does.
func VP9HeaderLen(frame []byte) (int, error) {
	h, err := parseVP9Header(frame)
	if err != nil {
		return 0, err
	}
	end, err := vp9HeaderEnd(frame, h)

	return (end + 7) / 8, err
}
