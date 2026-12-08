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

	// c03-d11-30fps, in three spatial layers: a packet of one layer is lost and
	// never repaired. The next key picture comes 2.7 s later, and the track goes
	// on 1 s past it.
	{
		o := vp9Camera(210, 90, 3, 2, 3000, next())
		o.SpatialLayers = 3
		t := must(corpus.GenerateVP9(o))
		lost := seqOf(t.Records, 100, 1)
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(lost), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, vp9Gen(o)+fmt.Sprintf("+DropSeqs(%d)+EOFAt", lost), nil, "vp9-c03-d11-30fps/camera",
			fmt.Sprintf("Every picture has three layers of 2 packets, or 3 in a key picture. The second packet of picture 100's base layer (seq %d) "+
				"is lost and never repaired. Key picture 180 is the next.", lost))
		out = append(out, seed{name: "vp9-c03-d11-30fps", class: "3", tracks: []*corpus.Trace{t}})
	}

	{
		o := vp9Camera(120, 60, 15, 4, 2000, next())
		out = append(out, probedCamera("vp9-c12-lkprobe-rtxdup", must(corpus.GenerateVP9(o)), vp9Gen(o)))
	}

	// In the three seeds below, each layer of a key picture has 5 packets.

	// c15-start-midframe: the subscription starts inside the base layer.
	{
		o := vp9Camera(120, 60, 5, 4, 7000, next())
		o.SpatialLayers, o.TopLayerOnly = 3, true
		t := must(corpus.GenerateVP9(o))
		t.Records = must(corpus.Apply(t.Records, corpus.StartAt(2), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, vp9Gen(o)+"+StartAt(2)+EOFAt", nil, "vp9-c15-start-midframe/camera",
			"The subscription starts at packet 3 of the first key picture's base layer; next key picture at 60 (2 s).")
		out = append(out, seed{name: "vp9-c15-start-midframe", class: "15", tracks: []*corpus.Trace{t}})
	}

	// c15-start-kfloss: the first key picture loses a packet.
	{
		o := vp9Camera(120, 60, 5, 4, 7000, next())
		o.SpatialLayers, o.TopLayerOnly = 3, true
		t := must(corpus.GenerateVP9(o))
		t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(1001), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, vp9Gen(o)+"+DropSeqs(1001)+EOFAt", nil, "vp9-c15-start-kfloss/camera",
			"Packet 2 of the first key picture's base layer (seq 1001) lost, never repaired.")
		out = append(out, seed{name: "vp9-c15-start-kfloss", class: "15", tracks: []*corpus.Trace{t}})
	}

	// Without the dependency descriptor, LiveKit can start a subscription at
	// the second layer, and sends every layer of each picture.
	{
		o := vp9Camera(120, 60, 5, 2, 7000, next())
		o.SpatialLayers = 3
		t := must(corpus.GenerateVP9(o))
		t.Records = must(corpus.Apply(t.Records, corpus.StartAt(5), corpus.EOFAt(endAt(t.Records)+50000)))
		synth(t, vp9Gen(o)+"+StartAt(5)+EOFAt", nil, "vp9-svc-start-no-base/camera",
			"The subscription starts at the first packet of the first key picture's second layer; next key picture at 60 (2 s).")
		out = append(out, seed{name: "vp9-svc-start-no-base", class: "vp9", tracks: []*corpus.Trace{t}})
	}

	{
		o := vp9Camera(66, 61, 4, 3, 2000, next())
		out = append(out, eofAfterGap("vp9-c17-eof-after-gap", must(corpus.GenerateVP9(o)), vp9Gen(o)))
	}

	// At 240 and 360 packets/s.
	for _, c := range []struct {
		tag     string
		packets int
	}{{"seq2160", 8}, {"seq3240", 12}} {
		o := vp9Camera(480, 63, c.packets, c.packets, 3000, next())
		out = append(out, blackedOutCamera("vp9-c24-blackout-9s-"+c.tag, must(corpus.GenerateVP9(o)), vp9Gen(o), c.packets))
	}

	{
		o := vp9Camera(360, 90, 8, 3, 3000, next())
		out = append(out, resumedCamera("vp9-c24-resume-4s", must(corpus.GenerateVP9(o)), vp9Gen(o), corpus.PauseVP9, "PauseVP9"))
	}

	{
		o := vp9Camera(240, 60, 8, 3, 3000, next())
		out = append(out, stalledCamera("vp9-c24-start-stall-2500ms", must(corpus.GenerateVP9(o)), vp9Gen(o)))
	}

	{
		o := vp9Camera(180, 90, 4, 2, 2000, next())
		o.StartSeq, o.StartTS = 65400, 1<<32-3*90000
		out = append(out, wrapCamera("vp9-wrap-seq-ts", must(corpus.GenerateVP9(o)), vp9Gen(o)+" from seq 65400 and timestamp 2^32-270000"))
	}

	{
		o := vp9Camera(90, 60, 7, 2, 3000, next())
		out = append(out, paddedCamera("vp9-padding-empty", "vp9", must(corpus.GenerateVP9(o)), vp9Gen(o),
			0, "no payload, as LiveKit sends them outside 1.13.5-1.13.9"))
	}

	{
		o := vp9Camera(90, 60, 7, 2, 3000, next())
		out = append(out, paddedCamera("vp9-padding-payload", "vp9", must(corpus.GenerateVP9(o)), vp9Gen(o),
			255, "255 zero bytes, as LiveKit 1.13.5-1.13.9 sends them"))
	}

	{
		o := vp9Camera(120, 60, 15, 4, 2000, next())
		out = append(out, duplicatedCamera("vp9-c11-dups-30fps", must(corpus.GenerateVP9(o)), vp9Gen(o)))
	}

	return out
}
