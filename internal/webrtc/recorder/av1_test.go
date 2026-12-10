package recorder

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/Eyevinn/mp4ff/av1"
	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/types"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// av1TestStream makes the OBUs of temporal units under one sequence header.
type av1TestStream struct {
	sh  av1TestOBU
	seq *av1.SequenceHeader
}

func newAV1TestStream(t testing.TB, seq av1TestSeq) av1TestStream {
	t.Helper()
	payload := seq.payload()
	parsed, err := av1.ParseSequenceHeader(payload)
	require.NoError(t, err)

	return av1TestStream{sh: av1TestOBU{typ: av1.OBUSequenceHeader, payload: payload}, seq: parsed}
}

// av1TestStreamOf returns the stream of av1TestHeaders called name.
func av1TestStreamOf(t testing.TB, name string) av1TestStream {
	t.Helper()
	for _, s := range av1TestHeaders {
		if s.name == name {
			payload := av1TestOBUFromHex(t, s.seq).Payload
			seq, err := av1.ParseSequenceHeader(payload)
			require.NoError(t, err)

			return av1TestStream{sh: av1TestOBU{typ: av1.OBUSequenceHeader, payload: payload}, seq: seq}
		}
	}
	require.Fail(t, "no stream", name)

	return av1TestStream{}
}

// frame returns f in a frame OBU, with some bytes for its tile group. It has
// an extension header when the stream has layers.
func (s av1TestStream) frame(f av1TestFrame) av1TestOBU {
	payload, _ := f.payload(s.seq)

	return s.obu(av1.OBUFrame, f.tid, f.sid, append(payload, av1TestBytes(len(payload), 9)...))
}

// header returns f in a frame header OBU.
func (s av1TestStream) header(f av1TestFrame) av1TestOBU {
	payload, _ := f.payload(s.seq)

	return s.obu(av1.OBUFrameHeader, f.tid, f.sid, payload)
}

// existing returns a frame header OBU with show_existing_frame, as libaom
// writes it.
func (s av1TestStream) existing(sid byte) av1TestOBU {
	return s.obu(av1.OBUFrameHeader, 0, sid, []byte{0xc8})
}

func (s av1TestStream) tiles(sid byte) av1TestOBU {
	return s.obu(av1.OBUTileGroup, 0, sid, av1TestBytes(3, 20))
}

func (s av1TestStream) obu(typ av1.OBUType, tid, sid byte, payload []byte) av1TestOBU {
	o := av1TestOBU{typ: typ, payload: payload}
	if s.seq.OperatingPointIdc[0] != 0 {
		o = o.layer(tid, sid)
	}

	return o
}

// real returns the frame called name in av1TestHeaders, up to a few bytes
// after its size.
func (s av1TestStream) real(t testing.TB, name string) av1TestOBU {
	t.Helper()
	for _, stream := range av1TestHeaders {
		if !bytes.Equal(av1TestOBUFromHex(t, stream.seq).Payload, s.sh.payload) {
			continue
		}
		for _, h := range stream.frames {
			if h.name == name {
				typ := av1.OBUFrame
				if h.header.showExisting {
					typ = av1.OBUFrameHeader
				}

				return s.obu(typ, h.tid, h.sid, mustHex(t, h.payload))
			}
		}
	}
	require.Fail(t, "no frame", name)

	return av1TestOBU{}
}

var (
	av1TestInter  = av1TestFrame{frameType: av1.FrameTypeInter}
	av1TestHidden = av1TestFrame{frameType: av1.FrameTypeInter, hidden: true}
	// av1TestNarrow states a width the recorder refuses.
	av1TestNarrow = av1TestFrame{frameType: av1.FrameTypeInter, override: true, width: 15, height: 16}
)

// av1TestLayer returns f in spatial layer sid.
func av1TestLayer(f av1TestFrame, sid byte) av1TestFrame {
	f.sid = sid

	return f
}

// av1TestSample sends each unit in packets of its own, at timestamps 1000,
// 4000 and so on.
func av1TestSample(units ...[]av1TestOBU) []*rtp.Packet {
	s := &h264TestSample{seq: 65530}
	for i, obus := range units {
		s.add(uint32(1000+3000*i), av1TestPacketizer{mtu: 100}.packetize(av1TestRaw(obus)...)...)
	}

	return s.packets
}

// av1TestDelta is the frame a delta unit becomes.
func av1TestDelta(ts uint32, obus ...av1TestOBU) videoFrame {
	return videoFrame{timestamp: ts, data: bytes.Join(av1TestWant(obus), nil)}
}

// av1TestKey is the frame a key unit becomes, with the size and CodecPrivate
// of its first sequence header.
func av1TestKey(t testing.TB, ts uint32, obus ...av1TestOBU) videoFrame {
	t.Helper()
	f := av1TestDelta(ts, obus...)
	i := slices.IndexFunc(obus, func(o av1TestOBU) bool { return o.typ == av1.OBUSequenceHeader })
	require.GreaterOrEqual(t, i, 0)
	seq, err := av1.ParseSequenceHeader(obus[i].payload)
	require.NoError(t, err)
	f.keyFrame, f.width, f.height = true, int(seq.Width()), int(seq.Height())
	f.codecPrivate, err = av1CodecPrivate(seq, av1.OBU{
		Header:  av1.OBUHeader{Type: av1.OBUSequenceHeader, ExtensionFlag: obus[i].ext, TemporalID: obus[i].tid, SpatialID: obus[i].sid},
		Payload: obus[i].payload,
	})
	require.NoError(t, err)

	return f
}

func TestAV1FramesKeyRule(t *testing.T) {
	plain := newAV1TestStream(t, av1TestSeq420(320, 240))
	layers := newAV1TestStream(t, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0x303}})
	libaom, superres, resize, openGOP := av1TestStreamOf(t, "libaom"), av1TestStreamOf(t, "SVT-AV1 superres"),
		av1TestStreamOf(t, "SVT-AV1 resize"), av1TestStreamOf(t, "SVT-AV1 open GOP")
	still, rav1e, chrome := av1TestStreamOf(t, "libaom still picture"), av1TestStreamOf(t, "rav1e"), av1TestStreamOf(t, "Chrome L3T3")
	key, hiddenKey := av1TestFrame{}, av1TestFrame{hidden: true, refresh: 1}

	for _, tt := range []struct {
		name   string
		stream av1TestStream
		unit   []av1TestOBU
		key    bool
	}{
		{"libaom key", libaom, []av1TestOBU{libaom.sh, libaom.real(t, "key")}, true},
		{"libaom still picture", still, []av1TestOBU{still.sh, still.real(t, "reduced still picture header")}, true},
		// The frame is 213x160, and the track 320x240.
		{"SVT-AV1 key of another size", resize, []av1TestOBU{resize.sh, resize.real(t, "key of another size")}, true},
		{"SVT-AV1 key with superres", superres, []av1TestOBU{superres.sh, superres.real(t, "key")}, true},
		{"rav1e key", rav1e, []av1TestOBU{rav1e.sh, rav1e.real(t, "key")}, true},
		// The first frame is 320x180, and the track 1280x720.
		{"Chrome key with three spatial layers", chrome, []av1TestOBU{
			chrome.sh, chrome.real(t, "key, layer 0"), chrome.real(t, "inter, layer 1"), chrome.real(t, "inter, layer 2"),
		}, true},
		{"frame header and tile groups", plain, []av1TestOBU{plain.sh, plain.header(key), plain.tiles(0), plain.tiles(0)}, true},
		{"metadata before the frame", plain, []av1TestOBU{av1TestMetadata(1, 4), plain.sh, av1TestMetadata(4, 9), plain.frame(key)}, true},
		{"metadata between spatial layers", layers, []av1TestOBU{
			layers.sh, layers.frame(key), av1TestMetadata(4, 9).layer(0, 1), layers.frame(av1TestLayer(av1TestInter, 1)),
		}, true},
		{"key frame in an upper spatial layer alone", layers, []av1TestOBU{layers.sh, layers.frame(av1TestLayer(key, 1))}, true},
		// Invalid (AV1 spec 6.2.2), but libdav1d decodes it.
		{"sequence header with an extension header", plain, []av1TestOBU{plain.sh.layer(0, 0), plain.frame(key)}, true},
		{"sequence header twice", plain, []av1TestOBU{plain.sh, plain.sh, plain.frame(key)}, true},

		{"no sequence header", plain, []av1TestOBU{plain.frame(key)}, false},
		{"sequence header after the frame", plain, []av1TestOBU{plain.frame(key), plain.sh}, false},
		{"inter frame", plain, []av1TestOBU{plain.sh, plain.frame(av1TestInter)}, false},
		{"temporal id 1", layers, []av1TestOBU{layers.sh, layers.frame(av1TestFrame{tid: 1})}, false},
		{"hidden key frame, then an inter frame", plain, []av1TestOBU{plain.sh, plain.frame(hiddenKey), plain.frame(av1TestInter)}, false},
		{"hidden inter frame, then a key frame", plain, []av1TestOBU{plain.sh, plain.frame(av1TestHidden), plain.frame(key)}, false},
		{"show_existing_frame", plain, []av1TestOBU{plain.sh, plain.existing(0)}, false},
		{"libaom hidden frames, then a shown one", libaom, []av1TestOBU{libaom.real(t, "hidden inter"), libaom.real(t, "inter")}, false},
		{"libaom show_existing_frame", libaom, []av1TestOBU{libaom.real(t, "show_existing_frame")}, false},
		{"SVT-AV1 hidden intra-only frame", openGOP, []av1TestOBU{
			openGOP.sh, openGOP.real(t, "hidden intra-only"), openGOP.existing(0),
		}, false},
		{"SVT-AV1 found_ref", resize, []av1TestOBU{resize.real(t, "hidden inter, found_ref"), resize.real(t, "inter, found_ref")}, false},
		{"shown intra-only frame", plain, []av1TestOBU{
			plain.sh, plain.frame(av1TestFrame{frameType: av1.FrameTypeIntraOnly, refresh: 1}),
		}, false},
		{"shown intra-only frame that refreshes every slot", plain, []av1TestOBU{
			plain.sh, plain.frame(av1TestFrame{frameType: av1.FrameTypeIntraOnly, refresh: 0xff}),
		}, false},
		{"rav1e switch frame", rav1e, []av1TestOBU{rav1e.real(t, "switch")}, false},
		{"rav1e switch frame after a sequence header", rav1e, []av1TestOBU{rav1e.sh, rav1e.real(t, "switch")}, false},
		{"Chrome upper spatial layer alone", chrome, []av1TestOBU{chrome.real(t, "inter, layer 2")}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A key unit comes first, so a sequence header is in force.
			before := []av1TestOBU{tt.stream.sh, tt.stream.frame(av1TestFrame{})}
			frames, err := new(av1Track).frames(av1TestSample(before, tt.unit))
			require.NoError(t, err)

			want := av1TestDelta(4000, tt.unit...)
			if tt.key {
				want = av1TestKey(t, 4000, tt.unit...)
			}
			assert.Equal(t, []videoFrame{av1TestKey(t, 1000, before...), want}, frames)
		})
	}
}

// The track's size and CodecPrivate come from the key unit's sequence header.
// Where it has several, the CodecPrivate holds the first, as ffmpeg's does.
func TestAV1FramesKeyUnitConfiguration(t *testing.T) {
	for _, s := range av1TestStreams {
		if s.kind != nil || s.codecPrivate == "" {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			payload := av1TestOBUFromHex(t, s.obu).Payload
			seq, err := av1.ParseSequenceHeader(payload)
			require.NoError(t, err)
			stream := av1TestStream{sh: av1TestOBU{typ: av1.OBUSequenceHeader, payload: payload}, seq: seq}

			// The frame is smaller than the maximum, if its header can say so.
			key := stream.frame(av1TestFrame{override: !seq.ReducedStillPictureHeader, width: 16, height: 16})
			frames, err := new(av1Track).frames(av1TestSample([]av1TestOBU{stream.sh, key}))
			require.NoError(t, err)
			require.Len(t, frames, 1)
			assert.Equal(t, mustHex(t, s.codecPrivate), frames[0].codecPrivate)
			assert.Equal(t, s.width, frames[0].width)
			assert.Equal(t, s.height, frames[0].height)
		})
	}

	// Sequence headers of one coded video sequence may differ in
	// operating_parameters_info (AV1 spec 7.5). Here it is the last bit of
	// decoder_buffer_delay.
	stream := av1TestStreamOf(t, "libaom decoder model")
	other := stream.sh
	other.payload = mustHex(t, "040000000400000079780000000a530000035f935f90bc3cffbcdaf90040")
	require.NotEqual(t, stream.sh.payload, other.payload)
	unit := []av1TestOBU{other, stream.sh, stream.real(t, "key with a buffer_removal_time")}
	frames, err := new(av1Track).frames(av1TestSample(unit))
	require.NoError(t, err)
	require.Len(t, frames, 1)
	assert.Equal(t, av1TestKey(t, 1000, unit...), frames[0])
	assert.True(t, bytes.HasSuffix(frames[0].codecPrivate, other.want()))
}

func TestAV1FramesWritesTheLowOverheadFormat(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0x301}})
	metadata := av1TestMetadata(4, 130)
	base, upper := stream.frame(av1TestFrame{}), stream.frame(av1TestLayer(av1TestInter, 1))
	kept := []av1TestOBU{stream.sh, metadata, base, upper}

	// obu_has_size_field is set, and obu_size takes as few bytes as it can.
	// The extension headers stay.
	want := slices.Concat(
		[]byte{0x0a, byte(len(stream.sh.payload))}, stream.sh.payload,
		[]byte{0x2a, 0x83, 0x01}, metadata.payload,
		[]byte{0x36, 0x00, byte(len(base.payload))}, base.payload,
		[]byte{0x36, 0x08, byte(len(upper.payload))}, upper.payload,
	)
	dropped := []av1TestOBU{
		av1TestOBUOf(av1.OBUTemporalDelimiter, 0), av1TestOBUOf(av1.OBUPadding, 12), av1TestMetadata(32, 5),
	}

	for _, tt := range []struct {
		name string
		unit []av1TestOBU
	}{
		{"without obu_size", kept},
		{"with obu_size", []av1TestOBU{kept[0].withSize(0), kept[1].withSize(0), kept[2].withSize(0), kept[3].withSize(0)}},
		{"obu_size of 8 bytes", []av1TestOBU{kept[0].withSize(8), kept[1].withSize(8), kept[2].withSize(8), kept[3].withSize(8)}},
		{"with OBUs that are dropped", slices.Concat(dropped[:1], kept[:2], dropped[1:2], kept[2:], dropped[2:])},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frames, err := new(av1Track).frames(av1TestSample(tt.unit))
			require.NoError(t, err)
			require.Len(t, frames, 1)
			assert.Equal(t, want, frames[0].data)
		})
	}
}

func TestAV1FramesRefuses(t *testing.T) {
	plain := newAV1TestStream(t, av1TestSeq420(320, 240))
	// Three spatial layers.
	layers := newAV1TestStream(t, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0x701, 0x301, 0x101}})
	all := newAV1TestStream(t, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0xf01}})
	zeroFirst := newAV1TestStream(t, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0, 0x101}})
	zeroLast := newAV1TestStream(t, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0x303, 0}})
	still := av1TestStreamOf(t, "libaom still picture")
	inter, hidden := av1TestInter, av1TestHidden
	in := av1TestLayer

	frameOBU := func(o av1TestOBU) av1TestOBU {
		o.typ = av1.OBUFrame

		return o
	}
	redundant := func(o av1TestOBU) av1TestOBU {
		o.typ = av1.OBURedundantFrameHeader

		return o
	}
	seqOf := func(s av1TestSeq) av1TestOBU { return newAV1TestStream(t, s).sh }
	cut := plain.frame(inter)
	cut.payload = cut.payload[:1]

	// layersOf has n hidden frames, then a shown one, in each of 4 layers.
	layersOf := func(n int) []av1TestOBU {
		var unit []av1TestOBU
		for sid := range byte(4) {
			unit = append(unit, slices.Repeat([]av1TestOBU{all.frame(in(hidden, sid))}, n)...)
			unit = append(unit, all.frame(in(inter, sid)))
		}

		return unit
	}

	for _, tt := range []struct {
		name   string
		stream av1TestStream
		unit   []av1TestOBU
		// kind is errAV1TestMalformed, the error kind the unit is refused
		// with, or nil when it is written.
		kind error
		want string
	}{
		{"show_existing_frame in a frame header OBU", plain, []av1TestOBU{plain.existing(0)}, nil, ""},
		{"show_existing_frame in a frame OBU", plain, []av1TestOBU{frameOBU(plain.existing(0))}, errAV1TestMalformed, "show_existing_frame"},

		{"tile groups after their frame header", plain, []av1TestOBU{plain.header(inter), plain.tiles(0), plain.tiles(0)}, nil, ""},
		{"tile group first", plain, []av1TestOBU{plain.tiles(0), plain.header(inter), plain.tiles(0)}, errAV1TestMalformed, "tile group"},
		{"tile group after show_existing_frame alone", plain, []av1TestOBU{plain.existing(0), plain.tiles(0)}, errAV1TestMalformed, "frame OBU or a show_existing_frame"},
		{
			"tile group after a coded frame and a show_existing_frame header", plain,
			[]av1TestOBU{plain.header(hidden), plain.tiles(0), plain.existing(0), plain.tiles(0)}, errAV1TestMalformed, "frame OBU or a show_existing_frame",
		},
		{"tile group of a frame after show_existing_frame", plain, []av1TestOBU{plain.existing(0), plain.header(hidden), plain.tiles(0)}, nil, ""},
		{"tile group after a frame OBU", plain, []av1TestOBU{plain.frame(hidden), plain.tiles(0), plain.frame(inter)}, errAV1TestMalformed, "frame OBU or a show_existing_frame"},
		{
			"tile group after a frame OBU that follows a frame header", plain,
			[]av1TestOBU{plain.header(hidden), plain.tiles(0), plain.frame(inter), plain.tiles(0)}, errAV1TestMalformed, "frame OBU or a show_existing_frame",
		},
		{"tile group after a frame OBU, last", plain, []av1TestOBU{plain.frame(inter), plain.tiles(0)}, errAV1TestMalformed, "frame OBU or a show_existing_frame"},
		// The recorder drops redundant frame headers before this check.
		{
			"tile group after a frame OBU and a redundant frame header", plain,
			[]av1TestOBU{plain.frame(inter), redundant(plain.header(inter)), plain.tiles(0)}, errAV1TestMalformed, "frame OBU or a show_existing_frame",
		},
		{
			"tile group of a frame header after a frame OBU", plain,
			[]av1TestOBU{plain.frame(hidden), plain.header(inter), plain.tiles(0)}, nil, "",
		},
		{
			"tile group of a layer after show_existing_frame of another", layers,
			[]av1TestOBU{layers.existing(0), layers.header(in(inter, 1)), layers.tiles(1)}, nil, "",
		},
		{
			"tile group after show_existing_frame of another layer", layers,
			[]av1TestOBU{layers.existing(0), layers.tiles(1), layers.frame(in(inter, 1))},
			errAV1TestMalformed, "tile group",
		},
		{
			"tile group in each layer", layers,
			[]av1TestOBU{layers.header(in(inter, 0)), layers.tiles(0), layers.header(in(inter, 1)), layers.tiles(1)}, nil, "",
		},
		{
			"tile group before the frame header of its layer", layers,
			[]av1TestOBU{layers.header(in(inter, 0)), layers.tiles(0), layers.tiles(1), layers.frame(in(inter, 1))},
			errAV1TestMalformed, "tile group",
		},

		{"no OBU kept", plain, []av1TestOBU{av1TestOBUOf(av1.OBUTemporalDelimiter, 0)}, errAV1TestMalformed, "no frame header"},
		{"sequence header alone", plain, []av1TestOBU{plain.sh}, errAV1TestMalformed, "no frame header"},
		{"no frame header, with layers", layers, []av1TestOBU{av1TestMetadata(4, 3)}, errAV1TestMalformed, "no frame header"},

		{"one shown frame", plain, []av1TestOBU{plain.frame(hidden), plain.frame(hidden), plain.frame(inter)}, nil, ""},
		{"a hidden frame, then shown", plain, []av1TestOBU{plain.frame(hidden), plain.existing(0)}, nil, ""},
		// Without layers, AV1 does not ask that the shown frame be the last.
		{"a hidden frame after the shown one", plain, []av1TestOBU{plain.frame(inter), plain.frame(hidden)}, nil, ""},
		{"no frame shown", plain, []av1TestOBU{plain.frame(hidden)}, errAV1TestMalformed, "0 shown frames"},
		{"two frames shown", plain, []av1TestOBU{plain.frame(inter), plain.frame(inter)}, errAV1TestMalformed, "2 shown frames"},
		{"two frames shown, one existing", plain, []av1TestOBU{plain.existing(0), plain.frame(inter)}, errAV1TestMalformed, "2 shown frames"},
		// operating_point_idc is 0, so the rule is on the unit, not on a layer.
		{"two frames shown, in two layers", plain, []av1TestOBU{
			plain.frame(inter).layer(0, 0), plain.frame(inter).layer(0, 1),
		}, errAV1TestMalformed, "2 shown frames"},
		{"two still pictures", still, []av1TestOBU{still.frame(av1TestFrame{}), still.frame(av1TestFrame{})}, errAV1TestMalformed, "2 shown frames"},

		{"a shown frame in each layer", layers, []av1TestOBU{
			layers.frame(in(inter, 0)), layers.frame(in(hidden, 1)), layers.frame(in(inter, 1)), layers.frame(in(hidden, 2)), layers.existing(2),
		}, nil, ""},
		{"an upper layer alone", layers, []av1TestOBU{layers.frame(in(inter, 2))}, nil, ""},
		// The rule is on layers with a coded frame.
		{"existing frames shown, with layers", layers, []av1TestOBU{layers.existing(1), layers.existing(1)}, nil, ""},
		{"no frame shown in a layer", layers, []av1TestOBU{
			layers.frame(in(inter, 0)), layers.frame(in(hidden, 1)), layers.frame(in(inter, 2)),
		}, errAV1TestMalformed, "spatial layer 1: 0 shown frames"},
		{"two frames shown in a layer", layers, []av1TestOBU{
			layers.frame(in(inter, 0)), layers.frame(in(inter, 1)), layers.frame(in(inter, 1)),
		}, errAV1TestMalformed, "spatial layer 1: 2 shown frames"},
		{"an existing frame and another shown in a layer", layers, []av1TestOBU{
			layers.existing(0), layers.frame(in(inter, 0)),
		}, errAV1TestMalformed, "spatial layer 0: 2 shown frames"},
		{"a shown frame, then an existing one in its layer", layers, []av1TestOBU{
			layers.frame(in(inter, 0)), layers.existing(0),
		}, errAV1TestMalformed, "spatial layer 0: 2 shown frames"},
		{"a hidden frame last in its layer", layers, []av1TestOBU{
			layers.frame(in(inter, 0)), layers.frame(in(hidden, 0)), layers.frame(in(inter, 1)),
		}, errAV1TestMalformed, "spatial layer 0: its last frame is not shown"},

		// Only operating point 0 tells which rule applies.
		{"a shown frame in two layers, idc 0 first", zeroFirst, []av1TestOBU{
			zeroFirst.frame(inter).layer(0, 0), zeroFirst.frame(inter).layer(0, 1),
		}, errAV1TestMalformed, "2 shown frames"},
		{"a shown frame in two layers, idc 0 last", zeroLast, []av1TestOBU{
			zeroLast.frame(in(inter, 0)), zeroLast.frame(in(inter, 1)),
		}, nil, ""},

		// 4 spatial layers, each with 8 reference slots and a shown frame.
		{"36 frames in 4 layers", all, layersOf(8), nil, ""},
		{"36 frames", plain, append(slices.Repeat([]av1TestOBU{plain.frame(hidden)}, 35), plain.frame(inter)), nil, ""},
		{"37 frames", plain, append(slices.Repeat([]av1TestOBU{plain.frame(hidden)}, 36), plain.frame(inter)), errUnsupportedFrame, "more than 36 frames"},
		{"37 existing frames in 2 layers", layers, append(slices.Repeat([]av1TestOBU{layers.existing(0)}, 36), layers.existing(1)), errUnsupportedFrame, "more than 36 frames"},

		{"smallest frame", plain, []av1TestOBU{plain.frame(av1TestFrame{frameType: inter.frameType, override: true, width: 16, height: 16})}, nil, ""},
		{"frame 15 wide", plain, []av1TestOBU{plain.frame(av1TestNarrow)}, errUnsupportedFrame, "15x16"},
		{"frame 15 wide in an upper layer", layers, []av1TestOBU{layers.frame(inter), layers.frame(in(av1TestNarrow, 1))}, errUnsupportedFrame, "15x16"},
		{
			"hidden frame 15 wide", plain,
			[]av1TestOBU{plain.frame(av1TestFrame{frameType: inter.frameType, hidden: true, override: true, width: 15, height: 16}), plain.frame(inter)},
			errUnsupportedFrame, "15x16",
		},
		{
			"frame over the sequence header's maximum", plain,
			[]av1TestOBU{plain.frame(av1TestFrame{frameType: inter.frameType, override: true, width: 321, height: 240})},
			errAV1TestMalformed, "321x240",
		},
		{"frame header cut short", plain, []av1TestOBU{cut}, errAV1TestMalformed, "frame header"},

		{"sequence header in a delta unit", plain, []av1TestOBU{plain.sh, plain.frame(inter)}, nil, ""},
		{
			"sequence header 15 wide in a delta unit", plain,
			[]av1TestOBU{seqOf(av1TestSeq420(15, 240)), plain.frame(inter)}, errUnsupportedFrame, "15x240",
		},
		{
			"sequence header with only temporal layers in a delta unit", layers,
			[]av1TestOBU{seqOf(av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0x701, 0x001}}), layers.frame(in(inter, 0))},
			errAV1TestMalformed, "operating_point_idc",
		},
		{
			"oversized sequence header after the frame", plain,
			[]av1TestOBU{plain.frame(inter), seqOf(av1TestSeq420(16385, 16))}, errOversizedKeyFrame, "16385x16",
		},
		{
			"frame of a sequence header's size over the samples of level 6.x", plain,
			[]av1TestOBU{seqOf(av1TestSeq420(16384, 2177)), plain.frame(inter)}, errOversizedKeyFrame, "16384x2177",
		},
		{
			"sequence header of profile 1 in a key unit", plain,
			[]av1TestOBU{seqOf(av1TestSeq{profile: 1, width: 320, height: 240}), plain.frame(av1TestFrame{})}, errPixelFormat, "seq_profile 1",
		},
		{
			"second sequence header of a reserved profile", plain,
			[]av1TestOBU{plain.sh, seqOf(av1TestSeq{profile: 3, width: 320, height: 240}), plain.frame(av1TestFrame{})}, errAV1TestMalformed, "seq_profile 3",
		},
		{
			"sequence headers of two sizes in a key unit", plain,
			[]av1TestOBU{plain.sh, seqOf(av1TestSeq420(1280, 720)), plain.frame(av1TestFrame{})}, errAV1TestMalformed, "unlike the unit's first",
		},
		{
			"sequence headers of two bit depths after the frame", plain,
			[]av1TestOBU{plain.sh, plain.frame(inter), seqOf(av1TestSeq{width: 320, height: 240, highBitDepth: true})}, errAV1TestMalformed, "unlike the unit's first",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key := []av1TestOBU{tt.stream.sh, tt.stream.frame(av1TestFrame{})}
			frames, err := new(av1Track).frames(av1TestSample(key, tt.unit, key))
			require.Len(t, frames, 3)
			assert.Equal(t, av1TestKey(t, 1000, key...), frames[0])
			assert.Equal(t, av1TestKey(t, 7000, key...), frames[2])

			av1TestCheckKind(t, tt.kind, err)
			if tt.kind == nil {
				assert.Equal(t, av1TestDelta(4000, tt.unit...), frames[1])

				return
			}
			assert.ErrorContains(t, err, "AV1 temporal unit at timestamp 4000: ")
			assert.ErrorContains(t, err, tt.want)
			assert.Equal(t, videoFrame{lost: true, err: err}, frames[1])
		})
	}
}

func TestAV1FramesKeepsTheSequenceHeaderPerTrack(t *testing.T) {
	small, large := newAV1TestStream(t, av1TestSeq420(320, 240)), newAV1TestStream(t, av1TestSeq420(1280, 720))
	key := func(s av1TestStream) []av1TestOBU { return []av1TestOBU{s.sh, s.frame(av1TestFrame{})} }
	inter := func(s av1TestStream, width int) []av1TestOBU {
		return []av1TestOBU{s.frame(av1TestFrame{frameType: av1.FrameTypeInter, override: true, width: width, height: 100})}
	}
	push := func(track *av1Track, unit []av1TestOBU) (videoFrame, error) {
		frames, err := track.frames(av1TestSample(unit))
		require.Len(t, frames, 1)

		return frames[0], err
	}
	accepted := func(track *av1Track, unit []av1TestOBU) {
		t.Helper()
		f, err := push(track, unit)
		require.NoError(t, err)
		assert.False(t, f.lost)
	}

	// The header stays in force in the next sample, and each track has its
	// own.
	a, b := new(av1Track), new(av1Track)
	accepted(a, key(small))
	accepted(b, key(large))
	accepted(a, inter(small, 320))
	accepted(b, inter(large, 321))
	_, err := push(a, inter(small, 321))
	assert.ErrorContains(t, err, "over the sequence header's 320x240")
	_, err = push(b, inter(large, 15))
	assert.ErrorIs(t, err, errUnsupportedFrame)

	// A later sequence header replaces it, in a key unit or not. It stays in
	// the unit it came in.
	for name, unit := range map[string][]av1TestOBU{
		"key unit":   key(small),
		"delta unit": append([]av1TestOBU{small.sh}, inter(small, 100)...),
	} {
		c := new(av1Track)
		accepted(c, key(large))
		accepted(c, inter(large, 321))
		f, err := push(c, unit)
		require.NoError(t, err, name)
		assert.Equal(t, name == "key unit", f.keyFrame, name)
		assert.True(t, bytes.HasPrefix(f.data, small.sh.want()), name)
		_, err = push(c, inter(small, 321))
		assert.ErrorContains(t, err, "over the sequence header's 320x240", name)
	}
}

func TestAV1FramesForgetsTheSequenceHeaderAtALoss(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	wider := newAV1TestStream(t, av1TestSeq420(1280, 720))
	key := []av1TestOBU{stream.sh, stream.frame(av1TestFrame{})}
	narrow := []av1TestOBU{stream.frame(av1TestNarrow)}
	packets := func(obus []av1TestOBU) [][]byte { return av1TestPacketizer{mtu: 100}.packetize(av1TestRaw(obus)...) }

	for _, tt := range []struct {
		name string
		lose func(s *h264TestSample, ts uint32)
	}{
		{"cut unit", func(s *h264TestSample, ts uint32) { s.add(ts, packets(key)...).unmark() }},
		{"sequence gap", func(s *h264TestSample, ts uint32) { s.add(ts, packets(key)...).skip(1) }},
		{"malformed unit", func(s *h264TestSample, ts uint32) { s.add(ts, []byte{}) }},
		// The unit's own sequence header is accepted first, then its frame
		// is refused.
		{"refused frame", func(s *h264TestSample, ts uint32) {
			s.add(ts, packets([]av1TestOBU{wider.sh, wider.frame(av1TestNarrow)})...)
		}},
		{"refused sequence header", func(s *h264TestSample, ts uint32) {
			s.add(ts, packets([]av1TestOBU{newAV1TestStream(t, av1TestSeq420(15, 240)).sh})...)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := (&h264TestSample{seq: 10}).add(1000, packets(key)...)
			tt.lose(s, 4000)
			// With no sequence header in force, the frame is not read.
			s.add(7000, packets(narrow)...)
			s.add(10000, packets(key)...)

			track := new(av1Track)
			frames, err := track.frames(s.packets)
			require.Error(t, err)
			frames = slices.DeleteFunc(frames, func(f videoFrame) bool { return f.timestamp == 4000 })
			require.Len(t, frames, 4)
			assert.True(t, frames[1].lost)
			assert.Equal(t, err, frames[1].err)
			assert.Equal(t, av1TestDelta(7000, narrow...), frames[2])
			assert.Equal(t, av1TestKey(t, 10000, key...), frames[3])

			// The key unit's header is in force again.
			_, err = track.frames(av1TestSample(narrow))
			assert.ErrorIs(t, err, errUnsupportedFrame)
		})
	}
}

// A unit read with no sequence header is a delta frame. Only the rules that
// do not need one apply.
func TestAV1FramesWithoutASequenceHeader(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	frame := stream.frame(av1TestFrame{})
	for _, tt := range []struct {
		name string
		unit []av1TestOBU
		kind error
	}{
		{"key frame", []av1TestOBU{frame}, nil},
		{"two frames shown", []av1TestOBU{frame, frame}, nil},
		{"frame 15 wide", []av1TestOBU{stream.frame(av1TestNarrow)}, nil},
		{"frame header and a tile group", []av1TestOBU{stream.header(av1TestInter), stream.tiles(0)}, nil},
		{"sequence header after the frame", []av1TestOBU{frame, stream.sh}, nil},
		// What is left of a unit whose first packets were lost.
		{"tile group first", []av1TestOBU{stream.tiles(0), frame}, errCutFrame},
		{"tile group after a sequence header", []av1TestOBU{stream.sh, stream.tiles(0), frame}, errAV1TestMalformed},
		{"tile group after a frame OBU", []av1TestOBU{frame, stream.tiles(0)}, errAV1TestMalformed},
		{
			"tile group in a layer without a frame header",
			[]av1TestOBU{stream.frame(av1TestInter).layer(0, 0), stream.tiles(1).layer(0, 1)}, errAV1TestMalformed,
		},
		{"no frame header", []av1TestOBU{av1TestMetadata(1, 4)}, errAV1TestMalformed},
		{"36 frames", slices.Repeat([]av1TestOBU{frame}, 36), nil},
		{"37 frames", slices.Repeat([]av1TestOBU{frame}, 37), errUnsupportedFrame},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frames, err := new(av1Track).frames(av1TestSample(tt.unit))
			av1TestCheckKind(t, tt.kind, err)
			if tt.kind == nil {
				assert.Equal(t, []videoFrame{av1TestDelta(1000, tt.unit...)}, frames)
			} else {
				assert.Equal(t, []videoFrame{{lost: true, err: err}}, frames)
			}
		})
	}
}

// A routine loss does not hide one that is not.
func TestAV1FramesReportsTheLossThatIsNotRoutine(t *testing.T) {
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	key := av1TestRaw([]av1TestOBU{stream.sh, stream.frame(av1TestFrame{})})
	narrow := av1TestRaw([]av1TestOBU{stream.frame(av1TestNarrow)})
	pk := av1TestPacketizer{mtu: 100}

	s := (&h264TestSample{seq: 10}).add(1000, pk.packetize(key...)...).unmark()
	s.add(4000, pk.packetize(key...)...).add(7000, pk.packetize(narrow...)...)
	// No sequence header is in force after the narrow frame, so a tile group
	// with no frame header is a cut unit.
	s.add(10000, pk.packetize(stream.tiles(0).bytes())...)
	frames, err := new(av1Track).frames(s.packets)
	require.ErrorIs(t, err, errUnsupportedFrame)
	require.Len(t, frames, 4)
	assert.ErrorIs(t, frames[0].err, errCutFrame)
	assert.Equal(t, videoFrame{lost: true, err: err}, frames[2])
	assert.ErrorIs(t, frames[3].err, errCutFrame)
}

func TestWebmRecorderAV1NeverWritesAUnitWithoutASequenceHeader(t *testing.T) {
	codec := &Codec{
		MimeType:        "video/x-test-av1",
		Video:           true,
		ClockRate:       90000,
		MatroskaID:      "V_AV1",
		WebM:            true,
		NewDepacketizer: func() rtp.Depacketizer { return &codecs.AV1Depacketizer{} },
		KeyFrameStart:   func(*rtp.Packet) bool { return false },
		newFrames:       func() framesFunc { return new(av1Track).frames },
	}
	stream := newAV1TestStream(t, av1TestSeq420(320, 240))
	key := []av1TestOBU{stream.sh, stream.frame(av1TestFrame{})}
	inter := []av1TestOBU{stream.frame(av1TestInter)}
	narrow := []av1TestOBU{stream.frame(av1TestNarrow)}
	want := func(obus []av1TestOBU) string { return string(av1TestDelta(0, obus...).data) }

	synctest.Test(t, func(t *testing.T) {
		rec := NewWebmRecorder(filepath.Join(t.TempDir(), "camera.webm"), 0o600, 256, 32, true, false)
		rec.WithContext(testSessionContext())
		rec.SetHasVideo(true)
		require.NoError(t, rec.SetVideoCodec(codec))
		s := &vp9Stream{rec: rec}
		push := func(follows, whole bool, obus []av1TestOBU) {
			sample := s.sample(av1TestPacketizer{mtu: 100}.packetize(av1TestRaw(obus)...))
			sample.Follows = follows
			sample.Packets[len(sample.Packets)-1].Marker = whole
			rec.PushVideoSample(sample)
		}

		push(false, true, narrow) // the track starts inside a sequence
		push(true, true, key)
		push(true, true, inter)
		push(false, true, narrow) // a packet was lost before it
		push(true, true, inter)
		push(true, true, key)
		push(true, false, inter) // cut
		push(true, true, narrow)
		push(true, true, key)
		push(true, true, inter)
		rec.Close()

		assert.Equal(t, []writtenBlock{
			{true, 0, want(key)},
			{false, 66, want(inter)},
			{true, 266, want(key)},
			{true, 466, want(key)},
			{false, 533, want(inter)},
		}, readVideoBlocks(t, rec.GetFilePath()))
		assert.Equal(t, map[string]int{types.DiscardRoutine: 1}, rec.GetStats().Video.DiscardedFrames)
	})
}

// FuzzAV1Frames reads its input as records of [flags, length, payload]. Bit 0
// of the flags starts a new timestamp, and bit 1 sets the marker. Bit 2 skips
// a sequence number, and bit 3 starts a new sample.
func FuzzAV1Frames(f *testing.F) {
	add := func(units ...[]av1TestOBU) {
		for _, pk := range []av1TestPacketizer{{mtu: 200}, {mtu: 20, w0: true}} {
			var in []byte
			for _, obus := range units {
				payloads := pk.packetize(av1TestRaw(obus)...)
				for i, p := range payloads {
					var flags byte
					if i == 0 {
						flags |= 1 | 8
					}
					if i == len(payloads)-1 {
						flags |= 2
					}
					in = append(in, flags, byte(len(p)))
					in = append(in, p...)
				}
			}
			f.Add(in)
		}
	}
	for _, s := range av1TestHeaders {
		stream := av1TestStreamOf(f, s.name)
		units := [][]av1TestOBU{{stream.sh, stream.frame(av1TestFrame{})}}
		for _, h := range s.frames {
			units = append(units, []av1TestOBU{stream.sh, stream.real(f, h.name)}, []av1TestOBU{stream.real(f, h.name), stream.existing(h.sid)})
		}
		add(units...)
	}
	layers := newAV1TestStream(f, av1TestSeq{width: 320, height: 240, opIdcs: []uint16{0x301}})
	add(
		[]av1TestOBU{layers.sh, av1TestMetadata(1, 4), layers.header(av1TestFrame{}), layers.tiles(0), layers.frame(av1TestLayer(av1TestInter, 1))},
		[]av1TestOBU{layers.frame(av1TestHidden), layers.existing(0), layers.frame(av1TestLayer(av1TestNarrow, 1))},
		[]av1TestOBU{layers.frame(av1TestInter)},
	)

	f.Fuzz(func(t *testing.T, in []byte) {
		var packets []*rtp.Packet
		var samples [][]*rtp.Packet
		seq, ts := uint16(65530), uint32(1<<32-6000)
		for len(in) >= 2 {
			flags, n := in[0], min(int(in[1]), len(in)-2)
			payload := slices.Clone(in[2 : 2+n])
			in = in[2+n:]
			if flags&8 != 0 && len(packets) > 0 {
				samples, packets = append(samples, packets), nil
			}
			if flags&1 != 0 {
				ts += 3000
			}
			if flags&4 != 0 {
				seq++
			}
			packets = append(packets, &rtp.Packet{
				Header:  rtp.Header{SequenceNumber: seq, Timestamp: ts, Marker: flags&2 != 0},
				Payload: payload,
			})
			seq++
		}
		samples = append(samples, packets)

		track := new(av1Track)
		var header *av1.SequenceHeader // the one in force
		for _, packets := range samples {
			frames, err := track.frames(packets)
			var losses []error
			for _, frame := range frames {
				if frame.lost {
					require.Error(t, frame.err)
					assert.Equal(t, videoFrame{lost: true, err: frame.err}, frame, "a lost frame holds only its error")
					losses = append(losses, frame.err)
					header = nil

					continue
				}
				header = av1TestCheckUnit(t, header, frame)
			}
			assert.Equal(t, header == nil, track.seq == nil)

			// The error is one of the losses: one that is not routine, if any is.
			if len(losses) == 0 {
				require.NoError(t, err)

				continue
			}
			assert.True(t, slices.ContainsFunc(losses, func(l error) bool { return errors.Is(err, l) }))
			if routineFrameError(err) {
				for _, l := range losses {
					assert.True(t, routineFrameError(l))
				}
			}
		}
	})
}

// av1TestCheckUnit checks a written unit with mp4ff's readers alone. header is
// the sequence header in force before it, or nil. It returns the one after it.
func av1TestCheckUnit(t *testing.T, header *av1.SequenceHeader, frame videoFrame) *av1.SequenceHeader {
	t.Helper()
	obus, err := av1.SplitOBUs(frame.data)
	require.NoError(t, err)
	var (
		first        *av1.OBU // the unit's first sequence header
		count        int
		key, unread  bool
		shown, coded [4]int
		lastShown    [4]bool
		// tiles: the layer's last frame is a frame header OBU of a coded frame.
		tiles [4]bool
		again []byte
	)
	for _, o := range obus {
		assert.True(t, o.Header.HasSizeField)
		assert.False(t, av1TestDropped(av1TestOBU{typ: o.Header.Type, payload: o.Payload}), "type %d", o.Header.Type)
		again = append(again, o.Encode()...)

		sid := o.Header.SpatialID
		switch o.Header.Type {
		case av1.OBUSequenceHeader:
			header, err = av1.ParseSequenceHeader(o.Payload)
			require.NoError(t, err)
			if first == nil {
				first = &o
			}
			want, err := av1.ParseSequenceHeader(first.Payload)
			require.NoError(t, err)
			assert.Equal(t, want, header, "the sequence headers of a unit")
		case av1.OBUTileGroup:
			assert.Positive(t, coded[sid], "a tile group before its frame header")
			assert.True(t, tiles[sid], "a tile group after a frame OBU or a show_existing_frame header")
		case av1.OBUFrameHeader, av1.OBUFrame:
			count++
			tiles[sid] = o.Header.Type == av1.OBUFrameHeader
			if header == nil {
				coded[sid]++
				unread = true

				continue
			}
			h, err := av1.ParseFrameHeaderStart(o.Payload, header)
			require.NoError(t, err)
			if count == 1 {
				key = first != nil && !h.ShowExistingFrame && h.FrameType == av1.FrameTypeKey && h.ShowFrame && o.Header.TemporalID == 0
			}
			assert.False(t, h.ShowExistingFrame && o.Header.Type == av1.OBUFrame)
			tiles[sid] = tiles[sid] && !h.ShowExistingFrame
			if !h.ShowExistingFrame {
				coded[sid]++
			}
			lastShown[sid] = h.ShowExistingFrame || h.ShowFrame
			if lastShown[sid] {
				shown[sid]++
			}
		}
	}
	assert.True(t, bytes.Equal(again, frame.data), "obu_size takes as few bytes as it can")
	assert.True(t, count >= 1 && count <= 36, "%d frames", count)
	assert.Equal(t, key, frame.keyFrame)

	if !unread {
		if header.OperatingPointIdc[0] == 0 {
			assert.Equal(t, 1, shown[0]+shown[1]+shown[2]+shown[3])
		} else {
			for sid := range coded {
				assert.True(t, coded[sid] == 0 || shown[sid] == 1 && lastShown[sid], "layer %d: %d shown", sid, shown[sid])
			}
		}
	}
	if !key {
		assert.Zero(t, frame.width+frame.height+len(frame.codecPrivate))

		return header
	}
	seq, err := av1.ParseSequenceHeader(first.Payload)
	require.NoError(t, err)
	assert.EqualValues(t, seq.Width(), frame.width)
	assert.EqualValues(t, seq.Height(), frame.height)
	av1TestCheckCodecPrivate(t, seq, first.Header, first.Payload, frame.codecPrivate)

	return header
}
