package main

import (
	"fmt"
	"slices"
	"sort"

	"github.com/bigbluebutton/bbb-webrtc-recorder/internal/corpus"
)

// Each function here makes a seed from a video track of any codec. t is the
// track as generated, and gen its generator note.

// paddedCamera has three padding packets of plen bytes at each of three frame
// boundaries. what describes their payload in the trace's note.
func paddedCamera(name, class string, t *corpus.Trace, gen string, plen int, what string) seed {
	var ops []corpus.Op
	var note string
	var added uint16
	for _, f := range []int{10, 25, 40} {
		fr := frames(t.Records)[f]
		// Each insert moves the later frames up by 3.
		last := t.Records[fr[len(fr)-1]].Seq + added
		added += 3
		note += fmt.Sprintf("+Padding(%d,3,%d)", last, plen)
		ops = append(ops, corpus.Padding(last, 3, plen))
	}
	ops = append(ops, corpus.EOFAt(endAt(t.Records)+50000))
	t.Records = must(corpus.Apply(t.Records, ops...))
	synth(t, gen+note+"+EOFAt", nil, name+"/camera",
		"3 padding packets after the markers of frames 10, 25 and 40, each with the padding bit and "+what+".")

	return seed{name: name, class: class, tracks: []*corpus.Trace{t}}
}

// wrapCamera is wrap-seq-ts-pic without the picture ID's wrap: the sequence
// number and the RTP timestamp wrap, with a repaired loss at seq 0.
func wrapCamera(name string, t *corpus.Trace, gen string) seed {
	r := t.Records
	var at int64
	for _, x := range r {
		if x.Seq == 0 {
			at = x.AtUs
		}
	}
	t.Records = must(corpus.Apply(r, corpus.Retransmit(0, at+50000), corpus.DropSeqs(0), corpus.EOFAt(endAt(r)+50000)))
	synth(t, gen+"+Retransmit(0,+50ms)+DropSeqs(0)+EOFAt", nil, name+"/camera",
		fmt.Sprintf("As wrap-seq-ts-pic: seq 0 is read at %.3f ms and repaired over RTX 50 ms later. The timestamp wraps at key frame 90, at 3 s.", ms(at)))

	return seed{name: name, class: "wrap", tracks: []*corpus.Trace{t}}
}

// duplicatedCamera is c11-dups-30fps: a duplicate inside a frame still
// assembling, and one after its frame left the buffer.
func duplicatedCamera(name string, t *corpus.Trace, gen string) seed {
	r := slices.Clone(t.Records)
	f50 := frames(r)[50]
	late := f50[2]
	lateSeq := r[late].Seq
	r[late].AtUs += 10000
	sort.SliceStable(r, func(i, j int) bool { return r[i].AtUs < r[j].AtUs })
	p1, dupIn := seqOf(r, 50, 1), atOf(r, 50, 1)+5000
	p80, dupAfter := seqOf(r, 80, 1), atOf(r, 80, 1)+40000
	t.Records = must(corpus.Apply(r, corpus.Duplicate(p1, dupIn), corpus.Duplicate(p80, dupAfter), corpus.EOFAt(endAt(r)+50000)))
	synth(t, gen+fmt.Sprintf("+late(%d,+10ms)+Duplicate(%d,%d)+Duplicate(%d,%d)+EOFAt", lateSeq, p1, dupIn, p80, dupAfter), nil, name+"/camera",
		"As c11-dups-30fps: frame 50's packet 3 read 10 ms late with a copy of packet 2 in between, and a copy of frame 80's packet 2 40 ms later.")

	return seed{name: name, class: "11", tracks: []*corpus.Trace{t}}
}

// probedCamera is c12-lkprobe-rtxdup: LiveKit's RTX probe resends the last 6
// packets, at a frame boundary and mid-frame in turn.
func probedCamera(name string, t *corpus.Trace, gen string) seed {
	r := t.Records
	fr := frames(r)
	var ops []corpus.Op
	for i, f := 0, 15; f < 115; i, f = i+1, f+15 {
		last := fr[f][len(fr[f])-1]
		if i%2 == 1 {
			last = fr[f][1]
		}
		at := r[last].AtUs + 200
		for k := range 6 {
			ops = append(ops, corpus.Retransmit(r[last].Seq-5+uint16(k), at+int64(k)*50))
		}
	}
	ops = append(ops, corpus.EOFAt(endAt(r)+50000))
	t.Records = must(corpus.Apply(r, ops...))
	synth(t, gen+"+Retransmit x6 every 15 frames+EOFAt", nil, name+"/camera",
		"As c12-lkprobe-rtxdup: probes at frames 15, 45, 75, 105 after the marker, and at 30, 60, 90 after the frame's second packet.")

	return seed{name: name, class: "12", tracks: []*corpus.Trace{t}}
}

// eofAfterGap is c17-eof-after-gap: the track ends right after a gap in frame
// 60. The frames after it are still held, and no gap request is due yet.
func eofAfterGap(name string, t *corpus.Trace, gen string) seed {
	lost, reveal := seqOf(t.Records, 60, 1), atOf(t.Records, 60, 2)
	eof := endAt(t.Records) + 10000
	t.Records = must(corpus.Apply(t.Records, corpus.DropSeqs(lost), corpus.EOFAt(eof)))
	synth(t, gen+fmt.Sprintf("+DropSeqs(%d)+EOFAt(%d)", lost, eof), nil, name+"/camera",
		fmt.Sprintf("Reveal at %.3f ms, eof at %.3f ms (%.0f ms later, before the 200 ms gap request).", ms(reveal), ms(eof), ms(eof-reveal)))

	return seed{name: name, class: "17", tracks: []*corpus.Trace{t}}
}

// Frames read in the 700 ms after a gap come 300 ms late, as in the VP8 c24
// seeds.
const twinLateUs, twinLateForUs = 300000, 700000

// resumedCamera is c24-resume-4s: a camera paused for 4 s and resumed, as
// LiveKit sends it. pause is the codec's pause operator, named in pauseName.
func resumedCamera(name string, t *corpus.Trace, gen string, pause func(fromUs, toUs int64) corpus.Op, pauseName string) seed {
	n, end := len(t.Records), endAt(t.Records)
	r := must(corpus.Apply(t.Records, pause(5e6, 9e6)))
	r = must(corpus.Apply(r, corpus.DelayFrames(lateFrames(r, 9e6, 9e6+twinLateForUs, twinLateUs))))
	t.Records = must(corpus.Apply(r, corpus.EOFAt(end+50000)))
	synth(t, gen+"+"+pauseName+"(5s,9s)+DelayFrames{read in [9s,9.7s):+300ms}+EOFAt", nil, name+"/camera",
		fmt.Sprintf("Frames 150-269 (%d packets) are not sent; the seqs after them follow on. Every frame read in the 700 ms after the resume is read 300 ms later. "+
			"Key frame 270 is read at %.3f ms, its timestamp 4.033 s after frame 149's.", n-len(t.Records)+1, ms(atOf(t.Records, 150, 0))))

	return seed{name: name, class: "24", tracks: []*corpus.Trace{t}}
}

// blackedOutCamera is c24-blackout-9s: a camera whose path carries nothing for
// 9 s mid-file. packets is how many each frame has.
func blackedOutCamera(name string, t *corpus.Trace, gen string, packets int) seed {
	end := endAt(t.Records)
	r := must(corpus.Apply(t.Records, corpus.Blackout(3e6, 12e6)))
	r = must(corpus.Apply(r, corpus.DelayFrames(lateFrames(r, 12e6, 12e6+twinLateForUs, twinLateUs))))
	t.Records = must(corpus.Apply(r, corpus.EOFAt(end+50000)))
	last, resume := seqOf(t.Records, 89, packets-1), seqOf(t.Records, 90, 0)
	synth(t, gen+"+Blackout(3s,12s)+DelayFrames{read in [12s,12.7s):+300ms}+EOFAt", nil, name+"/camera",
		fmt.Sprintf("Frames 90-359 are never read: seqs %d-%d (%d) and 9 s of RTP time. "+
			"Every frame read in the 700 ms after the blackout is read 300 ms later. "+
			"Delta 360 is read at %.3f ms. Key frames 126-315 fall in the blackout, so the next one is frame 378.",
			last+1, resume-1, resume-last-1, ms(atOf(t.Records, 90, 0))))

	return seed{name: name, class: "24", tracks: []*corpus.Trace{t}}
}

// stalledCamera is c24-start-stall-2500ms: nothing read for the first 2.5 s,
// then the backlog at once.
func stalledCamera(name string, t *corpus.Trace, gen string) seed {
	t.Records = must(corpus.Apply(t.Records, corpus.Stall(0, 2.5e6), corpus.EOFAt(endAt(t.Records)+50000)))
	synth(t, gen+"+Stall(0,2.5s)+EOFAt", nil, name+"/camera",
		"As c24-start-stall-2500ms: frames 0-74 are all read at 2500 ms; frame 75, sent then, is on time.")

	return seed{name: name, class: "24", tracks: []*corpus.Trace{t}}
}
