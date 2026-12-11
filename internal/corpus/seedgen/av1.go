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

	return out
}
