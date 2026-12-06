package recorder

import (
	"bytes"
	"fmt"
	"math/bits"
	"slices"
)

const (
	// H.264 key frames have the same limit.
	vp9MinSize = 16
	// Chrome's VP9 encoder has the same limit.
	vp9MaxSize = 16384
	// The most that VP9's highest level, 6.2, allows.
	vp9MaxSamples = 35651584
	// The most frames a superframe index can list.
	vp9MaxFrames = 8
	// show_frame in byte 0 of a frame of profile 0.
	vp9ShowFrame = 0x02
)

// vp9Picture returns the videoFrame for a picture, with no timestamp. frames
// are the picture's VP9 frames, one per spatial layer, in the order received.
// It may replace some of them.
//
// Several frames become one superframe that shows the last shown frame only.
// The spatial layers are all sent as shown, and ffmpeg would output a picture
// for each one.
func vp9Picture(frames [][]byte) (videoFrame, error) {
	if len(frames) > vp9MaxFrames {
		return videoFrame{}, fmt.Errorf("%w: a picture of %d frames", errUnsupportedFrame, len(frames))
	}

	headers := make([]vp9Header, len(frames))
	lastShown := -1
	for i, frame := range frames {
		h, err := parseVP9Header(frame)
		switch {
		case err != nil:
			return videoFrame{}, err
		case h.width > 0 && min(h.width, h.height) < vp9MinSize:
			return videoFrame{}, fmt.Errorf("%w: %dx%d", errUnsupportedFrame, h.width, h.height)
		case max(h.width, h.height) > vp9MaxSize || h.width*h.height > vp9MaxSamples:
			return videoFrame{}, fmt.Errorf("%w: %dx%d", errOversizedKeyFrame, h.width, h.height)
		case vp9HasIndex(frame):
			return videoFrame{}, fmt.Errorf("%w: it ends in a superframe index", errUnsupportedFrame)
		}
		headers[i] = h
		if h.shown {
			lastShown = i
		}
	}
	if lastShown < 0 {
		return videoFrame{}, fmt.Errorf("%w: a picture that shows no frame", errUnsupportedFrame)
	}

	f := videoFrame{keyFrame: headers[0].keyFrame}
	if f.keyFrame {
		for _, h := range headers[:lastShown+1] {
			if h.width > 0 {
				f.width, f.height = h.width, h.height
			}
		}
	}

	if len(frames) == 1 {
		f.data = frames[0]

		return f, nil
	}

	for i, h := range headers[:lastShown] {
		if !h.shown {
			continue
		}
		if !vp9CanHide(h, headers[i+1]) {
			return videoFrame{}, fmt.Errorf("%w: several frames shown", errUnsupportedFrame)
		}
		hidden, err := hideVP9Frame(frames[i], h)
		if err != nil {
			return videoFrame{}, err
		}
		frames[i] = hidden
	}
	f.data = vp9Superframe(frames)

	return f, nil
}

// vp9CanHide reports whether frame h can be hidden without a change to next,
// the frame after it. next may take motion vectors from h, but only from a
// shown frame (VP9 spec 7.2). It never does after a key frame, at another
// size, with error_resilient_mode, or when it has no motion vectors itself.
func vp9CanHide(h, next vp9Header) bool {
	if h.width == 0 || next.showExisting { // hideVP9Frame needs h's size
		return false
	}

	return h.keyFrame || next.errorResilient || next.keyFrame || next.intraOnly ||
		next.width > 0 && (next.width != h.width || next.height != h.height)
}

// hideVP9Frame returns a copy of frame with show_frame cleared. h is its
// header. In profile 0, byte 1 of a hidden inter frame starts with an extra
// bit, intra_only. The bits after it move by one, which may add a byte.
func hideVP9Frame(frame []byte, h vp9Header) ([]byte, error) {
	if h.keyFrame {
		out := bytes.Clone(frame)
		out[0] &^= vp9ShowFrame

		return out, nil
	}

	end, err := vp9HeaderEnd(frame, h)
	if err != nil {
		return nil, err
	}

	n := (end + 7) / 8
	out := make([]byte, 0, len(frame)+1)
	out = append(out, frame[0]&^vp9ShowFrame)
	var carry byte // intra_only, then the last bit of the byte before
	for _, b := range frame[1:n] {
		out = append(out, carry|b>>1)
		carry = b << 7
	}
	if end%8 == 0 {
		out = append(out, carry)
	}

	return append(out, frame[n:]...), nil
}

// vp9Superframe joins frames, and adds the index that gives their sizes (VP9
// spec Annex B).
func vp9Superframe(frames [][]byte) []byte {
	largest := 0
	for _, f := range frames {
		largest = max(largest, len(f))
	}
	sizeBytes := (bits.Len(uint(largest)) + 7) / 8
	marker := byte(0b110<<5 | (sizeBytes-1)<<3 | (len(frames) - 1))

	out := append(slices.Concat(frames...), marker)
	for _, f := range frames {
		for i := range sizeBytes {
			out = append(out, byte(len(f)>>(8*i)))
		}
	}

	return append(out, marker)
}

// vp9HasIndex reports whether frame ends in a superframe index.
func vp9HasIndex(frame []byte) bool {
	marker := frame[len(frame)-1]
	if marker>>5 != 0b110 {
		return false
	}
	n := 2 + int(marker>>3&3+1)*int(marker&7+1)

	return len(frame) >= n && frame[len(frame)-n] == marker
}
