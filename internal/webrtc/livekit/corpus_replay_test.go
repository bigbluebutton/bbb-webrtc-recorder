package livekit

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/config"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus/oracle"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const corpusDir = "testdata/corpus"

// bound is an inclusive count range; a missing max leaves it open.
type bound struct {
	Min int  `json:"min"`
	Max *int `json:"max,omitempty"`
}

func (b *bound) violation(name string, got int) string {
	if b == nil || (got >= b.Min && (b.Max == nil || got <= *b.Max)) {
		return ""
	}

	upper := "inf"
	if b.Max != nil {
		upper = fmt.Sprint(*b.Max)
	}

	return fmt.Sprintf("%s = %d, want [%d, %s]", name, got, b.Min, upper)
}

type webmExpect struct {
	NoDupPTS       bool `json:"noDupPTS"`
	Monotonic      bool `json:"monotonic"`
	MinVideoFrames int  `json:"minVideoFrames,omitempty"`
	MinAudioFrames int  `json:"minAudioFrames,omitempty"`
	MinKeyframes   int  `json:"minKeyframes,omitempty"` // by the VP8 payload bit, an H.264 IDR, or a VP9 or AV1 block's first frame
	// MaxAudioLagMs bounds the Opus frames' lag behind their read times
	// (oracle.TimelineLag) by magnitude, MaxFinalAudioLagMs the last frame's.
	MaxAudioLagMs      *float64 `json:"maxAudioLagMs,omitempty"`
	MaxFinalAudioLagMs *float64 `json:"maxFinalAudioLagMs,omitempty"`
	// VideoDropped counts the video frames read but not written
	// (oracle.VideoPlacement).
	VideoDropped *bound `json:"videoDropped,omitempty"`
	// AudioMaxGapMs bounds the Opus track's largest PTS step.
	AudioMaxGapMs *window `json:"audioMaxGapMs,omitempty"`
	// VideoSize is the video track entry's width and height.
	VideoSize *[2]int `json:"videoSize,omitempty"`
}

// window is an inclusive range, in ms. In BufferRequestsMs it holds times
// on the trace's atUs timeline; elsewhere it holds durations.
type window struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// checks are the bounds of an expect v1 sidecar; see testdata/corpus/README.md.
type checks struct {
	BufferRequests    *bound      `json:"bufferRequests,omitempty"`
	BufferRequestsMs  []window    `json:"bufferRequestsMs,omitempty"`
	WriterRequests    *bound      `json:"writerRequests,omitempty"`
	FirstRequestMinMs *float64    `json:"firstRequestMinMs,omitempty"`
	FirstRequestMaxMs *float64    `json:"firstRequestMaxMs,omitempty"`
	Written           *bound      `json:"written,omitempty"`
	PacketsWritten    *bound      `json:"packetsWritten,omitempty"`
	PacketsLostMax    *uint64     `json:"packetsLostMax,omitempty"`
	PacketsLostMin    *uint64     `json:"packetsLostMin,omitempty"`
	Webm              *webmExpect `json:"webm,omitempty"`
	// MediaStartUs is the media span's start, in µs on the trace's atUs
	// timeline, for a seed whose start is not the ideal one.
	MediaStartUs *float64 `json:"mediaStartUs,omitempty"`
	// DiscardedFrames counts the video frames the recorder discards, by
	// reason (types.DiscardReasons). An empty object asks for none.
	DiscardedFrames map[string]int `json:"discardedFrames,omitempty"`
}

type expectation struct {
	V      int      `json:"v"`
	Class  string   `json:"class"`
	Intent string   `json:"intent"`
	Traces []string `json:"traces"`
	// AudioClockSync replays with livekit.audioClockSync on.
	AudioClockSync bool `json:"audioClockSync,omitempty"`
	checks
	// Residuals explain the checks pinned away from their ideal value.
	Residuals []string `json:"residuals,omitempty"`
}

func msOf(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// violations lists every check of e that r fails.
func (e *checks) violations(r replayResult) []string {
	var v []string
	add := func(s string) {
		if s != "" {
			v = append(v, s)
		}
	}

	add(e.BufferRequests.violation("bufferRequests", len(r.bufferRequests)))
	add(e.WriterRequests.violation("writerRequests", len(r.writerRequests)))
	add(e.Written.violation("written", r.videoFrames+r.audioFrames))
	add(e.PacketsWritten.violation("packetsWritten", r.packets))

	if e.FirstRequestMinMs != nil || e.FirstRequestMaxMs != nil {
		if reqs := r.requests(); len(reqs) == 0 {
			add("no request, want a first one")
		} else {
			first := msOf(slices.Min(reqs))
			if (e.FirstRequestMinMs != nil && first < *e.FirstRequestMinMs) ||
				(e.FirstRequestMaxMs != nil && first > *e.FirstRequestMaxMs) {
				add(fmt.Sprintf("first request at %.3f ms, want [%v, %v]", first, deref(e.FirstRequestMinMs), deref(e.FirstRequestMaxMs)))
			}
		}
	}

	if len(e.BufferRequestsMs) > 0 {
		if len(r.bufferRequests) != len(e.BufferRequestsMs) {
			add(fmt.Sprintf("%d buffer requests, want one in each of %d windows", len(r.bufferRequests), len(e.BufferRequestsMs)))
		} else {
			for i, w := range e.BufferRequestsMs {
				if at := msOf(r.bufferRequests[i]); at < w.Min || at > w.Max {
					add(fmt.Sprintf("buffer request %d at %.3f ms, want [%v, %v]", i+1, at, w.Min, w.Max))
				}
			}
		}
	}

	if e.PacketsLostMax != nil && r.packetsLost > *e.PacketsLostMax {
		add(fmt.Sprintf("packetsLost = %d, want <= %d", r.packetsLost, *e.PacketsLostMax))
	}
	if e.PacketsLostMin != nil && r.packetsLost < *e.PacketsLostMin {
		add(fmt.Sprintf("packetsLost = %d, want >= %d", r.packetsLost, *e.PacketsLostMin))
	}

	if e.DiscardedFrames != nil && !maps.Equal(r.discarded, e.DiscardedFrames) {
		add(fmt.Sprintf("discardedFrames = %v, want %v", r.discarded, e.DiscardedFrames))
	}

	if e.Webm != nil {
		v = append(v, e.Webm.violations(r)...)
	}

	return v
}

func deref(f *float64) any {
	if f == nil {
		return "-"
	}

	return *f
}

func (e *webmExpect) violations(r replayResult) []string {
	// Nothing written leaves no file, which fails every WebM check.
	if r.webmErr != nil {
		return []string{fmt.Sprintf("webm: %v", r.webmErr)}
	}

	var v []string
	codecs := make([]string, 0, len(r.webm.Tracks))
	for c := range r.webm.Tracks {
		codecs = append(codecs, c)
	}
	slices.Sort(codecs)

	for _, c := range codecs {
		tr := r.webm.Tracks[c]
		if err := tr.CheckNoDuplicatePTS(); e.NoDupPTS && err != nil {
			v = append(v, fmt.Sprintf("webm %s: %v", c, err))
		}
		if err := tr.CheckMonotonic(); e.Monotonic && err != nil {
			v = append(v, fmt.Sprintf("webm %s: %v", c, err))
		}
	}

	videoTrack := replayedVideo(r.webm)
	video, keys, audio := 0, 0, 0
	if tr := videoTrack; tr != nil {
		video, keys = tr.Blocks, tr.VP8Keyframes+tr.H264Keyframes+tr.VP9Keyframes+tr.AV1Keyframes
	}
	if tr := r.webm.Track(oracle.CodecOpus); tr != nil {
		audio = tr.Blocks
	}

	if video < e.MinVideoFrames {
		v = append(v, fmt.Sprintf("webm: %d video frames, want >= %d", video, e.MinVideoFrames))
	}
	if keys < e.MinKeyframes {
		v = append(v, fmt.Sprintf("webm: %d key frames, want >= %d", keys, e.MinKeyframes))
	}
	if audio < e.MinAudioFrames {
		v = append(v, fmt.Sprintf("webm: %d audio frames, want >= %d", audio, e.MinAudioFrames))
	}

	if e.MaxAudioLagMs != nil || e.MaxFinalAudioLagMs != nil {
		switch {
		case r.audioLagErr != nil:
			v = append(v, fmt.Sprintf("webm audio lag: %v", r.audioLagErr))
		case r.audioLag == nil:
			v = append(v, "webm audio lag: needs exactly one Opus trace")
		default:
			if e.MaxAudioLagMs != nil && math.Abs(r.audioLag.MaxMs) > *e.MaxAudioLagMs {
				v = append(v, fmt.Sprintf("webm audio lag %.1f ms, want within %v ms", r.audioLag.MaxMs, *e.MaxAudioLagMs))
			}
			if e.MaxFinalAudioLagMs != nil && math.Abs(r.audioLag.FinalMs) > *e.MaxFinalAudioLagMs {
				v = append(v, fmt.Sprintf("webm final audio lag %.1f ms, want within %v ms", r.audioLag.FinalMs, *e.MaxFinalAudioLagMs))
			}
		}
	}

	if w := e.AudioMaxGapMs; w != nil {
		if tr := r.webm.Track(oracle.CodecOpus); tr == nil {
			v = append(v, "webm: no audio track for audioMaxGapMs")
		} else if m := float64(tr.MaxGapMs); m < w.Min || m > w.Max {
			v = append(v, fmt.Sprintf("webm audio max gap %d ms, want [%v, %v]", tr.MaxGapMs, w.Min, w.Max))
		}
	}

	if e.VideoSize != nil {
		switch tr := videoTrack; {
		case tr == nil:
			v = append(v, "webm: no video track for videoSize")
		case [2]int{tr.Width, tr.Height} != *e.VideoSize:
			v = append(v, fmt.Sprintf("webm video size %dx%d, want %dx%d", tr.Width, tr.Height, e.VideoSize[0], e.VideoSize[1]))
		}
	}

	if e.VideoDropped != nil {
		switch {
		case r.videoPlaceErr != nil:
			v = append(v, fmt.Sprintf("webm video placement: %v", r.videoPlaceErr))
		case r.videoPlace == nil:
			v = append(v, "webm video placement: needs exactly one video trace")
		default:
			if s := e.VideoDropped.violation("videoDropped", r.videoPlace.Dropped); s != "" {
				v = append(v, s)
			}
		}
	}

	return v
}

// replayedVideo is the video track of a replayed file, or nil.
func replayedVideo(s *oracle.Summary) *oracle.Track {
	for _, c := range []string{oracle.CodecVP8, oracle.CodecH264, oracle.CodecVP9, oracle.CodecAV1} {
		if tr := s.Track(c); tr != nil {
			return tr
		}
	}

	return nil
}

// videoTimelineSpreadMs bounds the spread of the video timeline errors. The
// writer floors each PTS to ms, counting from the first key frame it sees.
// When it rejects that key frame, the first block's PTS is floored too.
// The errors then fall either side of 0, less than 1 ms apart.
//
// The VP8 writer also truncates each frame duration to whole ns, so the PTS
// falls up to 1 ns per block behind. The 0.01 ms covers float error.
func videoTimelineSpreadMs(blocks int) float64 {
	return 1.01 + float64(blocks)*1e-6
}

// videoPlaceViolations checks every block of a replayed video track. Each
// must name a frame read, in increasing order. Their timeline errors must
// lie within videoTimelineSpreadMs of each other.
func videoPlaceViolations(r replayResult) []string {
	if r.videoPlaceErr != nil {
		return []string{fmt.Sprintf("video placement: %v", r.videoPlaceErr)}
	}

	if p := r.videoPlace; p != nil {
		if spread, want := p.TimelineMaxMs-p.TimelineMinMs, videoTimelineSpreadMs(p.Placed); spread > want {
			return []string{fmt.Sprintf("video blocks %d and %d play %+.3f and %+.3f ms from their RTP time since the first block, %.3f ms apart, want <= %.6f",
				p.TimelineMinAt, p.TimelineMaxAt, p.TimelineMinMs, p.TimelineMaxMs, spread, want)}
		}
	}

	return nil
}

// fileViolations checks what every replayed file must hold. The writer's
// count and the file must agree, or a frame the writer counts can go missing
// from the recording unseen. A video track must pass its codec's checks in
// package oracle. H.264 must be in a Matroska file, since WebM cannot hold it.
func fileViolations(t *testing.T, r replayResult, traces []*corpus.Trace) []string {
	if r.webm == nil {
		return nil
	}

	var v []string
	docType := "webm"
	videoCodec := videoCodecOf(t, traces)
	if videoCodec == oracle.CodecH264 {
		docType = "matroska"
	}
	if r.webm.DocType != docType {
		v = append(v, fmt.Sprintf("DocType %q, want %q", r.webm.DocType, docType))
	}

	for _, c := range []struct {
		codec  string
		frames int
	}{{videoCodec, r.videoFrames}, {oracle.CodecOpus, r.audioFrames}} {
		blocks := 0
		if tr := r.webm.Track(c.codec); tr != nil {
			blocks = tr.Blocks
		}
		if blocks != c.frames {
			v = append(v, fmt.Sprintf("%s: %d frames written, %d blocks in the file", c.codec, c.frames, blocks))
		}
	}

	if tr := r.webm.Track(oracle.CodecVP8); tr != nil {
		if err := tr.CheckVP8KeyFlags(); err != nil {
			v = append(v, err.Error())
		}
	}
	if tr := r.webm.Track(oracle.CodecH264); tr != nil {
		if err := tr.CheckH264(); err != nil {
			v = append(v, err.Error())
		}
	}
	if tr := r.webm.Track(oracle.CodecVP9); tr != nil {
		if err := tr.CheckVP9(); err != nil {
			v = append(v, err.Error())
		}
	}
	if tr := r.webm.Track(oracle.CodecAV1); tr != nil {
		if err := tr.CheckAV1(); err != nil {
			v = append(v, err.Error())
		}
	}
	if r.blocksErr != nil {
		v = append(v, r.blocksErr.Error())
	}

	return v
}

func loadExpectation(t *testing.T, path string) *expectation {
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	e := &expectation{}
	require.NoError(t, dec.Decode(e), path)
	require.Equal(t, 1, e.V, path)
	require.NotEmpty(t, e.Traces, path)

	return e
}

// traceInfo is the trackInfo of tr, the i-th of the traces replayed
// together, and its clock rate.
func traceInfo(t *testing.T, i int, tr *corpus.Trace) (trackInfo, uint32) {
	info := trackInfo{id: tr.Header.TrackID, ssrc: tr.Header.SSRC}
	if info.id == "" {
		info.id = fmt.Sprintf("track-%d", i)
	}

	switch tr.Header.Codec {
	case corpus.CodecVP8:
		info.kind, info.mime, info.source, info.pubMime = TrackKindVideo, MimeTypeVP8, "camera", "video/VP8"
	case corpus.CodecOpus:
		info.kind, info.mime, info.source, info.pubMime = TrackKindAudio, MimeTypeOpus, "microphone", "audio/opus"
	case corpus.CodecH264:
		info.kind, info.mime, info.source, info.pubMime = TrackKindVideo, MimeTypeH264, "camera", "video/H264"
	case corpus.CodecVP9:
		info.kind, info.mime, info.source, info.pubMime = TrackKindVideo, MimeTypeVP9, "camera", "video/VP9"
	case corpus.CodecAV1:
		info.kind, info.mime, info.source, info.pubMime = TrackKindVideo, MimeTypeAV1, "camera", "video/AV1"
	default:
		require.Failf(t, "unsupported codec", "%q", tr.Header.Codec)
	}

	codec, ok := recorder.CodecFor(string(info.mime))
	require.True(t, ok, info.mime)
	info.codec = codec

	return info, tr.Header.ClockRate
}

// videoCodecOf is the oracle codec ID of the first video trace of those
// replayed together, "" if none is video.
func videoCodecOf(t *testing.T, traces []*corpus.Trace) string {
	for _, tr := range traces {
		switch tr.Header.Codec {
		case corpus.CodecVP8:
			return oracle.CodecVP8
		case corpus.CodecH264:
			return oracle.CodecH264
		case corpus.CodecVP9:
			return oracle.CodecVP9
		case corpus.CodecAV1:
			return oracle.CodecAV1
		case corpus.CodecOpus:
		default:
			require.Failf(t, "unsupported codec", "%q", tr.Header.Codec)
		}
	}

	return ""
}

// tagH264Frames tags each H.264 frame read with its RTP timestamp, in the
// packet that starts its first slice and every copy of it
// (corpus.TagH264Frame). A packet too short for the tag grows to fit, since
// the writer copies it as it is. A STAP-A (type 24) cannot grow.
func tagH264Frames(reads []trackRead) {
	for _, read := range reads {
		p := read.pkt
		if p == nil || p.Padding || !corpus.H264PictureStart(p.Payload) {
			continue
		}

		for !corpus.TagH264Frame(p.Payload, p.Timestamp) && p.Payload[0]&0x1f != 24 {
			p.Payload = append(p.Payload, 0)
		}
	}
}

// tagVP9Frames is tagH264Frames for VP9. It tags each frame of a picture
// (corpus.TagVP9Frame).
func tagVP9Frames(reads []trackRead) {
	for _, read := range reads {
		if p := read.pkt; p != nil && !p.Padding {
			corpus.TagVP9Frame(p.Payload, p.Timestamp)
		}
	}
}

// tagAV1Frames is tagH264Frames for AV1. It tags each frame and frame header
// OBU of a temporal unit (corpus.TagAV1Frame).
func tagAV1Frames(reads []trackRead) {
	for _, read := range reads {
		if p := read.pkt; p != nil && !p.Padding {
			corpus.TagAV1Frame(p.Payload, p.Timestamp)
		}
	}
}

// fillPayloads fills each payload of reads past the prefix that its record
// in tr keeps and the skip bytes after it, which stay zero. Zeros would hide
// a writer that drops, repeats or zeroes part of a frame. The bytes come from
// the sequence number and the offset, so an RTX or duplicate copy gets the
// original's. They never read as a frame tag or as a VP9 superframe index.
func fillPayloads(tr *corpus.Trace, reads []trackRead, skip int) {
	i := 0
	for _, rec := range tr.Records {
		if rec.IsEvent() {
			continue
		}

		if p := reads[i].pkt; p != nil && !p.Padding {
			for k := len(rec.Pay) + skip; k < len(p.Payload); k++ {
				p.Payload[k] = 0x80 | byte(int(p.SequenceNumber)*7+k)
			}
		}
		i++
	}
}

// asRead is tr with each payload as reads hold it, filled and tagged, for
// oracle.CheckH264Blocks, oracle.CheckVP9Blocks and oracle.CheckAV1Blocks.
func asRead(tr *corpus.Trace, reads []trackRead) *corpus.Trace {
	out := &corpus.Trace{Header: tr.Header}
	i := 0
	for _, rec := range tr.Records {
		if rec.IsEvent() {
			continue
		}

		if p := reads[i].pkt; p != nil {
			rec.Pay, rec.PLen = slices.Clone(p.Payload), len(p.Payload)
		}
		out.Records = append(out.Records, rec)
		i++
	}

	return out
}

// tagVP8Frames tags the first packet of each VP8 frame in reads, and every
// copy of it, with its RTP timestamp. oracle.VideoPlacement reads it back
// from each block. Each read holds a packet of its own, so the trace is
// left as it is.
func tagVP8Frames(reads []trackRead) {
	for _, read := range reads {
		p := read.pkt
		if p == nil || p.Padding {
			continue
		}

		d, key := corpus.VP8FrameStart(p.Payload)
		if d == 0 {
			continue
		}

		// A small frame's first packet can be too short for the tag. Pad it with
		// zeros: the writer reads only the first 10 bytes of a frame. A packet
		// shorter than that stays as it is, since the writer drops a one-packet
		// frame that short.
		for len(p.Payload)-d >= 10 && !corpus.TagFrame(p.Payload, corpus.KindVideo, key, p.Timestamp) {
			p.Payload = append(p.Payload, 0)
		}
	}
}

// traceReads is what tr's records replay as, events skipped, and which of
// its packets are rtx copies.
func traceReads(tr *corpus.Trace) (reads []trackRead, rtx map[*rtp.Packet]bool) {
	rtx = map[*rtp.Packet]bool{}
	for _, rec := range tr.Records {
		if rec.IsEvent() {
			continue
		}

		read := trackRead{at: time.Duration(rec.AtUs) * time.Microsecond}
		switch rec.T {
		case corpus.RecordSR:
			read.sr = &rtcp.SenderReport{SSRC: tr.Header.SSRC, NTPTime: rec.NTP, RTPTime: rec.TS}
		case corpus.RecordEOF:
			read.err = io.EOF
		default:
			read.pkt = rec.Packet()
			read.pkt.SSRC = tr.Header.SSRC
			rtx[read.pkt] = rec.RTX
		}
		reads = append(reads, read)
	}

	return reads, rtx
}

// replayTraces plays traces together through the read loop into one WebM.
// Run it inside a synctest bubble: the traces' atUs are offsets from now.
func replayTraces(t *testing.T, traces []*corpus.Trace) replayResult {
	return replayTracesWith(t, (&config.Config{}).GetDefaults().LiveKit, traces)
}

// replayTracesWith is replayTraces with the adapter configured as cfg.
func replayTracesWith(t *testing.T, cfg config.LiveKit, traces []*corpus.Trace) replayResult {
	infos := make([]trackInfo, 0, len(traces))
	rates := make([]uint32, 0, len(traces))
	for i, tr := range traces {
		info, rate := traceInfo(t, i, tr)
		infos = append(infos, info)
		rates = append(rates, rate)
	}

	h := newReplayHarness(t, infos...)
	h.w.cfg = cfg
	for i, info := range infos {
		h.w.prepareTrack(info, rates[i])
	}
	turn := make(chan struct{}, 1)
	srcs := make([]trackSource, 0, len(traces))
	fakes := make([]*fakeTrack, 0, len(traces))
	var audio, video []int
	var videoRead *corpus.Trace
	for i, tr := range traces {
		reads, _ := traceReads(tr)
		switch tr.Header.Codec {
		case corpus.CodecVP8:
			tagVP8Frames(reads)
			video = append(video, i)
		case corpus.CodecH264:
			fillPayloads(tr, reads, 0)
			tagH264Frames(reads)
			videoRead = asRead(tr, reads)
			video = append(video, i)
		case corpus.CodecVP9:
			fillPayloads(tr, reads, 0)
			tagVP9Frames(reads)
			videoRead = asRead(tr, reads)
			video = append(video, i)
		case corpus.CodecAV1:
			// GenerateAV1 trims the zeros that end a payload, and those can be
			// in an extension header or a frame header. They reach at most
			// AV1TagSkip bytes past what the record keeps.
			fillPayloads(tr, reads, corpus.AV1TagSkip)
			tagAV1Frames(reads)
			videoRead = asRead(tr, reads)
			video = append(video, i)
		case corpus.CodecOpus:
			audio = append(audio, i)
		}
		fake := newFakeTrack(reads)
		fake.onRTCP = h.w.onRTCP
		fakes = append(fakes, fake)
		srcs = append(srcs, settledSource{trackSource: fake, turn: turn})
	}

	r := h.run(nil, srcs...)
	r.readStart = fakes[0].start
	for i, fake := range fakes {
		assert.False(t, fake.staleDeadline, "%s: a read without a deadline ahead", infos[i].id)
	}

	if len(audio) == 1 {
		if clock := h.w.mediaClock(infos[audio[0]].id); clock != nil {
			st := clock.Stats()
			r.audioClock = &st
		}
		if r.webm != nil {
			if tr := r.webm.Track(oracle.CodecOpus); tr != nil {
				lag, err := oracle.TimelineLag(tr, traces[audio[0]])
				r.audioLag, r.audioLagErr = &lag, err
			}
		}
	}

	if len(video) == 1 && r.webm != nil {
		codec := videoCodecOf(t, traces)
		if tr := r.webm.Track(codec); tr != nil {
			p, err := oracle.VideoPlacement(tr, traces[video[0]])
			r.videoPlace, r.videoPlaceErr = &p, err
			switch codec {
			case oracle.CodecH264:
				r.blocksErr = oracle.CheckH264Blocks(tr, videoRead)
			case oracle.CodecVP9:
				r.blocksErr = oracle.CheckVP9Blocks(tr, videoRead)
			case oracle.CodecAV1:
				r.blocksErr = oracle.CheckAV1Blocks(tr, videoRead)
			}
		}
	}

	return r
}

func (r replayResult) String() string {
	reqs := func(ds []time.Duration) string {
		s := make([]string, 0, len(ds))
		for _, d := range ds {
			s = append(s, fmt.Sprintf("%.3f", msOf(d)))
		}

		return "[" + strings.Join(s, " ") + "]"
	}

	webm := "none"
	if r.webm != nil {
		var parts []string
		for _, c := range []string{oracle.CodecVP8, oracle.CodecOpus} {
			if tr := r.webm.Track(c); tr != nil {
				parts = append(parts, fmt.Sprintf("%s{blocks=%d vp8key=%d keyBlocks=%d dup=%v mono=%v maxGap=%d}",
					c, tr.Blocks, tr.VP8Keyframes, tr.KeyBlocks, tr.DuplicatePTS, tr.Monotonic, tr.MaxGapMs))
			}
		}
		for _, c := range []string{oracle.CodecH264, oracle.CodecVP9, oracle.CodecAV1} {
			if tr := r.webm.Track(c); tr != nil {
				parts = append(parts, fmt.Sprintf("%s{%dx%d blocks=%d key=%d keyBlocks=%d dup=%v mono=%v maxGap=%d errors=%d}",
					c, tr.Width, tr.Height, tr.Blocks, tr.H264Keyframes+tr.VP9Keyframes+tr.AV1Keyframes, tr.KeyBlocks, tr.DuplicatePTS,
					tr.Monotonic, tr.MaxGapMs, len(tr.H264Errors)+len(tr.VP9Errors)+len(tr.AV1Errors)))
			}
		}
		webm = strings.Join(parts, " ")
	}

	if r.audioLagErr == nil && r.audioLag != nil {
		webm += fmt.Sprintf(" audioLag{max=%.1fms final=%.1fms start=%.1fms}", r.audioLag.MaxMs, r.audioLag.FinalMs, r.audioLag.StartMs)
	}

	if p := r.videoPlace; r.videoPlaceErr == nil && p != nil {
		webm += fmt.Sprintf(" videoPlace{frames=%d placed=%d dropped=%d timeline=[%+.3fms@%d,%+.3fms@%d] ideal=%.0fus}",
			p.Frames, p.Placed, p.Dropped, p.TimelineMinMs, p.TimelineMinAt, p.TimelineMaxMs, p.TimelineMaxAt,
			p.IdealStartUs)
	}

	return fmt.Sprintf("buffer=%d%s writer=%d%s frames v=%d a=%d packets=%d lost=%d dropped=%d discarded=%v webm=%s",
		len(r.bufferRequests), reqs(r.bufferRequests), len(r.writerRequests), reqs(r.writerRequests),
		r.videoFrames, r.audioFrames, r.packets, r.packetsLost, r.packetsDropped, r.discarded, webm)
}

// TestCorpusReplay plays each seed of testdata/corpus through the read loop,
// the track buffer and the WebM writer, and checks the run against the
// seed's expect file.
func TestCorpusReplay(t *testing.T) {
	expects, err := filepath.Glob(filepath.Join(corpusDir, "*.expect.json"))
	require.NoError(t, err)
	require.NotEmpty(t, expects)

	traceFiles, err := filepath.Glob(filepath.Join(corpusDir, "*.ndjson.gz"))
	require.NoError(t, err)
	replayed := map[string]int{}
	fence := newCorpusFence(t)

	for _, path := range expects {
		name := strings.TrimSuffix(filepath.Base(path), ".expect.json")
		e := loadExpectation(t, path)

		traces := make([]*corpus.Trace, 0, len(e.Traces))
		for _, f := range e.Traces {
			tr, err := corpus.ReadFile(filepath.Join(corpusDir, f))
			require.NoError(t, err)
			traces = append(traces, tr)
			replayed[filepath.Join(corpusDir, f)]++
		}

		t.Run(name, func(t *testing.T) {
			cfg := (&config.Config{}).GetDefaults().LiveKit
			cfg.AudioClockSync = e.AudioClockSync

			var r replayResult
			synctest.Test(t, func(t *testing.T) {
				r = replayTracesWith(t, cfg, traces)
			})
			t.Logf("measured: %s", r)
			checkCorpusFence(t, fence, name, r)

			for _, v := range e.violations(r) {
				assert.Fail(t, v)
			}

			for _, v := range mediaSpanViolations(r, traces, e.MediaStartUs) {
				assert.Fail(t, v)
			}

			for _, v := range videoPlaceViolations(r) {
				assert.Fail(t, v)
			}

			for _, v := range fileViolations(t, r, traces) {
				assert.Fail(t, v)
			}
		})
	}

	for _, f := range traceFiles {
		assert.Equal(t, 1, replayed[f], "%s: replayed by exactly one expect file", f)
	}
}

var replayTracesFlag = flag.String("corpus.replay", "",
	"comma-separated trace files that TestReplayTraces replays together, such as a live capture")

// TestReplayTraces replays the traces named by -corpus.replay with no expect
// file, to look at a capture before it is a seed. It logs what it measured,
// and fails when the recording cannot be read, or on the video placement and
// file checks of TestCorpusReplay.
func TestReplayTraces(t *testing.T) {
	if *replayTracesFlag == "" {
		t.Skip("set -corpus.replay=<trace>[,<trace>...]")
	}

	var traces []*corpus.Trace
	for _, path := range strings.Split(*replayTracesFlag, ",") {
		tr, err := corpus.ReadFile(path)
		require.NoError(t, err)
		traces = append(traces, tr)
	}

	var r replayResult
	synctest.Test(t, func(t *testing.T) {
		r = replayTraces(t, traces)
	})
	t.Logf("measured: %s", r)

	assert.NoError(t, r.webmErr, "reading the recording")
	for _, v := range append(videoPlaceViolations(r), fileViolations(t, r, traces)...) {
		assert.Fail(t, v)
	}
}

// TestReplayTagsShortFrames replays a camera whose small delta frames
// have a first packet too short for the tag, and are the only frames read
// on time. Replay grows them to fit, so they set the ideal start.
func TestReplayTagsShortFrames(t *testing.T) {
	tr, err := corpus.GenerateVP8(corpus.VP8Options{FPS: 30, Frames: 60, SSRC: 1})
	require.NoError(t, err)

	// 14 bytes, the generator's minimum, is one short of a delta frame's tag.
	short := 0
	late := map[uint32]int64{}
	for i, r := range tr.Records {
		if (r.TS/3000)%3 != 1 {
			late[r.TS] = 5000
		} else if r.Pay[0]&0x10 != 0 {
			tr.Records[i].PLen = 14
			short++
		}
	}
	require.Equal(t, 20, short)
	tr.Records, err = corpus.Apply(tr.Records, corpus.DelayFrames(late), corpus.EOFAt(2050000))
	require.NoError(t, err)

	var r replayResult
	synctest.Test(t, func(t *testing.T) {
		r = replayTraces(t, []*corpus.Trace{tr})
	})
	t.Logf("measured: %s", r)

	require.NoError(t, r.videoPlaceErr)
	require.NotNil(t, r.videoPlace)
	assert.Equal(t, 60, r.videoFrames)
	assert.Equal(t, 60, r.videoPlace.Placed)
	assert.Equal(t, 0, r.videoPlace.Dropped)
	assert.InDelta(t, 333, r.videoPlace.IdealStartUs, 1, "frame 1, read at 33.333 ms, PTS 33")
	assert.Empty(t, videoPlaceViolations(r))
	assert.Empty(t, mediaSpanViolations(r, []*corpus.Trace{tr}, nil))
}

// TestReplayH264 replays an H.264 camera that loses a delta frame, through
// the frames path into a Matroska file. The writer drops the frames up to the
// next key frame, and every block it writes names its frame.
func TestReplayH264(t *testing.T) {
	tr, err := corpus.GenerateH264(corpus.H264Options{
		FPS: 30, Frames: 90, KeyInterval: 30, Slices: 2, KeySlicePackets: 4, DeltaPLen: 12,
		SpreadUs: 3000, StartSeq: 65000, StartTS: 90000, SSRC: 1,
	})
	require.NoError(t, err)

	// Key frames are 9 packets, delta frames 2. Frame 40 loses its first slice.
	first := 9 + 29*2 + 9 + 9*2
	lost := tr.Records[first].Seq
	require.Equal(t, tr.Records[first+1].TS, tr.Records[first].TS)
	require.True(t, tr.Records[first+1].M)
	tr.Records, err = corpus.Apply(tr.Records, corpus.DropSeqs(lost), corpus.EOFAt(tr.Records[len(tr.Records)-1].AtUs+50000))
	require.NoError(t, err)

	var r replayResult
	synctest.Test(t, func(t *testing.T) {
		r = replayTraces(t, []*corpus.Trace{tr})
	})
	t.Logf("measured: %s", r)

	require.NoError(t, r.webmErr)
	assert.True(t, bytes.Contains(r.file[:64], []byte("matroska")), "the DocType")
	vt := r.webm.Track(oracle.CodecH264)
	require.NotNil(t, vt)
	require.NoError(t, vt.CheckH264())
	assert.Equal(t, 3, vt.H264Keyframes)
	assert.Empty(t, (&webmExpect{VideoSize: &[2]int{640, 360}}).violations(r))
	assert.Equal(t, []string{"webm video size 640x360, want 320x180"}, (&webmExpect{VideoSize: &[2]int{320, 180}}).violations(r))
	assert.Equal(t, 70, r.videoFrames, "frames 0-39, then from the key frame at 60")
	assert.Equal(t, 3*9+87*2-1, r.packets, "every packet read reaches the writer")

	require.NoError(t, r.videoPlaceErr)
	require.NotNil(t, r.videoPlace)
	assert.Equal(t, 70, r.videoPlace.Placed)
	assert.Equal(t, 20, r.videoPlace.Dropped)
	assert.Empty(t, videoPlaceViolations(r))
	assert.Empty(t, mediaSpanViolations(r, []*corpus.Trace{tr}, nil))
	assert.Empty(t, fileViolations(t, r, []*corpus.Trace{tr}))
}

// libwebrtc packs a key frame's SPS, PPS and IDR into one STAP-A when they
// fit one packet.
func TestReplayH264PlacesAKeyFrameInOneSTAPA(t *testing.T) {
	tr, err := corpus.GenerateH264(corpus.H264Options{
		FPS: 30, Frames: 60, KeyInterval: 30, KeySlicePackets: 1, KeyPLen: 300, DeltaPLen: 200,
		SpreadUs: 1000, StartSeq: 1000, StartTS: 90000, SSRC: 9,
	})
	require.NoError(t, err)

	// Key frame 30: a STAP-A of SPS and PPS, then the IDR in a packet of its own.
	var recs []corpus.Record
	for i := 0; i < len(tr.Records); i++ {
		r := tr.Records[i]
		if r.TS == 90000+30*3000 && r.Pay[0]&0x1f == 24 {
			idr := tr.Records[i+1].Packet().Payload
			r.Pay = append(binary.BigEndian.AppendUint16(r.Packet().Payload, uint16(len(idr))), idr...)
			r.PLen, r.M = len(r.Pay), true
			i++
		}
		recs = append(recs, r)
	}
	for k := range recs {
		recs[k].Seq = 1000 + uint16(k)
	}
	tr.Records, err = corpus.Apply(recs, corpus.EOFAt(recs[len(recs)-1].AtUs+50000))
	require.NoError(t, err)
	require.NoError(t, tr.Validate())

	var r replayResult
	synctest.Test(t, func(t *testing.T) {
		r = replayTraces(t, []*corpus.Trace{tr})
	})

	require.NoError(t, r.webmErr)
	require.NoError(t, r.webm.Track(oracle.CodecH264).CheckH264())
	assert.Equal(t, 60, r.videoFrames)
	require.NoError(t, r.videoPlaceErr)
	assert.Empty(t, mediaSpanViolations(r, []*corpus.Trace{tr}, nil))
	assert.Empty(t, fileViolations(t, r, []*corpus.Trace{tr}))
}

// TestReplayAV1 replays each camera stream of av1Shapes. Unit 30 loses its
// last packet, so the writer drops the units up to key unit 40. Every
// block it writes names its unit.
func TestReplayAV1(t *testing.T) {
	for _, shape := range av1Shapes {
		t.Run(shape.name, func(t *testing.T) {
			tr := av1Generate(t, shape.o)
			next := slices.IndexFunc(tr.Records, func(r corpus.Record) bool { return r.TS == 90000+31*3000 })
			require.Positive(t, next)
			var err error
			tr.Records, err = corpus.Apply(tr.Records, corpus.DropSeqs(tr.Records[next-1].Seq),
				corpus.EOFAt(tr.Records[len(tr.Records)-1].AtUs+50000))
			require.NoError(t, err)

			var r replayResult
			synctest.Test(t, func(t *testing.T) {
				r = replayTraces(t, []*corpus.Trace{tr})
			})
			t.Logf("measured: %s", r)

			require.NoError(t, r.webmErr)
			assert.Empty(t, (&webmExpect{MinVideoFrames: 50, MinKeyframes: 3, VideoSize: &[2]int{640, 360}}).violations(r))
			require.NoError(t, r.videoPlaceErr)
			require.NotNil(t, r.videoPlace)
			assert.Equal(t, 50, r.videoPlace.Placed, "units 0-29, then from key unit 40")
			assert.Equal(t, 10, r.videoPlace.Dropped)
			assert.Empty(t, videoPlaceViolations(r))
			assert.Empty(t, mediaSpanViolations(r, []*corpus.Trace{tr}, nil))
			assert.Empty(t, fileViolations(t, r, []*corpus.Trace{tr}))

			vt := r.webm.Track(oracle.CodecAV1)
			require.NotNil(t, vt)
			vt.AV1Errors = append(vt.AV1Errors, "a bad block")
			assert.Len(t, fileViolations(t, r, []*corpus.Trace{tr}), 1, "the file must pass CheckAV1")
		})
	}
}

// TestReplayAV1UnitSplitByAMarker replays a camera in two spatial layers
// whose unit 10 has a marker on its base layer too. The track buffer releases
// that unit as two samples, and the writer writes a block for each, both at
// the unit's time. The second block breaks the placement and file checks of
// TestCorpusReplay, so this cannot be a seed.
func TestReplayAV1UnitSplitByAMarker(t *testing.T) {
	tr := av1Generate(t, corpus.AV1Options{SpatialLayers: 2})
	// Every layer of a unit has 2 packets.
	base := 10*4 + 1
	require.False(t, tr.Records[base].M)
	require.Equal(t, tr.Records[base].TS, tr.Records[base+1].TS)
	tr.Records[base].M = true
	var err error
	tr.Records, err = corpus.Apply(tr.Records, corpus.EOFAt(tr.Records[len(tr.Records)-1].AtUs+50000))
	require.NoError(t, err)

	var r replayResult
	synctest.Test(t, func(t *testing.T) {
		r = replayTraces(t, []*corpus.Trace{tr})
	})
	t.Logf("measured: %s", r)

	require.NoError(t, r.webmErr)
	assert.Equal(t, 61, r.videoFrames, "60 units, one of them in two blocks")
	assert.Empty(t, r.requests())
	assert.Empty(t, r.discarded)

	vt := r.webm.Track(oracle.CodecAV1)
	require.NotNil(t, vt)
	require.NoError(t, vt.CheckAV1())
	assert.Equal(t, []int64{333}, vt.DuplicatePTS)
	require.ErrorContains(t, r.videoPlaceErr, "block 11 (PTS 333 ms): tags not increasing")
	require.ErrorContains(t, r.blocksErr, "2 blocks unlike their units")
}

// TestKeyframeLoopDoesNotPersist closes the loop the corpus cannot: the
// publisher answers each request with a key frame its pacer spreads over
// hundreds of ms. A key frame that expires before its last packet is a loss
// that requests the next one, so with too short a video latency one
// unrepaired loss never recovers.
func TestKeyframeLoopDoesNotPersist(t *testing.T) {
	// lostFrame is about 3 s in. At videoJitterLatency, the one request it
	// causes brings a key frame that completes, so only the frames up to it
	// are lost.
	tests := []struct {
		name         string
		fps          float64
		deltaPackets int
		keyPackets   int
		keySpread    time.Duration
		lostFrame    int
		minFrames    int // of int(20*fps)
	}{
		{name: "3.4fps", fps: 3.4, deltaPackets: 6, keyPackets: 16, keySpread: 664 * time.Millisecond, lostFrame: 10, minFrames: 65},
		{name: "15fps", fps: 15, deltaPackets: 3, keyPackets: 16, keySpread: 480 * time.Millisecond, lostFrame: 45, minFrames: 295},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				info := trackInfo{id: "camera", kind: TrackKindVideo, mime: MimeTypeVP8, source: "camera", ssrc: 4321, pubMime: "video/VP8"}
				h := newReplayHarness(t, info)
				cam := &pacedCamera{
					ssrc: info.ssrc, fps: tt.fps, frames: int(20 * tt.fps),
					deltaPackets: tt.deltaPackets, keyPackets: tt.keyPackets, keySpread: tt.keySpread,
					respond: 120 * time.Millisecond, lostFrame: tt.lostFrame, start: h.start,
				}

				r := h.run(cam.request, cam)
				t.Logf("measured: %s keyFramesSent=%d", r, cam.keys)
				assert.False(t, cam.staleDeadline, "a read without a deadline ahead")

				lossAt := time.Duration(float64(tt.lostFrame) * float64(time.Second) / tt.fps)
				reqs := r.requests()
				// A loop asks again once lossKeyframeInterval has passed.
				require.Len(t, reqs, 1, "requests")
				assert.GreaterOrEqual(t, reqs[0], lossAt, "the request")
				assert.Less(t, reqs[0], lossAt+lossKeyframeInterval, "the request")
				assert.Equal(t, 1, cam.keys, "key frames sent after the first")
				assert.GreaterOrEqual(t, r.videoFrames, tt.minFrames, "frames written")
			})
		})
	}
}
