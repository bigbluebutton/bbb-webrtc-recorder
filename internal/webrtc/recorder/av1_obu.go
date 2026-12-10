package recorder

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/pion/rtp"
)

// av1MaxOBUs caps the OBUs a temporal unit keeps. The AV1 spec sets no such
// count (section 7.5), so this is a resource limit: it bounds the memory of
// a unit's OBU list. Its value is the most tiles one frame can have,
// MAX_TILE_COLS x MAX_TILE_ROWS (section 3), as a tile group holds at least
// one tile. Dropped OBUs are not kept, so they do not count.
const av1MaxOBUs = 4096

// av1TemporalUnit is the OBUs of one RTP timestamp.
type av1TemporalUnit struct {
	// lost marks a dropped unit (see av1TemporalUnits). It holds only err,
	// the reason it was dropped.
	lost      bool
	err       error
	timestamp uint32
	// obus are the kept OBUs in order. Payload excludes the header and
	// obu_size, and shares no memory with the packets.
	obus []av1.OBU
}

// av1TemporalUnits splits packets, one jitter-buffer sample in sequence
// order, into units at RTP timestamp changes. It reads the OBUs of each unit
// (AV1 RTP payload format, section 4). A unit that is malformed, cut, over a
// limit or hit by a sequence gap leaves a lost unit in its place. The units
// after it are still returned, and lost units next to each other become one.
//
// The error describes the first loss that is not routine, or else the first
// routine one.
//
// Each unit is read on its own: a fragment never joins one from another
// unit. pion's AV1Depacketizer is not used: it rewrites or skips some OBUs
// that break the rules checked here, and returns no error.
func av1TemporalUnits(packets []*rtp.Packet) ([]av1TemporalUnit, error) {
	var (
		units    []av1TemporalUnit
		b        av1UnitBuilder
		open     bool
		firstErr error
		// While skipping, the packets of skipTS belong to a lost unit.
		skipping bool
		skipTS   uint32
	)
	lose := func(err error) {
		firstErr = lossToReport(firstErr, err)
		if n := len(units); n == 0 || !units[n-1].lost {
			units = append(units, av1TemporalUnit{lost: true, err: err})
		} else {
			units[n-1].err = lossToReport(units[n-1].err, err)
		}
		open = false
	}
	end := func() {
		open = false
		if err := b.cut(); err != nil {
			lose(fmt.Errorf("AV1 temporal unit at timestamp %d: %w", b.unit.timestamp, err))

			return
		}
		units = append(units, b.unit)
	}
	for i, p := range packets {
		if p == nil {
			lose(fmt.Errorf("AV1 packet %d is nil", i))

			return units, firstErr
		}
		// The jitter buffer leaves padding out of a sample. LiveKit
		// 1.13.5-1.13.9 send padding with a payload, which does not end the
		// sample, so the padding shows here as a sequence gap.
		if i > 0 && p.SequenceNumber != packets[i-1].SequenceNumber+1 {
			gap := fmt.Errorf("AV1 %w: %d follows %d", errSequenceGap, p.SequenceNumber, packets[i-1].SequenceNumber)
			// A unit that got its marker, followed by another timestamp, is
			// whole: the lost packets came after it. Any other open unit may
			// be missing some.
			if open && packets[i-1].Marker && !b.fragOpen && p.Timestamp != b.unit.timestamp {
				end()
			} else if open {
				skipping, skipTS = true, b.unit.timestamp
			}
			lose(gap)
		}
		if p.Padding {
			continue
		}
		if skipping && p.Timestamp == skipTS {
			continue
		}
		skipping = false
		if open && p.Timestamp != b.unit.timestamp {
			end()
		}
		if !open {
			b = av1UnitBuilder{unit: av1TemporalUnit{timestamp: p.Timestamp}}
			open = true
		}
		b.marker = p.Marker
		if err := b.push(p.Payload); err != nil {
			lose(fmt.Errorf("AV1 temporal unit at timestamp %d, sequence number %d: %w",
				p.Timestamp, p.SequenceNumber, err))
			skipping, skipTS = true, p.Timestamp
		}
	}
	if open {
		end()
	}

	return units, firstErr
}

// av1UnitBuilder reads the payloads of one temporal unit.
type av1UnitBuilder struct {
	unit av1TemporalUnit
	// frag holds the open fragment's bytes while fragOpen.
	frag     []byte
	fragOpen bool
	// marker is the marker bit of the last packet pushed.
	marker bool
	// size is the payload bytes pushed.
	size int
}

// cut returns errCutFrame when the unit ends inside a fragment or without
// the marker. The AV1 RTP payload format lets a receiver end a unit at the
// next timestamp instead (section 4.2). Here it must not: LiveKit cuts a
// unit at a layer switch with no sequence gap, so only the missing marker
// shows the cut.
func (b *av1UnitBuilder) cut() error {
	switch {
	case b.fragOpen:
		return fmt.Errorf("fragment not ended: %w", errCutFrame)
	case !b.marker:
		return fmt.Errorf("no marker: %w", errCutFrame)
	}

	return nil
}

// push reads one RTP payload: the aggregation header, then the OBU elements
// (AV1 RTP payload format, sections 4.4 and 4.5). N is not read: whether a
// unit can start decoding depends on its OBUs.
func (b *av1UnitBuilder) push(payload []byte) error {
	// The unit's payload bytes are counted before its fragments are joined,
	// so the recorder never joins a unit over the writer's size limit.
	b.size += len(payload)
	if b.size > maxVideoFrameSize {
		return fmt.Errorf("payload over %d bytes: %w", maxVideoFrameSize, errFrameTooLarge)
	}
	if len(payload) == 0 {
		return errors.New("empty payload")
	}
	z, y, w := payload[0]&0x80 != 0, payload[0]&0x40 != 0, int(payload[0]>>4&0x03)
	switch {
	case z && !b.fragOpen:
		return fmt.Errorf("fragment without its start: %w", errCutFrame)
	case !z && b.fragOpen:
		return fmt.Errorf("fragment without its end: %w", errCutFrame)
	}
	rest := payload[1:]
	if len(rest) == 0 {
		return errors.New("no OBU element")
	}
	// With W set, element W - 1 takes the rest of the payload. A payload
	// may end before it, as libwebrtc accepts.
	for i := 0; len(rest) > 0; i++ {
		var elem []byte
		if w == 0 || i < w-1 {
			n, size, err := av1ReadLEB128(rest)
			if err != nil {
				return fmt.Errorf("OBU element length: %w", err)
			}
			rest = rest[size:]
			if n > uint64(len(rest)) {
				return fmt.Errorf("OBU element of %d bytes overruns the %d bytes left", n, len(rest))
			}
			elem, rest = rest[:n], rest[n:]
		} else {
			elem, rest = rest, nil
		}
		if len(elem) == 0 {
			return errors.New("empty OBU element")
		}
		first, last := i == 0, len(rest) == 0
		switch {
		case first && z:
			b.frag = append(b.frag, elem...)
			if last && y {
				continue
			}
			obu := b.frag
			b.frag, b.fragOpen = nil, false
			if err := b.addOBU(obu, true); err != nil {
				return err
			}
		case last && y:
			// A copy: appending to elem would write into the packet's
			// capacity, which can hold its padding.
			b.frag, b.fragOpen = slices.Clone(elem), true
		default:
			if err := b.addOBU(elem, false); err != nil {
				return err
			}
		}
	}

	return nil
}

// addOBU reads a whole OBU and keeps it unless the recorder drops its type.
// owned reports that data is the builder's own copy.
func (b *av1UnitBuilder) addOBU(data []byte, owned bool) error {
	h, err := av1.ParseOBUHeader(data)
	if err != nil {
		return fmt.Errorf("OBU header: %w", err)
	}
	if h.Type == av1.OBUTemporalDelimiter || h.Type == av1.OBUTileList {
		// Receivers must ignore these (AV1 RTP payload format, section 5),
		// so not even their obu_size is read.
		return nil
	}
	payload := data[h.HeaderSize:]
	if h.HasSizeField {
		n, size, err := av1ReadLEB128(payload)
		if err != nil {
			return fmt.Errorf("obu_size: %w", err)
		}
		payload = payload[size:]
		if n != uint64(len(payload)) {
			return fmt.Errorf("obu_size %d for an OBU payload of %d bytes", n, len(payload))
		}
	}
	keep, err := av1KeepOBU(h.Type, payload)
	if err != nil || !keep {
		return err
	}
	if len(b.unit.obus) == av1MaxOBUs {
		return fmt.Errorf("more than %d OBUs: %w", av1MaxOBUs, errUnsupportedFrame)
	}
	if !owned {
		payload = slices.Clone(payload)
	}
	b.unit.obus = append(b.unit.obus, av1.OBU{Header: h, Payload: payload})

	return nil
}

// av1KeepOBU reports whether the recorder writes an OBU of type t. A
// Matroska block should not hold temporal delimiters, tile lists, padding or
// redundant frame headers (AV1 in Matroska, "Block Data"). A decoder must
// discard reserved OBU types and metadata types (AV1 RTP payload format,
// section 10). The recorder drops them all.
func av1KeepOBU(t av1.OBUType, payload []byte) (bool, error) {
	switch t {
	case av1.OBUSequenceHeader, av1.OBUFrameHeader, av1.OBUTileGroup, av1.OBUFrame:
		return true, nil
	case av1.OBUMetadata:
		mtype, _, err := av1ReadLEB128(payload)
		if err != nil {
			return false, fmt.Errorf("metadata_type: %w", err)
		}
		// 0 and 32 and above are reserved; 6 to 31 are for private use
		// (AV1 spec, section 6.7.1).
		return mtype >= 1 && mtype <= 31, nil
	default:
		return false, nil
	}
}

// av1ReadLEB128 reads a leb128 value as AV1 bounds it: at most 8 bytes and
// at most 2^32 - 1 (AV1 spec, section 4.10.5).
func av1ReadLEB128(data []byte) (value uint64, size int, err error) {
	value, size, err = av1.ReadLEB128(data)
	switch {
	case err != nil:
		return 0, 0, err
	case value > math.MaxUint32:
		return 0, 0, fmt.Errorf("leb128 value %d above 2^32 - 1", value)
	}

	return value, size, nil
}
