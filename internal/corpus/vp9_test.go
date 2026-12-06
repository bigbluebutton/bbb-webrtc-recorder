package corpus

import (
	"encoding/hex"
	"testing"

	lkcodec "github.com/livekit/mediatransportutil/pkg/codec"
	"github.com/pion/rtp/codecs"
	"github.com/pion/rtp/codecs/vp9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vp9Packet reads the descriptor of r's payload.
func vp9Packet(t *testing.T, r Record) *codecs.VP9Packet {
	t.Helper()

	p := &codecs.VP9Packet{}
	_, err := p.Unmarshal(r.Packet().Payload)
	require.NoError(t, err)

	return p
}

func TestGenerateVP9Layout(t *testing.T) {
	tr, err := GenerateVP9(VP9Options{
		FPS: 30, Frames: 4, KeyInterval: 3, KeyPackets: 3, DeltaPackets: 2, KeyPLen: 900, DeltaPLen: 300, SpreadUs: 10000,
		Width: 320, Height: 180, StartSeq: 65534, StartTS: 0xFFFFFF00, StartPictureID: 0x7FFE, SSRC: 7,
	})
	require.NoError(t, err)
	require.NoError(t, tr.Validate())

	assert.Equal(t, Header{V: 1, Kind: KindVideo, Codec: CodecVP9, ClockRate: 90000, SSRC: 7,
		Provenance: ProvenanceSynthetic, Generator: "corpus.GenerateVP9"}, tr.Header)
	require.Len(t, tr.Records, 3+2+2+3)

	i, start := 0, uint32(0xFFFFFF00)
	for f, n := range []int{3, 2, 2, 3} {
		key := f%3 == 0
		for j := range n {
			r := tr.Records[i]
			assert.Equal(t, uint16(65534)+uint16(i), r.Seq, "record %d", i)
			assert.Equal(t, start+uint32(f)*3000, r.TS, "record %d", i)
			assert.Equal(t, int64([]int{0, 33333, 66667, 100000}[f]+j*10000/(n-1)), r.AtUs, "record %d", i)
			assert.Equal(t, j == n-1, r.M, "record %d: the marker", i)
			assert.Equal(t, uint8(98), r.PT)
			if key {
				assert.Equal(t, 900, r.PLen)
			} else {
				assert.Equal(t, 300, r.PLen)
			}

			p := vp9Packet(t, r)
			assert.Equal(t, []uint16{0x7FFE, 0x7FFF, 0, 1}[f], p.PictureID)
			assert.Equal(t, j == 0, p.B, "record %d: the frame's start", i)
			assert.Equal(t, j == n-1, p.E, "record %d: the frame's end", i)
			assert.Equal(t, !key, p.P, "record %d", i)
			assert.True(t, p.F, "flexible mode")
			assert.True(t, p.L, "layer indices")
			assert.Equal(t, key && j == 0, p.V, "record %d: the scalability structure", i)
			assert.Equal(t, key && j == 0, lkcodec.IsVP9KeyFrame(nil, r.Packet().Payload), "record %d", i)

			if j == 0 {
				h, err := ParseVP9Header(p.Payload)
				require.NoError(t, err)
				assert.Equal(t, key, h.Key)
				assert.True(t, h.Shown)
				assert.True(t, h.ErrorResilient)
				assert.Equal(t, [2]int{320, 180}, [2]int{h.Width, h.Height})
			}
			if key && j == 0 {
				assert.Equal(t, []uint16{320}, p.Width)
				assert.Equal(t, []uint16{180}, p.Height)

				var h vp9.Header
				require.NoError(t, h.Unmarshal(p.Payload))
				assert.Equal(t, [2]uint16{320, 180}, [2]uint16{h.Width(), h.Height()})
			}
			i++
		}
	}
}

func TestGenerateVP9SpatialLayers(t *testing.T) {
	type frame struct {
		sid           uint8
		p, d, ss, z   bool
		key           bool
		refs          uint32 // ref_frame_idx and ref_frame_sign_bias
		width, height int
	}
	key := []frame{
		{sid: 0, ss: true, key: true, width: 320, height: 180},
		{sid: 1, d: true, refs: 0x020, width: 640, height: 360},
		{sid: 2, d: true, refs: 0x240, z: true, width: 1280, height: 720},
	}
	inter := []frame{
		{sid: 0, p: true, refs: 0x000, z: true, width: 320, height: 180},
		{sid: 1, p: true, refs: 0x200, z: true, width: 640, height: 360},
		{sid: 2, p: true, refs: 0x400, z: true, width: 1280, height: 720},
	}

	for _, c := range []struct {
		name     string
		topOnly  bool
		pictures [][]frame
	}{
		{"every picture with every layer", false, [][]frame{key, inter, key}},
		{"key pictures with every layer", true, [][]frame{key, inter[2:], key}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr, err := GenerateVP9(VP9Options{
				FPS: 30, Frames: 3, KeyInterval: 2, SpatialLayers: 3, TopLayerOnly: c.topOnly, KeyPackets: 2, DeltaPackets: 2,
				Width: 1280, Height: 720,
			})
			require.NoError(t, err)
			require.NoError(t, tr.Validate())

			i := 0
			for f, frames := range c.pictures {
				for k, want := range frames {
					for j := range 2 {
						r := tr.Records[i]
						p := vp9Packet(t, r)
						got := frame{sid: p.SID, p: p.P, d: p.D, ss: p.V, z: p.Z}
						if j == 0 {
							h, err := ParseVP9Header(p.Payload)
							require.NoError(t, err)
							assert.True(t, h.Shown && h.ErrorResilient, "record %d", i)
							got.key, got.width, got.height = h.Key, h.Width, h.Height
							if !h.Key {
								got.refs = h.Fields[1]
							}
						} else {
							want.key, want.ss, want.refs, want.width, want.height = false, false, 0, 0, 0
						}
						assert.Equal(t, want, got, "record %d", i)

						assert.True(t, p.L, "record %d: layer indices", i)
						assert.Equal(t, uint16(f), p.PictureID, "record %d", i)
						assert.Equal(t, uint32(f)*3000, r.TS, "record %d", i)
						assert.Equal(t, [2]bool{j == 0, j == 1}, [2]bool{p.B, p.E}, "record %d: the frame's start and end", i)
						assert.Equal(t, k == len(frames)-1 && j == 1, r.M, "record %d: the picture's last packet", i)
						if p.V {
							assert.Equal(t, []uint16{320, 640, 1280}, p.Width)
							assert.Equal(t, []uint16{180, 360, 720}, p.Height)
						}
						i++
					}
				}
			}
			assert.Len(t, tr.Records, i)
		})
	}
}

func TestGenerateVP9WritesAHeaderAsChromeDoes(t *testing.T) {
	tr, err := GenerateVP9(VP9Options{FPS: 30, Frames: 1, SpatialLayers: 3, KeyPackets: 1, Width: 1280, Height: 720})
	require.NoError(t, err)

	want, err := hex.DecodeString(chromeVP9Middle)
	require.NoError(t, err)
	middle := vp9Packet(t, Record{T: RecordRTP, Pay: tr.Records[1].Pay})
	assert.Equal(t, want, middle.Payload)
}

// tile_cols_log2 takes more bits in a wider frame.
func TestGenerateVP9WritesTheTileColumnsOfAnyWidth(t *testing.T) {
	for _, width := range []int{1280, 16384} {
		tr, err := GenerateVP9(VP9Options{FPS: 30, Frames: 1, SpatialLayers: 3, KeyPackets: 1, Width: width})
		require.NoError(t, err)

		for i, r := range tr.Records {
			h, err := ParseVP9Header(vp9Packet(t, r).Payload)
			require.NoError(t, err)
			assert.Equal(t, uint32(vp9CompressedHeaderLen), h.Fields[len(h.Fields)-1], "width %d, record %d", width, i)
		}
	}
}

// The descriptors are Chrome's in L1T3, except that Chrome's inter picture is
// in temporal layer 2.
func TestGenerateVP9WritesDescriptorsAsChromeDoes(t *testing.T) {
	tr, err := GenerateVP9(VP9Options{
		FPS: 30, Frames: 2, KeyPackets: 2, DeltaPackets: 1, Width: 1280, Height: 720, StartPictureID: 0x3924,
	})
	require.NoError(t, err)

	for i, want := range map[int]string{0: "bbb9241010050002d0", 1: "b5b92410", 2: "fdb9251002"} {
		p := tr.Records[i].Packet().Payload
		assert.Equal(t, want, hex.EncodeToString(p[:len(p)-len(vp9Packet(t, tr.Records[i]).Payload)]), "record %d", i)
	}
}

func TestGenerateVP9Defaults(t *testing.T) {
	tr, err := GenerateVP9(VP9Options{FPS: 30, Frames: 2})
	require.NoError(t, err)

	plens := make([]int, len(tr.Records))
	for i, r := range tr.Records {
		plens[i] = r.PLen
	}
	assert.Equal(t, []int{1000, 1000, 1000, 1000, 400, 400}, plens)

	h, err := ParseVP9Header(vp9Packet(t, tr.Records[0]).Payload)
	require.NoError(t, err)
	assert.Equal(t, [2]int{640, 360}, [2]int{h.Width, h.Height})
}

func TestGenerateVP9SpreadQueuesNextPicture(t *testing.T) {
	// The second picture is due at 33 ms.
	tr, err := GenerateVP9(VP9Options{FPS: 30, Frames: 2, KeyPackets: 3, DeltaPackets: 1, SpreadUs: 50000})
	require.NoError(t, err)

	at := make([]int64, len(tr.Records))
	for i, r := range tr.Records {
		at[i] = r.AtUs
	}
	assert.Equal(t, []int64{0, 25000, 50000, 50000}, at)
}

func TestGenerateVP9Rejects(t *testing.T) {
	_, err := GenerateVP9(VP9Options{FPS: 30, Frames: 1, KeyPLen: 128, DeltaPLen: 128})
	require.NoError(t, err)

	for _, o := range []VP9Options{
		{FPS: 30},
		{FPS: 30, Frames: 1, SpatialLayers: 4},
		{FPS: 30, Frames: 1, SpatialLayers: -1},
		{FPS: 30, Frames: 1, KeyPLen: 127},
		{FPS: 30, Frames: 1, DeltaPLen: 127},
	} {
		_, err := GenerateVP9(o)
		assert.Error(t, err, "%+v", o)
	}
}

// The uncompressed headers of frames that Chrome sent in L3T3_KEY.
const (
	chromeVP9Key       = "834983420013f00b3827f8167858e0907063980009c0"
	chromeVP9Middle    = "8702020004fe02cf04ff02cfc30704838318020059"
	chromeVP9Top       = "87204a0009fe059ec6870483832703002300"
	chromeVP9Segmented = "87010000027e016704ff02cf9101c120e0c9e1b578080b0180e225704828715c800000000780"
)

func TestParseVP9Header(t *testing.T) {
	for _, c := range []struct {
		name, frame string
		want        VP9Header
		last        uint32
	}{
		{"a Chrome key frame", chromeVP9Key, VP9Header{Key: true, Shown: true, ErrorResilient: true, Width: 320, Height: 180, Len: 22}, 39},
		{"a Chrome inter frame", chromeVP9Middle, VP9Header{Shown: true, ErrorResilient: true, Width: 640, Height: 360, Len: 21}, 89},
		{"two tile column bits", chromeVP9Top, VP9Header{Shown: true, ErrorResilient: true, Width: 1280, Height: 720, Len: 18}, 70},
		{"a Chrome inter frame with segments", chromeVP9Segmented, VP9Header{Shown: true, ErrorResilient: true, Width: 320, Height: 180, Len: 38}, 15},
		{"show_existing_frame", "8d", VP9Header{ShowExisting: true, Shown: true, Len: 1}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, err := hex.DecodeString(c.frame)
			require.NoError(t, err)

			got, err := ParseVP9Header(append(b, 0xff, 0xff))
			require.NoError(t, err)
			if !c.want.ShowExisting {
				assert.Equal(t, c.last, got.Fields[len(got.Fields)-1], "header_size_in_bytes")
			}
			got.Fields = nil
			assert.Equal(t, c.want, got)

			for n := range b {
				_, err := ParseVP9Header(b[:n])
				assert.Error(t, err, "%d of %d bytes", n, len(b))
			}
		})
	}

	key, err := hex.DecodeString(chromeVP9Key)
	require.NoError(t, err)
	for _, c := range []struct {
		name   string
		damage func([]byte)
		want   string
	}{
		{"frame marker", func(b []byte) { b[0] = 0xc3 }, "frame marker 3"},
		{"profile", func(b []byte) { b[0] |= 0x20 }, "profile 1"},
		{"profile", func(b []byte) { b[0] |= 0x10 }, "profile 2"},
		{"sync code", func(b []byte) { b[1] = 0 }, "sync code 0x008342"},
		{"compressed header size", func(b []byte) { b[20], b[21] = 0, 0 }, "no compressed header"},
	} {
		b := append([]byte(nil), key...)
		c.damage(b)
		_, err := ParseVP9Header(b)
		assert.ErrorContains(t, err, c.want, c.name)
	}
}

func TestParseVP9HeaderOfAnIntraFrame(t *testing.T) {
	for _, want := range []VP9Header{
		{Key: true, Shown: true},
		{IntraOnly: true},
		{IntraOnly: true, ErrorResilient: true},
	} {
		var w bitWriter
		w.u(5, 2<<3) // frame_marker, profile, show_existing_frame
		w.flag(!want.Key)
		w.flag(want.Shown)
		w.flag(want.ErrorResilient)
		if want.IntraOnly {
			w.u(1, 1) // intra_only
			if !want.ErrorResilient {
				w.u(2, 0) // reset_frame_context
			}
		}
		w.u(24, vp9SyncCode)
		if want.Key {
			w.u(4, 0) // color_space, color_range
		} else {
			w.u(8, 1) // refresh_frame_flags
		}
		w.u(16, 319) // the size
		w.u(16, 179)
		w.u(1, 0) // no render size
		if !want.ErrorResilient {
			w.u(2, 0) // refresh_frame_context, frame_parallel_decoding_mode
		}
		w.u(2, 0)     // frame_context_idx
		w.u(6+3+1, 0) // the loop filter
		w.u(8+3+1, 0) // the quantizer, no segmentation
		w.u(1, 0)     // tile_rows_log2
		w.u(16, 9)    // header_size_in_bytes

		got, err := ParseVP9Header(w.b)
		require.NoError(t, err, "%+v", want)
		assert.Equal(t, uint32(9), got.Fields[len(got.Fields)-1], "%+v", want)
		got.Fields = nil
		want.Width, want.Height, want.Len = 320, 180, len(w.b)
		assert.Equal(t, want, got)
	}
}

// An inter frame with every optional field. With found_ref, its tile_info has
// no known length, so Len counts the longest.
func TestParseVP9HeaderReadsEveryField(t *testing.T) {
	for ref := range 4 { // the reference with found_ref, or 3 for none
		found := ref < 3
		var w bitWriter
		var fields []uint32
		u := func(bits int, v uint64) {
			w.u(bits, v)
			fields = append(fields, uint32(v))
		}
		optional := func(bits int, v uint64) {
			u(1, 1)
			u(bits, v)
		}

		want := VP9Header{Shown: true}
		w.u(8, 0x86) // an inter frame, shown, not error resilient
		u(2, 1)      // reset_frame_context
		u(8, 0x5a)   // refresh_frame_flags
		u(12, 0x9c3) // the references
		for range ref {
			u(1, 0) // found_ref
		}
		if found {
			u(1, 1)
		} else {
			want.Width, want.Height = 4097, 2160
			u(16, 4096)
			u(16, 2159)
		}
		u(1, 1) // render_and_frame_size_different
		u(32, 0x12345678)
		u(1, 1) // allow_high_precision_mv
		u(1, 0) // is_filter_switchable
		u(2, 1) // raw_interpolation_filter
		u(2, 1) // refresh_frame_context, frame_parallel_decoding_mode
		u(2, 2) // frame_context_idx

		u(9, 0x155) // loop_filter_level, loop_filter_sharpness
		u(1, 1)     // loop_filter_delta_enabled
		u(1, 1)     // loop_filter_delta_update
		for range 6 {
			optional(7, 0x2d)
		}
		u(8, 200) // base_q_idx
		for range 3 {
			optional(5, 0x13) // delta_q
		}

		u(1, 1) // segmentation_enabled
		u(1, 1) // segmentation_update_map
		for range 7 {
			optional(8, 0xa6)
		}
		if found {
			u(1, 0) // segmentation_temporal_update
		} else {
			u(1, 1)
			for range 3 {
				optional(8, 0xb5)
			}
		}
		u(1, 1) // segmentation_update_data
		u(1, 1) // segmentation_abs_or_delta_update
		for range 8 {
			optional(9, 0x0a5)
			optional(7, 0x35)
			optional(2, 1)
			optional(0, 0)
		}

		if found {
			w.u(4+2, 0x3f) // the longest tile_info
			w.u(16, 9)
			// At ref 1 one bit more, and at ref 2 one bit less, changes Len.
			require.Equal(t, []int{7, 0, 1}[ref], w.n%8)
		} else {
			u(1, 1) // increment_tile_cols_log2, up to 3 times
			u(1, 0)
			optional(1, 1) // tile_rows_log2
			u(16, 9)       // header_size_in_bytes
		}

		want.Fields, want.Len = fields, len(w.b)
		got, err := ParseVP9Header(w.b)
		require.NoError(t, err, "reference %d", ref)
		assert.Equal(t, want, got, "reference %d", ref)
		for n := range w.b {
			_, err := ParseVP9Header(w.b[:n])
			assert.Error(t, err, "reference %d: %d of %d bytes", ref, n, len(w.b))
		}
	}
}

func TestVP9TileColsLog2(t *testing.T) {
	for width, want := range map[int][2]int{448: {0, 0}, 449: {0, 1}, 4096: {0, 4}, 4097: {1, 4}, 16384: {2, 6}} {
		lo, hi := vp9TileColsLog2(width)
		assert.Equal(t, want, [2]int{lo, hi}, "width %d", width)
	}
}
