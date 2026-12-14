package oracle

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// Sections cited here are the AV1 bitstream specification's, unless they
// name another one.

const (
	// av1CLen is the length of an av1C record without its configOBUs (AV1 in
	// Matroska, "CodecPrivate").
	av1CLen = 4
	// av1MinSide is the smallest frame side an AV1 level allows (Annex A.3).
	av1MinSide = 16
	// av1MaxWidth, av1MaxHeight and av1MaxSamples are the picture size limits
	// of the largest AV1 levels, 6.0 to 6.3 (Annex A.3).
	av1MaxWidth   = 16384
	av1MaxHeight  = 8704
	av1MaxSamples = 35651584
	// av1MaxFrames bounds the frames of a unit. It is a resource limit, as AV1
	// sets no such count. Each of the 4 spatial layers may fill the 8 reference
	// slots and show one frame more.
	av1MaxFrames = 4 * (8 + 1)
	// av1MaxOBUs bounds the OBUs of a unit. AV1 sets no such count either. A
	// frame has at most 64x64 tiles (MAX_TILE_COLS, MAX_TILE_ROWS), and a
	// tile group holds at least one.
	av1MaxOBUs = 64 * 64
	// av1MaxMetadataType is the last metadata_type not reserved (6.7.1).
	av1MaxMetadataType = 31
)

// av1DroppedTypes names the OBU types a block must not hold, or should not
// (AV1 in Matroska, "Block Data").
var av1DroppedTypes = map[int]string{
	corpus.AV1OBUTemporalDelimiter:    "a temporal delimiter",
	corpus.AV1OBURedundantFrameHeader: "a redundant frame header",
	corpus.AV1OBUTileList:             "a tile list",
	corpus.AV1OBUPadding:              "padding",
}

// av1Dropped names o if the recorder must leave it out of a block, and is
// empty otherwise. AV1 RTP section 10 has a decoder discard reserved OBU and
// metadata types.
func av1Dropped(o corpus.AV1OBU) (string, error) {
	switch o.Type {
	case corpus.AV1OBUSequenceHeader, corpus.AV1OBUFrameHeader, corpus.AV1OBUFrame, corpus.AV1OBUTileGroup:
		return "", nil
	case corpus.AV1OBUMetadata:
		typ, _, err := corpus.ReadAV1Leb128(o.Payload)
		switch {
		case err != nil:
			return "", fmt.Errorf("metadata_type: %w", err)
		case typ == 0 || typ > av1MaxMetadataType:
			return fmt.Sprintf("metadata of reserved type %d", typ), nil
		}

		return "", nil
	}
	if name := av1DroppedTypes[o.Type]; name != "" {
		return name, nil
	}

	return fmt.Sprintf("a reserved OBU type %d", o.Type), nil
}

// SplitAV1Block returns the OBUs of a block, which holds them in the low
// overhead format (5.2). There must be at least one, and each needs an
// obu_size in its shortest form, as the recorder writes it. The OBUs before
// an error are returned too.
func SplitAV1Block(data []byte) ([]corpus.AV1OBU, error) {
	if len(data) == 0 {
		return nil, errors.New("no OBU")
	}

	obus, err := corpus.SplitAV1OBUs(data)
	rest := data
	for i, o := range obus {
		if !o.HasSize {
			return obus[:i], fmt.Errorf("OBU %d: no obu_size", i)
		}
		// The last byte of a leb128 has its top bit clear. It is zero only in
		// a longer form than the value needs.
		n := 1
		for rest = rest[o.Len:]; rest[n-1]&0x80 != 0; {
			n++
		}
		if n > 1 && rest[n-1] == 0 {
			return obus[:i], fmt.Errorf("OBU %d: an obu_size of %d bytes, not its shortest form", i, n)
		}
		rest = rest[n+len(o.Payload):]
	}

	return obus, err
}

// av1Config is what the AV1 checks keep of a track from one block to the next.
type av1Config struct {
	// header is the payload of CodecPrivate's sequence header, nil if it
	// could not be read.
	header []byte
	// seq is the last sequence header read: CodecPrivate's, then the blocks'.
	seq *corpus.AV1SequenceHeader
}

// checkAV1Private checks a CodecPrivate as ffmpeg writes it: an av1C record
// whose configOBUs is a sequence header alone. The record's fields must be
// the sequence header's. It must state no initial presentation delay, which
// the recorder does not work out.
func checkAV1Private(cp []byte) (av1Config, error) {
	if len(cp) <= av1CLen {
		return av1Config{}, fmt.Errorf("%d bytes, too short for an av1C and a sequence header", len(cp))
	}

	obus, err := SplitAV1Block(cp[av1CLen:])
	switch {
	case err != nil:
		return av1Config{}, err
	case len(obus) != 1:
		return av1Config{}, fmt.Errorf("%d OBUs, want a sequence header alone", len(obus))
	case obus[0].Type != corpus.AV1OBUSequenceHeader:
		return av1Config{}, fmt.Errorf("an OBU of type %d, want a sequence header", obus[0].Type)
	}

	s, err := corpus.ParseAV1SequenceHeader(obus[0].Payload)
	if err != nil {
		return av1Config{}, err
	}

	c := av1Config{header: obus[0].Payload, seq: &s}
	if want := av1C(s); !bytes.Equal(cp[:av1CLen], want) {
		return c, fmt.Errorf("av1C %x, its sequence header gives %x", cp[:av1CLen], want)
	}

	return c, nil
}

// av1C is the av1C record of a stream with sequence header s, without
// configOBUs.
func av1C(s corpus.AV1SequenceHeader) []byte {
	flag := func(on bool, bit int) int {
		if on {
			return 1 << bit
		}

		return 0
	}
	op := s.OperatingPoints[0]

	return []byte{
		0x81, // marker, version 1
		byte(s.SeqProfile<<5 | op.SeqLevelIdx),
		byte(op.SeqTier<<7 | flag(s.BitDepth > 8, 6) | flag(s.BitDepth == 12, 5) | flag(s.MonoChrome, 4) |
			s.SubsamplingX<<3 | s.SubsamplingY<<2 | s.ChromaSamplePosition),
		0, // no initial_presentation_delay
	}
}

// av1Frame is a frame header of a block, and the OBU that holds it.
type av1Frame struct {
	corpus.AV1FrameHeader
	obu corpus.AV1OBU
}

func (f av1Frame) shown() bool { return f.ShowFrame || f.ShowExistingFrame }

// av1Block is what the AV1 checks read from a block.
type av1Block struct {
	// seq is the sequence header the block's frames are read with: its own,
	// or else the last one before it. It is nil without any.
	seq *corpus.AV1SequenceHeader
	// header is the payload of the block's first sequence header, nil without
	// one.
	header []byte
	frames []av1Frame
	// layer is the last OBU with an extension header.
	layer *corpus.AV1OBU
}

// parseAV1Block reads the temporal unit of a block. seq is the last sequence
// header before it. The OBUs before an error are still read.
func parseAV1Block(data []byte, seq *corpus.AV1SequenceHeader) (av1Block, error) {
	b := av1Block{seq: seq}
	obus, splitErr := SplitAV1Block(data)
	if len(obus) > av1MaxOBUs {
		return b, fmt.Errorf("%d OBUs, more than %d", len(obus), av1MaxOBUs)
	}
	for i, o := range obus {
		if err := b.add(o); err != nil {
			return b, fmt.Errorf("OBU %d: %w", i, err)
		}
	}
	if splitErr != nil {
		return b, splitErr
	}

	return b, b.checkShown()
}

// add reads the next OBU of the block, and checks its place (7.5).
func (b *av1Block) add(o corpus.AV1OBU) error {
	if dropped, err := av1Dropped(o); err != nil {
		return err
	} else if dropped != "" {
		return errors.New(dropped)
	}

	if o.Extension {
		if l := b.layer; l != nil {
			switch {
			case o.SpatialID < l.SpatialID:
				return fmt.Errorf("spatial layer %d after spatial layer %d", o.SpatialID, l.SpatialID)
			case o.SpatialID == l.SpatialID && o.TemporalID != l.TemporalID:
				return fmt.Errorf("temporal ids %d and %d in spatial layer %d", l.TemporalID, o.TemporalID, o.SpatialID)
			}
		}
		b.layer = &o
	}

	switch o.Type {
	case corpus.AV1OBUSequenceHeader:
		return b.addSequenceHeader(o)
	case corpus.AV1OBUMetadata:
		return nil
	}

	// With layers, every frame and tile group has an extension header. Without
	// layers, none has (6.4.1). This checks only that those of a unit agree,
	// not that they fit the sequence header.
	if len(b.frames) > 0 && o.Extension != b.frames[0].obu.Extension {
		return errors.New("an extension header on some of the unit's frames and tile groups only")
	}
	if o.Type == corpus.AV1OBUTileGroup {
		// The layer's last frame must be a frame header OBU of a coded frame.
		// A frame OBU holds every tile of its frame (6.10.1), and a
		// show_existing_frame header has none (5.9.1).
		for i := len(b.frames) - 1; i >= 0; i-- {
			if f := b.frames[i]; f.obu.SpatialID == o.SpatialID {
				if f.obu.Type == corpus.AV1OBUFrame || f.ShowExistingFrame {
					return errors.New("a tile group after a frame OBU or a show_existing_frame header")
				}

				return nil
			}
		}

		return errors.New("a tile group before a frame header of its layer")
	}

	return b.addFrame(o)
}

// addSequenceHeader reads a sequence header. The first of a unit must come
// before its first frame header. Others must repeat it, except for the
// contents of operating_parameters_info (7.5), which
// corpus.ParseAV1SequenceHeader leaves out.
func (b *av1Block) addSequenceHeader(o corpus.AV1OBU) error {
	s, err := corpus.ParseAV1SequenceHeader(o.Payload)
	if err != nil {
		return err
	}

	w, h := s.MaxFrameWidth, s.MaxFrameHeight
	switch {
	case s.SeqProfile != 0:
		// LiveKit negotiates AV1 without a profile, so it is 0 (AV1 RTP 7.2).
		return fmt.Errorf("seq_profile %d, want 0", s.SeqProfile)
	case w < av1MinSide || h < av1MinSide:
		return fmt.Errorf("a sequence header of %dx%d, want at least %d a side", w, h, av1MinSide)
	case w > av1MaxWidth || h > av1MaxHeight:
		// av1MaxSamples applies to each frame, in addFrame: SVT-AV1 states
		// 16384x8704 in streams with switch frames.
		return fmt.Errorf("a sequence header of %dx%d, over AV1 level 6.3", w, h)
	case b.header == nil && len(b.frames) > 0:
		return errors.New("the first sequence header comes after a frame header")
	case b.header != nil && !reflect.DeepEqual(s, *b.seq):
		return errors.New("a sequence header unlike the unit's first")
	}

	if b.header == nil {
		b.header = o.Payload
	}
	b.seq = &s

	return nil
}

// addFrame reads the frame header of a frame or frame header OBU.
func (b *av1Block) addFrame(o corpus.AV1OBU) error {
	if b.seq == nil {
		return errors.New("a frame without a sequence header before it")
	}

	// ParseAV1FrameHeader keeps a stated size within the sequence header's, so
	// within av1MaxWidth and av1MaxHeight too.
	h, err := corpus.ParseAV1FrameHeader(o.Payload, *b.seq, o.TemporalID, o.SpatialID)
	switch {
	case err != nil:
		return err
	case h.ShowExistingFrame && o.Type == corpus.AV1OBUFrame:
		return errors.New("show_existing_frame in a frame OBU")
	case len(b.frames) == av1MaxFrames:
		return fmt.Errorf("more than %d frames", av1MaxFrames)
	case h.ShowExistingFrame || h.FoundRef >= 0:
		// It states no size: an earlier frame did.
	case h.UpscaledWidth*h.FrameHeight > av1MaxSamples:
		return fmt.Errorf("a frame of %dx%d, over AV1 level 6.3", h.UpscaledWidth, h.FrameHeight)
	case h.FrameWidth < av1MinSide || h.FrameHeight < av1MinSide:
		return fmt.Errorf("a frame of %dx%d, coded %d wide, want at least %d a side",
			h.UpscaledWidth, h.FrameHeight, h.FrameWidth, av1MinSide)
	}

	b.frames = append(b.frames, av1Frame{h, o})

	return nil
}

// checkShown checks the unit's shown frames (7.5). Without scalability there
// is exactly one. With it, each spatial layer with a coded frame shows exactly
// one, its last: the frames of a spatial layer share their temporal id.
func (b *av1Block) checkShown() error {
	if len(b.frames) == 0 {
		return errors.New("no frame header")
	}

	if b.seq.OperatingPoints[0].IDC == 0 {
		shown := 0
		for _, f := range b.frames {
			if f.shown() {
				shown++
			}
		}
		if shown != 1 {
			return fmt.Errorf("%d shown frames of %d, want 1", shown, len(b.frames))
		}

		return nil
	}

	type layer struct {
		frames, shown int
		coded, last   bool
	}
	var layers [4]layer // spatial_id has 2 bits
	for _, f := range b.frames {
		l := &layers[f.obu.SpatialID]
		l.frames++
		l.coded = l.coded || !f.ShowExistingFrame
		l.last = f.shown()
		if l.last {
			l.shown++
		}
	}
	for sid, l := range layers {
		switch {
		case !l.coded:
		case l.shown != 1:
			return fmt.Errorf("spatial layer %d: %d shown frames of %d, want 1", sid, l.shown, l.frames)
		case !l.last:
			return fmt.Errorf("spatial layer %d: its last frame is hidden", sid)
		}
	}

	return nil
}

// key reports whether the unit starts a coded video sequence (7.5). It needs a
// sequence header before its first frame header. That frame must be a shown key
// frame of temporal layer 0.
func (b *av1Block) key() bool {
	if b.header == nil || len(b.frames) == 0 {
		return false
	}
	f := b.frames[0]

	return !f.ShowExistingFrame && f.FrameType == corpus.AV1KeyFrame && f.ShowFrame && f.obu.TemporalID == 0
}

// frameTag reads the first corpus.TagAV1Frame tag of the block's frames. A
// frame can be too short for one, such as a show_existing_frame header.
func (b *av1Block) frameTag() (uint32, bool) {
	for _, f := range b.frames {
		if tag, ok := corpus.TaggedFrame(f.obu.Payload); ok {
			return tag, true
		}
	}

	return 0, false
}

// checkAV1Block is checkH264Block for an AV1 block. The key flag must mark a
// key unit, and the first block must have it. The first key unit must carry
// CodecPrivate's sequence header. The track's size must be the maximum frame
// size in that header (AV1 in Matroska, "PixelWidth").
func (t *Track) checkAV1Block(k int, fr Block, b av1Block, err error, c *av1Config) {
	fail := func(format string, args ...any) {
		t.AV1Errors = append(t.AV1Errors, fmt.Sprintf("block %d (PTS %d ms): ", k, fr.PTS)+fmt.Sprintf(format, args...))
	}

	if err != nil {
		fail("%v", err)
	}
	c.seq = b.seq

	switch {
	case k == 0 && !fr.Key:
		fail("the first block is not a key block")
	case fr.Key && len(b.frames) > 0 && !b.key():
		fail("key flag set on a unit that is not a key unit")
	case !fr.Key && b.key():
		fail("a key unit without the key flag")
	}

	if !b.key() {
		return
	}

	t.AV1Keyframes++
	if t.AV1Keyframes > 1 {
		return
	}
	if c.header != nil && !bytes.Equal(b.header, c.header) {
		fail("the first key block's sequence header is not CodecPrivate's")
	}
	if w, h := b.seq.MaxFrameWidth, b.seq.MaxFrameHeight; w != t.Width || h != t.Height {
		fail("the first key block's sequence header gives %dx%d, the track %dx%d", w, h, t.Width, t.Height)
	}
}

// CheckAV1 returns an error naming the first AV1 problems, if any.
func (t *Track) CheckAV1() error {
	if len(t.AV1Errors) == 0 {
		return nil
	}

	shown := t.AV1Errors[:min(len(t.AV1Errors), 5)]

	return fmt.Errorf("%s track %d: %d AV1 problems: %s", t.Codec, t.Number, len(t.AV1Errors), strings.Join(shown, "; "))
}

// CheckAV1Blocks is CheckH264Blocks for an AV1 track. It compares each tagged
// block with the OBUs of a temporal unit.
func CheckAV1Blocks(t *Track, tr *corpus.Trace) error {
	if len(t.AV1Data) != t.Blocks {
		return fmt.Errorf("%d blocks, %d with data read", t.Blocks, len(t.AV1Data))
	}

	packets, _ := packetsRead(tr)
	_, read := framesRead(tr)
	var problems []string
	for k, data := range t.AV1Data {
		ps, ok := packets[t.Tags[k]]
		if !t.TagOK[k] || !ok {
			continue
		}

		at := fmt.Sprintf("block %d (PTS %d ms): unit %d", k, t.PTS[k], t.Tags[k])
		obus, err := av1UnitRead(ps, read)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s was not read whole: %v", at, err))

			continue
		}

		// CheckAV1 reports a block that cannot be split.
		written, _ := SplitAV1Block(data)
		if err := checkAV1Unit(written, obus); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", at, err))
		}
	}

	if len(problems) == 0 {
		return nil
	}

	shown := problems[:min(len(problems), 5)]

	return fmt.Errorf("%s track %d: %d blocks unlike their units: %s", t.Codec, t.Number, len(problems), strings.Join(shown, "; "))
}

// av1UnitRead depacketizes the OBUs of one temporal unit's packets, in
// sequence order (AV1 RTP 4), without those the recorder drops. read holds
// every sequence number read.
//
// The unit is whole when no packet inside it is missing, each fragment has its
// start and end, and the last packet has the marker.
func av1UnitRead(packets []readPacket, read map[int64]bool) ([]corpus.AV1OBU, error) {
	var (
		obus []corpus.AV1OBU
		obu  []byte // the open fragment
		open bool
	)
	for i, p := range packets {
		if i > 0 {
			for s := packets[i-1].seq + 1; s < p.seq; s++ {
				if !read[s] {
					return nil, fmt.Errorf("sequence number %d not read", uint16(s))
				}
			}
		}

		h, err := corpus.ParseAV1Packet(p.r.Packet().Payload)
		switch {
		case err != nil:
			return nil, fmt.Errorf("sequence number %d: %w", p.r.Seq, err)
		case h.Z && !open:
			return nil, fmt.Errorf("sequence number %d: a fragment without its start", p.r.Seq)
		case !h.Z && open:
			return nil, fmt.Errorf("sequence number %d: an OBU start inside a fragment", p.r.Seq)
		}

		for k, e := range h.Elements {
			obu = append(obu, e...)
			if open = h.Y && k == len(h.Elements)-1; open {
				break
			}

			o, err := corpus.ParseAV1OBU(obu)
			obu = nil
			if err != nil {
				return nil, fmt.Errorf("sequence number %d: %w", p.r.Seq, err)
			}
			dropped, err := av1Dropped(o)
			if err != nil {
				return nil, fmt.Errorf("sequence number %d: %w", p.r.Seq, err)
			}
			if dropped == "" {
				obus = append(obus, o)
			}
		}
	}

	switch {
	case open:
		return nil, errors.New("a fragment not ended")
	case !packets[len(packets)-1].r.M:
		return nil, errors.New("no marker")
	}

	return obus, nil
}

// checkAV1Unit checks the OBUs written in a block against the ones read. Only
// obu_size may differ, since most senders leave it out.
func checkAV1Unit(written, read []corpus.AV1OBU) error {
	if len(written) != len(read) {
		return fmt.Errorf("%d OBUs, %d read", len(written), len(read))
	}

	for i, w := range written {
		r := read[i]
		r.HasSize = w.HasSize
		if w.AV1OBUHeader != r.AV1OBUHeader || !bytes.Equal(w.Payload, r.Payload) {
			return fmt.Errorf("OBU %d is not the one read", i)
		}
	}

	return nil
}
