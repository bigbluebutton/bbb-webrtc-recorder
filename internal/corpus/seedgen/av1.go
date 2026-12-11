package main

import (
	"fmt"
	"math/rand/v2"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// av1Camera is the AV1 camera every seed starts from, 640x360 at 30 fps in one
// spatial layer and three temporal layers, as Chrome's L1T3.
func av1Camera(units, keyInterval, keyPackets, deltaPackets int, spreadUs int64, ssrc uint32) corpus.AV1Options {
	return corpus.AV1Options{FPS: 30, Frames: units, KeyInterval: keyInterval, KeyPackets: keyPackets, DeltaPackets: deltaPackets,
		SpreadUs: spreadUs, SpatialLayers: 1, TemporalLayers: 3, StartSeq: 1000, StartTS: 90000, SSRC: ssrc}
}

// av1Gen is the generator note of a trace of o.
func av1Gen(o corpus.AV1Options) string {
	// The options that av1Camera does not set.
	var more string
	if o.Width > 0 {
		more += fmt.Sprintf(",Width:%d,Height:%d", o.Width, o.Height)
	}
	if o.SentLayers > 0 {
		more += fmt.Sprintf(",SentLayers:%d", o.SentLayers)
	}
	if o.AltRefInterval > 0 {
		more += fmt.Sprintf(",AltRefInterval:%d", o.AltRefInterval)
	}
	if o.TileGroups > 0 {
		more += fmt.Sprintf(",TileGroups:%d", o.TileGroups)
	}
	if o.AllLengths {
		more += ",AllLengths:true"
	}
	if o.SizeFields {
		more += ",SizeFields:true"
	}

	return fmt.Sprintf("corpus.GenerateAV1{FPS:%.4g,Frames:%d,SpatialLayers:%d,TemporalLayers:%d,TopLayerOnly:%t,KeyInterval:%d,KeyPackets:%d,DeltaPackets:%d,SpreadUs:%d%s}",
		o.FPS, o.Frames, o.SpatialLayers, o.TemporalLayers, o.TopLayerOnly, o.KeyInterval, o.KeyPackets, o.DeltaPackets, o.SpreadUs, more)
}

// av1NewSequenceHeader is a camera in three spatial layers that goes from
// 320x180 to 1280x720 at key unit 30, with a new sequence header. The size
// fields of a frame header have more bits under the new one.
func av1NewSequenceHeader(ssrc uint32) (t *corpus.Trace, gen string) {
	o := av1Camera(30, 30, 1, 1, 3000, ssrc)
	o.SpatialLayers, o.TemporalLayers, o.Width, o.Height = 3, 1, 320, 180
	t = must(corpus.GenerateAV1(o))

	next := o
	next.Frames, next.Width, next.Height = 60, 1280, 720
	next.StartSeq = t.Records[len(t.Records)-1].Seq + 1
	next.StartTS = o.StartTS + 30*3000
	for _, r := range must(corpus.GenerateAV1(next)).Records {
		r.AtUs += 1e6
		t.Records = append(t.Records, r)
	}

	return t, av1Gen(o) + ", then " + av1Gen(next)
}

// av1Seeds come after every other seed, so that those seeds keep their SSRCs.
func av1Seeds(next func() uint32) []seed {
	var out []seed

	// A clean camera, with light seeded reordering.
	{
		const sd = 7349
		o := av1Camera(600, 60, 7, 2, 3000, next())
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.Reorder(2, 0.01, rand.New(rand.NewPCG(sd, sd))), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+Reorder(2,0.01,PCG(7349,7349))+EOFAt", seedp(sd), "av1-baseline/camera",
			"Clean 640x360 AV1 camera, 20 s at 30 fps in three temporal layers, with a key unit every 2 s. Reordering moves 1% of packets 1-2 slots later, no loss.")
		out = append(out, seed{name: "av1-baseline", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// A clean camera in three spatial layers, as LiveKit forwards L3T3_KEY.
	{
		o := av1Camera(120, 60, 3, 2, 3000, next())
		o.SpatialLayers, o.TopLayerOnly = 3, true
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+EOFAt", nil, "av1-svc-baseline/camera",
			"Clean AV1 camera, 4 s at 30 fps with a key unit every 2 s. A key unit has a frame of 160x90, one of 320x180 and one of 640x360, all sent as shown. The other units have the 640x360 frame alone.")
		out = append(out, seed{name: "av1-svc-baseline", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// c03-d11-30fps, in three spatial layers: a packet of one layer is lost and
	// never repaired. The next key unit comes 2.7 s later, and the track goes on
	// 1 s past it.
	{
		o := av1Camera(210, 90, 3, 2, 3000, next())
		o.SpatialLayers = 3
		t := must(corpus.GenerateAV1(o))
		lost := seqOf(t.Records, 100, 1)
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(lost), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+fmt.Sprintf("+DropSeqs(%d)+EOFAt", lost), nil, "av1-c03-d11-30fps/camera",
			fmt.Sprintf("Every unit has three layers of 2 packets, or 3 in a key unit. The second packet of unit 100's base layer (seq %d) "+
				"is lost and never repaired. Key unit 180 is the next.", lost))
		out = append(out, seed{name: "av1-c03-d11-30fps", class: "3", tracks: []*corpus.Trace{t}})
	}

	{
		o := av1Camera(120, 60, 15, 4, 2000, next())
		out = append(out, duplicatedCamera("av1-c11-dups-30fps", must(corpus.GenerateAV1(o)), av1Gen(o)))
	}

	{
		o := av1Camera(120, 60, 15, 4, 2000, next())
		out = append(out, probedCamera("av1-c12-lkprobe-rtxdup", must(corpus.GenerateAV1(o)), av1Gen(o)))
	}

	// In the two seeds below, each layer of a key unit has 5 packets.

	// c15-start-midframe: the subscription starts inside the base layer, past
	// the sequence header.
	{
		o := av1Camera(120, 60, 5, 4, 7000, next())
		o.SpatialLayers, o.TopLayerOnly = 3, true
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.StartAt(2), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+StartAt(2)+EOFAt", nil, "av1-c15-start-midframe/camera",
			"The subscription starts at packet 3 of the first key unit's base layer; next key unit at 60 (2 s).")
		out = append(out, seed{name: "av1-c15-start-midframe", class: "15", tracks: []*corpus.Trace{t}})
	}

	// c15-start-kfloss: the first key unit loses a packet.
	{
		o := av1Camera(120, 60, 5, 4, 7000, next())
		o.SpatialLayers, o.TopLayerOnly = 3, true
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(1001), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+DropSeqs(1001)+EOFAt", nil, "av1-c15-start-kfloss/camera",
			"Packet 2 of the first key unit's base layer (seq 1001) lost, never repaired.")
		out = append(out, seed{name: "av1-c15-start-kfloss", class: "15", tracks: []*corpus.Trace{t}})
	}

	{
		o := av1Camera(66, 61, 4, 3, 2000, next())
		out = append(out, eofAfterGap("av1-c17-eof-after-gap", must(corpus.GenerateAV1(o)), av1Gen(o)))
	}

	// At 240 and 360 packets/s.
	for _, c := range []struct {
		tag     string
		packets int
	}{{"seq2160", 8}, {"seq3240", 12}} {
		o := av1Camera(480, 63, c.packets, c.packets, 3000, next())
		out = append(out, blackedOutCamera("av1-c24-blackout-9s-"+c.tag, must(corpus.GenerateAV1(o)), av1Gen(o), c.packets))
	}

	{
		o := av1Camera(360, 90, 8, 3, 3000, next())
		out = append(out, resumedCamera("av1-c24-resume-4s", must(corpus.GenerateAV1(o)), av1Gen(o), corpus.PauseAV1, "PauseAV1"))
	}

	{
		o := av1Camera(240, 60, 8, 3, 3000, next())
		out = append(out, stalledCamera("av1-c24-start-stall-2500ms", must(corpus.GenerateAV1(o)), av1Gen(o)))
	}

	{
		o := av1Camera(180, 90, 4, 2, 2000, next())
		o.StartSeq, o.StartTS = 65400, 1<<32-3*90000
		out = append(out, wrapCamera("av1-wrap-seq-ts", must(corpus.GenerateAV1(o)), av1Gen(o)+" from seq 65400 and timestamp 2^32-270000"))
	}

	{
		o := av1Camera(90, 60, 7, 2, 3000, next())
		out = append(out, paddedCamera("av1-padding-empty", "av1", must(corpus.GenerateAV1(o)), av1Gen(o),
			0, "no payload, as LiveKit sends them outside 1.13.5-1.13.9"))
	}

	{
		o := av1Camera(90, 60, 7, 2, 3000, next())
		out = append(out, paddedCamera("av1-padding-payload", "av1", must(corpus.GenerateAV1(o)), av1Gen(o),
			255, "255 zero bytes, as LiveKit 1.13.5-1.13.9 sends them"))
	}

	// A simulcast layer switch. LiveKit cuts the low layer's key unit 30 after
	// its first packet, which has the sequence header and the frame's start.
	// The high layer's key unit follows with the next sequence number and a
	// timestamp one tick later.
	{
		lo := av1Camera(31, 30, 3, 2, 2000, next())
		lo.Width, lo.Height = 320, 180
		hi := av1Camera(60, 30, 4, 2, 3000, 0)
		low := must(corpus.GenerateAV1(lo))
		cut := seqOf(low.Records, 30, 0)
		r := must(corpus.Apply(low.Records, corpus.Switch(cut, must(corpus.GenerateAV1(hi)).Records)))
		t := &corpus.Trace{Header: low.Header, Records: must(corpus.Apply(r, corpus.EOFAt(endAt(r)+50000)))}
		synth(t, av1Gen(lo)+fmt.Sprintf("+Switch(%d,", cut)+av1Gen(hi)+")+EOFAt", nil, "av1-layer-switch/camera",
			fmt.Sprintf("Units 0-29 of a 320x180 layer, then key unit 30's first packet (seq %d) only. "+
				"The 640x360 layer's key unit follows at the next seq and one tick later, then its 59 units, with a key unit at 30.", cut))
		out = append(out, seed{name: "av1-layer-switch", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// A new sequence header with nothing lost.
	{
		t, gen := av1NewSequenceHeader(next())
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, gen+"+EOFAt", nil, "av1-new-sequence-header/camera",
			"30 units of at most 320x180, then 60 of at most 1280x720. Key units 30 and 60 have the new sequence header, and a frame that states 320x180.")
		out = append(out, seed{name: "av1-new-sequence-header", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// The same camera with the new sequence header lost. The unit after it
	// states a frame size, as an encoder may outside key units.
	{
		t, gen := av1NewSequenceHeader(next())
		// Every layer of a unit has one packet.
		f := frames(t.Records)
		first := t.Records[f[30][0]].Seq
		last := first + 2
		// The middle layer's frame of a key unit is an inter frame.
		t.Records[f[31][1]].Pay = t.Records[f[30][1]].Pay
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(first, first+1, last), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, gen+fmt.Sprintf("+unit 31's middle frame as unit 30's+DropSeqs(%d-%d)+EOFAt", first, last), nil, "av1-lost-sequence-header/camera",
			fmt.Sprintf("As av1-new-sequence-header, with key unit 30 (seqs %d-%d) lost whole and never repaired. "+
				"The middle layer's inter frame of unit 31 states its size, 640x360. Key unit 60 is the next.", first, last))
		out = append(out, seed{name: "av1-lost-sequence-header", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// BBB's medium camera: the sequence header names two spatial layers, and
	// the publisher sends only the lower one.
	{
		o := av1Camera(90, 60, 3, 2, 3000, next())
		o.SpatialLayers, o.SentLayers = 2, 1
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+EOFAt", nil, "av1-svc-missing-top/camera",
			"The sequence header names layers of 320x180 and 640x360. Every unit has the 320x180 frame alone.")
		out = append(out, seed{name: "av1-svc-missing-top", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// A key unit of three spatial layers that loses its first packet.
	{
		o := av1Camera(90, 30, 3, 2, 3000, next())
		o.SpatialLayers, o.TopLayerOnly = 3, true
		t := must(corpus.GenerateAV1(o))
		lost := seqOf(t.Records, 30, 0)
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(lost), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+fmt.Sprintf("+DropSeqs(%d)+EOFAt", lost), nil, "av1-lost-key-start/camera",
			fmt.Sprintf("Key unit 30's first packet (seq %d), with the sequence header and the base layer's start, is lost and never repaired. "+
				"The other two layers arrive whole.", lost))
		out = append(out, seed{name: "av1-lost-key-start", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// A key unit that loses the fragment that ends it. The next one is far
	// enough for the requests to repeat.
	{
		o := av1Camera(210, 90, 7, 2, 3000, next())
		t := must(corpus.GenerateAV1(o))
		lost := seqOf(t.Records, 90, 6)
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(lost), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+fmt.Sprintf("+DropSeqs(%d)+EOFAt", lost), nil, "av1-lost-fragment-end/camera",
			fmt.Sprintf("Key unit 90's last fragment (seq %d), the one with the marker, is lost and never repaired. Key unit 180 is the next.", lost))
		out = append(out, seed{name: "av1-lost-fragment-end", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// c15-start-small-key: a first key unit of 8x8, which the recorder
	// refuses.
	{
		o := av1Camera(120, 20, 8, 3, 3000, next())
		t := must(corpus.GenerateAV1(o))
		small := o
		small.Frames, small.Width, small.Height = 1, 8, 8
		// A key unit's first packet has its sequence header.
		p := must(corpus.GenerateAV1(small)).Records[0]
		t.Records[0].Pay, t.Records[0].PLen = p.Pay, p.PLen
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+unit 0's sequence header at 8x8+EOFAt", nil, "av1-c15-start-small-key/camera",
			"Key unit 0's sequence header states 8x8. Key unit 20, the next, is 666.667 ms of RTP time after it.")
		out = append(out, seed{name: "av1-c15-start-small-key", class: "15", tracks: []*corpus.Trace{t}})
	}

	// The seeds below have packets and frames that Chrome does not send. A
	// libaom stream published with ffmpeg or GStreamer can have hidden frames,
	// or many tile groups. The AV1 RTP payload format (4.4, 4.5) allows W = 0
	// and obu_size.

	// Hidden frames, as libaom makes them outside its realtime usage.
	{
		o := av1Camera(90, 60, 4, 2, 3000, next())
		o.TemporalLayers, o.AltRefInterval = 1, 4
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+EOFAt", nil, "av1-hidden-frames/camera",
			"Every fourth unit after a key unit has a hidden frame and a shown one. The next unit is one show_existing_frame header, which shows the hidden frame.")
		out = append(out, seed{name: "av1-hidden-frames", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// A tile group per tile. A 640x360 frame has at most 10x6 tiles, one per
	// 64x64 superblock.
	{
		o := av1Camera(60, 30, 3, 2, 3000, next())
		o.TileGroups = 60
		t := must(corpus.GenerateAV1(o))
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+"+EOFAt", nil, "av1-tile-groups/camera",
			"Each frame is a frame header OBU and 60 tile group OBUs. The first packet of a unit has more OBUs than W can count, so its W is 0.")
		out = append(out, seed{name: "av1-tile-groups", class: "av1", tracks: []*corpus.Trace{t}})
	}

	// W = 0 in every packet, and obu_size in every OBU. The loss shows that
	// the track buffer does not see the key units.
	{
		o := av1Camera(105, 60, 4, 2, 3000, next())
		o.AllLengths, o.SizeFields = true, true
		t := must(corpus.GenerateAV1(o))
		lost := seqOf(t.Records, 20, 1)
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(lost), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, av1Gen(o)+fmt.Sprintf("+DropSeqs(%d)+EOFAt", lost), nil, "av1-w0-obu-size/camera",
			fmt.Sprintf("Every OBU element has its length (W = 0), and every OBU keeps obu_size. "+
				"Unit 20's second packet (seq %d) is lost and never repaired. Key unit 60 is the next.", lost))
		out = append(out, seed{name: "av1-w0-obu-size", class: "av1", tracks: []*corpus.Trace{t}})
	}

	return out
}
