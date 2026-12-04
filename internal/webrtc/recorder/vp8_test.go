package recorder

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// unreadableVP8 has the X bit with no extension byte after it.
var unreadableVP8 = []byte{0x80}

// The custom VP8 assembler logs and counts a discarded frame the way
// PushVideoSample does. LiveKit's 8x8 blank key frames are routine.
func TestWebmRecorderReportsDiscardedVP8Frames(t *testing.T) {
	filler := bytes.Repeat([]byte{0xaa}, 100)
	noStartCode := corpus.VP8Payload(2, true, true, 8, 8)
	noStartCode[7] = 0 // the start code's first byte, after the 4-byte descriptor
	for _, tt := range []struct {
		name string
		// frame is the payloads of the frame after a valid key frame.
		frame [][]byte
		// warned are the starts of the messages logged at Warn.
		warned []string
		reason string
	}{
		{"blank key frame", [][]byte{corpus.VP8Payload(2, true, true, 8, 8)}, nil, "routine"},
		{"oversized key frame", [][]byte{corpus.VP8Payload(2, true, true, 9000, 9000)},
			[]string{"Discarding invalid VP8 frame: invalid dimensions: 9000x9000"}, "invalid"},
		{"short delta frame", [][]byte{corpus.VP8Payload(2, true, false, 0, 0)},
			[]string{"Discarding malformed VP8 frame: frame too small"}, "malformed"},
		{"small key frame without its start code", [][]byte{noStartCode},
			[]string{"Discarding malformed VP8 frame: key frame without its start code"}, "malformed"},
		{"packet the assembler cannot read", [][]byte{corpus.VP8Payload(2, true, false, 0, 0), unreadableVP8},
			[]string{"Discarding malformed VP8 frame: seq=3"}, "malformed"},
		{"frame over maxFrameSize", [][]byte{
			append(corpus.VP8Payload(2, true, false, 0, 0), filler...),
			append(corpus.VP8Payload(2, false, false, 0, 0), filler...),
		}, []string{"Frame exceeds max size"}, "too_large"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := NewWebmRecorder(filepath.Join(t.TempDir(), "video.webm"), 0o600, 256, 32, true, false)
			rec.SetHasVideo(true)
			rec.maxFrameSize = 150

			warned := warnings(func() {
				seq := uint16(1)
				for i, frame := range [][][]byte{{corpus.VP8Payload(1, true, true, 640, 480)}, tt.frame} {
					for j, payload := range frame {
						rec.PushVideo(&rtp.Packet{
							Header:  rtp.Header{SequenceNumber: seq, Timestamp: uint32(i) * 3000, Marker: j == len(frame)-1},
							Payload: payload,
						})
						seq++
					}
				}
			})
			rec.Close()

			require.Len(t, warned, len(tt.warned), "%q", warned)
			for i, want := range tt.warned {
				assert.True(t, strings.HasPrefix(warned[i], want), "%q", warned[i])
			}
			stats := rec.GetStats().Video
			assert.Equal(t, map[string]int{tt.reason: 1}, stats.DiscardedFrames)
			assert.Equal(t, 1, stats.WrittenSamples)
			stats.DiscardedFrames[tt.reason] = 0
			assert.Equal(t, map[string]int{tt.reason: 1}, rec.GetStats().Video.DiscardedFrames, "GetStats copies the map")
		})
	}
}

// A run of unreadable packets counts as one malformed frame. While the
// recording waits for a key frame, nothing is counted.
func TestWebmRecorderCountsNoUnreadableVP8PacketWhileWaitingForAKeyFrame(t *testing.T) {
	key := func(pic uint16) []byte { return corpus.VP8Payload(pic, true, true, 640, 480) }
	for _, tt := range []struct {
		name string
		// frames holds each frame's payloads, one packet per payload.
		frames  [][][]byte
		written int
		// warned is the start of the one message logged at Warn, if any.
		warned    string
		discarded map[string]int
	}{
		{"three in one frame", [][][]byte{
			{key(1)}, {corpus.VP8Payload(2, true, false, 0, 0), unreadableVP8, unreadableVP8, unreadableVP8}, {key(3)},
		}, 2, "Discarding malformed VP8 frame: seq=3", map[string]int{"malformed": 1}},
		{"before the first key frame", [][][]byte{{unreadableVP8}, {key(1)}}, 1, "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := NewWebmRecorder(filepath.Join(t.TempDir(), "video.webm"), 0o600, 256, 32, true, false)
			rec.SetHasVideo(true)

			seq := uint16(1)
			warned := warnings(func() {
				for i, frame := range tt.frames {
					for j, payload := range frame {
						rec.PushVideo(&rtp.Packet{
							Header:  rtp.Header{SequenceNumber: seq, Timestamp: uint32(i) * 3000, Marker: j == len(frame)-1},
							Payload: payload,
						})
						seq++
					}
				}
			})
			rec.Close()

			stats := rec.GetStats().Video
			assert.Equal(t, tt.written, stats.WrittenSamples)
			assert.Equal(t, tt.discarded, stats.DiscardedFrames)
			if tt.warned == "" {
				assert.Empty(t, warned)
			} else {
				require.Len(t, warned, 1)
				assert.True(t, strings.HasPrefix(warned[0], tt.warned), warned[0])
			}
		})
	}
}

// At a simulcast layer switch, LiveKit cuts a frame: the new layer's key frame
// starts right after the cut frame's last packet. At a pause without RTX,
// padding comes between them. A frame cut after a lost packet is a loss,
// which the recorder does not count. A packet the assembler cannot read makes
// its frame malformed.
func TestWebmRecorderCountsACutVP8FrameAsRoutine(t *testing.T) {
	for _, tt := range []struct {
		name string
		// gap is how many sequence numbers are missing before the key frame.
		gap uint16
		// samples pushes each sample with PushVideoSample, else each packet
		// with PushVideoAt. follows is the Follows of the key frame's sample.
		// malformed adds a packet the assembler cannot read to the cut frame.
		samples, follows, malformed bool

		warned    string
		discarded map[string]int
	}{
		{name: "cut", samples: true, follows: true, discarded: map[string]int{"routine": 1}},
		{name: "cut, pushed one packet at a time", discarded: map[string]int{"routine": 1}},
		{name: "cut at a pause", gap: 1, samples: true, follows: true, discarded: map[string]int{"routine": 1}},
		{name: "cut after a lost packet", gap: 1, samples: true, warned: "Discarding incomplete VP8 frame"},
		{name: "cut after a lost packet, pushed one packet at a time", gap: 1, warned: "Discarding incomplete VP8 frame"},
		{name: "packet the assembler cannot read", samples: true, follows: true, malformed: true,
			warned: "Discarding malformed VP8 frame", discarded: map[string]int{"malformed": 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := NewWebmRecorder(filepath.Join(t.TempDir(), "video.webm"), 0o600, 256, 32, true, false)
			rec.SetHasVideo(true)

			seq := uint16(1)
			packet := func(ts uint32, marker bool, payload []byte) ArrivedPacket {
				defer func() { seq++ }()

				return ArrivedPacket{Packet: &rtp.Packet{
					Header:  rtp.Header{SequenceNumber: seq, Timestamp: ts, Marker: marker},
					Payload: payload,
				}, At: time.Now()}
			}
			first := VideoSample{Packets: []ArrivedPacket{packet(0, true, corpus.VP8Payload(1, true, true, 640, 480))}}
			cut := VideoSample{Packets: []ArrivedPacket{packet(3000, false, corpus.VP8Payload(2, true, false, 0, 0))}, Follows: true}
			if tt.malformed {
				cut.Packets = append(cut.Packets, packet(3000, false, unreadableVP8))
			}
			seq += tt.gap
			key := VideoSample{Packets: []ArrivedPacket{packet(6000, true, corpus.VP8Payload(3, true, true, 640, 480))}, Follows: tt.follows}

			warned := warnings(func() {
				for _, s := range []VideoSample{first, cut, key} {
					if tt.samples {
						rec.PushVideoSample(s)

						continue
					}
					for _, p := range s.Packets {
						rec.PushVideoAt(p.Packet, p.At)
					}
				}
			})
			rec.Close()

			stats := rec.GetStats().Video
			assert.Equal(t, 2, stats.WrittenSamples, "both key frames")
			assert.Equal(t, tt.discarded, stats.DiscardedFrames)
			if tt.warned == "" {
				assert.Empty(t, warned)
			} else {
				require.Len(t, warned, 1)
				assert.True(t, strings.HasPrefix(warned[0], tt.warned), warned[0])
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
