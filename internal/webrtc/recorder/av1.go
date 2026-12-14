package recorder

import (
	"errors"
	"fmt"
	"reflect"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/pion/rtp"
)

const (
	// av1SpatialLayers is the number of values of spatial_id, which has 2
	// bits (AV1 spec 5.3.3).
	av1SpatialLayers = 4
	// av1MaxFrames caps the frames of a temporal unit, frames shown by
	// show_existing_frame included. The AV1 spec sets no such count (section
	// 7.5), so this is a resource limit. It lets each spatial layer fill the
	// 8 reference slots (NUM_REF_FRAMES, section 3) and show one more frame.
	av1MaxFrames = av1SpatialLayers * (8 + 1)
)

// av1Track turns the packets of one AV1 track into frames.
type av1Track struct {
	// seq is the last sequence header accepted. It is nil at the start of
	// the track and after a lost unit, which may have held a new one.
	seq *av1.SequenceHeader
}

// frames splits packets, one jitter-buffer sample, into a frame for each
// temporal unit. A lost unit leaves a lost frame in its place.
func (t *av1Track) frames(packets []*rtp.Packet) ([]videoFrame, error) {
	units, err := av1TemporalUnits(packets)

	frames := make([]videoFrame, 0, len(units))
	for _, u := range units {
		if !u.lost {
			f, unitErr := t.frame(u.obus)
			if unitErr == nil {
				f.timestamp = u.timestamp
				frames = append(frames, f)

				continue
			}
			u.err = fmt.Errorf("AV1 temporal unit at timestamp %d: %w", u.timestamp, unitErr)
			err = lossToReport(err, u.err)
		}
		// Here, not after the loop: the units after this one must not be
		// read with the old header, and may bring a new one.
		t.seq = nil
		frames = append(frames, videoFrame{lost: true, err: u.err})
	}

	return frames, err
}

// frame returns the frame, with no timestamp, for a temporal unit of the
// OBUs obus. Its data is the OBUs in the low overhead bitstream format (AV1
// spec 5.2), each with obu_size. That is how a Matroska block holds them.
//
// The unit is a key frame if it starts a coded video sequence (AV1 spec 7.5).
// Its first frame must be a shown key frame with temporal_id 0, after a
// sequence header. Any other unit is a delta frame, even one with a hidden
// key frame.
//
// While t.seq is nil, the unit's frame headers are counted but not read, up
// to its first sequence header. The unit is then a delta frame, and what it
// shows is not checked. The writer drops it: t.seq is nil only where the
// writer waits for a key frame.
func (t *av1Track) frame(obus []av1.OBU) (videoFrame, error) {
	var (
		f     videoFrame
		unit  av1UnitFrames
		first *av1.SequenceHeader
		// codecPrivate is for first, the unit's first sequence header.
		codecPrivate []byte
	)
	for _, obu := range obus {
		switch obu.Header.Type {
		case av1.OBUSequenceHeader:
			seq, err := av1CheckSequenceHeader(obu.Payload)
			if err != nil {
				return videoFrame{}, err
			}
			t.seq = seq
			switch {
			case first == nil:
				first = seq
				if codecPrivate, err = av1CodecPrivate(seq, obu); err != nil {
					return videoFrame{}, err
				}
			case !reflect.DeepEqual(seq, first):
				// Invalid (AV1 spec 7.5), and first would not describe the
				// unit's frames. Only operating_parameters_info may differ,
				// and mp4ff's parsed header leaves it out. mp4ff also leaves
				// out some fields that must not differ, such as
				// enable_filter_intra, so a change in those passes this check.
				return videoFrame{}, errors.New("sequence header unlike the unit's first")
			}
		case av1.OBUFrameHeader, av1.OBUFrame:
			h, err := unit.add(t.seq, obu)
			if err != nil {
				return videoFrame{}, err
			}
			if unit.count == 1 && first != nil && obu.Header.TemporalID == 0 &&
				!h.showExisting && h.frameType == av1.FrameTypeKey && h.shown {
				// The track's size is the sequence header's maximum (AV1 in
				// Matroska, "PixelWidth"). The frame can be smaller.
				f.keyFrame, f.codecPrivate = true, codecPrivate
				f.width, f.height = int(first.Width()), int(first.Height())
			}
		case av1.OBUTileGroup:
			l := unit.layers[obu.Header.SpatialID]
			switch {
			case l.tiles:
			case l.frames > 0:
				// A frame OBU holds every tile of its frame (AV1 spec
				// 6.10.1), and a show_existing_frame header has none (5.9.1).
				return videoFrame{}, errors.New("tile group after a frame OBU or a show_existing_frame header")
			case t.seq == nil && unit.count == 0:
				// After a lost packet, a sample can start inside a unit. The
				// frame header may have been in that packet.
				return videoFrame{}, fmt.Errorf("tile group without its frame header: %w", errCutFrame)
			default:
				return videoFrame{}, errors.New("tile group before a frame header of its layer")
			}
		}
		f.data = append(f.data, obu.Encode()...)
	}
	if err := unit.check(t.seq); err != nil {
		return videoFrame{}, err
	}

	return f, nil
}

// av1UnitFrames counts the frames of a temporal unit.
type av1UnitFrames struct {
	count int
	// unread reports whether a frame came with no sequence header in force.
	unread bool
	// layers are indexed by spatial_id. A layer has one temporal_id in a
	// unit (AV1 spec 7.5).
	layers [av1SpatialLayers]struct {
		// frames counts the frame headers of the layer.
		frames int
		// coded reports whether the layer has a frame that is not only an
		// earlier one shown again.
		coded bool
		// shown counts the frames shown, and lastShown reports whether the
		// last frame is one of them.
		shown     int
		lastShown bool
		// tiles reports whether the layer's last frame header is a frame
		// header OBU of a coded frame, so its tile groups may follow.
		// Without a sequence header, show_existing_frame is not read, and
		// any frame header OBU counts.
		tiles bool
	}
}

// add reads the frame header in obu, a frame header or frame OBU. The result
// is zero when seq, the sequence header in force, is nil.
func (u *av1UnitFrames) add(seq *av1.SequenceHeader, obu av1.OBU) (av1FrameHeader, error) {
	if u.count == av1MaxFrames {
		return av1FrameHeader{}, fmt.Errorf("%w: more than %d frames", errUnsupportedFrame, av1MaxFrames)
	}
	u.count++
	l := &u.layers[obu.Header.SpatialID]
	l.frames++
	l.tiles = obu.Header.Type == av1.OBUFrameHeader
	if seq == nil {
		u.unread, l.coded = true, true

		return av1FrameHeader{}, nil
	}

	h, err := parseAV1FrameHeader(seq, obu)
	switch {
	case err != nil:
		return av1FrameHeader{}, err
	case h.showExisting && obu.Header.Type == av1.OBUFrame:
		// Invalid (AV1 spec 6.8.2).
		return av1FrameHeader{}, errors.New("show_existing_frame in a frame OBU")
	}
	l.coded = l.coded || !h.showExisting
	l.tiles = l.tiles && !h.showExisting
	l.lastShown = h.shown
	if h.shown {
		l.shown++
	}

	return h, nil
}

// check returns an error when the unit does not show the frames it must (AV1
// spec 7.5). Without scalability, it shows exactly one. With it, each layer
// with a coded frame shows exactly one, the last of that layer. Operating
// point 0 tells which, since decoders use it by default.
func (u *av1UnitFrames) check(seq *av1.SequenceHeader) error {
	switch {
	case u.count == 0:
		return errors.New("no frame header")
	case u.unread:
		return nil
	case seq.OperatingPointIdc[0] == 0:
		shown := 0
		for _, l := range u.layers {
			shown += l.shown
		}
		if shown != 1 {
			return fmt.Errorf("%d shown frames, not 1", shown)
		}

		return nil
	}
	for sid, l := range u.layers {
		switch {
		case !l.coded:
		case l.shown != 1:
			return fmt.Errorf("spatial layer %d: %d shown frames, not 1", sid, l.shown)
		case !l.lastShown:
			return fmt.Errorf("spatial layer %d: its last frame is not shown", sid)
		}
	}

	return nil
}
