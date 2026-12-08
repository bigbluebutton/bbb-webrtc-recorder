package recorder

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// splitVP9Superframe returns the frames of a superframe, read by the index
// at its end (VP9 spec Annex B), or data alone when it has none.
func splitVP9Superframe(t testing.TB, data []byte) [][]byte {
	t.Helper()

	marker := int(data[len(data)-1])
	if marker&0xe0 != 0xc0 {
		return [][]byte{data}
	}
	size, count := marker>>3&3+1, marker&7+1
	at := len(data) - 2 - size*count
	require.GreaterOrEqual(t, at, 0)
	require.Equal(t, marker, int(data[at]), "the index starts with its marker")

	var frames [][]byte
	index, rest := data[at+1:], data[:at]
	for range count {
		n := 0
		for i := range size {
			n |= int(index[i]) << (8 * i)
		}
		index = index[size:]
		require.LessOrEqual(t, n, len(rest))
		frames, rest = append(frames, rest[:n]), rest[n:]
	}
	require.Empty(t, rest, "the sizes add up")

	return frames
}

func vp9FrameBytes(frames []vp9TestFrame) [][]byte {
	var out [][]byte
	for _, f := range frames {
		out = append(out, f.bytes())
	}

	return out
}

// An existing frame shown: show_existing_frame, and frame 2.
var vp9ExistingFrame = []byte{0x8a}

var (
	vp9Key   = vp9TestFrame{}
	vp9Inter = vp9TestFrame{inter: true}
	// Larger than the 320x180 of the others.
	vp9LargeInter = vp9TestFrame{inter: true, width: 640, height: 360}
	vp9HiddenKey  = vp9TestFrame{hidden: true}
	vp9Hidden     = vp9TestFrame{inter: true, hidden: true}
)

func TestVP9PictureHidesAFrame(t *testing.T) {
	key := vp9TestFrame{}
	inter := vp9TestFrame{inter: true}
	resilient := vp9TestFrame{inter: true, errorResilient: true}
	for _, tt := range []struct {
		name   string
		frames []vp9TestFrame
		want   bool
	}{
		{"key, inter of its size", []vp9TestFrame{key, inter}, true},
		{"inter, inter of its size", []vp9TestFrame{inter, inter}, false},
		{"inter, inter of another width", []vp9TestFrame{inter, {inter: true, width: 640, height: 180}}, true},
		{"inter, inter of another height", []vp9TestFrame{inter, {inter: true, width: 320, height: 360}}, true},
		{"inter, error resilient of its size", []vp9TestFrame{inter, resilient}, true},
		{"error resilient, inter of its size", []vp9TestFrame{resilient, inter}, false},
		{"inter, key of its size", []vp9TestFrame{inter, key}, true},
		{"inter, intra-only of its size", []vp9TestFrame{inter, {inter: true, hidden: true, intraOnly: true}, inter}, true},
		{"inter, inter of a reference's size", []vp9TestFrame{inter, {inter: true, foundRef: true}}, false},
		{"inter, error resilient of a reference's size", []vp9TestFrame{inter, {inter: true, foundRef: true, errorResilient: true}}, true},
		{"inter of a reference's size, inter", []vp9TestFrame{{inter: true, foundRef: true}, inter}, false},
		{"inter of a reference's size, error resilient", []vp9TestFrame{{inter: true, foundRef: true}, resilient}, false},
		{"inter of a reference's size, key", []vp9TestFrame{{inter: true, foundRef: true}, key}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frames := vp9FrameBytes(tt.frames)
			f, err := vp9Picture(frames)
			if !tt.want {
				assert.ErrorIs(t, err, errUnsupportedFrame)

				return
			}
			require.NoError(t, err)

			got := splitVP9Superframe(t, f.data)
			require.Len(t, got, len(frames))
			h, err := parseVP9Header(got[0])
			require.NoError(t, err)
			assert.False(t, h.shown)
			assert.Equal(t, frames[1:], got[1:])
		})
	}
}

func TestVP9PictureRefusesToHideAroundAnExistingFrame(t *testing.T) {
	resilient := vp9TestFrame{inter: true, errorResilient: true}.bytes()
	for name, frames := range map[string][][]byte{
		"existing, error resilient": {vp9ExistingFrame, resilient},
		"existing, key":             {vp9ExistingFrame, vp9Key.bytes()},
		"key, existing":             {vp9Key.bytes(), vp9ExistingFrame},
		"inter, existing":           {vp9Inter.bytes(), vp9ExistingFrame},
	} {
		_, err := vp9Picture(frames)
		assert.ErrorIs(t, err, errUnsupportedFrame, name)
	}
}

// The header of each frame, and 4 bytes after it. The frames are from Chrome
// and libvpx.
var vp9HideTests = []struct{ name, frame, want string }{
	{
		"key frame",
		"834983420013f00b3827f8167840e090706310000a805f7d2fbd",
		"814983420013f00b3827f8167840e090706310000a805f7d2fbd",
	},
	{
		"inter frame whose header has spare bits",
		"87010000027e016704ff02cf9101c120e0c9b1b578080b0180e225704828b15c80000000080073f2d103",
		"85008000013f00b3827f8167c880e0907064d8dabc040580c07112b8241458ae40000000040073f2d103",
	},
	{
		"inter frame whose header grows by a byte",
		"8702020004fe02cec2470483830e0200697fbc5eef",
		"85010100027f016761238241c187010034807fbc5eef",
	},
	{
		"not error resilient, header with spare bits",
		"86008080013f80b3a71714904004607ea33bee",
		"84004040009fc059d38b8a482002307ea33bee",
	},
	{
		"not error resilient, header that grows",
		"86008080004f802cc04fc02cfc404f2000397fbc5b74",
		"840040400027c0166027e0167e202790001c807fbc5b74",
	},
}

func TestHideVP9Frame(t *testing.T) {
	for _, tt := range vp9HideTests {
		t.Run(tt.name, func(t *testing.T) {
			frame := mustHex(t, tt.frame)
			h, err := parseVP9Header(frame)
			require.NoError(t, err)

			got, err := hideVP9Frame(frame, h)
			require.NoError(t, err)
			assert.Equal(t, mustHex(t, tt.want), got)
			assert.Equal(t, mustHex(t, tt.frame), frame, "the frame received is not changed")
		})
	}
}

func TestVP9PictureFailsOnAFrameToHideCutInItsHeader(t *testing.T) {
	inter := vp9Inter.bytes()
	_, err := vp9Picture([][]byte{inter[:9], vp9LargeInter.bytes()})
	require.ErrorContains(t, err, "read past the end")
	assert.Nil(t, refusedKeyFrame(err))
}

func TestVP9PictureKeyFlagAndSize(t *testing.T) {
	for _, tt := range []struct {
		name          string
		frames        []vp9TestFrame
		key           bool
		width, height int
	}{
		{"key", []vp9TestFrame{vp9Key}, true, 320, 180},
		{"key, larger inter", []vp9TestFrame{vp9Key, vp9LargeInter}, true, 640, 360},
		{"hidden key, larger inter", []vp9TestFrame{vp9HiddenKey, vp9LargeInter}, true, 640, 360},
		{"key, larger hidden", []vp9TestFrame{vp9Key, {inter: true, hidden: true, width: 640, height: 360}}, true, 320, 180},
		{"key, inter, larger hidden", []vp9TestFrame{
			vp9Key, vp9LargeInter, {inter: true, hidden: true, width: 1280, height: 720},
		}, true, 640, 360},
		{"key, inter of a reference's size", []vp9TestFrame{vp9Key, {inter: true, foundRef: true}}, true, 320, 180},
		{"inter, key", []vp9TestFrame{vp9Inter, vp9Key}, false, 0, 0},
		{"inter", []vp9TestFrame{vp9Inter}, false, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := vp9Picture(vp9FrameBytes(tt.frames))
			require.NoError(t, err)
			assert.Equal(t, tt.key, f.keyFrame)
			assert.Equal(t, []int{tt.width, tt.height}, []int{f.width, f.height})
			assert.Nil(t, f.codecPrivate)
		})
	}
}

func TestVP9PictureOfOneFrameIsUnchanged(t *testing.T) {
	for name, frame := range map[string][]byte{
		"key":                         vp9Key.bytes(),
		"inter":                       vp9Inter.bytes(),
		"inter of a reference's size": vp9TestFrame{inter: true, foundRef: true}.bytes(),
		"existing":                    vp9ExistingFrame,
		// Its last byte looks like an index's, but no marker starts the index.
		"inter that ends in a marker": append(vp9Inter.bytes(), 0xc1),
		"existing, then a marker":     {0x8a, 0xc1},
		// An index's marker starts with 0b110.
		"inter that ends in no index": append(vp9Inter.bytes(), 0xe0, 1, 0xe0),
	} {
		f, err := vp9Picture([][]byte{bytes.Clone(frame)})
		require.NoError(t, err, name)
		assert.Equal(t, frame, f.data, name)
		assert.Equal(t, name == "key", f.keyFrame, name)
	}
}

func TestVP9PictureShowsItsLastShownFrame(t *testing.T) {
	shown := vp9TestFrame{inter: true, errorResilient: true}
	for _, tt := range []struct {
		name   string
		frames []vp9TestFrame
		want   []bool
	}{
		{"shown, shown", []vp9TestFrame{shown, shown}, []bool{false, true}},
		{"hidden, shown", []vp9TestFrame{vp9Hidden, shown}, []bool{false, true}},
		{"shown, hidden", []vp9TestFrame{shown, vp9Hidden}, []bool{true, false}},
		{"shown, shown, hidden", []vp9TestFrame{shown, shown, vp9Hidden}, []bool{false, true, false}},
		{"shown, hidden, shown", []vp9TestFrame{vp9Key, vp9Hidden, shown}, []bool{false, false, true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frames := vp9FrameBytes(tt.frames)
			f, err := vp9Picture(slices.Clone(frames))
			require.NoError(t, err)

			got := splitVP9Superframe(t, f.data)
			require.Len(t, got, len(frames))
			for i, frame := range got {
				h, err := parseVP9Header(frame)
				require.NoError(t, err)
				assert.Equal(t, tt.want[i], h.shown, "frame %d", i)
				if in, _ := parseVP9Header(frames[i]); in.shown == h.shown {
					assert.Equal(t, frames[i], frame, "frame %d is not changed", i)
				}
			}
		})
	}
}

func TestVP9SuperframeIndex(t *testing.T) {
	frame := func(n int) []byte { return bytes.Repeat([]byte{0x11}, n) }
	for _, tt := range []struct {
		name  string
		sizes []int
		index []byte
	}{
		{"1-byte sizes", []int{1, 255}, []byte{0xc1, 1, 255, 0xc1}},
		{"2-byte sizes", []int{256, 2}, []byte{0xc9, 0, 1, 2, 0, 0xc9}},
		{"2-byte sizes at their limit", []int{3, 65535}, []byte{0xc9, 3, 0, 0xff, 0xff, 0xc9}},
		{"3-byte sizes", []int{0x10203, 7}, []byte{0xd1, 3, 2, 1, 7, 0, 0, 0xd1}},
		{"8 frames", []int{1, 2, 3, 4, 5, 6, 7, 8}, []byte{0xc7, 1, 2, 3, 4, 5, 6, 7, 8, 0xc7}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var frames [][]byte
			for _, n := range tt.sizes {
				frames = append(frames, frame(n))
			}
			assert.Equal(t, slices.Concat(slices.Concat(frames...), tt.index), vp9Superframe(frames))
		})
	}
}

func TestVP9PictureRefuses(t *testing.T) {
	resilient := vp9TestFrame{inter: true, errorResilient: true}.bytes()
	profile1 := slices.Concat([]byte{resilient[0] | 0x20}, resilient[1:])
	indexed := func(sizes ...int) []byte {
		var frames [][]byte
		for _, n := range sizes {
			frames = append(frames, append(bytes.Clone(resilient), make([]byte, n)...))
		}

		return vp9Superframe(frames)
	}
	for _, tt := range []struct {
		name   string
		frames [][]byte
		want   error
	}{
		{"empty frame", [][]byte{{}}, nil},
		{"unreadable frame", [][]byte{{0x00, 0x01}}, nil},
		{"unreadable upper frame", [][]byte{resilient, resilient[:6]}, nil},
		{"unreadable hidden frame", [][]byte{resilient, vp9Hidden.bytes()[:6]}, nil},
		{"profile 1", [][]byte{profile1}, errPixelFormat},
		{"profile 1 on an upper frame", [][]byte{resilient, profile1}, errPixelFormat},
		{"frame with an index", [][]byte{indexed(0, 10)}, errUnsupportedFrame},
		{"frame with an index of 2-byte sizes", [][]byte{indexed(300)}, errUnsupportedFrame},
		{"upper frame with an index", [][]byte{resilient, indexed(0, 0, 0)}, errUnsupportedFrame},
		{"no frame shown", [][]byte{vp9Hidden.bytes()}, errUnsupportedFrame},
		{"no frame of two shown", [][]byte{vp9HiddenKey.bytes(), vp9Hidden.bytes()}, errUnsupportedFrame},
		{"9 frames", slices.Repeat([][]byte{resilient}, 9), errUnsupportedFrame},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, err := vp9Picture(tt.frames)
			require.Error(t, err)
			assert.Equal(t, tt.want, refusedKeyFrame(err), "%v", err)
			assert.False(t, routineFrameError(err))
			assert.Zero(t, f)
		})
	}

	f, err := vp9Picture(slices.Repeat([][]byte{resilient}, 8))
	require.NoError(t, err)
	assert.Len(t, splitVP9Superframe(t, f.data), 8)
}

func TestVP9PictureSizeLimits(t *testing.T) {
	kinds := map[string]func(width, height int) [][]byte{
		"key": func(width, height int) [][]byte {
			return [][]byte{vp9TestFrame{width: width, height: height}.bytes()}
		},
		"inter": func(width, height int) [][]byte {
			return [][]byte{vp9TestFrame{inter: true, width: width, height: height}.bytes()}
		},
		"upper inter": func(width, height int) [][]byte {
			return [][]byte{vp9Key.bytes(), vp9TestFrame{inter: true, width: width, height: height}.bytes()}
		},
		"intra-only": func(width, height int) [][]byte {
			return [][]byte{vp9TestFrame{inter: true, hidden: true, intraOnly: true, width: width, height: height}.bytes(), vp9Inter.bytes()}
		},
	}
	for kind, frames := range kinds {
		for _, size := range [][2]int{{16, 16}, {16384, 16}, {16, 16384}, {16384, 2176}, {2176, 16384}} {
			_, err := vp9Picture(frames(size[0], size[1]))
			assert.NoError(t, err, "%s %v", kind, size)
		}
		// The last one is one sample over the limit.
		for _, size := range [][2]int{{16385, 16}, {16, 16385}, {65536, 16}, {16, 65536}, {16384, 2177}, {2177, 16384}, {3463, 10295}} {
			_, err := vp9Picture(frames(size[0], size[1]))
			require.ErrorIs(t, err, errOversizedKeyFrame, "%s %v", kind, size)
			assert.ErrorContains(t, err, fmt.Sprintf("%dx%d", size[0], size[1]))
		}
		for _, size := range [][2]int{{15, 16}, {16, 15}} {
			_, err := vp9Picture(frames(size[0], size[1]))
			require.ErrorIs(t, err, errUnsupportedFrame, "%s %v", kind, size)
			assert.ErrorContains(t, err, fmt.Sprintf("%dx%d", size[0], size[1]))
		}
	}
}

// FuzzVP9Hide hides any frame that can be hidden. The result must be hidden,
// and the rest of its header and data the same.
func FuzzVP9Hide(f *testing.F) {
	for _, tt := range vp9HideTests {
		f.Add(mustHex(f, tt.frame))
	}
	for _, tt := range vp9TestHeaders {
		f.Add(mustHex(f, tt.hex))
	}

	bitsOf := func(b []byte, from, to int) []byte {
		var out []byte
		for i := from; i < to; i++ {
			out = append(out, b[i/8]>>(7-i%8)&1)
		}

		return out
	}
	f.Fuzz(func(t *testing.T, frame []byte) {
		h, err := parseVP9Header(frame)
		if err != nil || !h.shown || h.showExisting {
			return
		}
		got, err := hideVP9Frame(frame, h)
		if err != nil {
			return
		}

		want := h
		want.shown = false
		if h.keyFrame {
			assert.Equal(t, frame[1:], got[1:])
		} else {
			want.sizeEnd++
			end, err := vp9HeaderEnd(frame, h)
			require.NoError(t, err)
			assert.Equal(t, bitsOf(frame, 8, end), bitsOf(got, 9, end+1))
			assert.Equal(t, frame[(end+7)/8:], got[(end+8)/8:])

			hiddenEnd, err := vp9HeaderEnd(got, want)
			require.NoError(t, err)
			assert.Equal(t, end+1, hiddenEnd)
		}
		hidden, err := parseVP9Header(got)
		require.NoError(t, err)
		assert.Equal(t, want, hidden)
	})
}
