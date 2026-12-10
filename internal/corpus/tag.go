package corpus

import (
	"bytes"
	"encoding/binary"

	"github.com/pion/rtp/codecs"
)

// frameTag precedes the value TagFrame writes, so TaggedFrame can find it.
var frameTag = []byte("BBBF")

// VP8DescriptorLen is the length of the RFC 7741 payload descriptor at p, or
// 0 if p is too short to hold it.
func VP8DescriptorLen(p []byte) int {
	if len(p) < 1 {
		return 0
	}

	n := 1
	if p[0]&0x80 == 0 {
		return n
	}

	if len(p) < 2 {
		return 0
	}

	x := p[1]
	n++

	if x&0x80 != 0 { // I: picture ID, 7 or 15 bits
		if len(p) <= n {
			return 0
		}

		if p[n]&0x80 != 0 {
			n += 2
		} else {
			n++
		}
	}

	if x&0x40 != 0 { // L: TL0PICIDX
		n++
	}

	if x&0x30 != 0 { // T or K: TID/Y/KEYIDX
		n++
	}

	if len(p) < n {
		return 0
	}

	return n
}

// VP8FrameStart returns the length of p's payload descriptor if p starts a
// VP8 frame: S set, partition 0, and a byte past the descriptor. Otherwise
// it returns zero. key is the inverse key frame bit, clear.
func VP8FrameStart(p []byte) (n int, key bool) {
	if len(p) == 0 || p[0]&0x10 == 0 || p[0]&0x07 != 0 {
		return 0, false
	}

	n = VP8DescriptorLen(p)
	if n == 0 || len(p) <= n {
		return 0, false
	}

	return n, p[n]&0x01 == 0
}

// VP8PictureID returns the picture ID of the descriptor at p, and its
// length in bits: 7 or 15, or 0 if p has none.
func VP8PictureID(p []byte) (id uint16, bits int) {
	if len(p) < 3 || p[0]&0x80 == 0 || p[1]&0x80 == 0 {
		return 0, 0
	}

	if p[2]&0x80 != 0 {
		if len(p) < 4 {
			return 0, 0
		}

		return uint16(p[2]&0x7F)<<8 | uint16(p[3]), 15
	}

	return uint16(p[2] & 0x7F), 7
}

// SetVP8PictureID writes id into the picture ID of the descriptor at p, in
// the ID's length there. A payload with no picture ID is left as it is.
func SetVP8PictureID(p []byte, id uint16) {
	if len(p) < 3 || p[0]&0x80 == 0 || p[1]&0x80 == 0 {
		return
	}

	if p[2]&0x80 != 0 {
		if len(p) >= 4 {
			p[2] = 0x80 | byte(id>>8)&0x7F
			p[3] = byte(id)
		}

		return
	}

	p[2] = byte(id) & 0x7F
}

// TagFrame writes frameTag and v into payload, the first packet of a frame,
// past the VP8 descriptor and frame header or the Opus TOC byte. The
// recorder does not change those bytes, so the tag reaches the WebM block
// as it is. It reports whether it wrote the tag: a payload too short for
// it is left as it is.
func TagFrame(payload []byte, kind Kind, key bool, v uint32) bool {
	at := 1
	if kind == KindVideo {
		at = VP8DescriptorLen(payload) + 3
		if key {
			at += 7
		}
	}

	if len(payload) < at+len(frameTag)+4 {
		return false
	}

	copy(payload[at:], frameTag)
	binary.BigEndian.PutUint32(payload[at+len(frameTag):], v)

	return true
}

// h264TagSkip is how far past its NAL unit or FU-A header TagH264Frame
// writes. The slice header prefix that GenerateH264 writes, and that a
// header-mode capture keeps, fits in it.
const h264TagSkip = 8

// TagH264Frame is TagFrame for an H.264 packet that starts a frame's first
// slice (H264PictureStart). The tag goes h264TagSkip bytes past the NAL unit
// or FU-A header. The recorder copies the bytes after that header into the
// block's NAL unit as they are, so the tag reaches the block.
//
// A slice in a STAP-A takes the tag in place, so the STAP-A sizes still
// match. A later slice is never tagged, so a frame written without its first
// slice names no frame.
func TagH264Frame(payload []byte, v uint32) bool {
	nal, ok := h264PictureSlice(payload)
	if !ok {
		return false
	}

	at := 1 + h264TagSkip
	if nal[0]&0x1f == h264FUA {
		at++
	}

	if len(nal) < at+len(frameTag)+4 {
		return false
	}

	copy(nal[at:], frameTag)
	binary.BigEndian.PutUint32(nal[at+len(frameTag):], v)

	return true
}

// TagVP9Frame is TagFrame for a VP9 packet that starts a frame, so each
// frame of a picture takes a tag. The tag goes right after the frame's
// uncompressed header, where it stays when the recorder rewrites the header.
func TagVP9Frame(payload []byte, v uint32) bool {
	var p codecs.VP9Packet
	frame, err := p.Unmarshal(payload)
	if err != nil || !p.B {
		return false
	}

	h, err := ParseVP9Header(frame)
	if err != nil || len(frame) < h.Len+len(frameTag)+4 {
		return false
	}

	copy(frame[h.Len:], frameTag)
	binary.BigEndian.PutUint32(frame[h.Len+len(frameTag):], v)

	return true
}

// AV1TagSkip is how far into a frame or frame header OBU's payload
// TagAV1Frame writes. It is past the longest frame header the recorder
// reads in Chrome, libaom, SVT-AV1 and rav1e frames. AV1 allows longer
// ones, where the tag would cover bits the recorder reads.
const AV1TagSkip = 32

// TagAV1Frame is TagFrame for an AV1 packet: each frame and frame header
// OBU that starts in it takes the tag, AV1TagSkip bytes into its payload.
// The recorder copies an OBU's payload into the block as it is, though it
// may rewrite obu_size. An OBU too short for the tag in this packet is left
// as it is, and so is a payload that does not parse.
func TagAV1Frame(payload []byte, v uint32) bool {
	p, err := ParseAV1Packet(payload)
	if err != nil {
		return false
	}

	tagged := false
	for k, e := range p.Elements {
		if k == 0 && p.Z {
			continue // the rest of an OBU that started in an earlier packet
		}
		h, err := ParseAV1OBUHeader(e)
		if err != nil || (h.Type != AV1OBUFrame && h.Type != AV1OBUFrameHeader) {
			continue
		}
		at := h.Len
		if h.HasSize {
			_, n, err := readAV1Leb128(e[at:])
			if err != nil {
				continue
			}
			at += n
		}
		at += AV1TagSkip
		if len(e) < at+len(frameTag)+4 {
			continue
		}
		copy(e[at:], frameTag)
		binary.BigEndian.PutUint32(e[at+len(frameTag):], v)
		tagged = true
	}

	return tagged
}

// TaggedFrame returns the value TagFrame wrote into a recorded frame's
// data, false if it has none.
func TaggedFrame(data []byte) (uint32, bool) {
	i := bytes.Index(data[:min(len(data), 64)], frameTag)
	if i < 0 || len(data) < i+len(frameTag)+4 {
		return 0, false
	}

	return binary.BigEndian.Uint32(data[i+len(frameTag):]), true
}
