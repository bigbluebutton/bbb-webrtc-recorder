package recorder

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vp9Packetize returns the RTP payloads of a picture as Chrome sends them,
// with at most mtu bytes of a frame in each. frames are its spatial layers,
// from the base up.
func vp9Packetize(mtu int, frames ...[]byte) [][]byte {
	key := frames[0][0]&0x04 == 0
	var payloads [][]byte
	for sid, frame := range frames {
		start := len(payloads)
		for part := range slices.Chunk(frame, mtu) {
			descriptor := []byte{0xb0, 0x80, 0x01, byte(sid << 1)} // I, L and F; picture ID 1; the layer
			if key && sid > 0 {
				descriptor[3] |= 0x01 // D
			}
			if !key {
				descriptor[0] |= 0x40              // P
				descriptor = append(descriptor, 2) // P_DIFF 1
			}
			payloads = append(payloads, append(descriptor, part...))
		}
		payloads[start][0] |= 0x08           // B
		payloads[len(payloads)-1][0] |= 0x04 // E
	}

	return payloads
}

// wantVP9 is the frame a picture gives, at RTP timestamp ts.
func wantVP9(t testing.TB, ts uint32, frames ...[]byte) videoFrame {
	t.Helper()

	f, err := vp9Picture(slices.Clone(frames))
	require.NoError(t, err)
	f.timestamp = ts

	return f
}

// vp9Layers are the frames of a key picture of two spatial layers.
func vp9Layers() [][]byte {
	return [][]byte{vp9Key.bytes(), vp9TestFrame{inter: true, errorResilient: true, width: 640, height: 360}.bytes()}
}

func TestVP9FramesPacketizations(t *testing.T) {
	inter := vp9Inter.bytes()
	for _, mtu := range []int{1200, 10, 1} {
		// Three pictures in one sample, none with a marker. The sequence number
		// left out is padding, which the jitter buffer drops.
		s := (&h264TestSample{seq: 65530}).add(1<<32-3000, vp9Packetize(mtu, vp9Layers()...)...).unmark()
		s.add(0, vp9Packetize(mtu, inter)...).unmark().skip(1)
		s.add(3000, vp9Packetize(mtu, vp9Layers()...)...).unmark()

		frames, err := vp9Frames(s.packets)
		require.NoError(t, err, "mtu %d", mtu)
		assert.Equal(t, []videoFrame{
			wantVP9(t, 1<<32-3000, vp9Layers()...), wantVP9(t, 0, inter), wantVP9(t, 3000, vp9Layers()...),
		}, frames, "mtu %d", mtu)
	}

	frames, err := vp9Frames(nil)
	require.NoError(t, err)
	assert.Empty(t, frames)
}

func TestVP9FramesDoesNotAliasPackets(t *testing.T) {
	inter := vp9Inter.bytes()
	s := (&h264TestSample{seq: 1}).add(10, vp9Packetize(1200, inter)...)
	frames, err := vp9Frames(s.packets)
	require.NoError(t, err)
	for _, p := range s.packets {
		clear(p.Payload)
	}
	assert.Equal(t, []videoFrame{wantVP9(t, 10, inter)}, frames)
}

// With the dependency descriptor, LiveKit leaves out the lower layers of a
// picture when the top one does not need them.
func TestVP9FramesKeepsAnUpperLayerAlone(t *testing.T) {
	top := vp9Packetize(1200, vp9Inter.bytes(), vp9LargeInter.bytes())[1:]
	frames, err := vp9Frames((&h264TestSample{seq: 1}).add(1000, top...).packets)
	require.NoError(t, err)
	assert.Equal(t, []videoFrame{wantVP9(t, 1000, vp9LargeInter.bytes())}, frames)
}

func TestVP9FramesLosesAPicture(t *testing.T) {
	layers := vp9Layers()
	base, top := vp9Packetize(10, layers[0]), vp9Packetize(10, layers...)
	top = top[len(base):]
	whole := slices.Concat(base, top)
	profile1 := vp9Inter.bytes()
	profile1[0] |= 0x20

	routine := []struct {
		name     string
		payloads [][]byte
		want     string
	}{
		{"frame without its end", base[:len(base)-1], "without its end"},
		{"upper frame without its end", whole[:len(whole)-1], "without its end"},
		{"frame without its end, then the next", slices.Concat(base[:1], top), "without its end"},
		{"frame without its end, then itself", slices.Concat(base[:1], base), "without its end"},
		{"frame without its start", base[1:], "without its start"},
		{"upper frame without its start", slices.Concat(base, top[1:]), "without its start"},
		{"frame without its start, then a whole one", slices.Concat(base[1:], base), "without its start"},
		{"base layer missing", top, "no base layer"},
		// The second layer of an inter picture: I, P, L, F, B, E; picture ID 1; SID 1, D; P_DIFF 1.
		{"base layer missing, inter picture", [][]byte{{0xfc, 0x80, 0x01, 0x03, 2, 0x86}}, "no base layer"},
	}
	others := []struct {
		name     string
		payloads [][]byte
		want     string
		kind     error
	}{
		{"empty payload", [][]byte{{}}, "payload descriptor", nil},
		{"unreadable descriptor", [][]byte{{0x80}}, "payload descriptor", nil},
		{"unreadable descriptor, then a whole picture", slices.Concat([][]byte{{0x88}}, whole), "payload descriptor", nil},
		{"unreadable descriptor inside a frame", slices.Insert(slices.Clone(whole), 1, []byte{0x80}), "payload descriptor", nil},
		{"no VP9 byte", [][]byte{{0x0c}}, "uncompressed header", nil},
		{"unreadable header", vp9Packetize(10, []byte{0x01, 0x02}), "uncompressed header", nil},
		{"profile 1", vp9Packetize(10, profile1), "profile 1", errPixelFormat},
		{"oversized", vp9Packetize(10, vp9TestFrame{width: 16385, height: 16}.bytes()), "16385x16", errOversizedKeyFrame},
		{"no frame shown", vp9Packetize(10, vp9Hidden.bytes()), "shows no frame", errUnsupportedFrame},
	}

	check := func(name string, payloads [][]byte, want string) error {
		good := vp9Inter.bytes()
		s := (&h264TestSample{seq: 40}).add(1000, vp9Packetize(10, good)...)
		s.add(4000, payloads...)
		n := len(s.packets)
		s.add(7000, vp9Packetize(10, layers...)...)

		frames, err := vp9Frames(s.packets)
		require.ErrorContains(t, err, want, name)
		assert.Equal(t, []videoFrame{wantVP9(t, 1000, good), {lost: true, err: err}, wantVP9(t, 7000, layers...)}, frames, name)

		// At the end of the sample, the same picture is lost too.
		frames, err = vp9Frames(s.packets[:n])
		require.ErrorContains(t, err, want, name)
		assert.Equal(t, []videoFrame{wantVP9(t, 1000, good), {lost: true, err: err}}, frames, name)

		return err
	}
	for _, tt := range routine {
		assert.ErrorIs(t, check(tt.name, tt.payloads, tt.want), errCutFrame, tt.name)
	}
	for _, tt := range others {
		err := check(tt.name, tt.payloads, tt.want)
		assert.False(t, routineFrameError(err), tt.name)
		assert.Equal(t, tt.kind, refusedKeyFrame(err), tt.name)
	}
}

// LiveKit cuts the old layer's picture at a simulcast layer switch. The new
// layer's key picture follows, with the next sequence number and timestamp.
func TestVP9FramesResumesAfterACutPicture(t *testing.T) {
	cut := vp9Packetize(10, vp9Inter.bytes())[:1]
	s := (&h264TestSample{seq: 10}).add(1000, cut...).unmark()
	s.add(1001, vp9Packetize(10, vp9Key.bytes())...)

	frames, err := vp9Frames(s.packets)
	require.ErrorIs(t, err, errCutFrame)
	assert.Equal(t, []videoFrame{{lost: true, err: err}, wantVP9(t, 1001, vp9Key.bytes())}, frames)
}

func TestVP9FramesMergesLosses(t *testing.T) {
	cut := vp9Packetize(10, vp9Inter.bytes())[:1]
	hidden := vp9Packetize(10, vp9Hidden.bytes())
	malformed := [][]byte{{0x80}}

	for _, tt := range []struct {
		name  string
		lost  [][][]byte
		wants string
	}{
		{"cut, refused", [][][]byte{cut, hidden}, "shows no frame"},
		{"refused, cut", [][][]byte{hidden, cut}, "shows no frame"},
		{"cut, malformed, refused", [][][]byte{cut, malformed, hidden}, "payload descriptor"},
		{"refused, malformed", [][][]byte{hidden, malformed}, "shows no frame"},
		{"cut twice", [][][]byte{cut, vp9Packetize(10, vp9Inter.bytes())[1:]}, "without its end"},
	} {
		s := &h264TestSample{seq: 10}
		ts := uint32(1000)
		for _, payloads := range tt.lost {
			s.add(ts, payloads...)
			ts += 3000
		}
		s.add(ts, vp9Packetize(10, vp9Key.bytes())...)

		frames, err := vp9Frames(s.packets)
		require.ErrorContains(t, err, tt.wants, tt.name)
		assert.Equal(t, []videoFrame{{lost: true, err: err}, wantVP9(t, ts, vp9Key.bytes())}, frames, tt.name)
	}

	// Losses with a frame between them are not merged. The error returned is the
	// one that is not routine.
	s := (&h264TestSample{seq: 10}).add(1000, cut...).add(4000, vp9Packetize(10, vp9Key.bytes())...).add(7000, hidden...)
	frames, err := vp9Frames(s.packets)
	require.ErrorIs(t, err, errUnsupportedFrame)
	require.Len(t, frames, 3)
	assert.ErrorIs(t, frames[0].err, errCutFrame)
	assert.Equal(t, videoFrame{lost: true, err: err}, frames[2])
}

// FuzzVP9Frames reads its input as records of [flags, length, payload]. The
// flags mark a timestamp change. Each block must be one frame unchanged, or a
// superframe that shows one frame.
func FuzzVP9Frames(f *testing.F) {
	for _, frames := range [][][]byte{
		vp9Layers(),
		{vp9Inter.bytes()},
		{vp9Hidden.bytes(), vp9Inter.bytes()},
		{vp9Key.bytes(), vp9TestFrame{inter: true, hidden: true, intraOnly: true}.bytes(), vp9LargeInter.bytes()},
		{vp9ExistingFrame},
	} {
		for _, mtu := range []int{200, 10} {
			var in []byte
			for _, flags := range []byte{0, 1} {
				for _, p := range vp9Packetize(mtu, frames...) {
					in = append(in, flags, byte(len(p)))
					in = append(in, p...)
					flags = 0
				}
			}
			f.Add(in)
		}
	}
	for _, tt := range vp9TestHeaders {
		frame := mustHex(f, tt.hex)
		for _, p := range [][]byte{slices.Concat([]byte{0x0c}, frame), slices.Concat([]byte{0x2c, 0x03, 0x00}, frame)} {
			f.Add(append([]byte{0, byte(len(p))}, p...))
		}
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		s := &h264TestSample{seq: 65530}
		ts := uint32(1<<32 - 6000)
		received := map[uint32][]byte{} // the VP9 data of each timestamp
		for len(in) >= 2 {
			flags, n := in[0], min(int(in[1]), len(in)-2)
			payload := in[2 : 2+n]
			in = in[2+n:]
			if flags&1 != 0 {
				ts += 3000
			}
			s.add(ts, payload)
			data, _ := new(codecs.VP9Packet).Unmarshal(payload)
			received[ts] = append(received[ts], data...)
		}

		frames, err := vp9Frames(s.packets)
		var losses []error
		for i, frame := range frames {
			if frame.lost {
				require.Error(t, frame.err)
				assert.Equal(t, videoFrame{lost: true, err: frame.err}, frame, "a lost frame holds only its error")
				assert.False(t, i > 0 && frames[i-1].lost, "two lost frames in a row")
				losses = append(losses, frame.err)

				continue
			}
			if frame.keyFrame {
				assert.Positive(t, frame.width*frame.height)
			}
			if !vp9HasIndex(frame.data) {
				assert.True(t, bytes.Equal(received[frame.timestamp], frame.data), "one frame, unchanged")
				h, err := parseVP9Header(frame.data)
				require.NoError(t, err)
				assert.True(t, h.shown)
				assert.Equal(t, h.keyFrame, frame.keyFrame)

				continue
			}

			layers := splitVP9Superframe(t, frame.data)
			assert.Greater(t, len(layers), 1)
			shown := 0
			for _, layer := range layers {
				h, err := parseVP9Header(layer)
				require.NoError(t, err)
				if h.shown {
					shown++
				}
			}
			assert.Equal(t, 1, shown)
		}

		// The error is one of the losses: one that is not routine, if any is.
		if len(losses) == 0 {
			require.NoError(t, err)

			return
		}
		assert.True(t, slices.ContainsFunc(losses, func(l error) bool { return errors.Is(err, l) }))
		if routineFrameError(err) {
			for _, l := range losses {
				assert.True(t, routineFrameError(l))
			}
		}
	})
}
