package recorder

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The uncompressed headers of VP9 frames from Chrome and libvpx. end is the
// bit after the header, 0 when only the frame's reference tells it.
var vp9TestHeaders = []struct {
	name   string
	hex    string
	header vp9Header
	end    int
}{
	{
		"Chrome key frame with a render size", "834983420013f00b3827f8167840e090706310000a80",
		vp9Header{keyFrame: true, shown: true, errorResilient: true, width: 320, height: 180, sizeEnd: 68}, 170,
	},
	{
		"Chrome key frame 1920 wide", "834983420077f0437098e0907064a0600df0",
		vp9Header{keyFrame: true, shown: true, errorResilient: true, width: 1920, height: 1080, sizeEnd: 68}, 140,
	},
	{
		"Chrome upper layer of a key picture", "8702020004fe02cec2470483830e020069",
		vp9Header{shown: true, errorResilient: true, width: 640, height: 360, sizeEnd: 63}, 136,
	},
	{
		"Chrome inter frame with segmentation and a render size",
		"87010000027e016704ff02cf9101c120e0c9b1b578080b0180e225704828b15c800000000800",
		vp9Header{shown: true, errorResilient: true, width: 320, height: 180, sizeEnd: 63}, 297,
	},
	{
		"Chrome inter frame with segmentation, 1920 wide", "870100000efe086e3271c120e0cd01a218080b0180f7e2b01827b14e800000c00840",
		vp9Header{shown: true, errorResilient: true, width: 1920, height: 1080, sizeEnd: 63}, 267,
	},
	{
		"libvpx key frame, not error resilient", "824983420004f002d809f8059e1638241c18e6000290",
		vp9Header{keyFrame: true, shown: true, width: 80, height: 46, sizeEnd: 68}, 172,
	},
	{
		"libvpx inter frame, not error resilient", "86008080004f802cc04fc02cfc404f200039",
		vp9Header{shown: true, width: 160, height: 90, sizeEnd: 65}, 144,
	},
	{"libvpx inter frame of its reference's size", "86011092f1614800004476", vp9Header{shown: true}, 0},
	{"libvpx hidden frame of its reference's size", "840080497a288f8200d2", vp9Header{}, 0},
	{"existing frame shown", "8a", vp9Header{showExisting: true, shown: true}, 0},
}

func TestParseVP9Header(t *testing.T) {
	for _, tt := range vp9TestHeaders {
		t.Run(tt.name, func(t *testing.T) {
			frame := mustHex(t, tt.hex)
			h, err := parseVP9Header(frame)
			require.NoError(t, err)
			assert.Equal(t, tt.header, h)

			end, err := vp9HeaderEnd(frame, h)
			n, lenErr := VP9HeaderLen(frame)
			if tt.end == 0 {
				assert.Error(t, err)
				assert.Error(t, lenErr)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.end, end)
			require.NoError(t, lenErr)
			assert.Equal(t, len(frame), n)
		})
	}
}

func TestParseVP9HeaderFailsOnTruncation(t *testing.T) {
	for _, tt := range vp9TestHeaders {
		frame := mustHex(t, tt.hex)
		for n := range frame {
			h, err := parseVP9Header(frame[:n])
			if n*8 < tt.header.sizeEnd {
				assert.Error(t, err, "%s: %d bytes", tt.name, n)
			} else if tt.end > 0 {
				require.NoError(t, err, "%s: %d bytes", tt.name, n)
				_, err = vp9HeaderEnd(frame[:n], h)
				assert.Error(t, err, "%s: %d bytes", tt.name, n)
			}
		}
	}

	_, err := parseVP9Header(nil)
	assert.Error(t, err)
	// An inter frame cut in its found_ref flags, and one just after them.
	_, err = parseVP9Header(mustHex(t, "860110"))
	assert.Error(t, err)
	_, err = parseVP9Header(mustHex(t, "86011092"))
	assert.NoError(t, err)
}

func TestParseVP9HeaderRejects(t *testing.T) {
	for name, frame := range map[string][]byte{
		"frame marker":                   {0x03, 0x49, 0x83, 0x42, 0, 0x13, 0xf0, 0x0b, 0x30},
		"key frame sync code":            {0x83, 0x49, 0x83, 0x43, 0, 0x13, 0xf0, 0x0b, 0x30},
		"intra-only frame sync code":     vp9TestFrame{inter: true, hidden: true, intraOnly: true, sync: 0x498343}.bytes(),
		"intra-only frame sync code cut": {0x85, 0xa4, 0xc1},
	} {
		_, err := parseVP9Header(frame)
		require.Error(t, err, name)
		assert.Nil(t, refusedKeyFrame(err), name)
	}
}

func TestParseVP9HeaderRefusesOtherProfiles(t *testing.T) {
	// The two profile bits come low bit first.
	for profile, bits := range map[int]byte{1: 0x20, 2: 0x10, 3: 0x30} {
		_, err := parseVP9Header([]byte{0x86 | bits, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		assert.ErrorIs(t, err, errPixelFormat, "profile %d", profile)
	}
}

// vp9TestFrame is a VP9 frame with the shortest header for its fields. The
// zero value is a key frame that is shown.
type vp9TestFrame struct {
	inter, hidden, errorResilient bool
	intraOnly, foundRef           bool
	// 320x180 when 0.
	width, height int
	// frame_sync_code, the right one when 0.
	sync uint64
	// rest writes the header after the size, when set.
	rest func(w *h264BitWriter)
}

func (f vp9TestFrame) bytes() []byte {
	if f.width == 0 {
		f.width, f.height = 320, 180
	}
	if f.sync == 0 {
		f.sync = 0x498342
	}
	size := func(w *h264BitWriter) {
		w.u(16, uint64(f.width-1))
		w.u(16, uint64(f.height-1))
	}

	w := &h264BitWriter{}
	w.u(2, 2) // frame_marker
	w.u(3, 0) // profile 0, show_existing_frame
	w.flag(f.inter)
	w.flag(!f.hidden)
	w.flag(f.errorResilient)
	switch {
	case !f.inter:
		w.u(24, f.sync)
		w.u(4, 0) // color_config
		size(w)
	case f.intraOnly:
		w.u(1, 1)
		if !f.errorResilient {
			w.u(2, 0) // reset_frame_context
		}
		w.u(24, f.sync)
		w.u(8, 1) // refresh_frame_flags
		size(w)
	default:
		if f.hidden {
			w.u(1, 0)
		}
		if !f.errorResilient {
			w.u(2, 0)
		}
		w.u(8, 1)
		w.u(12, 0) // reference indices and sign biases
		if f.foundRef {
			w.u(3, 1) // the third reference's size
		} else {
			w.u(3, 0)
			size(w)
		}
	}
	if f.rest != nil {
		f.rest(w)
	} else {
		w.u(1, 0) // render_and_frame_size_different
		if f.inter && !f.intraOnly {
			w.u(2, 1) // allow_high_precision_mv, is_filter_switchable
		}
		if !f.errorResilient {
			w.u(2, 0)
		}
		w.u(2, 0)  // frame_context_idx
		w.u(10, 0) // loop_filter_params
		w.u(8, 60) // base_q_idx
		w.u(3, 0)  // delta_q
		w.u(1, 0)  // segmentation_enabled
		if f.width > 7*64 {
			w.u(1, 0) // increment_tile_cols_log2
		}
		w.u(1, 0) // tile_rows_log2
		w.u(16, 2)
	}
	for len(w.bits)%8 != 0 {
		w.u(1, 0)
	}

	var out []byte
	for bits := range slices.Chunk(w.bits, 8) {
		var b byte
		for _, bit := range bits {
			b = b<<1 | bit
		}
		out = append(out, b)
	}

	return append(out, 0xaa, 0x55, 0x7f) // the compressed header and the tiles
}

func TestParseVP9HeaderOfIntraOnlyFrames(t *testing.T) {
	for _, er := range []bool{false, true} {
		frame := vp9TestFrame{inter: true, hidden: true, intraOnly: true, errorResilient: er, width: 1280, height: 720}.bytes()
		h, err := parseVP9Header(frame)
		require.NoError(t, err)
		sizeEnd := 75
		if er {
			sizeEnd = 73
		}
		assert.Equal(t, vp9Header{intraOnly: true, errorResilient: er, width: 1280, height: 720, sizeEnd: sizeEnd}, h)

		end, err := vp9HeaderEnd(frame, h)
		require.NoError(t, err)
		assert.Equal(t, len(frame)-3, (end+7)/8)
	}
}

// pion's Header holds a size in 16 bits, where 65536 is 0.
func TestParseVP9HeaderOfTheLargestFrames(t *testing.T) {
	for _, f := range []vp9TestFrame{
		{width: 65536, height: 65536},
		{inter: true, width: 65536, height: 65536},
		{inter: true, hidden: true, intraOnly: true, width: 65536, height: 65536},
	} {
		h, err := parseVP9Header(f.bytes())
		require.NoError(t, err)
		assert.Equal(t, []int{65536, 65536}, []int{h.width, h.height})
	}
}

// Every optional field of the header after the frame's size. The width sets
// how many bits increment_tile_cols_log2 can have.
func TestVP9HeaderEndReadsEveryField(t *testing.T) {
	rest := func(w *h264BitWriter, tileColsBits int) {
		w.u(1, 1) // render_and_frame_size_different
		w.u(32, 0)
		w.u(1, 0) // allow_high_precision_mv
		w.u(1, 0) // is_filter_switchable
		w.u(2, 0)
		w.u(2, 0) // refresh_frame_context, frame_parallel_decoding_mode
		w.u(2, 0) // frame_context_idx
		w.u(9, 0) // loop_filter_level, loop_filter_sharpness
		w.u(2, 3) // loop_filter_delta_enabled, loop_filter_delta_update
		for range 4 + 2 {
			w.u(1, 1)
			w.u(6+1, 0)
		}
		w.u(8, 0) // base_q_idx
		for range 3 {
			w.u(1, 1)
			w.u(4+1, 0)
		}
		w.u(2, 3) // segmentation_enabled, segmentation_update_map
		for range 7 {
			w.u(1, 1)
			w.u(8, 0)
		}
		w.u(1, 1) // segmentation_temporal_update
		for range 3 {
			w.u(1, 1)
			w.u(8, 0)
		}
		w.u(2, 2) // segmentation_update_data, segmentation_abs_or_delta_update
		for range 8 {
			w.u(1, 1)
			w.u(8+1, 0)
			w.u(1, 1)
			w.u(6+1, 0)
			w.u(1, 1)
			w.u(2, 0)
			w.u(1, 1)
		}
		for range tileColsBits {
			w.u(1, 1) // increment_tile_cols_log2
		}
		w.u(2, 3) // tile_rows_log2, increment_tile_rows_log2
		w.u(16, 2)
	}
	for width, tileColsBits := range map[int]int{448: 0, 449: 1, 4096: 4, 4097: 3} {
		frame := vp9TestFrame{inter: true, width: width, height: 64, rest: func(w *h264BitWriter) {
			rest(w, tileColsBits)
		}}.bytes()
		w := &h264BitWriter{}
		rest(w, tileColsBits)

		h, err := parseVP9Header(frame)
		require.NoError(t, err, "%d wide", width)
		end, err := vp9HeaderEnd(frame, h)
		require.NoError(t, err, "%d wide", width)
		assert.Equal(t, h.sizeEnd+len(w.bits), end, "%d wide", width)
	}
}
