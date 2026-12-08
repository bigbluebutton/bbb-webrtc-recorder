package livekit

import (
	"bytes"
	"slices"
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVP9HeaderPrefix(t *testing.T) {
	media := bytes.Repeat([]byte{liveMedia}, 40)
	cat := func(parts ...[]byte) []byte { return slices.Concat(parts...) }
	// 15-bit picture ID, layer indices, flexible mode.
	start := []byte{0xb8, 0x81, 0x23, 0x10}
	inter := []byte{0xf8, 0x81, 0x23, 0x10, 0x02}
	structure := []byte{0xba, 0x81, 0x23, 0x10, 0x10, 0x01, 0x40, 0x00, 0xb4}
	key := []byte{
		0x83, 0x49, 0x83, 0x42, 0x00, 0x13, 0xf0, 0x0b, 0x38, 0x27, 0xf8,
		0x16, 0x78, 0x40, 0xe0, 0x90, 0x70, 0x63, 0x10, 0x00, 0x0a, 0x80,
	}
	// It ends at the end of a byte.
	upper := []byte{0x87, 0x02, 0x02, 0x00, 0x04, 0xfe, 0x02, 0xce, 0xc2, 0x47, 0x04, 0x83, 0x83, 0x0e, 0x02, 0x00, 0x69}
	refSize := []byte{0x86, 0x01, 0x10, 0x92, 0xf1, 0x61, 0x48, 0x00, 0x00, 0x44, 0x76}

	tests := []struct {
		name string
		pay  []byte
		want []byte
	}{
		{name: "empty", pay: nil, want: nil},
		{name: "key frame start", pay: cat(start, key, media), want: cat(start, key)},
		{name: "key frame start with a scalability structure", pay: cat(structure, key, media), want: cat(structure, key)},
		{name: "upper layer's start", pay: cat(start, upper, media), want: cat(start, upper)},
		{name: "middle of a frame", pay: cat([]byte{0xb0, 0x81, 0x23, 0x10}, key, media), want: []byte{0xb0, 0x81, 0x23, 0x10}},
		{name: "end of an inter frame", pay: cat([]byte{0xf4, 0x81, 0x23, 0x10, 0x02}, media), want: []byte{0xf4, 0x81, 0x23, 0x10, 0x02}},
		{name: "frame of its reference's size", pay: cat(inter, refSize, media), want: cat(inter, refSize[:8])},
		{name: "existing frame shown", pay: cat(inter, []byte{0x8a}), want: cat(inter, []byte{0x8a})},
		{name: "profile 1", pay: cat(start, []byte{0xa3}, key[1:], media), want: cat(start, []byte{0xa3}, key[1:8])},
		{name: "no frame marker", pay: cat(start, media), want: cat(start, media[:8])},
		{name: "header cut short", pay: cat(start, key[:21]), want: cat(start, key[:8])},
		{name: "start without its frame", pay: start, want: start},
		{name: "descriptor cut short", pay: start[:2], want: start[:2]},
		{name: "descriptor that cannot be read", pay: cat([]byte{0xb8, 0x81, 0x23, 0x0a}, media), want: cat([]byte{0xb8, 0x81, 0x23, 0x0a}, media[:4])},
		{name: "LiveKit padding", pay: make([]byte, 255), want: []byte{0x00}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertPrefix(t, vp9HeaderPrefix, tt.pay, tt.want)
		})
	}
}

// vp9Live is a VP9 camera of three spatial layers, whose payloads carry media
// past their headers. In picture 5, the top frame takes its size from a
// reference. A padding packet follows picture 8. Picture 30 loses a packet, so
// the writer resumes at key picture 40.
func vp9Live(t *testing.T) *corpus.Trace {
	t.Helper()

	tr, err := corpus.GenerateVP9(corpus.VP9Options{
		FPS: 30, Frames: 60, KeyInterval: 20, SpatialLayers: 3, KeyPackets: 2, DeltaPackets: 2,
		KeyPLen: 200, DeltaPLen: 140, SpreadUs: 2000, StartSeq: 2000, StartTS: 90000, SSRC: 4242,
	})
	require.NoError(t, err)

	const perPicture = 3 * 2
	for i := range tr.Records {
		r := &tr.Records[i]
		if i == 5*perPicture+4 {
			// An error resilient inter frame, then found_ref.
			r.Pay = append(r.Pay[:5:5], 0x87, 0x04, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00)
		}
		assert.NotContains(t, r.Pay, byte(liveMedia), "the media byte must tell media apart")
		r.Pay = withMedia(*r)
	}

	tr.Records, err = corpus.Apply(tr.Records,
		corpus.DropSeqs(2000+30*perPicture+1),
		corpus.Padding(2000+9*perPicture-1, 1, 255),
		corpus.EOFAt(tr.Records[len(tr.Records)-1].AtUs+50000))
	require.NoError(t, err)
	require.NoError(t, tr.Validate())

	return tr
}

func TestTraceCaptureVP9(t *testing.T) {
	testHeaderCapture(t, vp9Live(t), func([]byte) int { return 0 })
}
