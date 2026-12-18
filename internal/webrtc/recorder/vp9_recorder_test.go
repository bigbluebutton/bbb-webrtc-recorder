package recorder

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// vp9Stream pushes pictures to a recorder as samples, one per picture, with
// consecutive sequence numbers and 15 fps timestamps.
type vp9Stream struct {
	rec *WebmRecorder
	seq uint16
	ts  uint32
}

func (s *vp9Stream) sample(payloads [][]byte) VideoSample {
	sample := VideoSample{Follows: true}
	for i, p := range payloads {
		sample.Packets = append(sample.Packets, ArrivedPacket{
			Packet: &rtp.Packet{
				Header:  rtp.Header{SequenceNumber: s.seq, Timestamp: s.ts, SSRC: 1234, Marker: i == len(payloads)-1},
				Payload: p,
			},
			At: time.Now(),
		})
		s.seq++
	}
	s.ts += 6000

	return sample
}

func (s *vp9Stream) push(payloads [][]byte) {
	s.rec.PushVideoSample(s.sample(payloads))
	time.Sleep(time.Second / 15)
}

func newVP9Recorder(t *testing.T) (*WebmRecorder, *frameRequester) {
	t.Helper()

	rec := NewWebmRecorder(filepath.Join(t.TempDir(), "camera.webm"), 0o600, 256, 32, true, false)
	rec.WithContext(testSessionContext())
	rec.SetHasVideo(true)
	require.NoError(t, rec.SetVideoCodec(CodecVP9))

	req := &frameRequester{}
	rec.SetKeyframeRequester(req)

	return rec, req
}

func TestCodecVP9KeyFrameStart(t *testing.T) {
	assert.False(t, CodecVP9.KeyFrameStart(nil))

	layers := vp9Packetize(1200, vp9Layers()...)
	parts := vp9Packetize(10, vp9Key.bytes())
	for _, tt := range []struct {
		name   string
		packet rtp.Packet
		want   bool
	}{
		{"key frame", rtp.Packet{Payload: layers[0]}, true},
		{"first packet of a key frame", rtp.Packet{Payload: parts[0]}, true},
		{"second packet of a key frame", rtp.Packet{Payload: parts[1]}, false},
		{"upper layer of a key picture", rtp.Packet{Payload: layers[1]}, false},
		{"inter frame", rtp.Packet{Payload: vp9Packetize(1200, vp9Inter.bytes())[0]}, false},
		{"existing frame", rtp.Packet{Payload: vp9Packetize(1200, vp9ExistingFrame)[0]}, false},
		{"padding", rtp.Packet{Header: rtp.Header{Padding: true}, Payload: layers[0]}, false},
		{"descriptor with no VP9 byte", rtp.Packet{Payload: []byte{0x0c}}, false},
		{"empty", rtp.Packet{}, false},
	} {
		assert.Equal(t, tt.want, CodecVP9.KeyFrameStart(&tt.packet), tt.name)
	}
}

func TestWebmRecorderWritesVP9ToWebM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec, req := newVP9Recorder(t)
		s := &vp9Stream{rec: rec, seq: 65534, ts: 1<<32 - 3000}
		s.push(vp9Packetize(10, vp9Layers()...))
		s.push(vp9Packetize(10, vp9Inter.bytes()))
		s.push(vp9Packetize(10, vp9ExistingFrame))
		rec.Close()

		doc := readContainer(t, rec.GetFilePath())
		assert.Equal(t, "webm", doc.Header.DocType)
		require.Len(t, doc.Segment.Tracks.TrackEntry, 1)
		entry := doc.Segment.Tracks.TrackEntry[0]
		assert.Equal(t, "V_VP9", entry.CodecID)
		assert.Equal(t, uint64(640), entry.Video.PixelWidth, "the top layer's")
		assert.Equal(t, uint64(360), entry.Video.PixelHeight)
		assert.Empty(t, entry.CodecPrivate)

		assert.Equal(t, []writtenBlock{
			{true, 0, string(wantVP9(t, 0, vp9Layers()...).data)},
			{false, 66, string(vp9Inter.bytes())},
			{false, 133, string(vp9ExistingFrame)},
		}, readVideoBlocks(t, rec.GetFilePath()))
		assert.Zero(t, req.count())
		assert.Equal(t, []string{"video/vp9"}, rec.Codecs())
	})
}

func TestWebmRecorderVP9SampleCostPerPictureIsFlat(t *testing.T) {
	costPerPicture := func(pictures int) time.Duration {
		best := time.Duration(math.MaxInt64)
		for range 3 {
			rec, _ := newVP9Recorder(t)
			sample := VideoSample{Follows: true}
			for i := range pictures {
				frame := vp9Inter.bytes()
				if i == 0 {
					frame = vp9Key.bytes()
				}
				sample.Packets = append(sample.Packets, ArrivedPacket{
					Packet: &rtp.Packet{
						Header: rtp.Header{
							SequenceNumber: uint16(i),
							Timestamp:      uint32(i * 6000),
							SSRC:           1234,
							Marker:         i == pictures-1,
						},
						Payload: vp9Packetize(1200, frame)[0],
					},
					At: time.Now(),
				})
			}

			start := time.Now()
			rec.PushVideoSample(sample)
			best = min(best, time.Since(start))
			rec.Close()
		}

		return best / time.Duration(pictures)
	}

	few, many := costPerPicture(1000), costPerPicture(16000)
	require.Less(t, many, 2*few, "a picture costs %v in a sample of 1000, %v in one of 16000", few, many)
}

func TestWebmRecorderVP9WaitsForAKeyPictureAfterALostOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec, req := newVP9Recorder(t)
		s := &vp9Stream{rec: rec}
		inter := vp9Packetize(10, vp9Inter.bytes())
		s.push(vp9Packetize(10, vp9Key.bytes()))
		s.push(inter)
		s.push(inter[:1]) // cut
		s.push(inter)
		// The base layer is an inter frame, so decoding cannot start here.
		s.push(vp9Packetize(10, vp9Inter.bytes(), vp9Key.bytes()))
		s.push(vp9Packetize(10, vp9Layers()...))
		s.push(inter)
		rec.Close()

		assert.Equal(t, []writtenBlock{
			{true, 0, string(vp9Key.bytes())},
			{false, 66, string(vp9Inter.bytes())},
			{true, 333, string(wantVP9(t, 0, vp9Layers()...).data)},
			{false, 400, string(vp9Inter.bytes())},
		}, readVideoBlocks(t, rec.GetFilePath()))
		assert.Equal(t, 1, req.count())
	})
}

func TestWebmRecorderVP9ReportsLosses(t *testing.T) {
	key, inter := vp9Packetize(10, vp9Key.bytes()), vp9Packetize(10, vp9Inter.bytes())
	profile1 := vp9Inter.bytes()
	profile1[0] |= 0x20
	indexed := vp9Superframe([][]byte{vp9Inter.bytes(), vp9Inter.bytes()})

	const (
		invalid   = "Discarding invalid video/vp9 frame: "
		malformed = "Discarding malformed video/vp9 frame: "
	)
	for _, tt := range []struct {
		name     string
		payloads [][]byte
		reason   string
		warning  string
	}{
		{name: "frame without its end", payloads: inter[:1], reason: "routine"},
		{name: "frame without its start", payloads: inter[1:], reason: "routine"},
		{name: "base layer missing", payloads: vp9Packetize(1200, vp9Layers()...)[1:], reason: "routine"},
		{name: "profile 1", payloads: vp9Packetize(10, profile1), reason: "invalid", warning: invalid},
		{
			name: "oversized", payloads: vp9Packetize(10, vp9TestFrame{inter: true, width: 65536, height: 16}.bytes()),
			reason: "invalid", warning: invalid,
		},
		{name: "superframe index", payloads: vp9Packetize(100, indexed), reason: "invalid", warning: invalid},
		{name: "no frame shown", payloads: vp9Packetize(10, vp9Hidden.bytes()), reason: "invalid", warning: invalid},
		{name: "9 frames", payloads: slices.Repeat(vp9Packetize(100, vp9Key.bytes()), 9), reason: "invalid", warning: invalid},
		{
			name: "two frames shown", payloads: vp9Packetize(10, vp9Inter.bytes(), vp9Inter.bytes()),
			reason: "invalid", warning: invalid,
		},
		{name: "unreadable descriptor", payloads: [][]byte{{0x80}}, reason: "malformed", warning: malformed},
		{name: "unreadable header", payloads: [][]byte{{0x0c, 0x01}}, reason: "malformed", warning: malformed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec, _ := newVP9Recorder(t)
				s := &vp9Stream{rec: rec}
				s.push(key)
				logged := warnings(func() {
					for range 2 {
						s.push(tt.payloads)
						s.push(key)
					}
				})
				rec.Close()

				assert.Equal(t, map[string]int{tt.reason: 2}, rec.GetStats().Video.DiscardedFrames)
				if tt.warning == "" {
					assert.Empty(t, logged)

					return
				}
				require.Len(t, logged, 1, "the second one is logged at Debug")
				assert.True(t, strings.HasPrefix(logged[0], tt.warning+"VP9 picture at timestamp 6000"), logged[0])
			})
		})
	}
}

// vp9Pictures reads a testdata stream: the frames of each of its superframes.
func vp9Pictures(t *testing.T, name string) [][][]byte {
	t.Helper()

	file, err := os.Open(filepath.Join("testdata", name))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	r, _, err := ivfreader.NewWith(file)
	require.NoError(t, err)

	var pictures [][][]byte
	for {
		data, _, err := r.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return pictures
		}
		require.NoError(t, err)
		pictures = append(pictures, splitVP9Superframe(t, data))
	}
}

// pictureHashes returns the hash of each picture of file, scaled to size.
// decoder is ffmpeg's options for another decoder than its default one.
func pictureHashes(t *testing.T, file, size string, decoder ...string) []string {
	t.Helper()

	args := append([]string{"-nostdin", "-v", "error", "-xerror"}, decoder...)
	args = append(args, "-i", file, "-vf", "scale="+size, "-f", "framemd5", "-")
	out, err := exec.Command("ffmpeg", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	var hashes []string
	for line := range strings.Lines(string(out)) {
		if !strings.HasPrefix(line, "#") {
			hashes = append(hashes, strings.TrimSpace(line[strings.LastIndex(line, ",")+1:]))
		}
	}

	return hashes
}

// vp9TopLayerHashes is pictureHashes of each picture's last frame, when
// every frame is shown. Each frame gets its own timestamp: ffmpeg keeps only
// one of the frames that share one.
func vp9TopLayerHashes(t *testing.T, pictures [][][]byte, size string) []string {
	t.Helper()

	ivf := make([]byte, 32)
	copy(ivf, "DKIF\x00\x00\x20\x00VP90")
	binary.LittleEndian.PutUint32(ivf[16:], 15) // frames per second
	binary.LittleEndian.PutUint32(ivf[20:], 1)
	frames := slices.Concat(pictures...)
	for i, frame := range frames {
		ivf = binary.LittleEndian.AppendUint32(ivf, uint32(len(frame)))
		ivf = binary.LittleEndian.AppendUint64(ivf, uint64(i))
		ivf = append(ivf, frame...)
	}
	file := filepath.Join(t.TempDir(), "layers.ivf")
	require.NoError(t, os.WriteFile(file, ivf, 0o600))

	hashes := pictureHashes(t, file, size)
	require.Len(t, hashes, len(frames))
	var top []string
	for _, p := range pictures {
		top = append(top, hashes[len(p)-1])
		hashes = hashes[len(p):]
	}

	return top
}

// The streams are from vp9_spatial_svc_encoder, an example program of libvpx
// 1.17.0. Each has 24 pictures of 2 or 3 spatial layers:
//
//	ffmpeg -f lavfi -i testsrc=size=<W>x<H>:rate=15 -frames:v 24 -pix_fmt yuv420p in.yuv
//	vp9_spatial_svc_encoder -f 24 -w <W> -h <H> -t 1/15 -sp 7 -b 200 \
//	  --rc-end-usage=1 --lag-in-frames=0 <options> in.yuv -o <name>
func TestWebmRecorderVP9DecodesWithFFmpeg(t *testing.T) {
	requireFFmpeg(t)

	for _, tt := range []struct {
		name, size string
		layers     int
		// One of every step pictures is written.
		step int
		// grows reports whether hiding makes some frame longer.
		grows bool
	}{
		// -k 24 -sl 2 -tl 3 -tlm 3 -r 1/1,1/1
		// Every frame is error resilient and, with 3 temporal layers, states
		// its size.
		{name: "vp9-one-size.ivf", size: "320:180", layers: 2, step: 1},
		// -k 24 -sl 3 -tl 3 -tlm 3 -r 1/4,1/2,1/1
		// As above. The header of a frame over 448 pixels wide has a field
		// that makes it fill its last byte in some frames.
		{name: "vp9-three-sizes.ivf", size: "960:64", layers: 3, step: 1, grows: true},
		// -k 8 -sl 3 -tl 1 -r "1/4,1/2,1/1 multi-frame-contexts=1"
		// No frame is error resilient. After a key picture, every frame has
		// the size of a reference, so only the key pictures are written.
		{name: "vp9-reference-size.ivf", size: "320:180", layers: 3, step: 8, grows: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pictures := vp9Pictures(t, tt.name)
			require.Len(t, pictures, 24)

			rec, _ := newVP9Recorder(t)
			s := &vp9Stream{rec: rec, seq: 65000, ts: 1<<32 - 6000}
			var written [][][]byte
			for i, frames := range pictures {
				require.Len(t, frames, tt.layers)
				rec.PushVideoSample(s.sample(vp9Packetize(300, frames...)))
				if i%tt.step == 0 {
					written = append(written, frames)
				}
			}
			rec.Close()

			blocks := readVideoBlocks(t, rec.GetFilePath())
			require.Len(t, blocks, 24/tt.step)
			grows := false
			for i, b := range blocks {
				for j, frame := range splitVP9Superframe(t, []byte(b.data)) {
					grows = grows || len(frame) > len(written[i][j])
				}
			}
			assert.Equal(t, tt.grows, grows)

			errs, decoded := ffmpegDecode(t, rec.GetFilePath())
			assert.Empty(t, errs)
			assert.Equal(t, len(blocks), decoded)
			assert.Equal(t, vp9TopLayerHashes(t, written, tt.size), pictureHashes(t, rec.GetFilePath(), tt.size))
		})
	}
}
