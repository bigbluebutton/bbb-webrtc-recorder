package corpus

import (
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	vp9ClockRate        = 90000
	defaultVP9PT        = 98
	vp9MaxSpatialLayers = 3
	vp9SyncCode         = 0x498342
	// vp9CompressedHeaderLen is the header_size_in_bytes of each frame.
	vp9CompressedHeaderLen = 89
	// vp9MinPLen has room for the longest descriptor (17 bytes) and
	// uncompressed header (22), and for the compressed header.
	vp9MinPLen = 128
)

// VP9Options configures GenerateVP9; zero values select the defaults noted.
type VP9Options struct {
	FPS      float64       // pictures per second, required
	Frames   int           // picture count; set this or Duration
	Duration time.Duration // stream length; set this or Frames

	// SpatialLayers is 1 to 3 (default 1). Each layer is half as wide and
	// high as the next one.
	SpatialLayers int
	// TopLayerOnly sends every layer in key pictures only, and the top one
	// alone in the others. LiveKit forwards Chrome's L3T3_KEY so when it has
	// the dependency descriptor.
	TopLayerOnly bool
	KeyInterval  int   // a key picture every KeyInterval pictures; 0 means picture 0 only
	KeyPackets   int   // packets per frame of a key picture (default 4)
	DeltaPackets int   // packets per frame of another picture (default 2)
	KeyPLen      int   // payload bytes per key picture packet (default 1000, min 128)
	DeltaPLen    int   // payload bytes per packet of another picture (default 400, min 128)
	SpreadUs     int64 // a picture's packets are read evenly over this span
	Width        int   // the top layer's (default 640)
	Height       int   // the top layer's (default 360)

	StartSeq       uint16
	StartTS        uint32
	StartPictureID uint16
	SSRC           uint32
	PT             uint8 // default 98
}

// GenerateVP9 returns a synthetic VP9 sent schedule as libwebrtc packetizes
// one. Each frame starts with a real uncompressed header of profile 0. The
// rest of each payload is zero.
func GenerateVP9(o VP9Options) (*Trace, error) {
	pictures, err := frameCount(o.Frames, o.Duration, o.FPS)
	if err != nil {
		return nil, err
	}

	o.SpatialLayers = withDefault(o.SpatialLayers, 1)
	o.KeyPackets = withDefault(o.KeyPackets, 4)
	o.DeltaPackets = withDefault(o.DeltaPackets, 2)
	o.KeyPLen = withDefault(o.KeyPLen, defaultKeyPLen)
	o.DeltaPLen = withDefault(o.DeltaPLen, defaultDelPLen)
	o.Width = withDefault(o.Width, 640)
	o.Height = withDefault(o.Height, 360)
	o.PT = uint8(withDefault(int(o.PT), defaultVP9PT))

	if o.SpatialLayers < 1 || o.SpatialLayers > vp9MaxSpatialLayers {
		return nil, fmt.Errorf("%d spatial layers, want 1 to %d", o.SpatialLayers, vp9MaxSpatialLayers)
	}

	if o.KeyPLen < vp9MinPLen || o.DeltaPLen < vp9MinPLen {
		return nil, fmt.Errorf("payload length must be at least %d", vp9MinPLen)
	}

	top := o.SpatialLayers - 1
	var recs []Record
	seq := o.StartSeq
	var prevAt int64

	for f := range pictures {
		key := f == 0 || (o.KeyInterval > 0 && f%o.KeyInterval == 0)
		n, plen := o.DeltaPackets, o.DeltaPLen
		if key {
			n, plen = o.KeyPackets, o.KeyPLen
		}

		first := 0
		if o.TopLayerOnly && !key {
			first = top
		}

		ts := o.StartTS + uint32(math.Round(float64(f)*vp9ClockRate/o.FPS))
		pictureAt := int64(math.Round(float64(f) * 1e6 / o.FPS))
		pic := o.StartPictureID + uint16(f)

		packets := (top - first + 1) * n
		for k := range packets {
			sid, j := first+k/n, k%n

			pay := o.descriptor(pic, sid, key, j == 0, j == n-1)
			if j == 0 {
				pay = append(pay, o.frameHeader(sid, key)...)
			}

			at := pictureAt
			if packets > 1 {
				at += int64(k) * o.SpreadUs / int64(packets-1)
			}
			at = max(at, prevAt)
			prevAt = at

			recs = append(recs, Record{
				T: RecordRTP, AtUs: at, Seq: seq, TS: ts, M: k == packets-1,
				PT: o.PT, PLen: plen, Pay: pay,
			})
			seq++
		}
	}

	h := NewSyntheticHeader(KindVideo, o.SSRC, "corpus.GenerateVP9")
	h.Codec, h.ClockRate = CodecVP9, vp9ClockRate

	return &Trace{Header: h, Records: recs}, nil
}

// descriptor is the payload descriptor (RFC 9628 4.2) of a packet of layer
// sid's frame in picture pic, in flexible mode as Chrome sends it.
func (o *VP9Options) descriptor(pic uint16, sid int, key, first, last bool) []byte {
	top := o.SpatialLayers - 1
	structure := key && sid == 0 && first

	var w bitWriter
	w.flag(true)                // I
	w.flag(!key)                // P
	w.flag(true)                // L
	w.flag(true)                // F
	w.flag(first)               // B
	w.flag(last)                // E
	w.flag(structure)           // V
	w.flag(!key || sid == top)  // Z: only a key picture's layers refer to each other
	w.u(16, 0x8000|uint64(pic)) // M: a 15-bit picture ID

	w.u(3, 0)              // TID
	w.u(1, 1)              // U
	w.u(3, uint64(sid))    // SID
	w.flag(key && sid > 0) // D

	if !key {
		w.u(8, 1<<1) // P_DIFF 1
	}
	if structure {
		w.u(3, uint64(top)) // N_S
		w.u(5, 0x10)        // Y: the size of each layer
		for s := range o.SpatialLayers {
			width, height := o.layerSize(s)
			w.u(16, uint64(width))
			w.u(16, uint64(height))
		}
	}

	return w.b
}

func (o *VP9Options) layerSize(sid int) (width, height int) {
	below := o.SpatialLayers - 1 - sid

	return o.Width >> below, o.Height >> below
}

// frameHeader is the uncompressed header (VP9 specification 6.2) of layer
// sid's frame. It is as Chrome writes it in L1T3 and L3T3_KEY: error resilient,
// with its size, and with the top layer's as the render size.
func (o *VP9Options) frameHeader(sid int, key bool) []byte {
	inter := !key || sid > 0
	width, height := o.layerSize(sid)

	var w bitWriter
	w.u(2, 2) // frame_marker
	w.u(2, 0) // profile
	w.u(1, 0) // show_existing_frame
	w.flag(inter)
	w.u(1, 1) // show_frame
	w.u(1, 1) // error_resilient_mode

	if inter {
		w.u(8, 1<<sid) // refresh_frame_flags
		refs := [3]int{sid}
		if key {
			refs = [3]int{sid - 1, sid} // the layer below
		}
		for _, ref := range refs {
			w.u(3, uint64(ref))
			w.u(1, 0) // ref_frame_sign_bias
		}
		w.u(3, 0) // found_ref, for each reference
	} else {
		w.u(24, vp9SyncCode)
		w.u(3, 0) // color_space
		w.u(1, 0) // color_range
	}

	w.u(16, uint64(width-1))
	w.u(16, uint64(height-1))
	w.flag(sid < o.SpatialLayers-1) // render_and_frame_size_different
	if sid < o.SpatialLayers-1 {
		w.u(16, uint64(o.Width-1))
		w.u(16, uint64(o.Height-1))
	}

	if inter {
		w.u(1, 1) // allow_high_precision_mv
		w.u(1, 1) // is_filter_switchable
	}
	w.u(2, 0) // frame_context_idx

	w.u(6, 12) // loop_filter_level
	w.u(3, 0)  // loop_filter_sharpness
	w.u(1, 1)  // loop_filter_delta_enabled
	w.u(1, 1)  // loop_filter_delta_update
	// update_ref_delta and loop_filter_ref_deltas: 1, 0, -1, -1.
	w.u(8, 0x82)
	w.u(1, 0)
	w.u(8, 0x83)
	w.u(8, 0x83)
	w.u(2, 0) // update_mode_delta

	w.u(8, 96) // base_q_idx
	w.u(3, 0)  // delta_coded, for each delta_q
	w.u(1, 0)  // segmentation_enabled

	lo, hi := vp9TileColsLog2(width)
	for range hi - lo {
		w.u(1, 1) // increment_tile_cols_log2
	}
	w.u(1, 0) // tile_rows_log2
	w.u(16, vp9CompressedHeaderLen)

	return w.b
}

// vp9TileColsLog2 is the range of tile_cols_log2 for a frame's width: the
// specification's calc_min_log2_tile_cols and calc_max_log2_tile_cols.
func vp9TileColsLog2(width int) (lo, hi int) {
	sb64 := (width + 63) / 64
	for 64<<lo < sb64 {
		lo++
	}
	for sb64>>(hi+1) >= 4 {
		hi++
	}

	return lo, hi
}

// VP9Header is a VP9 frame's uncompressed header.
type VP9Header struct {
	ShowExisting   bool
	Key            bool
	Shown          bool // show_frame, or show_existing_frame
	ErrorResilient bool
	IntraOnly      bool
	// Width and Height are zero when the frame states no size.
	Width, Height int
	// Fields holds every field after error_resilient_mode except intra_only,
	// so they stay the same when a frame is hidden.
	Fields []uint32
	// Len is the header's length in bytes. With found_ref it is the most
	// the header can take: its last fields depend on the reference's width,
	// and are not in Fields.
	Len int
}

// ParseVP9Header reads the uncompressed header that starts frame (VP9
// specification 6.2), to its end. It reads profile 0 only.
func ParseVP9Header(frame []byte) (VP9Header, error) {
	h := VP9Header{}
	r := vp9Reader{b: frame}

	marker, low, high := r.u(2), r.u(1), r.u(1)
	h.ShowExisting = r.flag()
	switch {
	case r.cut:
		return h, errVP9HeaderCut
	case marker != 2:
		return h, fmt.Errorf("frame marker %d", marker)
	case high<<1|low != 0:
		return h, fmt.Errorf("profile %d", high<<1|low)
	case h.ShowExisting:
		h.Shown, h.Len = true, 1

		return h, nil
	}

	h.Key = !r.flag()
	h.Shown = r.flag()
	h.ErrorResilient = r.flag()
	if !h.Key && !h.Shown {
		h.IntraOnly = r.flag()
	}
	r.fields = nil

	intra, found := h.Key || h.IntraOnly, false
	if !h.Key && !h.ErrorResilient {
		r.u(2) // reset_frame_context
	}
	if intra {
		if sync := r.u(24); !r.cut && sync != vp9SyncCode {
			return h, fmt.Errorf("sync code 0x%06x", sync)
		}
	}
	if h.Key {
		r.u(4) // color_space, color_range
	} else {
		r.u(8) // refresh_frame_flags
	}
	if !intra {
		r.u(12) // ref_frame_idx and ref_frame_sign_bias, three times
		for i := 0; i < 3 && !found; i++ {
			found = r.flag()
		}
	}
	if !found {
		h.Width, h.Height = int(r.u(16))+1, int(r.u(16))+1
	}
	if r.flag() { // render_and_frame_size_different
		r.u(32)
	}
	if !intra {
		r.u(1) // allow_high_precision_mv
		if !r.flag() {
			r.u(2) // raw_interpolation_filter
		}
	}
	if !h.ErrorResilient {
		r.u(2) // refresh_frame_context, frame_parallel_decoding_mode
	}
	r.u(2) // frame_context_idx

	r.loopFilter()
	r.u(8) // base_q_idx
	for range 3 {
		r.optional(5) // delta_q
	}
	r.segmentation()

	if found {
		// The most that tile_info and header_size_in_bytes can take. The
		// limits of tile_cols_log2 are never more than 4 apart.
		r.pos += 4 + 2 + 16
	} else {
		lo, hi := vp9TileColsLog2(h.Width)
		for ; lo < hi && r.flag(); lo++ {
		}
		r.optional(1) // tile_rows_log2
		if r.u(16) == 0 && !r.cut {
			return h, errors.New("no compressed header")
		}
	}

	if r.cut || r.pos > 8*len(frame) {
		return h, errVP9HeaderCut
	}
	h.Fields, h.Len = r.fields, (r.pos+7)/8

	return h, nil
}

var errVP9HeaderCut = errors.New("a frame header cut short")

// vp9Reader reads the fields of a VP9 uncompressed header.
type vp9Reader struct {
	b      []byte
	pos    int // bits read
	cut    bool
	fields []uint32 // each value read
}

func (r *vp9Reader) u(bits int) uint32 {
	var v uint32
	for range bits {
		if r.pos >= 8*len(r.b) {
			r.cut = true

			return 0
		}
		v = v<<1 | uint32(r.b[r.pos/8]>>(7-r.pos%8))&1
		r.pos++
	}
	r.fields = append(r.fields, v)

	return v
}

func (r *vp9Reader) flag() bool { return r.u(1) == 1 }

// optional reads a flag, and the field it announces if it is set.
func (r *vp9Reader) optional(bits int) {
	if r.flag() {
		r.u(bits)
	}
}

func (r *vp9Reader) loopFilter() {
	r.u(9)        // loop_filter_level, loop_filter_sharpness
	if r.flag() { // loop_filter_delta_enabled
		if r.flag() { // loop_filter_delta_update
			for range 4 + 2 {
				r.optional(7) // loop_filter_ref_deltas, loop_filter_mode_deltas
			}
		}
	}
}

func (r *vp9Reader) segmentation() {
	if !r.flag() {
		return
	}

	if r.flag() { // segmentation_update_map
		for range 7 {
			r.optional(8) // segmentation_tree_probs
		}
		if r.flag() { // segmentation_temporal_update
			for range 3 {
				r.optional(8) // segmentation_pred_prob
			}
		}
	}

	if r.flag() { // segmentation_update_data
		r.u(1) // segmentation_abs_or_delta_update
		for range 8 {
			for _, bits := range []int{8 + 1, 6 + 1, 2, 0} {
				r.optional(bits) // feature_value, and its sign
			}
		}
	}
}
