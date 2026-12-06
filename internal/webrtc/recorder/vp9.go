package recorder

import (
	"fmt"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

var errVP9NoFrameEnd = fmt.Errorf("frame without its end: %w", errCutFrame)

// vp9Frames splits packets, the packets of one jitter-buffer sample in
// sequence order, into pictures at RTP timestamp changes. It returns a frame
// for each one. A lost picture leaves a lost frame in its place, and the
// pictures after it are still returned. Lost frames next to each other become
// one.
//
// A sample can hold two pictures. At a simulcast layer switch, LiveKit cuts
// the old layer's picture, and the new layer's key picture follows. When
// LiveKit drops the top spatial layer, the marker can be missing too, though
// the picture is whole.
func vp9Frames(packets []*rtp.Packet) ([]videoFrame, error) {
	var (
		frames   []videoFrame
		b        vp9PictureBuilder
		open     bool
		firstErr error
		// Once skipping, the packets of skipTS belong to a lost picture.
		skipping bool
		skipTS   uint32
	)
	lose := func(err error) {
		firstErr = lossToReport(firstErr, err)
		if n := len(frames); n == 0 || !frames[n-1].lost {
			frames = append(frames, videoFrame{lost: true, err: err})
		} else {
			frames[n-1].err = lossToReport(frames[n-1].err, err)
		}
		open = false
	}
	finish := func() {
		f, err := b.finish()
		if err != nil {
			lose(fmt.Errorf("VP9 picture at timestamp %d: %w", b.timestamp, err))

			return
		}
		frames = append(frames, f)
		open = false
	}
	for _, p := range packets {
		if skipping && p.Timestamp == skipTS {
			continue
		}
		if open && p.Timestamp != b.timestamp {
			finish()
		}
		if !open {
			b = vp9PictureBuilder{timestamp: p.Timestamp}
			open = true
		}
		if err := b.push(p.Payload); err != nil {
			lose(fmt.Errorf("VP9 picture at timestamp %d, sequence number %d: %w", p.Timestamp, p.SequenceNumber, err))
			skipping, skipTS = true, p.Timestamp
		}
	}
	if open {
		finish()
	}

	return frames, firstErr
}

// vp9PictureBuilder depacketizes the payloads of one picture.
type vp9PictureBuilder struct {
	timestamp uint32
	frames    [][]byte
	// frameOpen reports whether the last of frames has not ended.
	frameOpen bool
}

func (b *vp9PictureBuilder) push(payload []byte) error {
	var d codecs.VP9Packet
	data, err := d.Unmarshal(payload)
	switch {
	case err != nil:
		return fmt.Errorf("payload descriptor: %w", err)
	case d.B && b.frameOpen:
		return errVP9NoFrameEnd
	case !d.B && !b.frameOpen:
		return fmt.Errorf("frame without its start: %w", errCutFrame)
	case d.D && len(b.frames) == 0:
		// Routine: LiveKit can start a track with such a picture when the
		// packets carry no dependency descriptor.
		return fmt.Errorf("no base layer: %w", errCutFrame)
	}

	if d.B {
		b.frames = append(b.frames, nil)
	}
	last := &b.frames[len(b.frames)-1]
	*last = append(*last, data...)
	b.frameOpen = !d.E

	return nil
}

func (b *vp9PictureBuilder) finish() (videoFrame, error) {
	if b.frameOpen {
		return videoFrame{}, errVP9NoFrameEnd
	}
	f, err := vp9Picture(b.frames)
	f.timestamp = b.timestamp

	return f, err
}
