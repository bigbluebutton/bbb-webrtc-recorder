package corpus

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each frame of a picture takes the tag, in the packet that starts it.
func TestTagVP9Frame(t *testing.T) {
	for _, layers := range []int{1, 3} {
		tr, err := GenerateVP9(VP9Options{FPS: 30, Frames: 2, SpatialLayers: layers, KeyPackets: 2, DeltaPackets: 2})
		require.NoError(t, err)

		for i, r := range tr.Records {
			payload := r.Packet().Payload
			want := bytes.Clone(payload)

			p := vp9Packet(t, r)
			require.Equal(t, p.B, TagVP9Frame(payload, 0xDEADBEEF), "record %d", i)
			if !p.B {
				assert.Equal(t, want, payload, "record %d", i)

				continue
			}

			desc := len(payload) - len(p.Payload)
			h, err := ParseVP9Header(p.Payload)
			require.NoError(t, err)
			at := desc + h.Len
			assert.Equal(t, want[:at], payload[:at], "record %d: the descriptor and the header are unchanged", i)
			assert.Equal(t, want[at+8:], payload[at+8:], "record %d: so is what follows the tag", i)

			v, ok := TaggedFrame(payload[desc:])
			require.True(t, ok, "record %d", i)
			assert.Equal(t, uint32(0xDEADBEEF), v)
		}
	}
}

func TestTagVP9FrameRefuses(t *testing.T) {
	tr, err := GenerateVP9(VP9Options{FPS: 30, Frames: 1, KeyPackets: 1})
	require.NoError(t, err)

	// The descriptor and the header, then 7 bytes: one short of the tag.
	p := append(bytes.Clone(tr.Records[0].Pay), make([]byte, 7)...)
	want := bytes.Clone(p)
	assert.False(t, TagVP9Frame(p, 1))
	assert.Equal(t, want, p)
	assert.True(t, TagVP9Frame(append(p, 0), 1), "one byte longer")

	middle := append(p, 0)
	middle[0] &^= 0x08
	assert.False(t, TagVP9Frame(middle, 1), "a packet that starts no frame")
	assert.False(t, TagVP9Frame(tr.Records[0].Pay[:10], 1), "a header cut short")

	profile1 := tr.Records[0].Packet().Payload
	profile1[len(profile1)-len(vp9Packet(t, tr.Records[0]).Payload)] |= 0x20
	want = bytes.Clone(profile1)
	assert.False(t, TagVP9Frame(profile1, 1), "a header of profile 1")
	assert.Equal(t, want, profile1)

	assert.False(t, TagVP9Frame([]byte{0x88}, 1), "a descriptor cut short")
	assert.False(t, TagVP9Frame(make([]byte, 255), 1), "padding")
	assert.False(t, TagVP9Frame(nil, 1))
}
