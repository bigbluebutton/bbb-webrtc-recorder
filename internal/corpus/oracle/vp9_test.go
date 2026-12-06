package oracle_test

import (
	"encoding/hex"
	"fmt"
	"slices"
	"testing"

	"github.com/at-wat/ebml-go/webm"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vp9AsRead is a VP9 trace of two key pictures and their inter pictures, at
// 25 fps and 1280x720. Its payloads are whole and tagged, as replay reads them.
func vp9AsRead(t *testing.T, layers int) *corpus.Trace {
	tr, err := corpus.GenerateVP9(corpus.VP9Options{
		FPS: 25, Frames: 6, KeyInterval: 3, SpatialLayers: layers, KeyPackets: 3, Width: 1280, Height: 720, StartSeq: 65530, StartTS: 90000,
	})
	require.NoError(t, err)

	for i, r := range tr.Records {
		p := r.Packet().Payload
		for k := len(r.Pay); k < len(p); k++ {
			p[k] = 0x80 | byte(i+k)
		}
		corpus.TagVP9Frame(p, r.TS)
		tr.Records[i].Pay, tr.Records[i].PLen = p, len(p)
	}

	return tr
}

// vp9Pictures is the frames of each picture of tr.
func vp9Pictures(t *testing.T, tr *corpus.Trace) [][][]byte {
	var pictures [][][]byte
	start := true
	for _, r := range tr.Records {
		if start {
			pictures = append(pictures, nil)
		}
		start = r.M

		var p codecs.VP9Packet
		data, err := p.Unmarshal(r.Packet().Payload)
		require.NoError(t, err)
		last := &pictures[len(pictures)-1]
		if p.B {
			*last = append(*last, nil)
		}
		frames := *last
		frames[len(frames)-1] = append(frames[len(frames)-1], data...)
	}

	return pictures
}

// vp9Hide clears show_frame in a frame of GenerateVP9. An inter frame gets
// intra_only too, after its first byte. The generator's header ends in a 1
// bit, so a 1 moved past its last byte makes the header longer.
func vp9Hide(t *testing.T, frame []byte) []byte {
	h, err := corpus.ParseVP9Header(frame)
	require.NoError(t, err)

	out := []byte{frame[0] &^ 0x02}
	if h.Key {
		return append(out, frame[1:]...)
	}

	var carry byte
	for _, b := range frame[1:h.Len] {
		out = append(out, carry<<7|b>>1)
		carry = b & 1
	}
	if carry == 1 {
		out = append(out, 0x80)
	}

	return append(out, frame[h.Len:]...)
}

// vp9Superframe joins frames, with an index of 2-byte sizes.
func vp9Superframe(frames ...[]byte) []byte { return vp9SuperframeOf(2, frames...) }

// vp9SuperframeOf joins frames, with an index of sizes of width bytes.
func vp9SuperframeOf(width int, frames ...[]byte) []byte {
	marker := byte(0xc0 | (width-1)<<3 | (len(frames) - 1))
	index := []byte{marker}
	for _, f := range frames {
		for k := range width {
			index = append(index, byte(len(f)>>(8*k)))
		}
	}

	return slices.Concat(slices.Concat(frames...), index, []byte{marker})
}

// vp9Joined is a picture's frames as the recorder writes them: all but the
// last hidden, in a superframe.
func vp9Joined(t *testing.T, frames [][]byte) []byte {
	if len(frames) == 1 {
		return frames[0]
	}

	var out [][]byte
	for i, f := range frames {
		if i < len(frames)-1 {
			f = vp9Hide(t, f)
		}
		out = append(out, f)
	}

	return vp9Superframe(out...)
}

// vp9WithoutSize is a frame that takes its size from a reference. Its header
// is one that Chrome sent in L3T1_KEY.
func vp9WithoutSize(t *testing.T) []byte {
	header, err := hex.DecodeString("8704400b0a1c120e0c7c1e030180c06030180c060301829514a800000c00aa")
	require.NoError(t, err)

	return append(header, slices.Repeat([]byte{0x2a, 0x55}, 50)...)
}

type vp9Block struct {
	key  bool
	data []byte
}

func writeVP9(t *testing.T, width, height uint64, blocks ...vp9Block) *oracle.Track {
	file := writeRaw(t, []webm.TrackEntry{{
		Name: "Video", TrackNumber: 1, TrackUID: 1, CodecID: oracle.CodecVP9, TrackType: 1,
		Video: &webm.Video{PixelWidth: width, PixelHeight: height},
	}}, func(ws []webm.BlockWriteCloser) {
		for i, b := range blocks {
			_, err := ws[0].Write(b.key, int64(i*40), b.data)
			require.NoError(t, err)
		}
	})

	s, err := oracle.SummarizeWebM(file)
	require.NoError(t, err)
	vt := s.Track(oracle.CodecVP9)
	require.NotNil(t, vt)

	return vt
}

func TestSummarizeWebMVP9(t *testing.T) {
	for _, layers := range []int{1, 3} {
		tr := vp9AsRead(t, layers)
		var blocks []vp9Block
		for i, frames := range vp9Pictures(t, tr) {
			blocks = append(blocks, vp9Block{i%3 == 0, vp9Joined(t, frames)})
		}
		require.Len(t, blocks, 6)

		vt := writeVP9(t, 1280, 720, blocks...)
		assert.Equal(t, 6, vt.Blocks)
		assert.Equal(t, 2, vt.KeyBlocks)
		assert.Equal(t, 2, vt.VP9Keyframes)
		assert.Equal(t, []bool{true, false, false, true, false, false}, vt.Keyframes)
		assert.Zero(t, vt.VP8Keyframes)
		assert.Zero(t, vt.H264Keyframes)
		assert.Equal(t, []uint32{90000, 93600, 97200, 100800, 104400, 108000}, vt.Tags)
		assert.Equal(t, []bool{true, true, true, true, true, true}, vt.TagOK)
		assert.Empty(t, vt.VP9Errors)
		require.NoError(t, vt.CheckVP9())
		require.NoError(t, oracle.CheckVP9Blocks(vt, tr))

		p, err := oracle.VideoPlacement(vt, tr)
		require.NoError(t, err)
		assert.Equal(t, 6, p.Placed)
		assert.Zero(t, p.Dropped)
	}
}

func TestSummarizeWebMVP9Checks(t *testing.T) {
	one := vp9Pictures(t, vp9AsRead(t, 1))
	two := vp9Pictures(t, vp9AsRead(t, 2))
	key, delta := vp9Block{true, one[0][0]}, vp9Block{false, one[1][0]}
	low, high := vp9Hide(t, two[0][0]), two[0][1] // a key picture's layers
	svc := vp9Block{true, vp9Superframe(low, high)}

	sizeless := vp9WithoutSize(t)
	eight := append(slices.Repeat([][]byte{vp9Hide(t, delta.data)}, 7), delta.data)
	// The last byte repeats where the index of two 1-byte sizes would start.
	like := func(marker byte) vp9Block {
		d := slices.Clone(delta.data)
		d[len(d)-1], d[len(d)-4] = marker, marker

		return vp9Block{false, d}
	}

	damaged := func(data []byte, damage func([]byte) []byte) []byte { return damage(slices.Clone(data)) }
	index := func(d []byte) []byte { return d[len(d)-6:] } // of two frames

	tests := []struct {
		name   string
		blocks []vp9Block
		size   [2]uint64 // the track's, by default 1280x720
		want   []string  // one per problem
	}{
		{name: "valid", blocks: []vp9Block{key, delta, key, svc, {false, vp9Joined(t, two[1])}}},
		{name: "a hidden frame after the shown one", blocks: []vp9Block{key, {false, vp9Superframe(two[1][0], vp9Hide(t, two[1][1]))}}},
		{name: "1-byte sizes", blocks: []vp9Block{key, {true, vp9SuperframeOf(1, low[:200], high[:250])}}},
		{name: "3-byte sizes", blocks: []vp9Block{key, {true, vp9SuperframeOf(3, low, append(slices.Clone(high), make([]byte, 1<<16)...))}}},
		{name: "4-byte sizes", blocks: []vp9Block{key, {true, vp9SuperframeOf(4, low, high)}}},
		{name: "eight frames", blocks: []vp9Block{key, {false, vp9Superframe(eight...)}}},
		{name: "a frame that ends like an index but for its marker", blocks: []vp9Block{key, like(0xe1), like(0x81), like(0x41)}},
		{name: "a shown frame without its size", blocks: []vp9Block{{true, vp9Superframe(vp9Hide(t, key.data), sizeless)}, {false, sizeless}}},
		{
			name: "a hidden frame larger than the shown one", size: [2]uint64{640, 360},
			blocks: []vp9Block{{true, vp9Superframe(vp9Hide(t, key.data), two[1][0])}},
		},
		{name: "a frame shown again", blocks: []vp9Block{key, {false, []byte{0x88}}}},
		{
			name:   "two shown frames",
			blocks: []vp9Block{key, {true, vp9Superframe(two[0]...)}},
			want:   []string{"block 1 (PTS 40 ms): 2 frames shown of 2"},
		},
		{
			name:   "a hidden frame alone",
			blocks: []vp9Block{key, {true, low}},
			want:   []string{"block 1 (PTS 40 ms): 0 frames shown of 1"},
		},
		{
			name:   "two frames without an index",
			blocks: []vp9Block{key, {true, slices.Concat(low, high)}},
			want:   []string{"block 1 (PTS 40 ms): 0 frames shown of 1"},
		},
		{
			name:   "another first byte of the index",
			blocks: []vp9Block{key, {true, damaged(svc.data, func(d []byte) []byte { index(d)[0] ^= 1; return d })}},
			want:   []string{"block 1 (PTS 40 ms): 0 frames shown of 1"},
		},
		{
			name:   "one frame with an index",
			blocks: []vp9Block{key, {true, vp9Superframe(one[0][0])}},
			want:   []string{"block 1 (PTS 40 ms): a superframe of one frame"},
		},
		{
			name: "big-endian sizes",
			blocks: []vp9Block{key, {true, damaged(svc.data, func(d []byte) []byte {
				slices.Reverse(index(d)[1:3])
				slices.Reverse(index(d)[3:5])
				return d
			})}},
			want: []string{"block 1 (PTS 40 ms): frame 0 of the superframe: a size of "},
		},
		{
			name:   "a size of zero",
			blocks: []vp9Block{key, {true, damaged(svc.data, func(d []byte) []byte { copy(index(d)[1:], []byte{0, 0}); return d })}},
			want:   []string{"block 1 (PTS 40 ms): frame 0 of the superframe: a size of 0 "},
		},
		{
			name:   "sizes that leave bytes over",
			blocks: []vp9Block{key, {true, damaged(svc.data, func(d []byte) []byte { index(d)[3]--; return d })}},
			want:   []string{"block 1 (PTS 40 ms): 1 bytes of the superframe in no frame"},
		},
		{
			name:   "a size of one byte too many",
			blocks: []vp9Block{key, {true, damaged(svc.data, func(d []byte) []byte { index(d)[3]++; return d })}},
			want:   []string{"block 1 (PTS 40 ms): frame 1 of the superframe: a size of "},
		},
		{
			name:   "key flag without a key frame",
			blocks: []vp9Block{key, {true, delta.data}},
			want:   []string{"block 1 (PTS 40 ms): key flag set, but the first frame is not a key frame"},
		},
		{
			name:   "key frame without the key flag",
			blocks: []vp9Block{key, {false, svc.data}},
			want:   []string{"block 1 (PTS 40 ms): the first frame is a key frame, but no key flag"},
		},
		{
			name:   "a key frame that is not the first",
			blocks: []vp9Block{key, {true, vp9Superframe(vp9Hide(t, two[1][0]), two[0][0])}},
			want:   []string{"block 1 (PTS 40 ms): key flag set, but the first frame is not a key frame"},
		},
		{
			name:   "first block not a key block",
			blocks: []vp9Block{delta, key},
			want:   []string{"block 0 (PTS 0 ms): the first block is not a key block"},
		},
		{
			name: "the hidden layer's size", size: [2]uint64{640, 360},
			blocks: []vp9Block{svc, key},
			want:   []string{"block 0 (PTS 0 ms): the first key block is 1280x720, the track 640x360"},
		},
		{
			name: "another width", size: [2]uint64{640, 720},
			blocks: []vp9Block{key},
			want:   []string{"block 0 (PTS 0 ms): the first key block is 1280x720, the track 640x720"},
		},
		{
			name: "another height", size: [2]uint64{1280, 360},
			blocks: []vp9Block{key},
			want:   []string{"block 0 (PTS 0 ms): the first key block is 1280x720, the track 1280x360"},
		},
		{
			name: "the size of a hidden frame after the shown one",
			blocks: []vp9Block{
				{true, vp9Superframe(two[0][0], vp9Hide(t, two[0][1]))},
			},
			want: []string{"block 0 (PTS 0 ms): the first key block is 640x360, the track 1280x720"},
		},
		{
			name: "a later key block of another size", size: [2]uint64{640, 360},
			blocks: []vp9Block{{true, two[0][0]}, svc},
		},
		{
			name:   "profile 2",
			blocks: []vp9Block{key, {false, damaged(delta.data, func(d []byte) []byte { d[0] |= 0x10; return d })}},
			want:   []string{"block 1 (PTS 40 ms): frame 0: profile 2"},
		},
		{
			name:   "profile 1 in the second frame",
			blocks: []vp9Block{key, {true, damaged(svc.data, func(d []byte) []byte { d[len(low)] |= 0x20; return d })}},
			want:   []string{"block 1 (PTS 40 ms): frame 1: profile 1"},
		},
		{
			name:   "a frame cut inside its header",
			blocks: []vp9Block{key, {false, delta.data[:10]}},
			want:   []string{"block 1 (PTS 40 ms): frame 0: a frame header cut short"},
		},
		{
			name:   "an index marker alone",
			blocks: []vp9Block{key, {false, []byte{0xc0}}},
			want:   []string{"block 1 (PTS 40 ms): frame 0: frame marker 3"},
		},
		{
			name:   "an empty block",
			blocks: []vp9Block{key, {false, nil}},
			want:   []string{"block 1 (PTS 40 ms): an empty block"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.size == [2]uint64{} {
				tt.size = [2]uint64{1280, 720}
			}
			vt := writeVP9(t, tt.size[0], tt.size[1], tt.blocks...)

			require.Len(t, vt.VP9Errors, len(tt.want), "%v", vt.VP9Errors)
			for i, want := range tt.want {
				assert.Contains(t, vt.VP9Errors[i], want)
			}
			keys := slices.DeleteFunc(slices.Clone(vt.Keyframes), func(key bool) bool { return !key })
			assert.Len(t, keys, vt.VP9Keyframes)
			if tt.want == nil {
				assert.NoError(t, vt.CheckVP9())
			} else {
				assert.ErrorContains(t, vt.CheckVP9(), tt.want[0])
			}
		})
	}
}

func TestCheckVP9BlocksAgainstTheFramesRead(t *testing.T) {
	tr := vp9AsRead(t, 3)
	pictures := vp9Pictures(t, tr)

	for _, c := range []struct {
		name  string
		block func(frames [][]byte) []byte // of picture 1
		want  string
	}{
		{"the top frame alone", func(f [][]byte) []byte { return f[2] }, "1 frames, 3 read"},
		{"one more frame", func(f [][]byte) []byte {
			return vp9Superframe(vp9Hide(t, f[0]), vp9Hide(t, f[1]), f[2], vp9Hide(t, f[2]))
		}, "4 frames, 3 read"},
		{"its frames in another order", func(f [][]byte) []byte {
			return vp9Superframe(vp9Hide(t, f[1]), vp9Hide(t, f[0]), f[2])
		}, "frame 1 is not the one read, hidden"},
		{"the top frame hidden, another shown", func(f [][]byte) []byte {
			return vp9Superframe(vp9Hide(t, f[0]), f[1], vp9Hide(t, f[2]))
		}, "frame 2 is not the one read"},
		{"a hidden frame's header changed", func(f [][]byte) []byte {
			low := vp9Hide(t, f[0])
			low[2] ^= 0x10

			return vp9Superframe(low, vp9Hide(t, f[1]), f[2])
		}, "frame 0 is not the one read, hidden"},
		{"a hidden frame's data changed", func(f [][]byte) []byte {
			low := vp9Hide(t, f[0])
			low[len(low)-1] = 0

			return vp9Superframe(low, vp9Hide(t, f[1]), f[2])
		}, "frame 0 is not the one read, hidden"},
		{"a hidden frame's data cut", func(f [][]byte) []byte {
			low := vp9Hide(t, f[0])

			return vp9Superframe(low[:len(low)-1], vp9Hide(t, f[1]), f[2])
		}, "frame 0 is not the one read, hidden"},
		{"the top frame's data changed", func(f [][]byte) []byte {
			high := slices.Clone(f[2])
			high[len(high)-1] = 0

			return vp9Superframe(vp9Hide(t, f[0]), vp9Hide(t, f[1]), high)
		}, "frame 2 is not the one read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			vt := writeVP9(t, 1280, 720, vp9Block{true, vp9Joined(t, pictures[0])}, vp9Block{false, c.block(pictures[1])})
			require.Equal(t, []uint32{90000, 93600}, vt.Tags)
			assert.NoError(t, vt.CheckVP9(), "the block is valid by itself")
			assert.ErrorContains(t, oracle.CheckVP9Blocks(vt, tr), "block 1 (PTS 40 ms): picture 93600: "+c.want)
		})
	}

	damaged := &corpus.Trace{Header: tr.Header, Records: slices.Clone(tr.Records)}
	top := &damaged.Records[13] // its first packet, in picture 1
	top.Pay = slices.Clone(top.Pay)
	top.Pay[5] |= 0x20
	vt := writeVP9(t, 1280, 720, vp9Block{true, vp9Joined(t, pictures[0])}, vp9Block{false, vp9Joined(t, pictures[1])})
	assert.ErrorContains(t, oracle.CheckVP9Blocks(vt, damaged), "block 1 (PTS 40 ms): picture 93600: frame 2 read: profile 1")

	vt = writeVP9(t, 1280, 720, vp9Block{true, vp9Superframe(pictures[0]...)})
	assert.ErrorContains(t, oracle.CheckVP9Blocks(vt, tr), "block 0 (PTS 0 ms): picture 90000: frame 1 is not the one read, hidden",
		"every frame shown")
}

func TestCheckVP9BlocksSkipsABlockOfNoPicture(t *testing.T) {
	tr := vp9AsRead(t, 1)
	data := vp9Pictures(t, tr)[0][0]
	for i := range tr.Records {
		tr.Records[i].TS -= 90000
	}

	// The first block's tag names no picture. The second has no tag, and the
	// trace has a picture at 0.
	vt := writeVP9(t, 1280, 720, vp9Block{true, data}, vp9Block{false, []byte{0x88}})
	require.Equal(t, []bool{true, false}, vt.TagOK)
	assert.NoError(t, oracle.CheckVP9Blocks(vt, tr))

	vt.VP9Data = nil
	assert.ErrorContains(t, oracle.CheckVP9Blocks(vt, tr), "2 blocks, 0 with data read")
}

// A frame sent hidden stays as it is.
func TestCheckVP9BlocksWithAFrameReadHidden(t *testing.T) {
	for _, c := range []struct{ hidden, shown int }{{1, 2}, {2, 1}} {
		tr := vp9AsRead(t, 3)
		r := &tr.Records[9+2*c.hidden] // the frame's first packet, in picture 1
		r.Pay = append(r.Pay[:5:5], vp9Hide(t, r.Pay[5:])...)
		r.PLen = len(r.Pay)

		pictures := vp9Pictures(t, tr)
		f := pictures[1]
		write := func() *oracle.Track {
			return writeVP9(t, 1280, 720, vp9Block{true, vp9Joined(t, pictures[0])}, vp9Block{false, vp9Superframe(f...)})
		}
		f[0] = vp9Hide(t, f[0])
		vt := write()
		require.NoError(t, vt.CheckVP9())
		assert.NoError(t, oracle.CheckVP9Blocks(vt, tr))

		f[c.hidden][len(f[c.hidden])-1] ^= 1
		assert.ErrorContains(t, oracle.CheckVP9Blocks(write(), tr), fmt.Sprintf("frame %d is not the one read", c.hidden))
	}
}

// A frame that takes its size from a reference is never hidden, but it may be
// sent so.
func TestCheckVP9BlocksWithAHiddenFrameWithoutItsSize(t *testing.T) {
	for _, sentHidden := range []bool{false, true} {
		tr := vp9AsRead(t, 1)
		frame := vp9WithoutSize(t)
		if sentHidden {
			frame = vp9Hide(t, frame)
		}
		first := &tr.Records[3] // of picture 1
		first.Pay = append(first.Pay[:5], frame...)
		first.PLen = len(first.Pay)
		require.True(t, corpus.TagVP9Frame(first.Pay, first.TS))
		frames := vp9Pictures(t, tr)

		// Pictures 1 and 2 become one picture of two frames.
		tr.Records[4].M = false
		tr.Records[5].TS, tr.Records[6].TS = tr.Records[4].TS, tr.Records[4].TS

		hidden := frames[1][0]
		if !sentHidden {
			hidden = vp9Hide(t, hidden)
		}
		vt := writeVP9(t, 1280, 720, vp9Block{true, frames[0][0]}, vp9Block{false, vp9Superframe(hidden, frames[2][0])})
		require.NoError(t, vt.CheckVP9())
		require.Equal(t, []uint32{90000, 93600}, vt.Tags)

		err := oracle.CheckVP9Blocks(vt, tr)
		if sentHidden {
			assert.NoError(t, err)
		} else {
			assert.ErrorContains(t, err, "block 1 (PTS 40 ms): picture 93600: frame 0 is not the one read, hidden")
		}
	}
}

func TestCheckVP9BlocksNeedsThePictureWhole(t *testing.T) {
	// Picture 1 has three frames of two packets each, seqs 3 to 8.
	tr := vp9AsRead(t, 3)
	pictures := vp9Pictures(t, tr)
	vt := writeVP9(t, 1280, 720, vp9Block{true, vp9Joined(t, pictures[0])}, vp9Block{false, vp9Joined(t, pictures[1])})
	require.Equal(t, uint16(3), tr.Records[9].Seq)
	require.Equal(t, uint16(8), tr.Records[14].Seq)

	for _, c := range []struct {
		name   string
		change func([]corpus.Record) []corpus.Record
		want   string
	}{
		{"a packet inside a frame lost", func(r []corpus.Record) []corpus.Record {
			return slices.Delete(r, 11, 13)
		}, "sequence number 5 not read"},
		{"a frame of one packet lost", func(r []corpus.Record) []corpus.Record {
			r[9].Pay[0] |= 0x04 // E

			return slices.Delete(r, 10, 11)
		}, "sequence number 4 not read"},
		{"the first packet lost", func(r []corpus.Record) []corpus.Record {
			return slices.Delete(r, 9, 10)
		}, "sequence number 4: a packet outside a frame"},
		{"a frame without its start", func(r []corpus.Record) []corpus.Record {
			r[11].Pay[0] &^= 0x08

			return r
		}, "sequence number 5: a packet outside a frame"},
		{"a frame without its end", func(r []corpus.Record) []corpus.Record {
			r[10].Pay[0] &^= 0x04

			return r
		}, "sequence number 5: a frame start inside a frame"},
		{"the last frame without its end", func(r []corpus.Record) []corpus.Record {
			r[14].Pay[0] &^= 0x04

			return r
		}, "a frame not ended"},
		{"the packet after the last frame's end lost", func(r []corpus.Record) []corpus.Record {
			r[14].M = false

			return slices.Delete(r, 15, 16)
		}, "no marker, and sequence number 9 not read"},
		{"the top frame lost, after padding", func(r []corpus.Record) []corpus.Record {
			r[13].Pad = true

			return slices.Delete(r, 14, 15)
		}, "no marker, and sequence number 8 not read"},
		{"the marker inside the last frame", func(r []corpus.Record) []corpus.Record {
			r[13].M = true

			return r
		}, "a frame not ended"},
		{"no base layer", func(r []corpus.Record) []corpus.Record {
			r[11].Pay[3] |= 0x01 // D

			return slices.Delete(r, 9, 11)
		}, "sequence number 5: no layer below"},
		{"no middle layer", func(r []corpus.Record) []corpus.Record {
			r[11].Pad, r[12].Pad = true, true
			r[13].Pay[3] |= 0x01

			return r
		}, "sequence number 7: no layer below"},
		{"a descriptor cut short", func(r []corpus.Record) []corpus.Record {
			r[10].Pay, r[10].PLen = r[10].Pay[:1], 1

			return r
		}, "sequence number 4: "},
		{"no marker", func(r []corpus.Record) []corpus.Record {
			r[14].M = false

			return r
		}, ""},
		{"no marker, and padding after the last frame", func(r []corpus.Record) []corpus.Record {
			r[14].M, r[15].Pad, r[16].Pad = false, true, true

			return r
		}, ""},
		{"a piece of another frame after the marker", func(r []corpus.Record) []corpus.Record {
			// Seq 9 is the next picture's first packet.
			r[15].TS = r[14].TS

			return r
		}, ""},
		{"packets read again, and out of order", func(r []corpus.Record) []corpus.Record {
			r[10], r[11] = r[11], r[10]

			return slices.Insert(r, 13, r[12])
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			changed := &corpus.Trace{Header: tr.Header}
			for _, r := range tr.Records {
				r.Pay = slices.Clone(r.Pay)
				changed.Records = append(changed.Records, r)
			}
			changed.Records = c.change(changed.Records)

			err := oracle.CheckVP9Blocks(vt, changed)
			if c.want == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "block 1 (PTS 40 ms): picture 93600 was not read whole: "+c.want)
			}
		})
	}
}

func TestCheckVP9BlocksSkipsPadding(t *testing.T) {
	for _, c := range []struct {
		plen int
		bit  bool // the padding bit
	}{{0, false}, {0, true}, {255, true}} {
		tr := vp9AsRead(t, 3)
		var blocks []vp9Block
		for i, frames := range vp9Pictures(t, tr) {
			blocks = append(blocks, vp9Block{i%3 == 0, vp9Joined(t, frames)})
		}
		vt := writeVP9(t, 1280, 720, blocks...)

		// Between the first two frames of key picture 3, and after it.
		recs, err := corpus.Apply(tr.Records, corpus.Padding(tr.Records[21+8].Seq, 2, c.plen), corpus.Padding(tr.Records[21+2].Seq, 2, c.plen))
		require.NoError(t, err)
		for i := range recs {
			recs[i].Pad = recs[i].Pad && c.bit
		}
		assert.NoError(t, oracle.CheckVP9Blocks(vt, &corpus.Trace{Header: tr.Header, Records: recs}))
	}
}
