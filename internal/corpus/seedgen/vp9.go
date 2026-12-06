package main

import (
	"fmt"
	"math/rand/v2"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// vp9Camera is the VP9 camera every seed starts from, 640x360 at 30 fps in one
// spatial layer.
func vp9Camera(pictures, keyInterval, keyPackets, deltaPackets int, spreadUs int64, ssrc uint32) corpus.VP9Options {
	return corpus.VP9Options{FPS: 30, Frames: pictures, KeyInterval: keyInterval, KeyPackets: keyPackets, DeltaPackets: deltaPackets,
		SpreadUs: spreadUs, SpatialLayers: 1, StartSeq: 1000, StartTS: 90000, StartPictureID: 100, SSRC: ssrc}
}

// vp9Gen is the generator note of a trace of o.
func vp9Gen(o corpus.VP9Options) string {
	return fmt.Sprintf("corpus.GenerateVP9{FPS:%.4g,Frames:%d,SpatialLayers:%d,TopLayerOnly:%t,KeyInterval:%d,KeyPackets:%d,DeltaPackets:%d,SpreadUs:%d}",
		o.FPS, o.Frames, o.SpatialLayers, o.TopLayerOnly, o.KeyInterval, o.KeyPackets, o.DeltaPackets, o.SpreadUs)
}

// vp9Seeds come after every other seed, so that those seeds keep their SSRCs.
func vp9Seeds(next func() uint32) []seed {
	var out []seed

	// A clean camera, with light seeded reordering.
	{
		const sd = 7349
		o := vp9Camera(600, 60, 7, 2, 3000, next())
		t := must(corpus.GenerateVP9(o))
		t.Records = must(corpus.Apply(t.Records, corpus.Reorder(2, 0.01, rand.New(rand.NewPCG(sd, sd))), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, vp9Gen(o)+"+Reorder(2,0.01,PCG(7349,7349))+EOFAt", seedp(sd), "vp9-baseline/camera",
			"Clean 640x360 VP9 camera, 20 s at 30 fps with a key picture every 2 s. Reordering moves 1% of packets 1-2 slots later, no loss.")
		out = append(out, seed{name: "vp9-baseline", class: "vp9", tracks: []*corpus.Trace{t}})
	}

	// A clean camera in three spatial layers.
	{
		o := vp9Camera(120, 60, 3, 2, 3000, next())
		o.SpatialLayers = 3
		t := must(corpus.GenerateVP9(o))
		t.Records = must(corpus.Apply(t.Records, corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, vp9Gen(o)+"+EOFAt", nil, "vp9-svc-baseline/camera",
			"Clean VP9 camera, 4 s at 30 fps with a key picture every 2 s. Each picture has a frame of 160x90, one of 320x180 and one of 640x360, all sent as shown.")
		out = append(out, seed{name: "vp9-svc-baseline", class: "vp9", tracks: []*corpus.Trace{t}})
	}

	return out
}
