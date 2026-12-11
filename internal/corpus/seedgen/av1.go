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
	return fmt.Sprintf("corpus.GenerateAV1{FPS:%.4g,Frames:%d,SpatialLayers:%d,TemporalLayers:%d,TopLayerOnly:%t,KeyInterval:%d,KeyPackets:%d,DeltaPackets:%d,SpreadUs:%d}",
		o.FPS, o.Frames, o.SpatialLayers, o.TemporalLayers, o.TopLayerOnly, o.KeyInterval, o.KeyPackets, o.DeltaPackets, o.SpreadUs)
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

	return out
}
