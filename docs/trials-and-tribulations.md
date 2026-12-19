# Trials and tribulations

Recording scenarios that are hard to get right: senders and networks that
misbehave, and edge cases the code handles on purpose. Read a scenario when a
recording comes out wrong, or before you change the code that handles it.

Each scenario is one section with the same four parts: what goes wrong, what
the recorder does, where to look, and known limits. A new scenario gets its
own section with the same parts.

## Audio clock drift (LiveKit microphones)

### What goes wrong

Some senders lose captured audio in bursts, before they encode it. Their RTP
timestamps count only the samples they kept, so their media clock runs slower
than the wall clock. A microphone recording timed by those timestamps alone is
shorter than the time it covered, and plays ahead of the video by the
difference.

### What the recorder does

The recorder measures each microphone's media clock against the packets'
arrival and against the sender reports LiveKit forwards. With
`livekit.audioClockSync: true` (the default), it moves the timestamps
forward by the media time lost. Each time the track falls 40 ms behind, it
inserts one gap, a multiple of 120 ms long. Playback fills a gap that long
with silence, without stretching the audio around it.

- A gap is inserted only when the sender reports show the loss, so a network
  delay alone does not add one, except in the cases under Known limits.
- When the publisher mutes and unmutes, LiveKit moves the downtrack's audio
  timestamps forward to the wall clock. The recorder then gives back the gaps
  that this jump already covers.
- Only LiveKit microphones are corrected. Screen-share audio and the mediasoup
  adapter keep the sender's timestamps.

### Where to look

- **Log:** `Audio media clock behind the wall clock: inserting timestamp gaps`
  at the first gap of a track, and `Audio timestamps jumped ahead of their
  arrival: LiveKit moved them to the wall clock` at its first realignment. The
  `Track recording stopped` line of a microphone carries the stats file's
  fields below, under the same names.
- **Drift the recording kept**, two estimates:
  - By the packets' arrival: `lagMs` at the end, after the gaps. At 200 ms or
    more, the log warns `Microphone ended behind the wall clock by its
    packets' arrival`. A network delay that grew near the end adds to it.
  - By the sender reports:
    `-reportedDriftMs - realignedMs - insertedGapMs + givenBackMs`. A network
    delay does not change it, but it misses media lost after the newest
    report.
- **Stats file** (`recorder.writeStatsFile`), under
  `captureStats.tracks.MICROPHONE.mediaClock`:
  - `rateRatio`: media time over arrival time, below 1 for a slow sender
    (`rtpDurationMs` less `realignedMs`, over `arrivalDurationMs`).
  - `reportedDriftMs`: the sender's media time less its wall time, by its
    sender reports; negative when slow, as LiveKit's `driftMs`.
  - `insertedGaps` and `insertedGapMs`: the gaps inserted.
  - `realignments` and `realignedMs`: how many times LiveKit moved the
    timestamps to the wall clock, and by how much. A realignment is a jump
    ahead of the arrivals that the next sender reports confirm. `rateRatio`
    and `reportedDriftMs` leave the realignments out, so they show the
    sender's own clock.
  - `givenBackMs`: the gaps given back where the timestamps jumped ahead of
    their arrival.
  - `lagMs` and `maxLagMs`: how far behind the wall clock the track is after
    its gaps, positive when behind. They come from the packets' arrival, so a
    network delay that grows adds to them.
  - `senderReports`: the sender reports used. `senderReportsIgnored`: those
    repeated or outside the stream's timestamps. `senderClockSteps`: those
    whose NTP or RTP time stepped; they add no loss.
- **Metrics:** `recorder_media_clock_rate_ratio` and
  `recorder_media_clock_end_lag_seconds` (what was left at the end, by the
  packets' arrival) observe each track of 10 s or more.
  `recorder_media_clock_inserted_gaps_total` and
  `recorder_media_clock_inserted_gap_seconds_total` count the gaps of every
  track.
- **Trace capture** (`livekit.traceCapture`): the sender reports appear as
  `sr` records next to the packets. The packets keep the sender's own
  timestamps, without the inserted gaps.
- **livekit-server:** `received sender report, clock skew against media path`
  names the publisher once its drift passes 5 s. Its `packetDrift.clockRate`
  over the codec rate is the rate ratio, and `ntpReportDrift.driftMs` is the
  drift. Both count from the publication's start, not the recording's.
- **Code and tests:** `MediaClock` (`internal/webrtc/utils/mediaclock.go`)
  holds the correction, and the LiveKit read loop applies it before the
  jitter buffer. The replay corpus seeds `c18-slow-mic-clock` and
  `c18-delay-step` replay a slow microphone and a healthy one behind a delay
  step. `c18-mic-clock-gap-at-start` replays a correction in a microphone's
  first 2 s, while its start can still move. `TestSlowMicClockKeepsWallClock`
  (`tests/e2e`) covers a slow microphone end to end.

### Known limits

- **Delay before a correction.** A burst is corrected only once a sender
  report shows it. Until then, the audio plays early by the media lost since
  the previous report: up to about 300 ms at 4.5 %, with Chrome's reports
  about 5 s apart and LiveKit forwarding them every 3 s. The loss before the
  first report waits longer: it is corrected only once the reports span 5 s
  and show its rate. If they show no loss in their first 30 s, it is never
  corrected. With Chrome losing 4.5 %, the start of a recording played up to
  0.7 s early.
- **Network delay rising after a burst.** For up to 11 s after the sender
  reports last show the loss growing, the recorder still allows gaps at about
  the burst's rate. A network delay that rises in that window adds gaps that
  stay. The extra gaps total at most the burst's rate times 11 s: about 0.5 s
  at 4.5 %. In tests, a 400 ms rise added up to 0.36 s at 4.5 % and 0.24 s at
  2 %, and a rise 12 s after the burst ended still added one or two gaps.
- **Noisy sender reports.** Reports whose RTP times are off by 15 ms or more,
  with a network delay rise of 150 ms, can give a healthy sender one 120 ms
  gap. It did not happen at 10 ms or less, nor with Chrome in tests.
- **Timestamps that jump back.** After a backward jump of more than 10 s, a
  late packet from before the jump reads as a forward jump and gives back all
  the gaps inserted so far. LiveKit keeps a downtrack's audio timestamps from
  going back, and the WebM writer skips any frame that would.
- **A sender whose clock runs fast.** It is only measured. Correcting it would
  mean dropping frames.
- **Realignment counts.** `realignments` and `realignedMs` can be off, and with
  them `rateRatio` and `reportedDriftMs`; no correction reads them. A
  realignment goes uncounted before the first sender report, after the last,
  or when the sender loses at least three quarters as much in the same report
  interval. With a sender clock 2 % fast, a network delay that drops during
  silence can count as a realignment: up to 400 ms with reports 5 s apart.

## H.264 video (LiveKit)

### What goes wrong

An H.264 frame usually spans several RTP packets: one NAL unit split into
FU-A fragments, or several NAL units packed into one STAP-A. A frame missing
any packet cannot be decoded, and neither can the frames after it until the
next IDR. A key frame also needs its own SPS and PPS: an IDR decoded with
older parameter sets shows garbage after a resolution change.

LiveKit adds cases of its own:

- **Simulcast layer switch.** The old layer's last frame can be cut short,
  and arrive in the same jitter-buffer sample as the new layer's key frame.
  An SPS of one layer can also arrive without its IDR.
- **Blank frames.** LiveKit can send 2x2 key frames, for example when a
  downtrack closes. They are valid H.264, but would set a 2x2 track size.
- **Padding.** LiveKit 1.13.5-1.13.9 sends padding with a 255-byte payload,
  which looks like media unless the padding bit is checked.
- **Backup codec.** A publisher can list VP8 as a backup for H.264. LiveKit
  may send either one, and can switch to the other mid-session.

Browsers add a case too. Chrome sends a screen in H.264 up to Level 5.2:
36864 macroblocks (4096x2304) and 8688 pixels per side. It sends a larger
screen as VP8, which the default VP8 assembler writes up to 8192 pixels per
side. A screen 8193 to 8688 pixels wide or high within Level 5.2, such as
8400x1050, goes as H.264, fails the SPS check and is not written.

### What the recorder does

- **Whole frames.** The track buffer releases H.264 as whole samples, not
  packets. A sample is marked `follows` when no packet was lost since the
  previous one, and every packet between them was padding or empty. A sample
  that does not follow, or a frame broken inside a sample, stops writing
  until the next key frame. The recorder then requests one, at most once a
  second, and not while one is due.
- **Broken frames inside a sample.** Parsing goes on past a broken frame, so
  a key frame later in the same sample, as after a layer switch, is written.
- **Key frames.** A key frame is an IDR with an SPS and a PPS in the same
  frame, at least 16x16, whose SPS passes the check below. Blank frames and
  an IDR whose parameter sets were lost are not key frames.
- **SPS check.** Every SPS written, key frame or not, is 4:2:0 8-bit, as
  browsers send for cameras and screen shares. Its coded size, before
  cropping, is at most 8192 per side and 139264 macroblocks (H.264 Level
  6.2, about 8192x4352). A delta frame whose SPS fails is dropped like a
  broken frame.
- **File and track header.** The file is Matroska (`.mkv`) when a requested
  publication lists H.264, primary or backup. The track's size and
  `CodecPrivate` come from the first key frame's own SPS and PPS. Every key
  frame keeps its SPS and PPS in band, so later sizes still decode.
- **Codec changes.** At a codec regression, LiveKit closes the recorder's
  subscription and subscribes the track again in the new codec. The first
  reader's end stops the session as `closed`; the new subscription is not
  recorded. A codec change in place, which LiveKit does not make for a Go SDK
  subscriber, would end the reader the same way. The README's protocol
  section says what a requester does next.
- **Timestamps.** The presentation time counts the RTP ticks since the first
  key frame. A delta frame whose timestamp goes back is skipped, and so are
  the frames after it until a key frame. A key frame behind the last frame
  written starts a new timestamp base. It is placed after that frame by the
  time between their arrivals, and at least 1 ms after it. A jump of 2^31 to
  2^32 ticks (6.6 to 13.3 h), such as a long mute, reads as a step back.

### Where to look

- **Log:** `First video/h264 key frame: timestamp=..., WxH` once per
  recording. `Discarding malformed video/h264 frame` names the broken packets
  and why, and `Discarding invalid video/h264 frame` a key frame or delta
  frame refused for its parameter sets.
  `Discarding video/h264 frame: ...`, at debug level, names the others.
- **Warnings:** those two, `Skipping video frame whose timestamp goes back`,
  `Video timestamps restart at a key frame`, `Duplicate frame detected` and
  `Discarding video/h264 frame of N bytes: the limit is M` are logged at warn
  level once per kind per recording. Later ones are at debug level. A
  simulcast switch up can log `Duplicate frame detected` once; it is routine.
- **Codec changes:** at a regression, the reader logs `video/H264 track=...
  stopped` and LiveKit logs `renegotiate new codec`. `Not recording track ...
  subscribed again with ...` marks a new subscription in another codec, and
  `Track ... changed codec from ... to ...` a change in place. At a
  regression, LiveKit can send a few packets of the backup VP8 under H.264's
  payload type before it closes the subscription. A malformed H.264 frame
  logged right before the track stops is those packets, not a broken
  publisher.
- **Stats file:** the camera's `mimeType` names the codec written,
  `keyframeCount` the key frames seen and `pliRequests` the key-frame
  requests sent. For H.264, `totalSamples` counts every frame, written or
  not, except broken frames, IDRs that are not key frames and delta frames
  whose SPS fails the check. H.264 sample durations are RTP intervals. With
  VP8's default assembler, they are the time each frame took to arrive.
- **Metrics:** the `mime` label is the publication's MIME type, also for a
  camera that LiveKit sends in its backup codec. On `recorder_active_tracks`
  it is the codec LiveKit sends.
- **Discarded frames:** the stats file's `discardedFrames` and
  `recorder_discarded_frames_total` count the video frames discarded, by
  `reason`. `routine` covers LiveKit's blank key frames, frames cut at a
  layer switch or a pause, and padding. The log shows routine discards at
  debug level only. A `malformed` or `invalid` frame's log message has that
  word, and a `too_large` frame's message gives the size limit.
- **Not counted:** frames dropped for lost packets, frames skipped until the
  next key frame, and VP8 frames when `recorder.useCustomSampler` is off. The
  end of an H.264 key frame, VP9 picture or AV1 temporal unit that lost its
  first packets can count, as `routine`. A VP8 packet the default assembler
  cannot read is not counted while the recording waits for a key frame.
- **Counted once:** lost units next to each other in one sample. These are
  H.264 units that are malformed, cut or hit by a sequence gap, and VP9
  pictures that are malformed, cut or refused. For AV1, they are units
  dropped while their RTP packets are read. An AV1 unit refused later, for its
  headers or frames, counts on its own.
- **Replay corpus:** the `h264-*` seeds in
  `internal/webrtc/livekit/testdata/corpus/README.md`. `h264-layer-switch`,
  `h264-simulcast-orphan-sps`, `h264-blank-close`,
  `h264-blank-close-midframe`, `h264-lost-stapa`, `h264-padding-payload` and
  `h264-padding-empty` cover the cases above. The `h264-c*` seeds and
  `h264-wrap-seq-ts` are twins of VP8 seeds, which that README's Source
  column names.
- **E2E:** `TestH264UnrepairedLossRequestsKeyframe`, `TestH264ClipDecodes`
  (an x264 clip decoded by ffmpeg) and `TestBrowserH264Camera` in
  `tests/e2e`.
- **E2E by case:** `TestH264SimulcastMediaTimestampsPlaceEachFrame` covers
  layer switches between frames, `TestH264UnpublishWritesNoBlankFrames`
  blank frames (on LiveKit before 1.14) and
  `TestH264CodecRegressionStopsAsClosed` a codec regression.
  `TestBrowserH264CameraDecodesAcrossALayerSwitch` decodes a browser's camera
  across layer switches.
  `TestBrowserVP8CameraWithH264Backup` records a VP8 camera with an H.264
  backup. `TestBrowserH264ScreenShare` covers the large key frames of a
  screen share.
- **Code:** `h264.go`, `h264_sps.go` and `frames.go` in
  `internal/webrtc/recorder`, and `trackbuffer.go` in
  `internal/webrtc/livekit`.

### Known limits

- **File name.** An H.264 recording ends in `.mkv`, whatever name the
  requester sent. A requester that writes the `.webm` name it sent into the
  recording events leaves the camera out of the published recording. The
  `.mkv` stays in the raw archive.
- **Parameter sets.** An IDR without its own SPS and PPS is not a key frame,
  and writing waits for an IDR with them. LiveKit itself does not start
  forwarding a sender whose key frames lack an SPS.
- **Track size.** The track header keeps the first key frame's size, which
  is often a reduced one: Chrome can start a 1280x720 camera at 320x180. A
  player that reads only the header reports that size.
- **Backup codec.** `startRecordingResponse` names the primary codec. When
  LiveKit sends the backup codec, the stats file, `recorder_active_tracks`
  and the log name it.
- **Packetization.** Modes 0 and 1 are recorded. Mode 2 (STAP-B, MTAP, FU-B)
  is refused as malformed; WebRTC senders do not use it.
- **Frame reordering.** The recorder writes frames in the order they were sent.
  Browsers never send reordered frames: their WebRTC H.264 encoders write no
  B-frames. A non-browser publisher that sends B-frames with timestamps that
  go back gets only the frames from each key frame to the first one that goes
  back. B-frames with rising timestamps are written in decode order with
  those timestamps.
- **VP8 timestamps that go back.** The VP8 writer reads a timestamp step
  back as a jump of about 13 h forward. The rest of the file then starts 13 h
  later. Browsers do not step back; other publishers can.
- **mediasoup.** Only the LiveKit adapter records H.264.

## VP9 video (LiveKit)

### What goes wrong

A VP9 picture is usually one frame. With scalable video coding (SVC), it is
one frame per spatial layer: the same image at growing sizes. A layer can be
coded from the one below.

Each frame's header says to show it (`show_frame`). So a file that holds the
frames as they arrive plays every layer as a picture of its own, at alternating
sizes.

As with an H.264 frame, a picture with a packet missing breaks the pictures
after it, until the next key picture: one whose first frame is a key frame.

LiveKit adds cases of its own:

- **The layers sent.** LiveKit forwards the layers up to the one it picked for
  the subscriber. In Chrome's SVC, an upper layer needs the lower ones in key
  pictures only. Chrome says so in the dependency descriptor, an RTP header
  extension, so in other pictures LiveKit forwards only the layer it picked.
  Without the descriptor, it forwards every layer up to that one in all
  pictures.
- **No base layer.** Without the dependency descriptor, a recording's first
  picture can lack its lowest layer, and cannot be decoded.
- **No marker.** Without the dependency descriptor, the last packet of a
  picture can lack the marker bit when LiveKit drops the top layer. The
  jitter buffer then puts that picture and the next in one sample.
- **Early marker.** With the dependency descriptor, when the publisher adds a
  layer back, LiveKit can set the marker bit inside a key picture, after its
  lowest layer. The other layers are then in the next sample, and are lost.
  The recorder waits for another key picture.
- **Cut frames.** As in H.264, a layer switch can put a frame cut short and a
  key picture in one sample. A screen share can do so with no switch.

### What the recorder does

Sample loss, key-frame requests, codec changes and timestamps work as for
[H.264](#h264-video-livekit). Where that section says frame, read picture.

- **Pictures.** A sample is split into pictures by RTP timestamp, and each
  picture into frames by its payload descriptors. A picture that lacks a part
  is lost. Parsing goes on after it, so a key picture later in the same sample
  is written.
- **One block per picture.** A picture of one frame is written as it came. One
  of several frames becomes a superframe, with an index that gives their
  sizes. Only the last shown frame, the top layer, stays shown. The recorder
  clears `show_frame` in the headers of those before it.
- **Safe to hide.** A VP9 frame can reuse the motion vectors of the frame
  before it, but only if that frame is shown. Hiding it could then change how
  the next one decodes. So a frame is hidden only if it is a key frame, or if
  the next one has another size, is error-resilient or is intra-coded. Chrome's
  SVC frames are all error-resilient.
- **Refused pictures.** A picture counts as lost if it shows no frame, has more
  than 8 frames, or must hide a frame that cannot be hidden. The same goes for
  a picture with a frame:
  - of a profile other than 0 (4:2:0, 8-bit);
  - under 16 or over 16384 pixels per side, or over 35651584 pixels in all,
    the most that VP9 Level 6.2 allows;
  - that already ends in a superframe index.
- **File and track header.** The file is WebM, or Matroska if the session
  needs it for H.264. The track's size is the first key picture's, at its top
  layer. There is no `CodecPrivate`.

### Where to look

- **Log:** `First video/vp9 key frame: timestamp=..., WxH` once per recording.
  `Discarding malformed video/vp9 frame` is a picture the recorder cannot
  read, and `Discarding invalid video/vp9 frame` a refused one.
  `Discarding video/vp9 frame: ...`, at debug level, is a cut picture or one
  with no base layer.
- **Stats file, metrics and discarded frames:** as for H.264. A picture counts
  as one frame.
- **Replay corpus:** the `vp9-*` seeds in
  `internal/webrtc/livekit/testdata/corpus/README.md`. The `vp9-chrome-*` ones
  are cut from real sessions and cover the cases above.
- **E2E:** the `TestVP9*` and `TestBrowserVP9*` scenarios in `tests/e2e`. The
  first use a Go publisher, with one frame per picture. `TestBrowserVP9Camera`
  records Chrome's SVC.
- **Code:** `vp9.go`, `vp9_header.go`, `vp9_superframe.go` and `frames.go` in
  `internal/webrtc/recorder`.

### Known limits

- **Publish options.** Without `scalabilityMode: 'L1T3'`, cameras are recorded
  small, and screen shares at a low frame rate. See "Codecs and file formats"
  in the README.
- **SVC and packet loss.** When an SVC publisher loses packets, LiveKit 1.13.7
  leaves holes in the sequence numbers that nothing fills. At each one, the
  recorder skips pictures until the next key picture: with 3 % loss, a test
  kept 281 of 1193 pictures. LiveKit 1.13.10 fills the holes with padding, and
  the same test kept 1192.
- **SVC and a short mute.** After a camera mute of up to about 2 s, LiveKit
  can resume with pictures whose references it did not send. The recorder
  writes them, so the video can be damaged, usually for about 0.1 s.
- **Publisher outages.** When a publisher's network stops for about a second or
  more, some LiveKit versions, such as 1.13.10, send padding in place of
  pictures that arrive late. The pictures after it are damaged until the next
  key picture. VP8 has this limit too.
- **Sizes taken from earlier pictures.** A frame may state no size, and take an
  earlier frame's. The recorder keeps nothing between samples, so it does not
  know that size, and cannot hide such a frame. A picture that needs it hidden
  is refused.

  Chrome sends such frames in modes with several spatial layers and one temporal
  layer, which BBB does not use. In `L2T1` and `L3T1`, only the key pictures are
  recorded, about one a second.
- **Safari.** The versions that publish VP9 send SVC without the dependency
  descriptor, and are untested.
- **A picture in two samples.** Without the dependency descriptor, packet loss
  where LiveKit drops a layer can split a picture's layers between two
  samples. If both can be written, the file has two blocks with the same
  timestamp, and the picture shows twice.
- **Two key pictures one RTP tick apart.** LiveKit can send them at a simulcast
  layer switch. Both are written, with the same timestamp in the file.
- **mediasoup.** Only the LiveKit adapter records VP9.

## AV1 video (LiveKit)

### What goes wrong

AV1 groups the frames of one moment in a temporal unit. With SVC, a unit holds
one frame per spatial layer. A unit can also hold a hidden frame, which a later
unit shows with no new image data (`show_existing_frame`).

A unit is a list of OBUs (open bitstream units): sequence headers, frames and a
few others. RTP packets usually leave out the size of each OBU, and a large OBU
is split over several packets. The last packet of a unit has the marker bit set.
A file needs the OBUs whole, each with its size.

After a missing packet, the pictures are broken until the next key unit. A key
unit starts with a sequence header and a key frame.

LiveKit and Chrome add cases of their own:

- **The layers sent.** LiveKit picks a size for each subscriber. With the
  dependency descriptor (see [VP9](#vp9-video-livekit)), it forwards only the
  layers needed for that size. Without it, it forwards every layer.
- **A missing top layer.** The sequence header lists every spatial layer the
  camera may send. Chrome stops sending the largest ones at a low bitrate, and
  LiveKit can forward a smaller one.
- **New sequence headers.** Each simulcast layer of a camera has its own
  sequence header, with its own size. A layer switch or a resized screen share
  changes the header in the middle of a recording.
- **Cut units.** At a layer switch, the jitter buffer can release an incomplete
  unit and a key unit together, in one sample (the packets it releases at once).
  A screen share can do so with no switch. No packet looks lost. The only sign
  is that the first unit has no marker bit, or ends inside an OBU.

### What the recorder does

Sample loss, broken frames inside a sample, key-frame requests, codec changes
and timestamps work as for [H.264](#h264-video-livekit), applied to whole
temporal units.

- **Temporal units.** A sample is split into units by RTP timestamp. A unit
  that ends without the marker bit, or inside a split OBU, is lost.
- **One block per unit.** The block holds the unit's OBUs in order, each with
  its size (`obu_size`), and all the layers that arrived. Nothing is hidden or
  rewritten: an AV1 decoder picks the layer to show. "A unit in two blocks",
  below, is the exception.
- **OBUs left out.** Temporal delimiters, padding, tile lists, redundant frame
  headers, and the OBU and metadata types that AV1 reserves.
- **Key units.** A block is a key frame if the unit's first frame is a shown
  key frame of the base temporal layer (`temporal_id` 0). The unit must also
  hold a sequence header before that frame. Any other unit is written as a
  delta frame, even with a hidden key frame.
- **Refused units.** A unit counts as lost if it does not parse, breaks an AV1
  rule that the recorder checks, or has:
  - a profile other than 0 (8-bit or 10-bit, 4:2:0 or monochrome);
  - a size under 16 pixels per side, or over the width or height limit in the
    README's [Codecs and file formats](../README.md#codecs-and-file-formats),
    which are those of AV1 levels 6.0 to 6.3;
  - a frame over that table's pixel limit;
  - a frame larger than its sequence header's maximum;
  - an operating point with only temporal or only spatial layers, which dav1d,
    ffmpeg's default AV1 decoder, refuses;
  - a tile group that does not follow the frame header OBU of its frame, or
    another tile group of that frame. A frame OBU holds all the tiles of its
    frame, and a `show_existing_frame` header has none;
  - more than 36 frames, 4096 OBUs or 10 MiB. These are limits of the recorder,
    not of AV1.
- **AV1 rules not checked.** For example, the recorder writes streams with
  these, which AV1 forbids but dav1d plays:
  - a zero `num_units_in_display_tick`, `time_scale` or
    `num_units_in_decoding_tick`;
  - a repeated `operating_point_idc`;
  - an identity matrix without 4:4:4;
  - frame ids over 16 bits;
  - an intra-only frame that replaces every reference.
- **File and track header.** The file is WebM, or Matroska if the session needs
  it for H.264. The `CodecPrivate` is an `av1C` record, AV1's decoder settings,
  with the first key unit's sequence header. The track's size is that header's
  maximum. Later sequence headers stay in their blocks.

### Where to look

- **Log:** `First video/av1 key frame: timestamp=..., WxH` once per recording,
  with the track's size.
- **Log, refused units:** `Discarding malformed video/av1 frame` is a unit that
  does not parse, breaks an AV1 rule or has an operating point that dav1d
  refuses. `Discarding invalid video/av1 frame` is one the recorder does not
  write, for its pixel format, a size outside the recorder's limits, or too
  many frames or OBUs.
- **Log, other units:** `Discarding video/av1 frame: ...`, at debug level, is a
  cut unit or a sequence gap. If the message ends in `the limit is N`, the unit
  was over 10 MiB, and the first such message is logged at warn level.
- **Stats file, metrics and discarded frames:** as for H.264. A temporal unit
  counts as one frame. `keyframeCount` counts key units.
- **Layers in a file:** with ffmpeg, `-c:v libdav1d -alllayers 1` before `-i`
  decodes every layer as a picture of its own.
- **Replay corpus:** the `av1-*` seeds in
  `internal/webrtc/livekit/testdata/corpus/README.md`. The `av1-chrome-*` ones
  are cut from real sessions. `av1-svc-missing-top`, `av1-new-sequence-header`
  and `av1-layer-switch` cover the cases above.
- **E2E:** the `TestAV1*` and `TestBrowserAV1*` scenarios in `tests/e2e`.
  `TestAV1ClipDecodes` records a libaom clip with hidden frames, and
  `TestBrowserAV1Camera` Chrome's SVC.
- **Code:** `av1.go`, `av1_obu.go`, `av1_sequence.go`, `av1_header.go` and
  `frames.go` in `internal/webrtc/recorder`.

### Known limits

- **Publish options.** AV1 requires `scalabilityMode: 'L1T3'`. See "Codecs and
  file formats" in the README.
- **Track size.** Later key units can be larger than the size in the track
  header: with `L1T3`, a 640x480 camera can start at 448x336. The Matroska
  mapping for AV1 asks for one size and one sequence header per track, and here
  both can change. ffmpeg, which BBB's processing uses, plays such a file. Other
  tools may not.
- **A track larger than its pictures.** The track header can state a size far
  above its pictures. The README's
  [Codecs and file formats](../README.md#codecs-and-file-formats) says when,
  and what ffprobe reports for such a track.
- **What a publisher must send.** Browsers do all of this. Another publisher
  must too:
  - set the marker bit on the last packet of each temporal unit, and no other;
  - start each key unit with one packet that LiveKit sees as a key frame.
    Otherwise LiveKit may forward nothing. After a loss, the recorder also asks
    for key frames until such a packet comes. The packet has:
    - the sequence header as its first OBU, with no temporal delimiter or
      metadata before it;
    - the start of the key frame, with no `obu_size` on that OBU;
    - an AV1 RTP aggregation header with Z = 0, N = 1 and W = 2 or 3;
  - show its key frames. Recording starts only at a shown key frame, so a stream
    whose key frames are all hidden gives no file. Some libaom settings make
    such streams.
- **Super-resolution.** Frames coded narrower, which the decoder scales up, are
  not fully checked. One that takes its size from an earlier frame is written
  even if it is narrower than AV1 allows. Chrome does not use super-resolution.
- **Two key units a few RTP ticks apart.** LiveKit can send them at a simulcast
  layer switch, as it does for [VP9](#vp9-video-livekit). Both are written, and
  the two blocks can have the same timestamp in the file.
- **A unit in two blocks.** With the dependency descriptor, LiveKit can set the
  marker bit inside a key unit when it adds a spatial layer back. The recorder
  then writes the unit as two blocks with the same timestamp, and logs
  `Duplicate frame detected`. This was not seen in tests with Chrome's AV1.
- **SVC and packet loss.** AV1 has [VP9](#vp9-video-livekit)'s limit: the holes
  in the sequence numbers are at packets of layers that LiveKit does not
  forward. With `L1T3`, a stream has one spatial layer, so LiveKit drops none.
- **Short mutes and outages.** AV1 has [VP9](#vp9-video-livekit)'s limits on
  both, which come from LiveKit. In tests with Chrome's AV1, the picture stood
  still where VP9's would be damaged.
- **mediasoup.** Only the LiveKit adapter records AV1.
