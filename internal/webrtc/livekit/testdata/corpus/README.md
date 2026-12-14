# LiveKit replay seed corpus

Read traces for the in-process replay of the LiveKit path (read loop, `trackBuffer`, `WebmRecorder`), one `<name>.expect.json` per seed.

- **Traces** are `internal/corpus` trace v1: gzipped NDJSON, a header line and one record per packet read, ending with an `eof` record. `atUs` is the read time.
  - **Event records** log what the reader did: `pli`, a keyframe request with its `reason` (`packet_drop` or `direct_request`), and `timeout`, a read that hit its deadline. Replay skips them, since the events re-emerge from the replayed packets and read times.
  - **The `eof` reason** is optional. A capture sets it when its trace misses records: `truncated` when it was cut at its byte cap, `dropped` when its writer fell behind and dropped records.
  - **`pad`** marks an RTP padding packet. LiveKit sends padding probes ahead of a track's first key frame, and the jitter buffer drops them before it starts.
  - **`sr` records** are RTCP sender reports for the track: `ntp` is the 64-bit NTP time and `ts` the RTP time. Replay hands each one to the adapter's RTCP handler at its `atUs`, as lksdk would; a capture writes the ones LiveKit sends.
  - **`epochUnixUs`** in the header is the wall-clock time of `atUs` 0. Each recording session has its own clock, so the traces of one meeting align only through it.
- **Traces hold headers, with little or no media.** Every payload is a header prefix that replay zero-pads to `plen`:
  - a VP8 descriptor and frame header in the `corpus.GenerateVP8` layout;
  - an Opus TOC byte;
  - for H.264, the SPS and PPS whole, the STAP-A sizes and NAL unit headers, and the first 8 bytes of each slice past its NAL unit or FU-A header. `corpus.GenerateH264` writes a slice header that fits in them. A capture zeroes the media between the fields it keeps in a STAP-A. Replay fills the rest of an H.264 payload with bytes from its sequence number and offset instead of zeros (`fillPayloads`), so a writer that drops or zeroes part of a slice changes the file.
  - for VP9, the payload descriptor and, in a packet that starts a frame, its uncompressed header. A capture keeps 8 bytes of the frame instead where it cannot tell the header's end, as when the frame takes its size from a reference. Replay fills the rest as it does for H.264.
  - for AV1, the aggregation header, the OBU element lengths, each OBU header and `obu_size`, the sequence headers whole and the type of a metadata OBU. A frame or frame header OBU also keeps the first 32 bytes of its payload (`corpus.AV1TagSkip`). Those hold the frame headers of Chrome, libaom, SVT-AV1 and rav1e; a longer one is cut. They can also hold the first media bytes of a frame. A packet that continues an OBU keeps nothing of it. A capture zeroes the media between the fields it keeps. `TestCapturedAV1SeedsHoldHeadersOnly` fails on a captured seed that keeps more than header mode does. It also fails when the part of a frame header that `corpus.ParseAV1FrameHeader` reads, up to `allow_intrabc`, is longer than 32 bytes. `corpus.GenerateAV1` drops the zeros at the end of a payload, so a frame header can run past the header prefix (`pay`) into them. Replay fills the rest as it does for H.264, but starts 32 bytes past `pay`, so those zeros stay zero.
- **Provenance:**
  - `synthetic`: built with the `corpus` generators and mutations. The header's `generator` field records the exact call chain.
  - `pcap-extract`: per-packet read schedules taken from header-only SRTP captures of live test runs. The header `note` says what was synthesized.
  - `capture`: a live capture written by the LiveKit adapter with `livekit.traceCapture` enabled. Its `generator` names the payload mode; in `full` mode the trace carries the media. The `vp9-chrome-*` and `av1-chrome-*` seeds are such captures of Chrome, cut short. Replay's frame tag overwrites 8 media bytes of each frame's first packet. The recorder reads them only in an audio and video file: until both tracks have a frame written, it takes a delta frame's bytes 6-9 for the video's dimensions.
- **Regenerating:** `go run ./internal/corpus/seedgen`, from the repository root, rewrites every synthetic and pcap-extract trace. `TestCorpusMatchesGenerator` fails when a committed trace differs from what the generator writes. The expect files are written by hand.

## Adding a seed

A seed is one or more traces plus one expect file. `TestCorpusReplay` replays every `*.expect.json` in this directory, and fails on a trace that no expect file lists.

1. **Write the trace.**
   - **Synthetic:** add a block at the end of `seeds()` in `internal/corpus/seedgen/main.go`, or of `av1Seeds()` in `av1.go` there for an AV1 seed, then run `go run ./internal/corpus/seedgen`. Build it from the `internal/corpus` generators (`GenerateVP8`, `GenerateOpus`, `GenerateH264`, `GenerateVP9`, `GenerateAV1`) and operators (`DropSeqs`, `Retransmit`, `Duplicate`, `Reorder`, `StartAt`, `EOFAt`, `MediaClock`, `SenderReports`, `Delay`, `Blackout`, `Stall`, `Pause`, `PauseOpus`, `PauseH264`, `PauseVP9`, `PauseAV1`, `DelayFrames`, `Switch`, `Padding`, `H264BlankClose`). Each seed takes the next SSRC, so a block inserted earlier changes every trace after it.
   - **Live capture:** run the recorder with `livekit.traceCapture` enabled and record the session. `payload: header` keeps all but a few bytes of the media out of the trace (see the list above). Copy the track's `<recording>.<trackID>.trace.ndjson.gz` here under the seed's name. `seedgen` does not write it, so `TestCorpusMatchesGenerator` only checks that its provenance is `capture`. To look at a capture before making it a seed, replay it with no expect file: `go test ./internal/webrtc/livekit/ -run 'TestReplayTraces$' -v -args -corpus.replay=<trace>[,<trace>...]`, with absolute paths, logs the same `measured:` line. It replays with the recorder's defaults, so it matches a seed with `audioClockSync: true`.
     - **Cut it short:** keep the packets that show the point, by sequence number, since a late packet is read out of order. Start at a key frame, unless the start is the point, and end at a packet with the marker. Give the trace a neutral `trackId`, and keep `epochUnixUs` and each `atUs`.
2. **Write `<name>.expect.json`** with `v`, `class`, `intent` and `traces`, and no checks yet.
3. **Measure:** run `go test ./internal/webrtc/livekit/ -run 'TestCorpusReplay/<name>$' -v`. It logs a `measured:` line with:
   - the requests and their times;
   - the frames and packets written;
   - `PacketsLost`;
   - for a video track, `videoPlace`: the frames read, the blocks placed, the frames dropped, and the lowest and highest timeline errors with their blocks. It also gives the ideal start in µs.
4. **Pin the checks** that guard the defect, from the measured values. See Expect v1 below.
5. **Prove the RED:**
   - Put the defect back, or the setting the intent names, such as `videoJitterLatency` at 200 ms.
   - Check that the seed fails, then revert.
   - Say what the RED is in `intent`, and add the seed to the Seeds table.
6. **Pin the fence:** run `go test ./internal/webrtc/livekit/ -run 'TestCorpusReplay$' -args -update`. `testdata/corpus-fence.json` pins each seed's recording bytes and keyframe requests, so any change to them fails `TestCorpusReplay`. Run it again with `-update` only when a change to the output is intended, and say why in the commit.

## Seeds

The class groups the seeds that guard one defect, or a few related ones, named in the Guards column. A RED on a class-9 seed, for example, means the push-lag window defect has come back. Class 24 holds three: a mid-file blackout and a pause and resume, each for a camera and a microphone, and a camera's start stall. An H.264, VP9 or AV1 seed that guards a VP8 seed's defect takes that seed's class; classes h264, vp9 and av1 hold the others. Each seed's expect file states its RED in `intent`.

| Seed | Class | Provenance | Source | Guards |
|---|---|---|---|---|
| `c01-paced-6x45` | 1 | synthetic | a 3.4 fps camera pacing each frame over 225 ms | Paced key frames dropped by a short expiry window |
| `c01-trickle-11x50` | 1 | synthetic | frames trickled over 500 ms, back to back | Same defect, with a 500 ms trickle per frame |
| `c01-px-ml-ab-1-reccam` | 1 | pcap-extract | the recorder's camera downtrack in a live run with mixed join and leave | The live keyframe loop in mixed-leave: 3.5 fps, frames spread up to 497 ms |
| `c02-opus-tail-blank` | 2 | synthetic | `webm_audio_test.go` | LiveKit's close-out blank pair, with one frame +1 tick past the last |
| `c03-d11-30fps` | 3 | synthetic | `TestTrackBufferLowFrameRateRetransmit` bursts | An unrepaired mid-frame loss is requested only at the 2 s expiry |
| `c03-d11-5fps` | 3 | synthetic | same | Same, at 5 fps |
| `c03-d11-3.4fps` | 3 | synthetic | same | Same, at 3.4 fps (the fake-device camera rate) |
| `c05-repaired-5fps` | 5 | synthetic | `TestTrackBufferLowFrameRateRetransmit` in-band and RTX cases | A repaired loss at 5 fps requests a key frame |
| `c09-mx-rev5b-2-drop1` | 9 | pcap-extract | a slice of a live camera track, one packet withheld | Push-lag window: the writer asks again when frames reach it 20 ms past the window |
| `c09-mx-rev5-1-residual` | 9 | pcap-extract | a live camera track, seq 13100 withheld | Of every packet withheld in turn while the stream flows, the one whose frames reach the writer latest: an accepted residual, pinned rather than 0 |
| `c10-two-losses-1500ms` | 10 | synthetic | generators | Two losses 1.5 s apart, beyond the 1 s loss-request limit |
| `c11-dups-30fps` | 11 | synthetic | a duplicate inside a frame still assembling, one after its frame left | Duplicates underflow `PacketsLost` |
| `c11-dup-held-700pps` | 11 | synthetic | `TestTrackBufferDropsDuplicateOfHeldPacketAtHighRate` | A duplicate of a held packet, 1050 seqs behind, at 700 pkt/s |
| `c12-lkprobe-rtxdup` | 12 | synthetic | LiveKit's RTX padding probe, at a frame boundary and mid-frame | A probe resends the last 6 packets over RTX |
| `c15-start-midframe` | 15 | synthetic | generators | A subscription that starts inside the first key frame |
| `c15-start-kfloss` | 15 | synthetic | generators | The first key frame loses a packet |
| `c15-start-blank-key` | 15 | synthetic | generators | A first key frame of 8x8, which the writer rejects but still counts PTS from: blocks play up to a fraction of a ms either side of their RTP time |
| `c17-eof-after-gap` | 17 | synthetic | generators | Eof right after a gap |
| `wrap-seq-ts-pic` | wrap | synthetic | generators | Wraps of seq, timestamp and picture ID, with a repair at seq 0 |
| `wrap-unrepaired-loss` | wrap | synthetic | `c03-d11-30fps` moved onto the seq wrap | An unrepaired mid-frame loss at seq 65535, revealed by seq 0: a gap tracker that takes the wrap for a jump back loses the gap |
| `wrap-dup-probe` | wrap | synthetic | `c12-lkprobe-rtxdup` moved onto the seq wrap | RTX probe copies of pre-wrap packets read after the wrap: a duplicate window that takes the wrap for a jump back lets them through |
| `c18-slow-mic-clock` | 18 | synthetic | generators, at two rates a production sender measured | A microphone whose media clock runs slow: contiguous timestamps read over more time than they cover, with sender reports that show it. RTP timestamps alone time the last frame 1.28 s early |
| `c18-delay-step` | 18 | synthetic | generators | A healthy microphone behind a 400 ms delay step: correcting by arrivals without the sender reports leaves the rest of the track 480 ms late |
| `c18-mic-clock-gap-at-start` | 18 | synthetic | generators, with reports every 400 ms | A microphone whose clock correction starts within `MediaSpanWindow`. The first gap must settle the start. With `MediaSpanAudioJumpStep` at 140 ms or more, the gap moves the start back 19 ms |
| `c24-blackout-9s-seq2160` | 24 | synthetic | generators | A 9 s mid-file blackout, 2160 seqs (< 3000); the frames read in the 700 ms after it are read 300 ms late. The jitter buffer holds and counts the loss, and the PTS must keep the 9.6 s gap |
| `c24-blackout-9s-seq3240` | 24 | synthetic | generators | The same blackout and late frames at 360 pkt/s, 3240 seqs (>= 3000): the jitter buffer's new-stream path |
| `c24-resume-4s` | 24 | synthetic | generators | A LiveKit pause and resume: seqs and picture IDs follow on, and only the timestamp, re-based to the wall clock, carries the 4 s. The frames read in the 700 ms after it are read 300 ms late |
| `c24-start-stall-2500ms` | 24 | synthetic | generators | Every read of the first 2.5 s held to 2.5 s: pins MediaSpanMaxBacklog (1 s), which leaves the start late by the stall less 1 s |
| `c24-mic-blackout-9s` | 24 | synthetic | generators | A 9 s mid-file blackout of a microphone, 450 seqs, and the 300 ms after it read in one burst: the PTS must keep the 9.02 s gap |
| `c24-mic-resume-4s` | 24 | synthetic | generators | A microphone that sends nothing for 4 s: seqs follow on, and only the timestamp carries the 4.02 s. The 300 ms after it is read in one burst. LiveKit's 1 s of silence at a mute is left out; `TestBrowserMidMeetingFilesKeepLipSync` records through it |
| `baseline-av` (`.video` + `.audio`) | baseline | synthetic | generators | The ordinary path |
| `h264-baseline` | h264 | synthetic | generators | The ordinary H.264 path: whole samples to the frames path, AVCC blocks in Matroska |
| `h264-layer-switch` | h264 | synthetic | LiveKit's simulcast switch (`Switch`) | A cut frame ahead of the next layer's key frame in one sample: the parse must go on past the lost unit |
| `h264-simulcast-orphan-sps` | h264 | synthetic | LiveKit's simulcast start (`Switch`) | The low layer's orphan SPS and PPS ahead of the high layer's key frame: size and CodecPrivate come from the key frame's own SPS |
| `h264-blank-close` | h264 | synthetic | LiveKit's downtrack close (`H264BlankClose`) | 2x2 blank key frames at the end, which the 16 px rule rejects |
| `h264-blank-close-midframe` | h264 | synthetic | LiveKit's downtrack close inside a frame (`H264BlankClose`) | A frame cut inside its FU-A and ended by a blank STAP-A at its timestamp: one access unit, dropped whole, then the blank frames |
| `h264-lost-stapa` | h264 | synthetic | generators | An IDR whose STAP-A of SPS and PPS is lost is no key frame |
| `h264-lost-first-slice` | h264 | synthetic | generators | A P frame released without its first slice, in a sample that does not follow |
| `h264-lost-fua-end` | h264 | synthetic | generators | A key frame that loses its last FU-A fragment: the requests end at the next key frame's SPS |
| `h264-mode0-slices` | h264 | synthetic | generators, packetization mode 0 | Key frames that start with a lone SPS: the track buffer's key frame hint must see it |
| `h264-padding-payload` | h264 | synthetic | LiveKit 1.13.5-1.13.9 (`Padding`) | Padding with a 255-byte payload between frames counts as padding by its bit, so the next frame follows |
| `h264-padding-empty` | h264 | synthetic | LiveKit outside 1.13.5-1.13.9 (`Padding`) | Padding with no payload between frames is a sample of its own, which the jitter buffer releases, so the next frame follows |
| `h264-c01-paced-6x45` | 1 | synthetic | `c01-paced-6x45` for H.264 | Same defect: at 200 ms, each key frame's STAP-A expires and the writer rejects its IDR |
| `h264-c01-trickle-11x50` | 1 | synthetic | `c01-trickle-11x50` for H.264 | Same defect |
| `h264-c03-d11-30fps` | 3 | synthetic | `c03-d11-30fps` for H.264 | Same defect, through the H.264 frames path |
| `h264-c11-dups-30fps` | 11 | synthetic | `c11-dups-30fps` for H.264 | Same defect |
| `h264-c12-lkprobe-rtxdup` | 12 | synthetic | `c12-lkprobe-rtxdup` for H.264 | Same defect |
| `h264-c15-start-midframe` | 15 | synthetic | `c15-start-midframe` for H.264 | Same defect; the writer asks for no key frame the track buffer's request already covers |
| `h264-c15-start-kfloss` | 15 | synthetic | `c15-start-kfloss` for H.264 | Same defect, with the same writer rule |
| `h264-c15-start-blank-key` | 15 | synthetic | `c15-start-blank-key` for H.264 | A first key frame of 8x8, which the 16 px rule rejects: the file stays 640x360 |
| `h264-c17-eof-after-gap` | 17 | synthetic | `c17-eof-after-gap` for H.264 | Same defect: the flush at EOF passes the held frames on as samples |
| `h264-c24-blackout-9s-seq2160` | 24 | synthetic | `c24-blackout-9s-seq2160` for H.264 | Same defect: the sample after the gap does not follow, and the PTS keeps the 9.6 s gap |
| `h264-c24-blackout-9s-seq3240` | 24 | synthetic | `c24-blackout-9s-seq3240` for H.264 | The jitter buffer's new-stream path with no picture ID: only the track buffer's follows flag shows the writer the gap |
| `h264-c24-resume-4s` | 24 | synthetic | `c24-resume-4s` for H.264 (`PauseH264`) | Same defect: the frame writer must keep the 4 s step |
| `h264-c24-start-stall-2500ms` | 24 | synthetic | `c24-start-stall-2500ms` for H.264 | Same defect |
| `h264-wrap-seq-ts` | wrap | synthetic | `wrap-seq-ts-pic` for H.264 | Same defects at the sequence wrap; the frame writer must take the ticks since the previous frame across the timestamp wrap in 32 bits |
| `vp9-baseline` | vp9 | synthetic | generators | The ordinary VP9 path: one block per picture, its frame unchanged |
| `vp9-svc-baseline` | vp9 | synthetic | generators, three spatial layers | A picture of several shown frames: one superframe that shows only the top layer's |
| `vp9-svc-start-no-base` | vp9 | synthetic | generators, three spatial layers | A start without the base layer: the writer drops the picture and asks for a key frame at once |
| `vp9-padding-empty` | vp9 | synthetic | `h264-padding-empty` for VP9 | Same defect |
| `vp9-padding-payload` | vp9 | synthetic | `h264-padding-payload` for VP9 | Same defect. The padding holds the next picture for 2 s: an accepted residual |
| `vp9-c03-d11-30fps` | 3 | synthetic | `c03-d11-30fps` for VP9, three spatial layers | Same defect, in one layer's packet: the rest of the picture is released alone, in a sample that does not follow. The requests end at the next key picture |
| `vp9-c11-dups-30fps` | 11 | synthetic | `c11-dups-30fps` for VP9 | Same defect |
| `vp9-c12-lkprobe-rtxdup` | 12 | synthetic | `c12-lkprobe-rtxdup` for VP9 | Same defect |
| `vp9-c15-start-midframe` | 15 | synthetic | `c15-start-midframe` for VP9, three spatial layers | Same defect, inside the base layer: its tail expires, and the writer gets the other two layers |
| `vp9-c15-start-kfloss` | 15 | synthetic | `c15-start-kfloss` for VP9, three spatial layers | Same defect, in the base layer |
| `vp9-c17-eof-after-gap` | 17 | synthetic | `c17-eof-after-gap` for VP9 | Same defect |
| `vp9-c24-blackout-9s-seq2160` | 24 | synthetic | `c24-blackout-9s-seq2160` for VP9 | Same defect |
| `vp9-c24-blackout-9s-seq3240` | 24 | synthetic | `c24-blackout-9s-seq3240` for VP9 | Same defect: only the track buffer's follows flag shows the writer the gap |
| `vp9-c24-resume-4s` | 24 | synthetic | `c24-resume-4s` for VP9 (`PauseVP9`) | Same defect |
| `vp9-c24-start-stall-2500ms` | 24 | synthetic | `c24-start-stall-2500ms` for VP9 | Same defect |
| `vp9-wrap-seq-ts` | wrap | synthetic | `wrap-seq-ts-pic` for VP9 | Same defects, but for the picture ID, which the recorder does not read |
| `vp9-chrome-svc-down` | vp9 | capture | Chrome, three spatial layers | A switch from layer 2 to layer 0 with no key picture: every picture is written |
| `vp9-chrome-svc-no-dd` | vp9 | capture | Chrome, two spatial layers, no dependency descriptor | The hidden frame of a picture that turns segmentation on |
| `vp9-chrome-no-marker` | vp9 | capture | Chrome, two spatial layers, the top one not forwarded | A picture without the marker is whole when the next one starts |
| `vp9-chrome-start-no-base` | vp9 | capture | Chrome, three spatial layers, no dependency descriptor | `vp9-svc-start-no-base` from a real session |
| `vp9-chrome-after-marker` | vp9 | capture | Chrome, three spatial layers, loss | What is left of a picture whose base layer is already written: dropped, and the writer asks for a key frame |
| `vp9-chrome-switch-cut` | vp9 | capture | Chrome, screen share, simulcast | A layer switch that cuts a key frame short, with a whole key picture after it: pictures are told apart by timestamp, not by picture ID |
| `vp9-chrome-key-pair` | vp9 | capture | Chrome, simulcast | Two key pictures one tick apart: both are written. They share a PTS: a residual |
| `vp9-chrome-screen-cut` | vp9 | capture | Chrome, screen share | A cut frame and a key picture in one sample: the key picture keeps its own time, and nothing is asked |
| `vp9-chrome-paced-key` | 1 | capture | Chrome, screen share | A key picture that takes 1.44 s to arrive is not a loss |
| `vp9-chrome-loss-holes` | vp9 | capture | Chrome, three spatial layers, loss, LiveKit 1.13.7 | Holes in the sequence numbers count as losses, up to the next key picture. They hide no lost picture: a residual |
| `vp9-chrome-loss-padding` | vp9 | capture | Chrome, three spatial layers, loss, LiveKit 1.13.10 | Padding read late still counts as padding: the picture after it follows |
| `av1-baseline` | av1 | synthetic | generators, three temporal layers | The ordinary AV1 path: one block per temporal unit, with the frame's data unchanged |
| `av1-svc-baseline` | av1 | synthetic | generators, three spatial layers in key units, and only the top one in the other units | A key unit of several shown frames: one block that holds them all, in a track of the top layer's size |
| `av1-padding-empty` | av1 | synthetic | `h264-padding-empty` for AV1 | Same defect |
| `av1-padding-payload` | av1 | synthetic | `h264-padding-payload` for AV1 | Same defect. Unlike in `vp9-padding-payload`, the padding holds back no unit: its first byte reads as an aggregation header with Z = 0, the start of a frame |
| `av1-c03-d11-30fps` | 3 | synthetic | `c03-d11-30fps` for AV1, three spatial layers in every unit | Same defect, in one layer's packet: the rest of the unit is released alone, in a sample that does not follow. The requests end at the next key unit |
| `av1-c11-dups-30fps` | 11 | synthetic | `c11-dups-30fps` for AV1 | Same defect |
| `av1-c12-lkprobe-rtxdup` | 12 | synthetic | `c12-lkprobe-rtxdup` for AV1 | Same defect |
| `av1-c15-start-midframe` | 15 | synthetic | `c15-start-midframe` for AV1, three spatial layers | Same defect, inside the base layer: its tail expires, and the writer gets the other two layers without a sequence header |
| `av1-c15-start-kfloss` | 15 | synthetic | `c15-start-kfloss` for AV1, three spatial layers | Same defect, in the base layer |
| `av1-c17-eof-after-gap` | 17 | synthetic | `c17-eof-after-gap` for AV1 | Same defect |
| `av1-c24-blackout-9s-seq2160` | 24 | synthetic | `c24-blackout-9s-seq2160` for AV1 | Same defect |
| `av1-c24-blackout-9s-seq3240` | 24 | synthetic | `c24-blackout-9s-seq3240` for AV1 | Same defect: only the track buffer's follows flag shows the writer the gap |
| `av1-c24-resume-4s` | 24 | synthetic | `c24-resume-4s` for AV1 (`PauseAV1`) | Same defect |
| `av1-c24-start-stall-2500ms` | 24 | synthetic | `c24-start-stall-2500ms` for AV1 | Same defect |
| `av1-wrap-seq-ts` | wrap | synthetic | `wrap-seq-ts-pic` for AV1 | Same defects, except the picture ID wrap: AV1 over RTP has no picture ID |
| `av1-layer-switch` | av1 | synthetic | LiveKit's simulcast switch (`Switch`) | A cut key unit ahead of the next layer's key unit in one sample: the recorder goes on past the cut unit, and reads the next one with its own sequence header |
| `av1-new-sequence-header` | av1 | synthetic | generators, three spatial layers | A larger picture size from a key unit on, with nothing lost: the frames are read with the new sequence header, and the track keeps the first size and CodecPrivate |
| `av1-lost-sequence-header` | av1 | synthetic | `av1-new-sequence-header` without its key unit 30 | An inter frame that states its size after a loss: the recorder does not read it with the sequence header from before the loss |
| `av1-svc-missing-top` | av1 | synthetic | generators, two spatial layers, the lower one sent | BBB's medium camera: the units lack the top layer that the sequence header names, and the track still has its size |
| `av1-lost-key-start` | av1 | synthetic | generators, three spatial layers | A key unit that loses its sequence header and its base layer: the other two layers are no key unit |
| `av1-lost-fragment-end` | av1 | synthetic | `h264-lost-fua-end` for AV1 | A key unit that loses its last fragment: its start does not end the requests, the next key unit does |
| `av1-c15-start-small-key` | 15 | synthetic | `c15-start-blank-key` for AV1 | A first key unit of 8x8, which the 16 px rule refuses: the file stays 640x360 |
| `av1-hidden-frames` | av1 | synthetic | generators, libaom's alternate reference frames | Units with a hidden frame, and units that only show it again: one block each |
| `av1-tile-groups` | av1 | synthetic | generators, 60 tile groups per frame | Units of many OBUs: one block with all of them |
| `av1-w0-obu-size` | av1 | synthetic | generators, W = 0 and `obu_size` everywhere | OBU elements that all have a length, and OBUs that keep `obu_size`. The track buffer does not recognize such a key unit, so after a gap it keeps asking for key frames past it: a residual |
| `av1-chrome-screen-start` | av1 | capture | Chrome, screen share, simulcast, LiveKit 1.13.7 | Padding with a payload ahead of the first media packet, then a layer switch that cuts the first key unit: the next key unit starts the file |
| `av1-chrome-switch-cut` | av1 | capture | Chrome, simulcast | `av1-layer-switch` from a real session |
| `av1-chrome-key-pair` | av1 | capture | Chrome, simulcast | Two key units two ticks apart: both are written. They share a PTS: a residual |
| `av1-chrome-screen-cut` | av1 | capture | Chrome, screen share | A cut delta unit and a key unit in one sample: the key unit keeps its own time, and nothing is asked |
| `av1-chrome-paced-key` | 1 | capture | Chrome, screen share | A key unit that takes 1.97 s to arrive is not a loss. The track buffer still asks for a key frame once, when it drops the unit with no end before it: a residual |
| `av1-chrome-screen-resize` | av1 | capture | Chrome, screen share | A picture that grows: the key unit at the new size is written with its own sequence header, and the track keeps the first size |
| `av1-chrome-svc-step-down` | av1 | capture | Chrome, three spatial layers, the top one not forwarded | Units without the top layer, with frames that take their size from a reference |
| `av1-chrome-svc-no-dd` | av1 | capture | Chrome, three spatial layers, no dependency descriptor | Units of three shown frames, one per layer: one block each |

## Expect v1

`TestCorpusReplay` (`corpus_replay_test.go`) replays every expect file, and fails if a trace is not listed by exactly one. Unknown fields fail the load. Every check is optional: `bufferRequests`, `bufferRequestsMs`, `writerRequests`, `firstRequestMinMs`, `firstRequestMaxMs`, `written`, `packetsWritten`, `packetsLostMax`, `packetsLostMin`, `discardedFrames`, `webm` and `mediaStartUs`. The required fields are:

- `v`: 1;
- `class`;
- `intent`: what the seed checks and its RED;
- `traces`: the files replayed together into one WebM.

**Conventions:**
- **Requests** are counted where they are made:
  - `bufferRequests` at the track buffer's `onLoss`;
  - `writerRequests` at the writer's own requester.
- **`firstRequest*Ms`** are inclusive, in ms on the trace's `atUs` timeline, over requests of both origins.
- **`bufferRequestsMs`** gives one inclusive window per track-buffer request, in order; the count must match.
- **`written`** counts the video plus audio frames the writer wrote.
- **`packetsWritten`** counts the packets the track buffers released to the writer. Where set, it is pinned exactly.
- **`packetsLostMax`** bounds the jitter buffers' `PacketsLost`, summed over the tracks. **`packetsLostMin`** bounds it from below, for a seed that needs a loss counted.
- **`discardedFrames`** pins the video frames the recorder discards, by reason, as its stats count them. An empty object asks for none. A delta frame dropped while the writer waits for a key frame is not one of them.
- **`webm`** checks the file read back with `oracle.SummarizeWebM`. Key frames are counted by the VP8 payload bit, by an H.264 IDR slice, or by a VP9 or AV1 block's first frame. A missing file fails every `webm` check: nothing written leaves none.
- **`audioClockSync`**, optional, replays with `livekit.audioClockSync` on. A seed without it replays with the setting off, whatever the recorder's default.
- **`webm.maxAudioLagMs`** and **`webm.maxFinalAudioLagMs`** bound, by magnitude, how far each Opus frame plays from where it was read, and the last frame (`oracle.TimelineLag`). A frame read late in a burst after a stall is placed by the frames after it. They need exactly one Opus trace and one block per frame read.
- **`webm.videoDropped`** bounds the video frames read but not written. A timestamp read only with padding or an empty payload is no frame, nor is an H.264 timestamp read with no slice data, such as parameter sets alone. **`webm.audioMaxGapMs`** is an inclusive window on the Opus track's `MaxGapMs`. **`webm.videoSize`** pins the video track entry's `[width, height]`.
- **Every seed:** the file must hold as many blocks per track as the writer counted frames, so a frame the writer counts but loses fails without a check of its own.
- **Every VP8 seed:** a block has the key flag exactly when its VP8 frame tag marks a key frame. Replay tags each frame's first packet, and its copies, with "BBBF" and the frame's RTP timestamp (`corpus.TagFrame`). A first packet needs 11 bytes past the VP8 descriptor for a delta frame's tag, and 18 for a key frame's. A shorter one grows to fit if it holds the 10 bytes the writer reads of a frame. With one VP8 trace, each block must name a frame read, in increasing order (`oracle.VideoPlacement`). A delta block must name the frame read right after the previous block's, with every sequence number between them read: a delta frame after a frame lost whole cannot be decoded, and a lost padding packet counts as one. A block's timeline error is its PTS since the first block, less its RTP time since that block's. The errors must lie within 1.01 ms of each other, plus 1 ns per block: the writer truncates each frame duration to whole ns before it adds them up. The writer floors each PTS to ms, counting from the first key frame it sees, and it may reject that frame (`c15-start-blank-key`). So the first block's PTS can be off its RTP time too, and the errors fall either side of 0.
- **Every H.264 seed:**
  - Replay records it into Matroska, `replay.mkv`, and sets the codec through `acceptCodec`, as `onTrackSubscribed` does. The read loop passes whole jitter-buffer samples to the writer.
  - The file must pass `oracle.CheckH264`. Its CodecPrivate is an avcC record, and its blocks are 4-byte length-prefixed NAL units. The key flag marks exactly the blocks with an IDR, each key block carries an SPS and a PPS, and the first block is a key block. The first key block's SPS and PPS are the ones CodecPrivate holds.
  - Replay tags the packet that starts each frame's first slice, the one with `first_mb_in_slice` 0, and its copies. The tag goes 8 bytes past its NAL unit or FU-A header (`corpus.TagH264Frame`), and a shorter packet grows to fit. A slice in a STAP-A takes the tag in place, since a STAP-A cannot grow. A later slice, or a STAP-A slice too short for the tag, is never tagged. So a written frame that lost its first slice, or a blank frame, fails the placement.
  - Its blocks are placed, and its timeline errors bounded, as a VP8 seed's.
  - Each tagged block must hold the NAL units of its frame, rebuilt from the payloads as read, filled and tagged: 4-byte lengths, no AUD or filler (`oracle.CheckH264Blocks`). A block fails too when its frame was not read whole: a sequence number missing, an FU-A not ended, or no marker.
- **Every VP9 seed:**
  - Replay records it into WebM, through the same read loop and frame writer as an H.264 seed.
  - The file must pass `oracle.CheckVP9`. Each block is one frame, or a superframe of several, and shows one. The key flag marks exactly the blocks whose first frame is a key frame, and the first block is one of them. The track's size is the first key block's.
  - Replay tags the packet that starts each frame, and its copies, right after the frame's uncompressed header (`corpus.TagVP9Frame`).
  - Its blocks are placed, and its timeline errors bounded, as a VP8 seed's. All the frames of a picture count as one.
  - Each block must hold the frames of its picture as read, filled and tagged, with each shown frame hidden if a later one is shown (`oracle.CheckVP9Blocks`). A block fails too when its picture was not read whole: a sequence number or a layer missing, or a frame without its start or end.
- **Every AV1 seed:**
  - Replay records it into WebM, through the same read loop and frame writer as an H.264 seed.
  - The file must pass `oracle.CheckAV1`. Each block is one temporal unit, and each of its OBUs has `obu_size`. The key flag marks exactly the blocks that have a sequence header and then, as the first frame, a shown key frame of temporal layer 0. The first block is one of them. The track's size is the maximum frame size in the first key block's sequence header, and CodecPrivate holds that header.
  - Replay tags each frame and frame header OBU, and its copies, 32 bytes into its payload (`corpus.TagAV1Frame`). An OBU too short for the tag stays as it is, such as the `show_existing_frame` header of a real encoder. A block with no tag fails the placement.
  - Its blocks are placed, and its timeline errors bounded, as a VP8 seed's. All the frames of a unit count as one.
  - Each block must hold the OBUs of its unit as read, filled and tagged, less those the recorder drops, such as temporal delimiters and padding (`oracle.CheckAV1Blocks`). A block fails too when its unit was not read whole: a sequence number missing, an OBU without its start or end, or no marker.
  - A marker inside a unit breaks these checks: the writer writes a block for each part. `TestReplayAV1UnitSplitByAMarker` covers it without a seed.
- **Every single-track seed:** the media span must last the file's media and its last frame within 2 ms, and start within 1 ms of its ideal start (`mediaspan_replay_test.go`). The last frame lasts the PTS step before it, at most 1 s for video and 120 ms for Opus, as the recorder caps it. For video the ideal start is the latest start that plays no written frame after its read: the least delayed frame's read, less its PTS since the first block. For Opus it is the first frame's read, less the lag oracle's backlog.
- **`mediaStartUs`**, in µs on the trace's `atUs` timeline, replaces either for a seed whose start is not there, or whose oracle cannot place it.
- **`residuals`** is a list of notes, one per check pinned away from its ideal value: what the ideal is, and why the pin differs.

## Determinism

The replay goes through the real `readTrack` with a fake track source, inside a `testing/synctest` bubble. A jitter buffer timer that fires at the instant of a read runs before it, and 20 runs (`-count=20`) give identical results for every seed.

## Closed loop

The keyframe loop needs a publisher that answers requests, which a fixed trace cannot do. `TestKeyframeLoopDoesNotPersist` models it in Go:
- a camera at F fps, running for 20 s, with one frame about 3 s in missing a packet that is never repaired;
- each request that reaches the publisher is answered 120 ms later with a key frame of 16 packets;
- a FIFO pacer spreads that key frame over S ms, within the 480-664 ms of the live mixed flow.

| Case | 2 s (production) | 200 ms |
|---|---|---|
| 3.4 fps, 6-packet deltas, S = 664 ms, frame 10 lost | 1 buffer request, 588 ms after the loss; 1 key frame; 65/68 frames | 17 requests up to 19.6 s; 16 key frames; 10 frames |
| 15 fps, 3-packet deltas, S = 480 ms, frame 45 lost | 1 buffer request, 200 ms after the loss; 1 key frame; 295/300 frames | 13 + 13 requests up to 19.9 s; 25 key frames; 45 frames |

The test requires exactly 1 request, within `lossKeyframeInterval` of the loss, and 1 answering key frame. It also requires at least 65 or 295 frames written. A loop that persists asks again every `lossKeyframeInterval`, so it fails the count. It also writes nothing after the loss, so it fails the frame bound as well.

## pcap-extract details

The pcaps and the extractor that read them are not in this repository. The read schedules extracted from them are, in `internal/corpus/seedgen/schedules/`:
- **Per packet:** seq, RTP timestamp, marker, padding bit, payload type, the estimated `plen` and the capture time.
- **`mx-rev5b-2-drop1.json`:** the slice of `mx-rev5b-2` that `c09-mx-rev5b-2-drop1` starts from, and the seq it withholds.

`seedgen` turns a schedule into a trace that carries header fields and capture times only:
- **Times:** capture time is used as read time.
- **Payload:** S is set on the lowest seq of each RTP timestamp, and every frame gets a picture ID.
- **Key frames:** the first frame of the trace, and every frame of 10 or more packets.
  - The captures' delta frames have 6-8 packets and their key frames 11-21.
  - The rule matches the frame list a subscriber decoded from the same runs.
- **Blank frames:** LiveKit's close-out blank frames are synthesized as 8x8 key frames.
- **`plen`:** estimated as the wire length minus the RTP header and a 16-byte SRTP tag.
- **Padding:** padding-only probes are recorded with `plen` 0.
