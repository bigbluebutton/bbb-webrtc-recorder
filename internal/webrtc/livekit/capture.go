package livekit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/config"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/webrtc/recorder"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	log "github.com/sirupsen/logrus"
)

const (
	// The eof reasons of a trace that misses records: cut at its byte cap,
	// or with records dropped while its writer fell behind.
	truncatedReason = "truncated"
	droppedReason   = "dropped"

	// captureQueueLen bounds the records waiting for a capture's writer: a
	// full queue drops records rather than hold up the recording.
	captureQueueLen = 1024
)

// trackCapture writes one track's reads as an internal/corpus read trace:
// its packets, read timeouts, keyframe requests and sender reports. observe,
// keyframeRequest and senderReport only queue records for its writer
// goroutine, so they never wait on the file. Once the trace ends, by close,
// the byte cap or a write error, every later record is ignored.
type trackCapture struct {
	ssrc     uint32
	full     bool
	codec    corpus.Codec
	maxBytes int64
	now      func() int64
	logger   *log.Entry
	out      io.Closer
	tw       *corpus.Writer
	records  chan corpus.Record
	done     chan struct{} // closed once the writer goroutine is gone

	mu      sync.Mutex
	closed  bool // records is closed
	stopped bool // the trace has ended before close
	dropped int
	closeAt int64
}

// newTrackCapture starts a trace with header h on out, which it closes when
// the trace ends, and the writer goroutine that close stops. now gives the
// read time of each record.
func newTrackCapture(out io.WriteCloser, h corpus.Header, full bool, maxBytes int64,
	now func() int64, logger *log.Entry) (*trackCapture, error) {
	tw, err := corpus.NewWriter(out, h)
	if err != nil {
		return nil, err
	}

	c := &trackCapture{
		ssrc:     h.SSRC,
		full:     full,
		codec:    h.Codec,
		maxBytes: maxBytes,
		now:      now,
		logger:   logger,
		out:      out,
		tw:       tw,
		records:  make(chan corpus.Record, captureQueueLen),
		done:     make(chan struct{}),
	}
	go c.run()

	return c, nil
}

// observe records what a ReadRTP returned: a packet, or a timeout. Other
// errors are not recorded; the terminal ones end the read loop, which
// closes the capture.
func (c *trackCapture) observe(p *rtp.Packet, attrs interceptor.Attributes, err error) {
	at := c.now()

	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			c.send(corpus.Record{T: corpus.RecordTimeout, AtUs: at})
		}

		return
	}

	if p == nil {
		return
	}

	c.send(corpus.Record{
		T:    corpus.RecordRTP,
		AtUs: at,
		Seq:  p.SequenceNumber,
		TS:   p.Timestamp,
		M:    p.Marker,
		PT:   p.PayloadType,
		RTX:  attrs.Get(webrtc.AttributeRtxSsrc) != nil,
		Pad:  p.Padding,
		PLen: len(p.Payload),
		Pay:  slices.Clone(c.payloadPrefix(p.Payload)),
	})
}

func (c *trackCapture) keyframeRequest(reason string) {
	c.send(corpus.Record{T: corpus.RecordPLI, AtUs: c.now(), Reason: reason})
}

func (c *trackCapture) senderReport(sr *rtcp.SenderReport) {
	c.send(corpus.Record{T: corpus.RecordSR, AtUs: c.now(), NTP: sr.NTPTime, TS: sr.RTPTime})
}

// send queues r for the writer, or counts it dropped if the queue is full.
func (c *trackCapture) send(r corpus.Record) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed || c.stopped {
		return
	}

	select {
	case c.records <- r:
	default:
		c.dropped++
	}
}

func (c *trackCapture) payloadPrefix(p []byte) []byte {
	switch {
	case c.full:
		return p
	case c.codec == corpus.CodecVP8:
		return p[:vp8HeaderLen(p)]
	case c.codec == corpus.CodecH264:
		return h264HeaderPrefix(p)
	case c.codec == corpus.CodecVP9:
		return vp9HeaderPrefix(p)
	case c.codec == corpus.CodecAV1:
		return av1HeaderPrefix(p)
	case len(p) <= 3:
		return p // Opus DTX frames, which carry no media
	default:
		return p[:1] // the Opus TOC byte
	}
}

// vp8HeaderLen is the length of p's VP8 payload descriptor (RFC 7741 4.2)
// plus, on the first packet of a frame, its frame header (RFC 6386 9.1):
// the 3-byte frame tag, and on a key frame the start code and dimensions
// too. What follows is media. It is capped at len(p).
func vp8HeaderLen(p []byte) int {
	if len(p) == 0 {
		return 0
	}

	n := 1
	if p[0]&0x80 != 0 { // X: an extension byte follows
		if len(p) < 2 {
			return len(p)
		}

		ext := p[1]
		n = 2

		if ext&0x80 != 0 { // I: a picture ID, 15 bits if its first bit is set
			if len(p) <= n {
				return len(p)
			}

			n++
			if p[2]&0x80 != 0 {
				n++
			}
		}

		if ext&0x40 != 0 { // L: TL0PICIDX
			n++
		}

		if ext&0x30 != 0 { // T or K: one TID/Y/KEYIDX byte
			n++
		}
	}

	// S set and partition index 0: the frame starts here.
	if p[0]&0x17 == 0x10 && n < len(p) {
		if p[n]&0x01 == 0 { // the frame tag's inverse key frame bit
			n += 10
		} else {
			n += 3
		}
	}

	return min(n, len(p))
}

// h264SliceKept is how many bytes of a slice a capture keeps past its NAL
// unit or FU-A header. They hold the start of its slice header.
const h264SliceKept = 8

// h264HeaderPrefix is what a header-mode capture keeps of an H.264 payload
// (RFC 6184). It keeps the SPS and PPS whole, the STAP-A sizes and NAL unit
// headers, and h264SliceKept bytes of each slice. Inside a STAP-A, the media
// dropped before a later size field is zeroed, so that field keeps its
// offset. The kept STAP-A ends at a size field that is zero or larger than
// the rest of the packet.
func h264HeaderPrefix(p []byte) []byte {
	if len(p) == 0 {
		return p
	}

	switch t := p[0] & 0x1f; {
	case t == 24: // STAP-A
		return h264STAPPrefix(p)
	case t == 28: // FU-A
		switch {
		case len(p) < 2:
			return p
		case p[1]&0x1f == 7 || p[1]&0x1f == 8:
			return p
		case p[1]&0x80 != 0 && (p[1]&0x1f == 1 || p[1]&0x1f == 5):
			return p[:min(len(p), 2+h264SliceKept)]
		}

		return p[:2]
	case t >= 1 && t <= 23:
		return p[:h264NALKept(p)]
	}

	// One byte is enough for the other packet types, which the recorder
	// refuses by this byte, and for LiveKit's padding.
	return p[:1]
}

// h264NALKept is how many bytes a capture keeps of a whole NAL unit.
func h264NALKept(nal []byte) int {
	switch nal[0] & 0x1f {
	case 7, 8:
		return len(nal)
	case 1, 5:
		return min(len(nal), 1+h264SliceKept)
	}

	return 1
}

// h264STAPPrefix is h264HeaderPrefix for a STAP-A. It returns a new slice:
// the packet still goes to the recorder.
func h264STAPPrefix(p []byte) []byte {
	out := []byte{p[0]}
	for rest := p[1:]; len(rest) > 0; {
		if len(rest) < 2 {
			return append(out, rest...)
		}

		n := int(binary.BigEndian.Uint16(rest))
		out = append(out, rest[:2]...)
		rest = rest[2:]
		if n == 0 || n > len(rest) {
			return out
		}

		kept := h264NALKept(rest[:n])
		out = append(out, rest[:kept]...)
		rest = rest[n:]
		if len(rest) > 0 {
			out = append(out, make([]byte, n-kept)...)
		}
	}

	return out
}

// vp9UnreadKept is how many bytes a capture keeps of a frame whose
// uncompressed header has no known end. It is also how many it keeps of a
// payload whose descriptor it cannot read.
const vp9UnreadKept = 8

// vp9HeaderPrefix is what a header-mode capture keeps of a VP9 payload (RFC
// 9628): its payload descriptor and, where a frame starts, the frame's
// uncompressed header. The recorder rewrites that header to hide a frame, so
// replay needs all of it.
func vp9HeaderPrefix(p []byte) []byte {
	var d codecs.VP9Packet
	frame, err := d.Unmarshal(p)
	if err != nil {
		return p[:min(len(p), vp9UnreadKept)]
	}

	kept := 0
	if d.B {
		if kept, err = recorder.VP9HeaderLen(frame); err != nil {
			kept = min(len(frame), vp9UnreadKept)
		}
	}

	return p[:len(p)-len(frame)+kept]
}

const (
	// av1FrameKept is how many bytes a capture keeps of the payload of a
	// frame or frame header OBU. corpus.TagAV1Frame writes after them.
	av1FrameKept = corpus.AV1TagSkip
	// av1LEB128Max is the most bytes a leb128 value may take (AV1 spec
	// 4.10.5).
	av1LEB128Max = 8
)

// av1HeaderPrefix is what a header-mode capture keeps of an AV1 payload (AV1
// RTP payload format, section 4). It keeps the aggregation header, the OBU
// element lengths, and the first av1OBUKept bytes of each OBU that starts in
// the packet. As h264STAPPrefix, it returns a new slice, with zeros in place of
// the bytes it leaves out. It ends at a length that the recorder refuses: zero,
// unreadable or larger than the rest of the packet.
//
// A packet that continues an OBU does not tell the OBU's type, so it keeps
// nothing of that OBU. A header split across packets is cut.
//
// LiveKit's IsAV1KeyFrame can read bytes that the capture does not keep, so a
// replay's key-frame requests can differ from the session's.
func av1HeaderPrefix(p []byte) []byte {
	if len(p) == 0 {
		return nil
	}

	out := make([]byte, len(p))
	out[0] = p[0]
	kept := 1
	keep := func(from, n int) {
		kept = from + copy(out[from:], p[from:from+n])
	}

	continues, w := p[0]&0x80 != 0, int(p[0]>>4&0x03)
	for i, at := 0, 1; at < len(p); i++ {
		size := len(p) - at
		// With W set, element W - 1 has no length and takes the rest.
		if w == 0 || i < w-1 {
			v, n, ok := av1LEB128(p[at:])
			keep(at, n)
			at += n
			if !ok || v == 0 || v > uint64(len(p)-at) {
				break
			}
			size = int(v)
		}

		if i > 0 || !continues {
			keep(at, av1OBUKept(p[at:at+size]))
		}
		at += size
	}

	return out[:kept]
}

// av1OBUKept is how many bytes a capture keeps of an OBU, or of the part of
// it in the packet. It keeps the OBU header, obu_size and what the recorder
// reads of the payload:
//   - all of a sequence header;
//   - the first av1FrameKept bytes of a frame or frame header OBU. A frame
//     header's length depends on the sequence header in force, which the
//     capture does not track. A longer one is cut;
//   - metadata_type, by which the recorder keeps or drops a metadata OBU.
func av1OBUKept(obu []byte) int {
	h, err := av1.ParseOBUHeader(obu)
	if err != nil {
		// The forbidden bit, or an extension in the next packet.
		return 1
	}

	at := h.HeaderSize
	if h.HasSizeField {
		_, n, ok := av1LEB128(obu[at:])
		at += n
		if !ok {
			return at
		}
	}

	switch h.Type {
	case av1.OBUSequenceHeader:
		return len(obu)
	case av1.OBUFrame, av1.OBUFrameHeader:
		return min(len(obu), at+av1FrameKept)
	case av1.OBUMetadata:
		_, n, _ := av1LEB128(obu[at:])

		return at + n
	}

	return at
}

// av1LEB128 reads the leb128 value at the start of b, of n bytes. ok is false
// for a value the recorder refuses. Such a value has no end within b or within
// av1LEB128Max bytes, or is over 2^32 - 1 (AV1 spec 4.10.5). n then counts the
// bytes that a capture keeps to show the refusal.
func av1LEB128(b []byte) (v uint64, n int, ok bool) {
	v, n, err := av1.ReadLEB128(b)
	if err != nil {
		return 0, min(len(b), av1LEB128Max), false
	}

	return v, n, v <= math.MaxUint32
}

// run writes the queued records until close, then ends the trace.
func (c *trackCapture) run() {
	defer close(c.done)

	ended := false
	var last int64

	for r := range c.records {
		if ended {
			continue
		}

		// Senders stamp a record before queueing it, so two of them can queue
		// out of time order: a record never takes a time before its predecessor's.
		r.AtUs = max(r.AtUs, last)
		last = r.AtUs

		if err := c.tw.WriteRecord(r); err != nil {
			ended = true
			c.stop()
			_ = c.tw.Close()
			_ = c.out.Close()
			c.logger.Warnf("Trace capture stopped on a write error: %v", err)

			continue
		}

		// Written lags the records by up to a flush interval, so a trace can
		// pass the cap by that much.
		if c.maxBytes > 0 && c.tw.Written() > c.maxBytes {
			ended = true
			if err := c.finish(truncatedReason, last); err != nil {
				c.logger.Warnf("Trace capture truncated at its %d-byte cap, and failed to close: %v", c.maxBytes, err)
			} else {
				c.logger.Warnf("Trace capture truncated at its %d-byte cap", c.maxBytes)
			}
		}
	}

	c.mu.Lock()
	closeAt, dropped := c.closeAt, c.dropped
	c.mu.Unlock()

	if !ended {
		if err := c.finish("", max(closeAt, last)); err != nil {
			c.logger.Warnf("Failed to close trace capture: %v", err)
		}
	}

	if dropped > 0 {
		c.logger.Warnf("Trace capture dropped %d records, its writer falling behind", dropped)
	}
}

// stop makes later records no-ops.
func (c *trackCapture) stop() {
	c.mu.Lock()
	c.stopped = true
	c.mu.Unlock()
}

// finish ends the trace with an eof record at at, whose reason is
// droppedReason once a record was dropped.
func (c *trackCapture) finish(reason string, at int64) error {
	c.mu.Lock()
	c.stopped = true
	if c.dropped > 0 {
		reason = droppedReason
	}
	c.mu.Unlock()

	err := c.tw.WriteRecord(corpus.Record{T: corpus.RecordEOF, AtUs: at, Reason: reason})

	return errors.Join(err, c.tw.Close(), c.out.Close())
}

// close ends the trace with an eof record, unless it has ended already, and
// returns once the writer goroutine has written what was queued and exited.
func (c *trackCapture) close() {
	at := c.now()

	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.closeAt = at
		close(c.records)
	}
	c.mu.Unlock()

	<-c.done
}

// traceCapturePath is <base>.<trackID>.trace.ndjson.gz next to the recording.
func traceCapturePath(recordingPath, trackID string) string {
	return trackFilePath(recordingPath, trackID, ".trace.ndjson.gz")
}

// sinceStart is the read-time clock of every trace of the session, so
// that its tracks' traces share one timeline.
func (w *LiveKitWebRTC) sinceStart() int64 {
	return time.Since(w.startTs).Microseconds()
}

// openTraceCapture starts info's trace for readTrack and the keyframe
// request queue to write to. A failure only leaves the track uncaptured.
func (w *LiveKitWebRTC) openTraceCapture(info trackInfo, clockRate uint32) {
	logger := log.WithField("session", w.ctx.Value("session")).WithField("trackID", info.id)

	recordingPath := w.rec.GetFilePath()
	if recordingPath == os.DevNull {
		logger.Infof("Trace capture skipped for track %s: the recording goes to %s", info.id, os.DevNull)

		return
	}

	payload := w.cfg.TraceCapture.Payload
	if payload != config.TraceCapturePayloadHeader && payload != config.TraceCapturePayloadFull {
		logger.Warnf("Unknown trace capture payload %q, capturing %q", payload, config.TraceCapturePayloadHeader)
		payload = config.TraceCapturePayloadHeader
	}

	maxBytes := w.cfg.TraceCapture.MaxBytesPerTrack
	if maxBytes < 0 {
		logger.Warnf("Negative trace capture maxBytesPerTrack %d, capping at %d", maxBytes, config.DefaultTraceCaptureMaxBytesPerTrack)
		maxBytes = config.DefaultTraceCaptureMaxBytesPerTrack
	}

	h := corpus.Header{
		V:           corpus.Version,
		Kind:        corpus.Kind(info.kind),
		ClockRate:   clockRate,
		SSRC:        info.ssrc,
		TrackID:     info.id,
		EpochUnixUs: w.startTs.UnixMicro(),
		Provenance:  corpus.ProvenanceCapture,
		Generator:   fmt.Sprintf("bbb-webrtc-recorder %s traceCapture/%s", internal.AppVersion, payload),
	}

	switch info.mime {
	case MimeTypeVP8:
		h.Codec = corpus.CodecVP8
	case MimeTypeOpus:
		h.Codec = corpus.CodecOpus
	case MimeTypeH264:
		h.Codec = corpus.CodecH264
	case MimeTypeVP9:
		h.Codec = corpus.CodecVP9
	case MimeTypeAV1:
		h.Codec = corpus.CodecAV1
	}

	// A track subscribed again reuses the path: its earlier capture must
	// stop writing before the file is truncated.
	w.capturesMu.Lock()
	prev := w.traceCaptures[info.id]
	delete(w.traceCaptures, info.id)
	w.capturesMu.Unlock()

	if prev != nil {
		prev.close()
	}

	path := traceCapturePath(recordingPath, info.id)
	logger = logger.WithField("path", path)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		logger.Warnf("Failed to create trace capture for track %s: %v", info.id, err)

		return
	}

	c, err := newTrackCapture(f, h, payload == config.TraceCapturePayloadFull,
		maxBytes, w.sinceStart, logger)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		logger.Warnf("Failed to start trace capture for track %s: %v", info.id, err)

		return
	}

	w.capturesMu.Lock()
	// As for the rtp dump, a subscription can land after Close.
	if w.traceCapturesClosed {
		w.capturesMu.Unlock()
		c.close()
		_ = os.Remove(path)

		return
	}

	if w.traceCaptures == nil {
		w.traceCaptures = make(map[string]*trackCapture)
	}

	// A concurrent subscription of the same track can have stored its own.
	prev = w.traceCaptures[info.id]
	w.traceCaptures[info.id] = c
	w.capturesMu.Unlock()

	if prev != nil {
		prev.close()
	}

	logger.Infof("Trace capture enabled for track %s to %s", info.id, path)
}

// captureKeyframeRequest records a queued request in the trace of the
// track with ssrc, if it is captured. Like replay, it records requests
// made: one still queued when Close stops the processor is never sent.
func (w *LiveKitWebRTC) captureKeyframeRequest(ssrc uint32, reason string) {
	var target *trackCapture

	w.capturesMu.Lock()
	for _, c := range w.traceCaptures {
		if c.ssrc == ssrc {
			target = c

			break
		}
	}
	w.capturesMu.Unlock()

	if target != nil {
		target.keyframeRequest(reason)
	}
}

// captureSenderReport records sr in the trace of the track with its SSRC,
// if it is captured.
func (w *LiveKitWebRTC) captureSenderReport(sr *rtcp.SenderReport) {
	var target *trackCapture

	w.capturesMu.Lock()
	for _, c := range w.traceCaptures {
		if c.ssrc == sr.SSRC {
			target = c

			break
		}
	}
	w.capturesMu.Unlock()

	if target != nil {
		target.senderReport(sr)
	}
}

// closeTraceCaptures ends every trace and stops new ones from starting.
func (w *LiveKitWebRTC) closeTraceCaptures() {
	w.capturesMu.Lock()
	captures := w.traceCaptures
	w.traceCaptures = nil
	w.traceCapturesClosed = true
	w.capturesMu.Unlock()

	for _, c := range captures {
		c.close()
	}
}
