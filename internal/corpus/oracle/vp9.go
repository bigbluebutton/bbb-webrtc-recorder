package oracle

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/pion/rtp/codecs"
)

// vp9Block is what the VP9 checks read from a block: its frames, and the
// header of each one that could be read.
type vp9Block struct {
	frames  [][]byte
	headers []corpus.VP9Header
}

// parseVP9Block reads the frames of a block. The block must be one frame, or
// a superframe of several, and show one picture. The frames before an error
// are still read.
func parseVP9Block(data []byte) (vp9Block, error) {
	var b vp9Block
	var err error
	if b.frames, err = SplitVP9Block(data); err != nil {
		return b, err
	}

	shown := 0
	for i, f := range b.frames {
		h, err := corpus.ParseVP9Header(f)
		if err != nil {
			return b, fmt.Errorf("frame %d: %w", i, err)
		}
		b.headers = append(b.headers, h)
		if h.Shown {
			shown++
		}
	}

	if shown != 1 {
		return b, fmt.Errorf("%d frames shown of %d", shown, len(b.frames))
	}

	return b, nil
}

// SplitVP9Block returns the frames of a block that ends in a superframe index
// (VP9 specification, Annex B), or the block itself. The frames must cover it
// exactly.
func SplitVP9Block(data []byte) ([][]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("an empty block")
	}

	// A frame's last byte can look like a marker, so an index also starts with
	// that byte.
	marker := data[len(data)-1]
	count, width := int(marker&0x07)+1, int(marker>>3&0x03)+1
	size := 2 + count*width
	if marker>>5 != 0b110 || size > len(data) || data[len(data)-size] != marker {
		return [][]byte{data}, nil
	}
	if count == 1 {
		return nil, errors.New("a superframe of one frame")
	}

	rest, sizes := data[:len(data)-size], data[len(data)-size+1:]
	var frames [][]byte
	for i := range count {
		n := 0
		for k := range width {
			n |= int(sizes[i*width+k]) << (8 * k)
		}
		if n == 0 || n > len(rest) {
			return nil, fmt.Errorf("frame %d of the superframe: a size of %d in the %d bytes left", i, n, len(rest))
		}
		frames = append(frames, rest[:n])
		rest = rest[n:]
	}

	if len(rest) > 0 {
		return nil, fmt.Errorf("%d bytes of the superframe in no frame", len(rest))
	}

	return frames, nil
}

func (b vp9Block) key() bool { return len(b.headers) > 0 && b.headers[0].Key }

// size is the size of the picture shown: the last one stated, up to the
// frame shown.
func (b vp9Block) size() (width, height int) {
	for _, h := range b.headers {
		if h.Width > 0 {
			width, height = h.Width, h.Height
		}
		if h.Shown {
			break
		}
	}

	return width, height
}

// frameTag reads the corpus.TagVP9Frame tag of the block's first frame.
func (b vp9Block) frameTag() (uint32, bool) {
	if len(b.frames) == 0 {
		return 0, false
	}

	return corpus.TaggedFrame(b.frames[0])
}

// checkVP9Block is checkH264Block for a VP9 block. The key flag must mark a
// block whose first frame is a key frame, and the first block must have it.
// The track's size must be the first key block's.
func (t *Track) checkVP9Block(k int, fr Block, b vp9Block, err error) {
	fail := func(format string, args ...any) {
		t.VP9Errors = append(t.VP9Errors, fmt.Sprintf("block %d (PTS %d ms): ", k, fr.PTS)+fmt.Sprintf(format, args...))
	}

	if err != nil {
		fail("%v", err)
	}

	switch {
	case k == 0 && !fr.Key:
		fail("the first block is not a key block")
	case fr.Key && len(b.headers) > 0 && !b.key():
		fail("key flag set, but the first frame is not a key frame")
	case !fr.Key && b.key():
		fail("the first frame is a key frame, but no key flag")
	}

	if !b.key() {
		return
	}

	t.VP9Keyframes++
	if w, h := b.size(); t.VP9Keyframes == 1 && (w != t.Width || h != t.Height) {
		fail("the first key block is %dx%d, the track %dx%d", w, h, t.Width, t.Height)
	}
}

// CheckVP9 returns an error naming the first VP9 problems, if any.
func (t *Track) CheckVP9() error {
	if len(t.VP9Errors) == 0 {
		return nil
	}

	shown := t.VP9Errors[:min(len(t.VP9Errors), 5)]

	return fmt.Errorf("%s track %d: %d VP9 problems: %s", t.Codec, t.Number, len(t.VP9Errors), strings.Join(shown, "; "))
}

// CheckVP9Blocks is CheckH264Blocks for a VP9 track. It compares each tagged
// block with the frames of a picture.
func CheckVP9Blocks(t *Track, tr *corpus.Trace) error {
	if len(t.VP9Data) != t.Blocks {
		return fmt.Errorf("%d blocks, %d with data read", t.Blocks, len(t.VP9Data))
	}

	packets, media := packetsRead(tr)
	_, read := framesRead(tr)
	var problems []string
	for k, data := range t.VP9Data {
		ps, ok := packets[t.Tags[k]]
		if !t.TagOK[k] || !ok {
			continue
		}

		at := fmt.Sprintf("block %d (PTS %d ms): picture %d", k, t.PTS[k], t.Tags[k])
		frames, err := vp9FramesRead(ps, read, media)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s was not read whole: %v", at, err))

			continue
		}

		// A block that cannot be split has no tag.
		written, _ := SplitVP9Block(data)
		if err := checkVP9Picture(written, frames); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", at, err))
		}
	}

	if len(problems) == 0 {
		return nil
	}

	shown := problems[:min(len(problems), 5)]

	return fmt.Errorf("%s track %d: %d blocks unlike their pictures: %s", t.Codec, t.Number, len(problems), strings.Join(shown, "; "))
}

// vp9FramesRead depacketizes the frames of one picture's packets, in sequence
// order. read holds every sequence number read, and media those that are not
// padding.
//
// The picture is whole when no packet inside it is missing, and each frame has
// its start and end. A frame that needs the layer below must follow that
// layer's frame. The last packet must have the marker. LiveKit can drop the
// marker with a layer, so it is enough that the next media packet was read,
// with only padding in between.
func vp9FramesRead(packets []readPacket, read, media map[int64]bool) ([][]byte, error) {
	var (
		frames [][]byte
		open   bool
		sid    uint8 // the last frame's spatial layer
		last   readPacket
	)
	for i, p := range packets {
		for s := last.seq + 1; i > 0 && s < p.seq; s++ {
			if !read[s] {
				return nil, fmt.Errorf("sequence number %d not read", uint16(s))
			}
		}
		last = p

		var d codecs.VP9Packet
		data, err := d.Unmarshal(p.r.Packet().Payload)
		switch {
		case err != nil:
			return nil, fmt.Errorf("sequence number %d: %w", p.r.Seq, err)
		case d.B && open:
			return nil, fmt.Errorf("sequence number %d: a frame start inside a frame", p.r.Seq)
		case !d.B && !open:
			return nil, fmt.Errorf("sequence number %d: a packet outside a frame", p.r.Seq)
		case d.B && d.D && (len(frames) == 0 || d.SID != sid+1):
			return nil, fmt.Errorf("sequence number %d: no layer below", p.r.Seq)
		case d.B:
			frames = append(frames, nil)
		}
		frames[len(frames)-1] = append(frames[len(frames)-1], data...)
		open, sid = !d.E, d.SID

		// After the marker, LiveKit can still send part of a layer it dropped.
		if p.r.M {
			break
		}
	}

	next := last.seq + 1
	for read[next] && !media[next] {
		next++
	}

	switch {
	case open:
		return nil, errors.New("a frame not ended")
	case !last.r.M && !media[next]:
		return nil, fmt.Errorf("no marker, and sequence number %d not read", uint16(next))
	}

	return frames, nil
}

// checkVP9Picture checks the frames written in a block against the frames
// read: the same ones, but hidden if a later one is shown.
func checkVP9Picture(written, read [][]byte) error {
	if len(written) != len(read) {
		return fmt.Errorf("%d frames, %d read", len(written), len(read))
	}

	shown := false
	for i := len(read) - 1; i >= 0; i-- {
		h, err := corpus.ParseVP9Header(read[i])
		switch {
		case err != nil:
			return fmt.Errorf("frame %d read: %w", i, err)
		case h.Shown && shown && !hiddenVP9Frame(written[i], read[i], h):
			return fmt.Errorf("frame %d is not the one read, hidden", i)
		case (!h.Shown || !shown) && !bytes.Equal(written[i], read[i]):
			return fmt.Errorf("frame %d is not the one read", i)
		}
		shown = shown || h.Shown
	}

	return nil
}

// hiddenVP9Frame reports whether written is the frame read, of header h, with
// show_frame cleared: the same fields and the same data after the header. A
// frame that states no size fails, since its header's end is not known.
func hiddenVP9Frame(written, read []byte, h corpus.VP9Header) bool {
	w, err := corpus.ParseVP9Header(written)
	if err != nil || h.Width == 0 || !bytes.Equal(written[w.Len:], read[h.Len:]) {
		return false
	}

	h.Shown, h.Len = false, w.Len

	return reflect.DeepEqual(w, h)
}
