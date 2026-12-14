//go:build e2e && linux

package e2e

import (
	"testing"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	av1ClipPath = "testdata/av1-640x360-15fps.ivf"
	// av1ClipKeyInterval is the clip's key frame interval, in temporal units.
	av1ClipKeyInterval = 15
)

// TestAV1ClipDecodes is TestH264ClipDecodes on a real libaom clip. Some of
// its temporal units hold hidden frames, and some only a
// show_existing_frame header. Each unit shows one picture, and must be one
// block.
func TestAV1ClipDecodes(t *testing.T) {
	checkClipDecodes(t, av1ClipPath, av1ClipSchedule(t), (*Publisher).PublishAV1)
}

// av1ClipSchedule packetizes the AV1 clip. TestAV1ClipDecodes needs hidden
// frames, show_existing_frame headers, and OBUs split across packets in key
// units and in others. It fails t if the clip or its packets lack one.
func av1ClipSchedule(t *testing.T) *corpus.Trace {
	t.Helper()

	units := ivfFrames(t, av1ClipPath)
	hidden, existing := av1ClipFrames(t, units)
	require.Positive(t, hidden, "hidden frames in the clip")
	require.Positive(t, existing, "show_existing_frame headers in the clip")

	trace := clipSchedule(t, corpus.CodecAV1, av1ClipPath, units, &codecs.AV1Payloader{}, 35)

	// LiveKit starts to forward AV1 only at a packet that keyFrameStart
	// accepts. So a key unit's first packet must be one, and no other packet
	// may be.
	isKey := keyFrameStart(t, corpus.CodecAV1)
	// Packets that continue an OBU, by whether their unit is a key unit.
	fragments := map[bool]int{}
	for i, r := range trace.Records {
		unit := int(r.TS) * clipFPS / 90000
		keyUnit := unit%av1ClipKeyInterval == 0
		first := i == 0 || trace.Records[i-1].TS != r.TS
		require.Equal(t, keyUnit && first, isKey(r.Pay), "seq %d, of unit %d: the start of a key unit", r.Seq, unit)

		p, err := corpus.ParseAV1Packet(r.Pay)
		require.NoError(t, err, "seq %d", r.Seq)
		if p.Z {
			fragments[keyUnit]++
		}
	}
	require.Positive(t, fragments[true], "fragments in key units")
	require.Positive(t, fragments[false], "fragments in the other units")

	return trace
}

// av1ClipFrames counts the hidden frames and the show_existing_frame headers
// of units. Each unit must show one frame (AV1 spec 7.5).
func av1ClipFrames(t *testing.T, units [][]byte) (hidden, existing int) {
	t.Helper()

	var seq *corpus.AV1SequenceHeader
	for i, unit := range units {
		obus, err := corpus.SplitAV1OBUs(unit)
		require.NoError(t, err, "unit %d", i)

		shown := 0
		for _, o := range obus {
			switch o.Type {
			case corpus.AV1OBUSequenceHeader:
				s, err := corpus.ParseAV1SequenceHeader(o.Payload)
				require.NoError(t, err, "unit %d", i)
				seq = &s
			case corpus.AV1OBUFrame, corpus.AV1OBUFrameHeader:
				require.NotNil(t, seq, "unit %d: a frame before any sequence header", i)
				h, err := corpus.ParseAV1FrameHeader(o.Payload, *seq, o.TemporalID, o.SpatialID)
				require.NoError(t, err, "unit %d", i)

				switch {
				case h.ShowExistingFrame:
					existing++
					shown++
				case h.ShowFrame:
					shown++
				default:
					hidden++
				}
			}
		}
		assert.Equal(t, 1, shown, "unit %d: frames shown", i)
	}

	return hidden, existing
}
