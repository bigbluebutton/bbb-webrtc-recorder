package recorder

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAV1Recorder(t *testing.T) (*WebmRecorder, *frameRequester) {
	t.Helper()

	rec := NewWebmRecorder(filepath.Join(t.TempDir(), "camera.webm"), 0o600, 256, 32, true, false)
	rec.WithContext(testSessionContext())
	rec.SetHasVideo(true)
	require.NoError(t, rec.SetVideoCodec(CodecAV1))

	req := &frameRequester{}
	rec.SetKeyframeRequester(req)

	return rec, req
}

// av1TestPayloads sends the unit of obus in packets of up to 100 bytes.
func av1TestPayloads(obus ...av1TestOBU) [][]byte {
	return av1TestPacketizer{mtu: 100}.packetize(av1TestRaw(obus)...)
}

// av1TestBlock is the data of the block that holds the unit of obus.
func av1TestBlock(obus ...av1TestOBU) string {
	return string(bytes.Join(av1TestWant(obus), nil))
}

func TestCodecAV1KeyFrameStart(t *testing.T) {
	assert.False(t, CodecAV1.KeyFrameStart(nil))

	stream := av1TestStreamOf(t, "libaom")
	key := []av1TestOBU{stream.sh, stream.real(t, "key")}
	whole := av1TestPacketizer{mtu: 1200, n: []int{0}}
	small := av1TestPacketizer{mtu: 20, n: []int{0}}
	one := func(pk av1TestPacketizer, obus ...av1TestOBU) []byte { return pk.packetize(av1TestRaw(obus)...)[0] }
	for _, tt := range []struct {
		name   string
		packet rtp.Packet
		want   bool
	}{
		{"key unit", rtp.Packet{Payload: one(whole, key...)}, true},
		{"first packet of a key unit", rtp.Packet{Payload: one(small, key...)}, true},
		{"second packet of a key unit", rtp.Packet{Payload: small.packetize(av1TestRaw(key)...)[1]}, false},
		{"key unit with W = 0", rtp.Packet{Payload: one(av1TestPacketizer{mtu: 1200, w0: true, n: []int{0}}, key...)}, false},
		{"key unit without N", rtp.Packet{Payload: one(av1TestPacketizer{mtu: 1200}, key...)}, false},
		{"key frame with no sequence header", rtp.Packet{Payload: one(whole, key[1])}, false},
		{"inter frame", rtp.Packet{Payload: one(whole, stream.real(t, "inter"))}, false},
		{"inter frame after a sequence header", rtp.Packet{Payload: one(whole, stream.sh, stream.real(t, "inter"))}, false},
		{"show_existing_frame", rtp.Packet{Payload: one(whole, stream.sh, stream.real(t, "show_existing_frame"))}, false},
		{"padding", rtp.Packet{Header: rtp.Header{Padding: true}, Payload: one(whole, key...)}, false},
		{"aggregation header alone", rtp.Packet{Payload: []byte{0x18}}, false},
		{"empty", rtp.Packet{}, false},
	} {
		assert.Equal(t, tt.want, CodecAV1.KeyFrameStart(&tt.packet), tt.name)
	}
}

func TestWebmRecorderWritesAV1ToWebM(t *testing.T) {
	stream := av1TestStreamOf(t, "libaom")
	key := []av1TestOBU{av1TestOBUOf(av1.OBUTemporalDelimiter, 0), stream.sh, stream.real(t, "key")}
	hidden := []av1TestOBU{stream.real(t, "hidden inter"), stream.real(t, "inter")}
	existing := []av1TestOBU{stream.real(t, "show_existing_frame")}

	synctest.Test(t, func(t *testing.T) {
		rec, req := newAV1Recorder(t)
		s := &vp9Stream{rec: rec, seq: 65534, ts: 1<<32 - 3000}
		s.push(av1TestPayloads(key...))
		s.push(av1TestPayloads(hidden...))
		s.push(av1TestPayloads(existing...))
		rec.Close()

		doc := readContainer(t, rec.GetFilePath())
		assert.Equal(t, "webm", doc.Header.DocType)
		require.Len(t, doc.Segment.Tracks.TrackEntry, 1)
		entry := doc.Segment.Tracks.TrackEntry[0]
		want := av1TestKey(t, 0, key...)
		assert.Equal(t, "V_AV1", entry.CodecID)
		assert.Equal(t, uint64(320), entry.Video.PixelWidth)
		assert.Equal(t, uint64(240), entry.Video.PixelHeight)
		assert.Equal(t, want.codecPrivate, entry.CodecPrivate)

		assert.Equal(t, []writtenBlock{
			{true, 0, av1TestBlock(key...)},
			{false, 66, av1TestBlock(hidden...)},
			{false, 133, av1TestBlock(existing...)},
		}, readVideoBlocks(t, rec.GetFilePath()))
		summary, err := oracle.SummarizeWebM(rec.GetFilePath())
		require.NoError(t, err)
		require.NoError(t, summary.Track(oracle.CodecAV1).CheckAV1())
		assert.Zero(t, req.count())
		assert.Equal(t, []string{"video/av1"}, rec.Codecs())
		assert.Empty(t, rec.GetStats().Video.DiscardedFrames)
	})
}

func TestWebmRecorderAV1ReportsLosses(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	key := []av1TestOBU{stream.sh, stream.frame(av1TestFrame{})}
	inter := stream.frame(av1TestInter)
	whole := av1TestPayloads(key...)
	parts := av1TestPacketizer{mtu: 20}.packetize(av1TestRaw(key)...)
	sized := func(width, height int) [][]byte {
		s := newAV1TestStream(t, av1TestSeq420(width, height))

		return av1TestPayloads(s.sh, s.frame(av1TestFrame{}))
	}
	profile1 := newAV1TestStream(t, av1TestSeq{profile: 1, width: 320, height: 240})
	// A fragment that goes on over every packet: Z is 0 in the first only.
	chunk := av1TestBytes(1, 1<<16)
	large := slices.Repeat([][]byte{append([]byte{0xd0}, chunk...)}, maxVideoFrameSize/len(chunk)+1)
	large[0] = append([]byte{0x50, 0x30}, chunk...)

	const (
		invalid   = "Discarding invalid video/av1 frame: "
		malformed = "Discarding malformed video/av1 frame: "
	)
	for _, tt := range []struct {
		name     string
		payloads [][]byte
		// gap skips a sequence number before the last payload.
		gap     bool
		reason  string
		warning string
	}{
		{name: "unit without its end", payloads: parts[:len(parts)-1], reason: "routine"},
		{name: "unit without its start", payloads: parts[1:], reason: "routine"},
		{name: "sequence gap", payloads: parts, gap: true, reason: "routine"},
		{name: "profile 1", payloads: av1TestPayloads(profile1.sh, profile1.frame(av1TestFrame{})), reason: "invalid", warning: invalid},
		{name: "too wide", payloads: sized(16386, 16), reason: "invalid", warning: invalid},
		{name: "too narrow", payloads: sized(14, 240), reason: "invalid", warning: invalid},
		{
			name:     "more OBUs than av1MaxOBUs",
			payloads: av1TestPayloads(append(slices.Clone(key), slices.Repeat([]av1TestOBU{av1TestMetadata(4, 1)}, av1MaxOBUs)...)...),
			reason:   "invalid", warning: invalid,
		},
		{
			name:     "more frames than av1MaxFrames",
			payloads: av1TestPayloads(slices.Repeat([]av1TestOBU{stream.frame(av1TestHidden)}, av1MaxFrames+1)...),
			reason:   "invalid", warning: invalid,
		},
		{name: "no OBU element", payloads: [][]byte{{0x10}}, reason: "malformed", warning: malformed},
		{name: "OBU forbidden bit", payloads: [][]byte{{0x10, 0xb0, 0x10}}, reason: "malformed", warning: malformed},
		{name: "unreadable sequence header", payloads: [][]byte{{0x10, 0x08, 0x00}}, reason: "malformed", warning: malformed},
		{name: "unreadable frame header", payloads: [][]byte{{0x10, 0x30}}, reason: "malformed", warning: malformed},
		{name: "two frames shown", payloads: av1TestPayloads(inter, inter), reason: "malformed", warning: malformed},
		{name: "payload over the size limit", payloads: large, reason: "too_large", warning: "Discarding video/av1 frame: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec, req := newAV1Recorder(t)
				s := &vp9Stream{rec: rec}
				s.push(whole)
				logged := warnings(func() {
					for range 2 {
						sample := s.sample(tt.payloads)
						if tt.gap {
							sample.Packets[len(sample.Packets)-1].SequenceNumber++
							s.seq++
						}
						rec.PushVideoSample(sample)
						s.push(whole)
					}
				})
				rec.Close()

				assert.Equal(t, map[string]int{tt.reason: 2}, rec.GetStats().Video.DiscardedFrames)
				assert.Len(t, readVideoBlocks(t, rec.GetFilePath()), 3, "the key units")
				assert.Positive(t, req.count())
				if tt.warning == "" {
					assert.Empty(t, logged)

					return
				}
				require.Len(t, logged, 1, "the second one is logged at Debug")
				assert.True(t, strings.HasPrefix(logged[0], tt.warning+"AV1 temporal unit at timestamp 6000"), logged[0])
			})
		})
	}
}

func TestWebmRecorderAV1DiscardsAUnitOverMaxFrameSize(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	key := []av1TestOBU{stream.sh, stream.frame(av1TestFrame{})}
	inter := stream.frame(av1TestInter)
	// Metadata fills a unit up to the limit, or one byte past it.
	fill := func(n int) av1TestOBU { return av1TestMetadata(4, n-len(av1TestBlock(inter, av1TestMetadata(4, 0)))) }

	synctest.Test(t, func(t *testing.T) {
		rec, _ := newAV1Recorder(t)
		rec.maxFrameSize = 120
		at, over := []av1TestOBU{fill(120), inter}, []av1TestOBU{fill(121), inter}
		require.Len(t, av1TestBlock(at...), 120)
		require.Len(t, av1TestBlock(over...), 121)

		s := &vp9Stream{rec: rec}
		s.push(av1TestPayloads(key...))
		s.push(av1TestPayloads(at...))
		s.push(av1TestPayloads(over...))
		s.push(av1TestPayloads(inter))
		s.push(av1TestPayloads(key...))
		rec.Close()

		assert.Equal(t, []writtenBlock{
			{true, 0, av1TestBlock(key...)},
			{false, 66, av1TestBlock(at...)},
			{true, 266, av1TestBlock(key...)},
		}, readVideoBlocks(t, rec.GetFilePath()))
		assert.Equal(t, map[string]int{"too_large": 1}, rec.GetStats().Video.DiscardedFrames)
	})
}

// The track entry describes the first key unit. Later sequence headers stay
// in their blocks, where a decoder reads the new size.
func TestWebmRecorderAV1KeepsTheFirstConfigAcrossASizeChange(t *testing.T) {
	small, big := newAV1TestStream(t, av1TestSeq420(320, 180)), newAV1TestStream(t, av1TestSeq420(1280, 720))
	smallKey := []av1TestOBU{small.sh, small.frame(av1TestFrame{})}
	bigKey := []av1TestOBU{big.sh, big.frame(av1TestFrame{})}
	// Wider than the first sequence header allows.
	bigInter := big.frame(av1TestFrame{frameType: av1.FrameTypeInter, override: true, width: 640, height: 360})

	synctest.Test(t, func(t *testing.T) {
		rec, req := newAV1Recorder(t)
		s := &vp9Stream{rec: rec}
		s.push(av1TestPayloads(smallKey...))
		s.push(av1TestPayloads(bigKey...))
		s.push(av1TestPayloads(bigInter))
		rec.Close()

		assert.Equal(t, []writtenBlock{
			{true, 0, av1TestBlock(smallKey...)},
			{true, 66, av1TestBlock(bigKey...)},
			{false, 133, av1TestBlock(bigInter)},
		}, readVideoBlocks(t, rec.GetFilePath()))
		assert.Zero(t, req.count())

		entry := readContainer(t, rec.GetFilePath()).Segment.Tracks.TrackEntry[0]
		assert.Equal(t, uint64(320), entry.Video.PixelWidth)
		assert.Equal(t, uint64(180), entry.Video.PixelHeight)
		assert.Equal(t, av1TestKey(t, 0, smallKey...).codecPrivate, entry.CodecPrivate)
	})
}

// A marker inside a temporal unit would split it into two samples at one
// timestamp. The writer does not join them: it writes a block for each, at
// one PTS, and warns once.
func TestWebmRecorderAV1WritesEachUnitAtTheLastTimestamp(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	key := []av1TestOBU{stream.sh, stream.frame(av1TestFrame{})}
	inter := stream.frame(av1TestInter)

	synctest.Test(t, func(t *testing.T) {
		rec, req := newAV1Recorder(t)
		s := &vp9Stream{rec: rec}
		s.push(av1TestPayloads(key...))
		logged := warnings(func() {
			for range 2 {
				s.push(av1TestPayloads(inter))
				s.ts -= 6000
				s.push(av1TestPayloads(inter))
			}
		})
		rec.Close()

		assert.Equal(t, []writtenBlock{
			{true, 0, av1TestBlock(key...)},
			{false, 66, av1TestBlock(inter)},
			{false, 66, av1TestBlock(inter)},
			{false, 133, av1TestBlock(inter)},
			{false, 133, av1TestBlock(inter)},
		}, readVideoBlocks(t, rec.GetFilePath()))
		assert.Equal(t, []string{"Duplicate frame detected: pts=66, ts=6000"}, logged)
		assert.Empty(t, rec.GetStats().Video.DiscardedFrames)
		assert.Zero(t, req.count())
	})
}

// requireAV1Decoder skips t without ffmpeg or oracle.AV1Decoder, or fails it
// with FFMPEG_REQUIRED=1.
func requireAV1Decoder(t *testing.T) {
	t.Helper()
	requireFFmpeg(t)

	if err := oracle.AV1Decoder.Check(); err != nil {
		if os.Getenv("FFMPEG_REQUIRED") == "1" {
			require.NoError(t, err, "FFMPEG_REQUIRED=1")
		}
		t.Skip(err)
	}
}

// av1Units reads a testdata stream: the temporal units in its IVF frames.
func av1Units(t *testing.T, name string) [][]byte {
	t.Helper()

	file, err := os.Open(filepath.Join("testdata", name))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	r, _, err := ivfreader.NewWith(file)
	require.NoError(t, err)

	var units [][]byte
	for {
		data, _, err := r.ParseNextFrame()
		if errors.Is(err, io.EOF) {
			return units
		}
		require.NoError(t, err)
		units = append(units, data)
	}
}

// The encoders' streams were made with ffmpeg 6.1.1 of Ubuntu 24.04, with
// libaom 3.8.2 and SVT-AV1 1.7.0:
//
//	ffmpeg -f lavfi -i testsrc2=size=<W>x<H>:rate=15 -frames:v 24 -pix_fmt yuv420p <options> <name>
//
// Both hold hidden frames and units of one show_existing_frame header.
//
// av1-chrome-svc.ivf is the first 16 units of a 1280x720 camera, Chrome 158's
// fake one, in mode L3T3_KEY at 500 kbps, as LiveKit 1.13.10 forwarded them.
// They lack the top one of the three spatial layers that the sequence header
// names. The first unit holds the other two, and the rest only the 640x360
// one. The IVF file adds the temporal delimiters and each obu_size.
//
// The other 64x64 streams break the AV1 spec in ways that dav1d plays. Each
// starts as libaom's
//
//	ffmpeg -f lavfi -i testsrc2=size=64x64:rate=15 -frames:v 12 -pix_fmt yuv420p -c:v libaom-av1
//	  -threads 1 -row-mt 0 -usage realtime -cpu-used 8 -lag-in-frames 0 -b:v 50k -g 6 <name>
//
// with -pix_fmt gray for av1-identity-gray.ivf. The fields in its row's
// comment are then written into every sequence header, and into the frame
// headers the comment names. Each OBU's obu_size grows by the bytes added.
func TestWebmRecorderAV1DecodesWithFFmpeg(t *testing.T) {
	requireAV1Decoder(t)

	// 320x180: -c:v libaom-av1 -threads 1 -row-mt 0 -usage good -cpu-used 6
	// -lag-in-frames 35 -auto-alt-ref 1 -g 12 -b:v 100k
	const libaom = "av1-libaom.ivf"
	// 160x120: -c:v libsvtav1 -preset 10 -crf 45 -g 24 -svtav1-params lp=1
	const svt = "av1-svt.ivf"
	// 64x64, 12 frames: options as "SVT-AV1 switch frames" in av1TestStreams.
	const svtSwitch = "av1-svt-switch.ivf"

	for _, tt := range []struct {
		name, size string
		streams    []string
		units      int
		// options are more ffmpeg options.
		options []string
	}{
		{"hidden frames", "320:180", []string{libaom}, 24, nil},
		{"spatial layers without the top one", "640:360", []string{"av1-chrome-svc.ivf"}, 16, nil},
		{"size change", "320:180", []string{libaom, svt, libaom}, 72, nil},
		// The sequence header's maximum is 16384x8704.
		{"switch frames", "64:64", []string{svtSwitch}, 12, nil},

		// timing_info_present_flag 1, num_units_in_display_tick 0, time_scale 0,
		// equal_picture_interval 0 and decoder_model_info_present_flag 0.
		// ffmpeg logs an error for the zeros, but dav1d does not refuse them.
		{"zero timing info", "64:64", []string{"av1-zero-timing.ivf"}, 12, []string{"-v", "fatal"}},
		// operating_points_cnt_minus_1 is 1, and the second operating point has
		// operating_point_idc 0 and seq_level_idx 0, as the first.
		{"repeated operating_point_idc", "64:64", []string{"av1-repeated-idc.ivf"}, 12, nil},
		// color_description_present_flag 1, color_primaries 1,
		// transfer_characteristics 1 and matrix_coefficients 0.
		{"identity matrix", "64:64", []string{"av1-identity.ivf"}, 12, nil},
		{"monochrome identity matrix", "64:64", []string{"av1-identity-gray.ivf"}, 12, nil},
		// frame_id_numbers_present_flag 1, delta_frame_id_length_minus_2 14 and
		// additional_frame_id_length_minus_1 7. Each frame header gets its
		// current_frame_id: 101 in the first unit, and one more in each next
		// one. After each ref_frame_idx[i] it gets delta_frame_id_minus_1: its
		// current_frame_id, less that of the frame that last refreshed slot
		// ref_frame_idx[i], less 1.
		{"long frame ids", "64:64", []string{"av1-long-frame-ids.ivf"}, 12, nil},
		// In the sequence header, frame_width_bits_minus_1 is 11 and
		// frame_height_bits_minus_1 is 10, for the same maximum size. The
		// second key frame, in the seventh unit, becomes an intra-only frame:
		// frame_type 2 and error_resilient_mode 0, with frame_size_override_flag
		// set. It also gets refresh_frame_flags 0xff, and a frame_width_minus_1
		// and frame_height_minus_1 of 63 each.
		{"intra-only frame that refreshes every slot", "64:64", []string{"av1-intra-only-all-slots.ivf"}, 12, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec, req := newAV1Recorder(t)
			s := &vp9Stream{rec: rec, seq: 65000, ts: 1<<32 - 6000}
			decoder := append(oracle.AV1Decoder.Args(), tt.options...)
			var want []string
			for _, name := range tt.streams {
				for _, unit := range av1Units(t, name) {
					rec.PushVideoSample(s.sample((&codecs.AV1Payloader{}).Payload(300, unit)))
				}
				want = append(want, pictureHashes(t, filepath.Join("testdata", name), tt.size, decoder...)...)
			}
			rec.Close()

			assert.Zero(t, req.count())
			assert.Empty(t, rec.GetStats().Video.DiscardedFrames)
			assert.Len(t, readVideoBlocks(t, rec.GetFilePath()), tt.units)
			require.Len(t, want, tt.units, "pictures of the streams")
			assert.Equal(t, want, pictureHashes(t, rec.GetFilePath(), tt.size, decoder...))
		})
	}
}
