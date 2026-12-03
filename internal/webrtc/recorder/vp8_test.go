package recorder

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// VP8 payloads that are only a payload descriptor, with and without the
// start bit, carry no frame header to read.
var descriptorOnlyPayloads = [][]byte{{0x10}, {0x80, 0x00}, {0x90, 0x00}, {0x90, 0x80, 0x81, 0x02}}

func TestVP8HelpersOnDescriptorOnlyPayloads(t *testing.T) {
	for _, payload := range descriptorOnlyPayloads {
		p := &rtp.Packet{Payload: payload}
		assert.False(t, IsVP8KeyFrame(p), "%x", payload)

		width, height := GetVP8KFDimension(p)
		assert.Zero(t, width, "%x", payload)
		assert.Zero(t, height, "%x", payload)
	}
}

func TestWebmRecorderDescriptorOnlyVideoPackets(t *testing.T) {
	for _, custom := range []bool{false, true} {
		rec := NewWebmRecorder(filepath.Join(t.TempDir(), "video.webm"), 0o600, 256, 32, custom, false)
		rec.SetHasVideo(true)

		assert.NotPanics(t, func() {
			for i, payload := range descriptorOnlyPayloads {
				rec.PushVideo(&rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(i), Timestamp: 3000}, Payload: payload})
			}
		}, "custom sampler %v", custom)

		rec.Close()
	}
}

// A key frame of several packets takes its block key flag and its
// KeyframeCount from its first packet.
func TestWebmRecorderFlagsKeyFramesThatSpanPackets(t *testing.T) {
	tr, err := corpus.GenerateVP8(corpus.VP8Options{FPS: 30, Frames: 90, KeyInterval: 30, KeyPackets: 3})
	require.NoError(t, err)

	for _, custom := range []bool{true, false} {
		file := filepath.Join(t.TempDir(), "video.webm")
		rec := NewWebmRecorder(file, 0o600, 256, 32, custom, false)
		rec.SetHasVideo(true)

		for _, r := range tr.Records {
			if p := r.Packet(); p != nil {
				rec.PushVideo(p)
			}
		}
		rec.Close()

		s, err := oracle.SummarizeWebM(file)
		require.NoError(t, err)
		video := s.Track("V_VP8")
		require.NotNil(t, video)
		assert.Equal(t, 3, video.VP8Keyframes, "custom sampler %v", custom)
		assert.NoError(t, video.CheckVP8KeyFlags(), "custom sampler %v", custom)
		assert.Equal(t, 3, rec.GetStats().Video.KeyframeCount, "custom sampler %v", custom)
	}
}

// The custom assembler words a discarded frame as PushVideoSample does.
// LiveKit's blank key frames, 8x8, are routine.
func TestWebmRecorderLogsDiscardedVP8Frames(t *testing.T) {
	for _, tt := range []struct {
		name    string
		payload []byte
		// warned are the starts of the messages logged at Warn.
		warned []string
	}{
		{"blank key frame", corpus.VP8Payload(2, true, true, 8, 8), nil},
		{"oversized key frame", corpus.VP8Payload(2, true, true, 9000, 9000),
			[]string{"Discarding invalid VP8 frame: invalid dimensions: 9000x9000"}},
		{"short delta frame", corpus.VP8Payload(2, true, false, 0, 0),
			[]string{"Discarding malformed VP8 frame: frame too small"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := NewWebmRecorder(filepath.Join(t.TempDir(), "video.webm"), 0o600, 256, 32, true, false)
			rec.SetHasVideo(true)

			warned := warnings(func() {
				for i, payload := range [][]byte{corpus.VP8Payload(1, true, true, 640, 480), tt.payload} {
					rec.PushVideo(&rtp.Packet{
						Header:  rtp.Header{SequenceNumber: uint16(i + 1), Timestamp: uint32(i) * 3000, Marker: true},
						Payload: payload,
					})
				}
			})
			rec.Close()

			require.Len(t, warned, len(tt.warned), "%q", warned)
			for i, want := range tt.warned {
				assert.True(t, strings.HasPrefix(warned[i], want), "%q", warned[i])
			}
		})
	}
}

// GetVP8KFDimension is handed the packet that completes a key frame, which can
// carry less than a key frame header.
func TestWebmRecorderKeyFrameWithShortLastPacket(t *testing.T) {
	keyFrame := func(seq uint16, ts uint32) []*rtp.Packet {
		return []*rtp.Packet{
			{Header: rtp.Header{SequenceNumber: seq, Timestamp: ts}, Payload: []byte{
				0x10, 0x10, 0x02, 0x00, 0x9d, 0x01, 0x2a, 0x80, 0x02, 0xe0, 0x01, 0xaa, 0xaa,
			}},
			{Header: rtp.Header{SequenceNumber: seq + 1, Timestamp: ts, Marker: true}, Payload: []byte{0x00, 0xa0, 0xa1, 0xa2}},
		}
	}

	rec := NewWebmRecorder(filepath.Join(t.TempDir(), "video.webm"), 0o600, 256, 32, false, false)
	rec.SetHasVideo(true)

	assert.NotPanics(t, func() {
		for _, p := range append(keyFrame(1, 3000), keyFrame(3, 6000)...) {
			rec.PushVideo(p)
		}
	})

	rec.Close()
}
