# Recorder end-to-end tests

These tests run the recorder binary against a real `livekit-server` and
`redis-server` on loopback. They drive the recorder over Redis the way
bbb-webrtc-sfu does, and publish generated media from a Go LiveKit
participant (lksdk) running inside the test process. In browser mode,
Chromium publishes instead (see [Browser mode](#browser-mode)). Nothing runs
in Docker.
Every process gets its own free loopback ports, so the suite never touches
LiveKit, Redis or recorder instances already running on the host. A child
that loses a port to another process before binding it is started once more
on fresh ones. LiveKit gathers candidates on `lo` only, and hands clients a
STUN server on a loopback port nothing listens on, so no traffic leaves the
host.

The files carry the `e2e` build tag, so a plain `go test ./...` skips them.

## What runs

For each test, the harness:
- starts `livekit-server` from a generated loopback-only config using the
  well-known dev key pair (`devkey`/`secret`), and a `redis-server`;
- starts the recorder, built once per run from `./cmd/bbb-webrtc-recorder`.
  Its generated config turns on Prometheus, trace capture (header mode) and
  the stats file, and gives it its own recordings directory;
- publishes VP8, H.264, VP9, AV1 and Opus tracks from `internal/corpus`
  generator schedules, or a real H.264, VP9 or AV1 clip, in real time. The
  publisher answers each PLI with a key frame after a set delay, paced over
  a set spread, and can withhold packets (loss nothing repairs) or pause
  whole frames.

Each test checks the recording through `internal/corpus/oracle`, along with
the recorder's trace, the `recordingStopped` events and the `/metrics` deltas.

When a row says when a frame was sent, it means when its first packet was
due, so a late wake of the publisher's send loop does not move it.
`mediaStart` comes from the least-late of a file's first frames (its first
2 s of media). So a late wake moves the file's blocks only if all of
those frames had one.

| Test | Scenario |
|---|---|
| `TestBaselineRecording` | **Baseline.** A camera and a microphone, one session per track, about 10 s on a clean path. It checks the frame counts against what was sent and the PTS (increasing, no duplicates, gaps bounded), that the trace and the metrics agree, and that the recorder asks for no key frames. Each track's metric series must carry its kind, and no camera frame may be discarded as malformed, invalid or too large. |
| `TestH264BaselineRecording` | **H.264 baseline.** A synthetic H.264 camera, two slices a frame sent as FU-A fragments, records for about 8 s on a clean path. The file must be `.mkv`, pass the oracle's H.264 checks and carry the SPS's size. Frame counts, PTS, trace and metrics are checked as in the baseline, and the recorder must request no key frame. Each block must land within 15 ms of when its frame was sent, and hold the frame after the previous block's. |
| `TestVP9BaselineRecording` | **VP9 baseline.** `TestH264BaselineRecording`'s scenario on a synthetic VP9 camera, with its checks. The file must be `.webm`, pass the oracle's VP9 checks and carry the key frame's size. |
| `TestAV1BaselineRecording` | **AV1 baseline.** `TestH264BaselineRecording`'s scenario on a synthetic AV1 camera, with its checks. Each temporal unit is one frame. The file must be `.webm`, pass the oracle's AV1 checks and carry the sequence header's size. |
| `TestStartResponseNamesTheCodec` | **Codec in the start response.** A VP8, an H.264, a VP9 and an AV1 camera started under a `.webm` name, and a microphone under none, one session each. `startRecordingResponse` and `getRecordingsResponse` must name the file on disk, `.mkv` for H.264, and list the track's codec. A requester must write that name into the recording's events, or processing looks for a `.webm` file that does not exist. |
| `TestUnrepairedLossRequestsKeyframe` | **Unrepaired loss.** One packet is withheld from the middle of a tagged camera frame, at 15 and at 5 fps. The trace must show exactly one unrepaired gap, at that packet. The recorder must request a key frame early, from the sequence gap (trace PLI reason `packet_drop`), within a bound that depends on the fps. The WebM must skip the lossy frame and at least one more, and go on from the key frame the publisher sends for the PLI. Every block must still land within 15 ms of when its frame was sent, so the PTS keep the gap where the skipped frames were. `recordingStopped` must repeat `mediaStart`, and its `mediaEnd` must add the file's media and its last frame. |
| `TestH264UnrepairedLossRequestsKeyframe` | **H.264 loss that nothing repairs.** `TestUnrepairedLossRequestsKeyframe`'s scenario on an H.264 camera, with its checks. Each frame is one slice of 8 FU-A fragments, and the third is withheld. The file must skip the frames from the lossy one to the PLI's key frame, and resume at that key frame. |
| `TestVP9UnrepairedLossRequestsKeyframe` | **VP9 loss that nothing repairs.** `TestUnrepairedLossRequestsKeyframe`'s scenario on a VP9 camera, with its checks. One picture, of 8 packets, loses its third. The file must skip the pictures from that one to the PLI's key picture, and resume at that key picture. |
| `TestAV1UnrepairedLossRequestsKeyframe` | **AV1 loss that nothing repairs.** `TestUnrepairedLossRequestsKeyframe`'s scenario on an AV1 camera, with its checks. One temporal unit, of 8 packets, loses its third. The file must skip the units from that one to the PLI's key unit, and resume at that key unit. |
| `TestH264ClipDecodes` | **H.264 decode.** A real x264 clip (see [The H.264 clip](#the-h264-clip)), packetized with pion's `H264Payloader` at a 300-byte MTU so that every slice goes as FU-A fragments, records for 6 s. The publisher answers a PLI with the clip's next key frame. The file must pass the oracle's checks and hold every frame sent from its first block to its last. Each block must play when its frame was sent. `ffmpeg -v error -xerror -err_detect explode -i <file> -fps_mode vfr -f null -`, with `-vsync vfr` for ffmpeg before 5.1, must exit 0 and print nothing, so ffmpeg may not conceal a frame. ffprobe must decode one frame per block. Each picture ffmpeg decodes from the file must be the clip's next one, compared through `-f framemd5`, and the clip must decode to one picture per frame. `ffmpeg -i <file> -c copy`, as BBB's archive step runs it, must give a Matroska file with the recording's duration. |
| `TestVP9ClipDecodes` | **VP9 decode.** `TestH264ClipDecodes`'s scenario on a real libvpx clip (see [The VP9 clip](#the-vp9-clip)), packetized with pion's `VP9Payloader`, with its checks. The picture comparison finds a damaged frame, for which ffmpeg may report no error. The file is remuxed to WebM. |
| `TestAV1ClipDecodes` | **AV1 decode.** `TestH264ClipDecodes`'s scenario on a real libaom clip (see [The AV1 clip](#the-av1-clip)), packetized with pion's `AV1Payloader`, with its checks. A temporal unit is one block, and must decode to one picture, also when it holds hidden frames or only a `show_existing_frame` header. ffmpeg decodes and counts the pictures with libdav1d and `-flags low_delay`. ffprobe only names the codec. The file is remuxed to WebM. |
| `TestH264UnpublishWritesNoBlankFrames` | **H.264 unpublish.** The H.264 clip records for 3 s, until its publisher stops sharing the camera. LiveKit before 1.14 sends the recorder's downtrack blank 2x2 key frames as it closes it, and the driver stops the session 500 ms later, as the SFU does on `track_unpublished`. With such a LiveKit the trace must hold blank frames. The file must pass the oracle's H.264 checks and the ffmpeg checks of `TestH264ClipDecodes`, the picture comparison included, so it holds none of them. |
| `TestVP9UnpublishWritesEveryFrame` | **VP9 unpublish.** A tagged VP9 camera records for 3 s, until its publisher stops sharing it, as in `TestH264UnpublishWritesNoBlankFrames`. The file must pass the oracle's VP9 checks, and each block must hold the frame after the previous block's. At most one frame read, which the unpublish cut short, may be missing. |
| `TestAV1UnpublishWritesEveryFrame` | **AV1 unpublish.** `TestVP9UnpublishWritesEveryFrame`'s scenario on a tagged AV1 camera, with its frame checks. The file must pass the oracle's AV1 checks. |
| `TestPacedKeyframesNoLoop` | **Paced key frames.** A 3.4 fps camera whose key frames are paced over 664 ms, plus one lost packet. Key-frame requests must stay bounded (no keyframe loop) and frames must keep being written. |
| `TestFlowingFollowsFirstMedia` | **Flowing at start.** A camera answers the recorder's key-frame request 400 ms late, so LiveKit sends padding ahead of the first frame. The first `flowing` event, on which the SFU stamps the recording's start, must not reach the driver before the recorder reads the first media packet, and the trace must hold padding before that read. Only LiveKit 1.13.5 to 1.13.9 give that padding a payload, so only they fail it on a recorder that takes a payload for media. |
| `TestH264CodecRegressionStopsAsClosed` | **H.264 codec regression.** An H.264 camera with a VP8 backup records until a subscriber that takes VP8 only joins. LiveKit then ends the recorder's subscription instead of changing its codec in place. The session must stop by itself as `closed`, having read one payload type, with an H.264 file that passes the oracle's H.264 checks. A new recording of the track must record VP8. |
| `TestVP9CodecRegressionStopsAsClosed` | **VP9 codec regression.** `TestH264CodecRegressionStopsAsClosed`'s scenario on a VP9 camera with a VP8 backup, with its checks. The VP9 file must pass the oracle's VP9 checks. |
| `TestAV1CodecRegressionStopsAsClosed` | **AV1 codec regression.** `TestH264CodecRegressionStopsAsClosed`'s scenario on an AV1 camera with a VP8 backup, with its checks. The AV1 file must pass the oracle's AV1 checks. |
| `TestH264FlowingFollowsFirstMedia` | **H.264 flowing at start.** The flowing scenario on a tagged H.264 camera. The oracle and placement checks hold, and the recorder asks for no key frame. Here LiveKit pads only ahead of the first key frame, so the H.264 handling of padding is tested in process instead. |
| `TestVP9FlowingFollowsFirstMedia` | **VP9 flowing at start.** `TestH264FlowingFollowsFirstMedia`'s scenario on a tagged VP9 camera, with its checks. |
| `TestAV1FlowingFollowsFirstMedia` | **AV1 flowing at start.** `TestH264FlowingFollowsFirstMedia`'s scenario on a tagged AV1 camera, with its checks. |
| `TestAudioAfterTrailingLossIsWritten` | **Audio after a trailing loss.** One microphone packet is withheld shortly before the recording stops, in two cases. In the first the source pauses 10 frames later; in the second it keeps talking and the stop comes 3 frames later, within the adapter's 200 ms jitter latency. Both times the recorder has not moved past the loss when it stops. Every frame the recorder read after the loss must be in the WebM. The scenario checks that it read some, and fewer than 32. |
| `TestNACKRepairUnderLoss` | **NACK/RTX repair under loss.** `livekit-server` and `redis-server` run in one network namespace and the recorder in another, and netem drops 3% of what the servers send the recorder. The recorder's ICE pair must use the link between the namespaces. Lost packets must be read later (by sequence number, whichever SSRC carried them), nearly every frame must be written, and key-frame requests must not loop. The publisher tags each frame. At least one written frame must wait over 15 ms for its retransmission (the test says why every run has one). Every block must still land within 15 ms of when its frame was sent, and `recordingStopped` must repeat `mediaStart`, with `mediaEnd` matching the file. When the first key frame waits for a retransmission, the frames after it arrive on time and still set `mediaStart`. So this test does not show how `mediaStart` treats a late first frame; the replay corpus covers that. It needs root and `E2E_NETEM=1`, and is skipped otherwise, or fails with `E2E_NETEM_REQUIRED=1`. |
| `TestH264NACKRepairUnderLoss` | **H.264 NACK/RTX repair under loss** (root). The NACK scenario on an H.264 camera, with its checks. Its frames take as many packets as the VP8 camera's: four for a key frame, two for a delta frame. The oracle's H.264 checks are added. |
| `TestVP9NACKRepairUnderLoss` | **VP9 NACK/RTX repair under loss** (root). `TestH264NACKRepairUnderLoss`'s scenario on a VP9 camera, with the oracle's VP9 checks. |
| `TestAV1NACKRepairUnderLoss` | **AV1 NACK/RTX repair under loss** (root). `TestH264NACKRepairUnderLoss`'s scenario on an AV1 camera, with the oracle's AV1 checks. |
| `TestNACKRepairControl`, `TestNetemPlan`, `TestNetemDryPlan` | The NACK scenario's stack and checks, placement and `mediaEnd` included, without the namespaces or the loss. Loopback addresses stand in for the links. `TestNetemPlan` checks the namespace plan and config edits, and `TestNetemDryPlan` that the controls' dry plan runs no command. All three run unprivileged. The control cannot show that ICE uses the link between the namespaces; only the NACK scenario can. |
| `TestSignalCutResumesInPlace` | **Signal cut.** A TCP proxy resets the recorder's signalling connections and lets the redial through. Each session resumes in place, in its one file. Both tracks are tagged. Each block must land within 15 ms of when its frame was sent, and the two tracks within 15 ms of each other. `recordingStopped` must repeat `mediaStart`, with `mediaEnd` matching the file. The cut is on the signal only and the media path stays up. So this guards against a resume that re-bases timestamps or re-subscribes. The test logs the largest PTS step and the frames missing in the 3 s after the cut; an unrepaired packet there does not fail it. |
| `TestSignalRefusedSplitsFile` | **Signal refused.** The proxy also refuses redials for 5 s. The SDK falls back to a full reconnect and every session stops as `closed`. The test retries as the SFU does, so each session ends with two files. Each of the four files must pass the same placement and `mediaEnd` checks. The camera's and the microphone's first files must land within 15 ms of each other, and so must their second files. The first file's closed `recordingStopped` must carry its media span. The second file must hold only frames sent after the refusal ended. This pins today's behaviour; it is not a target. |
| `TestSlowMicClockKeepsWallClock` | **Slow media clock.** A microphone sends contiguous timestamps at 0.955 of real time, with pion's sender reports, as a sender that loses captured audio does. For 30 s of recording, every frame must play within the onset and steady-state bounds of where it was read, instead of 1.35 s early at the end. A second case mutes the publisher for 2 s: LiveKit then moves the downtrack's timestamps to the wall clock itself, and the recorder must give back the gaps that the jump covers instead of playing the rest up to 0.6 s late. The stats file's `mediaClock` and the `recorder_media_clock_*` metrics must report the rate and the gaps inserted. |
| `TestBrowserMicCaptureFreeze` | **Browser loses captured audio** (browser mode). Chromium publishes its fake microphone while the test stops its audio service process for 90 ms every 2 s. Chromium drops the audio it missed and keeps its timestamps contiguous. With `livekit.audioClockSync` off, the recording must end early by the time lost. The stats file, the recorder's "Microphone ended behind the wall clock" warning and Chromium's sender reports must show it. With it on, every frame must play within the onset and steady-state bounds of where it was read. A healthy microphone with it on must get no gap. |
| `TestMediaTimestampsPlaceEachFrame` | **Media timestamps.** A camera and a microphone, as in the baseline. The first key frame the recorder gets loses a packet, so the camera's file starts at the next one, about 600 ms after the flowing event. A 3 s camera mute in the middle, BBB's away mode, must leave a gap in the camera's file. The publisher tags each frame's index into its payload. Each WebM block must land within 15 ms of when its frame was sent, at `mediaStart` plus its PTS since the first block. The two tracks must land within 15 ms of each other. `recordingStopped` must repeat `mediaStart`, and its `mediaEnd` must add the file's media and its last frame. `recorderStatus` must list `mediaTimestamps`. The test logs where a start stamped on flowing would put the first frame. |
| `TestMediaTimestampsTakeOffAStartDelay` | **Media timestamps behind a delay at start.** On the NACK scenario's namespaces, with no loss, netem delays everything the test sends the servers by 300 ms. Both recordings start at once. 800 ms after the microphone's flowing event, the delay comes off over 400 ms, 10 ms at a time. So the delay is still on 1 s into the microphone's media, and off before 2 s into either track's. Each WebM block must land within 15 ms of when its frame was sent, and the two tracks within 15 ms of each other. The test also checks that timing, so it cannot pass without a delay to take off. It needs root and `E2E_NETEM=1`, as the NACK scenario does. |
| `TestSimulcastMediaTimestampsPlaceEachFrame` | **Simulcast media timestamps.** A camera sends BBB's default layers (`bbbCameraLayers`): q at 451x338 and h at 640x480, each a stream with its own sequence numbers, timestamps and picture IDs. A microphone sends with it. Midway, h stops for 3 s: the recorder gets q until h has flowed again for 10 s. Each WebM block, whichever layer its frame came from, must land within 15 ms of when that frame was sent, and the two tracks within 15 ms of each other. `recordingStopped` must repeat `mediaStart`, and its `mediaEnd` must add the file's media and its last frame. The camera's file must hold both switches. If LiveKit sends q before h stops, the test starts again in a new room, as `runSimulcast` describes. |
| `TestH264SimulcastMediaTimestampsPlaceEachFrame` | **H.264 simulcast media timestamps.** The simulcast scenario on an H.264 camera, with its checks. q is 450x338, since `GenerateH264` takes even sizes only. The camera's `.mkv` must also pass the oracle's H.264 checks across both switches. |
| `TestVP9SimulcastMediaTimestampsPlaceEachFrame` | **VP9 simulcast media timestamps.** The simulcast scenario on a VP9 camera, with its checks. The camera's `.webm` must also pass the oracle's VP9 checks across both switches. |
| `TestAV1SimulcastMediaTimestampsPlaceEachFrame` | **AV1 simulcast media timestamps.** The simulcast scenario on an AV1 camera, with its checks. The camera's `.webm` must also pass the oracle's AV1 checks across both switches, where the sequence header changes. The recorder must request no key frame. |
| `TestBrowserSimulcastMediaTimestamps` | **Browser simulcast** (browser mode). Chromium publishes its fake camera and microphone as BBB's client does: BBB's room options (dynacast on), and the camera with the default profile's capture and VP8 simulcast layers. LiveKit must list `bbbCameraLayers`. Midway, the page stops sending h for 3 s. The camera's file must hold both switches, and repeat a PTS only for one frame sent on both layers. Both files must pass the browser lip sync scenario's checks and the simulcast scenario's `recordingStopped` checks. A second case starts recording once dynacast has paused the unwatched camera. The recorder's subscription resumes the camera, and the recorder then gets the same media as in the first case. What this case adds is a check that LiveKit and Chromium resume a paused camera. |
| `TestBrowserMediaTimestampsKeepLipSync` | **Browser lip sync** (browser mode). Chromium publishes its fake camera and microphone as BBB's client does, one session each, once per camera. Each camera is one VP8 stream whose first frames Chromium sends late. The cameras are BBB's low profile; the hidden low-u30 profile at 30 kbps, whose first on-time frame follows a 700 ms gap; and low captured at 5 fps. The two tracks' sender reports give each block's frame a capture time on the host's wall clock. A file's delay is its `mediaStart` less its first frame's capture time, how late it plays its media. It must be from -25 ms (-5 ms for the camera) to 30 ms. `mediaStart` must also be at most 5 ms after the start that the reads in the file's start window give. The two files' delays must agree within 45 ms, and each block must play within 30 ms of its file's delay. |
| `TestBrowserMidMeetingFilesKeepLipSync` | **Files that start mid-meeting** (browser mode). Chromium publishes a microphone and a camera as BBB's client does, the camera with the low-u30 profile, whose first frames come late. The microphone is user-provided, with RED on and no DTX, and BBB's 5 s unpublish-on-mute timer runs in the page. The test records each new track as the SFU does on `track_published`, and stops it on `track_unpublished`. A 3 s mute keeps the file and must leave a read gap over 1 s in it. The test logs how many of LiveKit's silence packets the trace holds. A mute past 5 s unpublishes the microphone, and the unmute publishes it again as a new track and file. The camera is stopped and shared again, with the low profile after a 1 s preview, as a new track and file. Four files result, and each new one starts while a file of the other kind runs. A file's delay is its `mediaStart` less its first frame's capture time from Chromium's sender reports. It must be from -25 ms (-5 ms for a camera) to 30 ms, and agree with every other file's within 45 ms. Each file must also pass the lip sync scenario's check on its start window's reads. Each block must play within 30 ms of its file's delay, and `recordingStopped` must repeat `mediaStart` and end at the last frame. |
| `TestBrowserNetemKeepsPlacement` | **Browser behind a bad network** (root, browser mode). Chromium gets a namespace whose only link goes to the servers, and netem shapes both ends of that link. Chromium publishes a microphone and a camera as BBB's client does, and the test records each new track as the SFU does on `track_published`. (a) 3% loss and 40 ms ± 20 ms delay from before publish, on BBB's low camera. (b) A 3 s blackout, on BBB's default simulcast camera. (c) A 13.5 s blackout on that camera: the server's ICE goes disconnected and recovers. (d) A 25 s blackout on the low camera. LiveKit closes the participant, and livekit-client reconnects with new tracks, recorded in new files. Each file's delay must be from -25 ms (-5 ms for a camera) to 30 ms. In (a) the upper bound is 50 ms, for netem's least delay of 20 ms. Each file must also pass the lip sync scenario's check on its start window's reads. Each block must play within 30 ms of its file's delay, through the sender reports read on its own side of each blackout. All files of a case must agree on their delay within 45 ms. Across a blackout, the PTS step must equal the capture step. `mediaEnd` must end at the last block, the old files' included. In (d), the old files must hold no media captured after the link went dark, apart from the silence frames LiveKit sends the old microphone at the close. In (a), Chromium must get NACKs and retransmit. The microphone's reads must lag capture by 15 ms or more (median), with a p10-p90 spread of 20 ms or more, in the file and in its first second. In (b) and (c), no media that Chromium captured during a blackout may be read before it ends. The microphone's `not_flowing` must come in the blackout, within 600 ms of its last read. |
| `TestBrowserH264Camera` | **Browser H.264 camera** (browser mode). Chromium publishes its fake camera in H.264 with BBB's low profile, once with livekit-client's backup codec off and once with its default VP8 backup. LiveKit must list those codecs and Chromium must send H.264. Either way the recorder must get H.264, in a `.mkv` file that passes the oracle's H.264 checks and the ffmpeg checks of `TestH264ClipDecodes`. Each block must hold a frame read. |
| `TestBrowserVP9Camera` | **Browser VP9 camera** (browser mode). `TestBrowserH264Camera`'s scenario in VP9 with BBB's hd profile, with its checks. livekit-client publishes the camera as SVC `L3T3_KEY`, and Chromium sends two spatial layers; at the default profile's bitrate it sends one. The trace must hold pictures with a frame for each layer. The file must be `.webm`, hold each picture in one block, and pass the oracle's VP9 checks. The recorder rewrites the uncompressed header of a frame it hides, so the fields of that header are compared instead of its bytes. A third case removes the dependency descriptor from Chromium's offers, and Chromium must send none. The first picture read then lacks its base layer, or the start of it. So the recorder must ask for a key picture, and the first one read whole must start the file. |
| `TestBrowserAV1Camera` | **Browser AV1 camera** (browser mode). `TestBrowserH264Camera`'s scenario in AV1, with its checks. livekit-client publishes the camera as SVC `L3T3_KEY`. The file must be `.webm`, hold each temporal unit in one block, and pass the oracle's AV1 checks. A block must hold the OBUs read, each with an `obu_size`. Three cases use BBB's hd profile: one with livekit-client's backup codec off, one with its VP8 backup, and one that removes the dependency descriptor from Chromium's offers. Without the descriptor, LiveKit forwards every layer Chromium sends. If the first unit read is whole, the file must start at it, and the recorder must ask for no key frame. If not, the recorder must ask for one, and the file must start at the first key unit read whole. The fourth case uses BBB's default profile. Its sequence header lists a top layer that Chromium does not send at that bitrate, and the recorder must write the units without it. The layers Chromium sends depend on its CPU and bandwidth estimate. So the test logs how many units have several layers, but does not require any. |
| `TestBrowserH264CameraDecodesAcrossALayerSwitch` | **Browser H.264 layer switch** (browser mode). Chromium publishes its fake camera in H.264 with BBB's default profile, whose two layers LiveKit must list. While it records, the page stops sending h for 3 s, as in `TestBrowserSimulcastMediaTimestamps`, and each wait for LiveKit to take h watches h's PLI count. If Chromium stops h for a moment, the wait is longer, since LiveKit can go back to q. Its file must show both switches, from h to q and back, and pass the oracle's H.264 checks and the ffmpeg checks of `TestH264ClipDecodes`. The frames read must be in the file, by the rules of `TestBrowserH264ScreenShare`. Blocks that share a PTS must be two encodings of one captured frame. |
| `TestBrowserVP9CameraDecodesAcrossALayerSwitch` | **Browser VP9 layer switch** (browser mode). `TestBrowserH264CameraDecodesAcrossALayerSwitch`'s scenario in VP9, with its checks, once with livekit-client's default VP8 backup and once with it off. The camera is simulcast with `scalabilityMode` `L1T3`, so each layer is a stream of its own. The file must pass the oracle's VP9 checks. |
| `TestBrowserAV1CameraDecodesAcrossALayerSwitch` | **Browser AV1 layer switch** (browser mode). `TestBrowserVP9CameraDecodesAcrossALayerSwitch`'s scenario in AV1, with its checks and its two cases. Each layer has its own sequence header. The file must pass the oracle's AV1 checks, with each new sequence header in its blocks and the first one in the CodecPrivate. The test does not show that the recorder checks frames against the newest sequence header, as Chromium's frames state no size of their own. `TestAV1FramesKeepsTheSequenceHeaderPerTrack` and the `av1-new-sequence-header` replay seed do. |
| `TestBrowserH264ScreenShare` | **Browser H.264 screen share** (browser mode). Chromium publishes a 1920x1080 canvas as a BBB screen share in H.264. It has BBB's two full-size layers, 500 kbps at 5 fps and 1.5 Mbps at 15 fps, livekit-client's default VP8 backup and contentHint `detail`. The page shows a new screen every 1.5 s for 21 s: a slide, a code editor or a web page. In between, it paints the same screen 5 times a second. The canvas sends a frame only when the page paints, so the 15 fps layer encodes about 5 fps too. Midway a viewer joins, so LiveKit asks Chromium for a key frame. Chromium must count a request on either layer, from any subscriber, between the viewer's join and 1 s after its subscription. The recording stops 2 s after the last screen. LiveKit must list H.264 and VP8, and both layers, and Chromium must send H.264. Its key frames take up to about 140 FU-A packets. How long they take to arrive depends on Chromium's bandwidth estimate. The slowest takes about 0.6 to 0.95 s in a typical run. On a cold host's first run, where the estimate rises slowly, they have taken up to about 1.9 s, 0.1 s short of the jitter buffer's 2 s. The test checks the file by the jitter buffer's rules. The buffer drops a frame still incomplete 2 s after its first packet, and the recorder asks for another key frame (`packet_drop`), a known limit. A frame cut at a layer switch and the key frame after it make one sample, which waits from the cut frame's first packet. Past 2 s, the buffer drops the cut frame but keeps the key frame. A frame whose sample took 1.8 s or more is slow. LiveKit can also send padding inside the first frame. The buffer drops padding until its first sample, so that frame stays incomplete, also a known limit. With no slow frame and no such padding, the recorder must send no `packet_drop` request. With a slow frame or such padding, the test does not count those requests. Every complete key frame whose own packets arrived within 1.8 s must be in the file, from the first one read. At most one frame read may be missing from the file, apart from those the recorder cannot write. Those are frames before the first complete key frame, incomplete frames, and a missing slow frame with the frames after it until the next key frame. So the test fails if the recorder's video jitter latency drops below the run's slowest key frame. A latency between that and 1.8 s passes a typical run. The `.mkv` file must be 1920x1080 and pass the oracle's H.264 checks and the ffmpeg checks of `TestH264ClipDecodes`. |
| `TestBrowserVP9ScreenShare` | **Browser VP9 screen share** (browser mode). `TestBrowserH264ScreenShare`'s scenario in VP9, with its checks, in two cases. The first sets `scalabilityMode` `L1T3`, and its frames arrive within about 0.3 s. The second sets none, as BBB's client does. livekit-client then picks `L1T3` itself, so LiveKit must list one stream per layer in both cases. For VP9 and AV1, livekit-client replaces the contentHint with `motion`. The file must be `.webm` and pass the oracle's VP9 checks. |
| `TestBrowserAV1ScreenShare` | **Browser AV1 screen share** (browser mode). `TestBrowserVP9ScreenShare`'s scenario in AV1, with its checks and its two cases. A key unit of a full screen can span more than 100 packets. The samples arrive within about 0.75 s. The recorder drops a unit that takes more than the jitter buffer's 2 s to arrive, and asks for another (`packet_drop`). For a unit whose sample took 1.8 s or more, the test allows both, by the rules of `TestBrowserH264ScreenShare`, and logs the unit as slow. The file must be `.webm` and pass the oracle's AV1 checks. |
| `TestScreenFrameSamples` | How the browser scenarios find jitter buffer samples and key frames, on synthetic H.264, VP9 and AV1 traces. A cut frame, or padding with a payload, joins the next frame's sample, so that sample's wait starts there. In VP9, the jitter buffer also holds the frame after such padding for 2 s. A sequence gap, padding with no payload and padding before any media have no such effect. Padding inside the first frame leaves that frame incomplete. It runs without a browser. |
| `TestBrowserVP8CameraWithH264Backup` | **Browser VP8 camera with an H.264 backup** (browser mode). Chromium publishes a VP8 camera, BBB's low profile, whose livekit-client backup codec is H.264. BBB's client sets no such backup. LiveKit must list both codecs, and Chromium must send VP8. The recorder must write a VP8 track to a `.mkv` file, and its start response must name VP8 alone. The driver checks the file's extension against the codecs LiveKit lists. |
| `TestBrowserNetemControl` | The browser netem scenario's 3 s blackout case on loopback (browser mode), where the blackout changes nothing. The checks that detect the fault must find none. The placement checks must pass, the split at the blackout included. Two checks must find the opposite of a blackout, to show they can tell one. Media captured during the blackout is read during it. The microphone's capture step across the blackout stays well under its length, and its PTS step is at most one 20 ms frame plus the 30 ms drift bound. |
| `TestNetemBrowserPlan`, `TestSenderClockSegments` | The browser netem plan's commands, and how the oracle splits the sender reports at a blackout. After a LiveKit re-base, a report from before it maps a frame 500 ms off; one from the frame's side maps it right. Both run unprivileged, without a browser. |
| `TestShutdownSignalClosesRecordings` | **Shutdown signal.** A camera records for 3 s, then the recorder gets SIGINT, and in a second run SIGTERM, the signal systemd sends on stop. Either way it must exit 0 by itself, having closed the WebM (every frame read is written) and ended the trace with its EOF record. |
| `TestPublisherSendLoop`, `TestPublisherSendLoopH264`, `TestPublisherSendLoopKeyframeFromSchedule`, `TestScheduleFramesFindsKeyFrames` | The publisher's send loop (PLI answers, pacing, drops, pauses, H.264 tags) and how it finds key frames, with no servers involved. |

## Adding a scenario

A scenario is a `Test` function in a file of its own under `tests/e2e`,
with the `//go:build e2e && linux` header, named after what it checks. Use
this tier for what needs the real path: livekit-server, signalling, ICE or
the network. A deterministic read schedule is cheaper and faster as a seed
of the in-process replay corpus
(`internal/webrtc/livekit/testdata/corpus/README.md`).

1. **Start a stack.** `s := NewStack(t, StackOptions{})` starts
   livekit-server, redis-server and the recorder on free loopback ports,
   and stops them when the test ends. `StackOptions` edits the generated
   configs.
2. **Publish.** `pub := s.NewPublisher(room, identity)`, with a room unique
   to the test (`"e2e-<scenario>-"` plus a short UUID), then
   `pub.PublishVP8`, `PublishH264`, `PublishVP9`, `PublishAV1` or
   `PublishOpus` with `TrackOptions`, or `pub.PublishVP8Simulcast` with
   one `TrackOptions` per layer. A track sends a `corpus.GenerateVP8`,
   `GenerateH264`, `GenerateVP9`, `GenerateAV1` or `GenerateOpus` schedule.
   `TrackOptions` also sets how the publisher answers a keyframe request
   (`KeyframeDelay`, `KeyframeSpread`, `KeyframeFromSchedule`) and which
   packets it never sends (`Drop`). Wait with `pub.WaitPublished`.
3. **Record as the SFU does,** one session per track:
   `s.Driver.StartRecording(ctx, room, track.SID)`, then
   `WaitRtpStatus(..., "flowing")`. Record for a fixed time, then `Stop`
   and `WaitStopped`. `rec.Path` is the file: `.mkv` when LiveKit lists
   H.264 for the track, even as a backup codec, else `.webm`.
4. **Read what came out.** `ReadOutput(t, rec, trackID)` reads the recording
   through `internal/corpus/oracle`, checks that its DocType matches its
   extension, and summarises the recorder's trace (see `Output`). It also
   fails a VP8 track that does not pass `oracle.CheckVP8KeyFlags`. A scenario
   that reads a file through the oracle directly, not through `ReadOutput`,
   calls `assertVP8KeyFlags`.
   `ScrapeMetrics` and `Delta` give the metrics, and `SentBetween` what the
   publisher sent.
5. **Assert bounds derived from the mechanism,** not tuned to a run. Name
   each constant and say where it comes from, as the existing scenarios do
   for the start-up allowance and the frames held at stop. Log what was
   measured with `t.Logf`, so a failure shows its margin.
6. **Prove it can fail.** Put back the defect it guards in the recorder,
   build that recorder, run the scenario against it with
   `E2E_RECORDER_BIN`, and check that it fails. Then run it a few times
   (`-count=3`) to check that its bounds hold.
7. **Register it** with a row in the table above.

A scenario that needs root, as the netem scenarios do for their network
namespaces, starts with `requireNetem(t)`: it skips unless `E2E_NETEM=1`
and fails instead when `E2E_NETEM_REQUIRED=1`.

CI runs the whole package unprivileged. A root-only scenario also needs to
run in a root step of `.github/workflows/e2e.yml`, as the netem scenarios do.

## Browser mode

In browser mode, Chromium publishes into the stack the way a BBB participant
does: livekit-client in a page, with Chromium's capture, encoder, pacing and
sender reports. Use it for what the Go publisher cannot model.

Playwright drives Chromium from a Node runner, `browser/runner.mjs`. Its
`package.json` pins `playwright`, which fixes the Chromium build, and
`livekit-client`, at the version BBB ships with this recorder.
`browser_test.go` starts the runner and calls its methods, one JSON line per
request and per reply over stdin and stdout.

Set it up once, with Node 22.22 or later:

```sh
cd tests/e2e/browser && npm ci && npx playwright install --no-shell chromium
```

On a host without Chromium's system libraries, add `--with-deps`, which
installs them with apt through sudo, as CI does.

Browser scenarios are named `TestBrowser*` and skip unless `E2E_BROWSER=1`.
`TestBrowserNetemKeepsPlacement` also needs root (see
[The browser netem scenario (root)](#the-browser-netem-scenario-root)):

```sh
E2E_BROWSER=1 go test -tags e2e -timeout 25m -run '^TestBrowser' -v ./tests/e2e/...
```

To add a browser scenario, follow [Adding a scenario](#adding-a-scenario),
with these changes:
1. Start the test with `RequireBrowser(t)`, before the stack.
2. Publish from the browser: `b := s.NewBrowser()`, then
   `b.Join(room, identity).PublishBBBMic("microphone")`, which returns once
   LiveKit lists the track. `JoinAsBBB` and the other BBB-style methods in
   `browser_test.go` act as BBB's client does. `UnmuteMic` needs
   `StackOptions{LiveKitConfig: bbbLiveKitRoom}`.
3. To change what the page sends, `PublishBBBCameraCodec` sets the runner's
   `videoCodec`, `backupCodec` and `scalabilityMode`, and
   `RemoveHeaderExtension` takes an RTP header extension out of the page's
   offers.
4. Impair the browser through the runner, e.g. `b.FreezeCapture`, which
   stops Chromium's audio service process in bursts until `b.ThawCapture`.

When a scenario needs something the runner cannot do yet, add a method to
`methods` in `runner.mjs`, and a Go wrapper on `Browser` or `BrowserPeer`
that calls it with `call`. Page code runs through Playwright's
`page.evaluate`, where `window.LivekitClient` is the livekit-client UMD
build and `window.e2eRoom` the peer's connected `Room`.

## Running locally

You need Go (the version in `go.mod`), `livekit-server` 1.14.1 and
`redis-server`.

```sh
LIVEKIT_SERVER_BIN=/usr/bin/livekit-server \
  go test -tags e2e -v -timeout 15m ./tests/e2e/...

# One scenario, three times
go test -tags e2e -run 'TestBaselineRecording' -count=3 -v ./tests/e2e/...
```

Environment:

| Variable | Effect |
|---|---|
| `LIVEKIT_SERVER_BIN` | The `livekit-server` binary. Default: `livekit-server` on `PATH`. |
| `REDIS_SERVER_BIN` | The `redis-server` binary. Default: `redis-server` on `PATH`. |
| `REDIS_ADDR` | Use this Redis instead of starting one. Channel names get a suffix naming the run (stamp and PID) and the test, so concurrent runs and tests do not cross. The netem scenarios and their controls always start their own. |
| `E2E_RECORDER_BIN` | Use this recorder binary instead of building one. |
| `E2E_RECORDER_RACE=1` | Build the recorder with `-race`; a test fails when its recorder's log reports a data race. The race build needs a lot of cache space. |
| `E2E_AUDIO_CLOCK_SYNC` | `on` or `off` sets the recorder's `livekit.audioClockSync`, except in the scenarios that set it themselves. Unset keeps the recorder's default. |
| `E2E_ARTIFACTS` | Root directory for artifacts. When set, every test's artifacts are kept. |
| `E2E_KEEP_ARTIFACTS=1` | Keep the artifacts of passing tests under the default root. |
| `E2E_RECORDER_LOG_LEVEL`, `E2E_LIVEKIT_LOG_LEVEL` | Log levels. Defaults: `debug` and `info`. |
| `E2E_NETEM=1` | Allow the netem scenarios' privileged path. The test must also run as root. |
| `E2E_NETEM_REQUIRED=1` | Fail the netem scenarios instead of skipping them when the privileged path cannot run. |
| `E2E_BROWSER=1` | Run the browser scenarios. They need Node and the runner set up (see [Browser mode](#browser-mode)). |
| `E2E_BROWSER_REQUIRED=1` | Fail the browser scenarios instead of skipping them when they cannot run. |
| `E2E_BROWSER_BIN` | Run this Chrome or Chromium binary instead of Playwright's Chromium. |
| `E2E_FFMPEG_REQUIRED=1` | Fail the ffmpeg checks instead of skipping them when `ffmpeg`, `ffprobe` or, for AV1, ffmpeg's libdav1d decoder is missing. CI sets it. |

The child processes do not inherit `BBBRECORDER_*`, `LIVEKIT_*`, `REDIS_*`,
`NODE_IP` or `UDP_PORT`, so a shell set up for a dev recorder cannot override
the generated configs. Each child runs in its own process group and is
killed when its test ends, and also when the test binary dies on a panic or
a `-timeout`.

### H.264, VP9 and AV1 runs

The H.264 scenarios have `H264` in their names, the VP9 ones `VP9` and the
AV1 ones `AV1`. The decode checks need `ffmpeg` and `ffprobe`, 4.2 or
later. The AV1 ones also need its libdav1d decoder, and have only run on
ffmpeg 6.1.

An H.264 recording is Matroska, `.mkv`, and the oracle reads it as it reads
a WebM.

CI runs them on LiveKit 1.14.1. After a change to how the recorder handles
padding or blank frames, run them and the VP8 flowing scenario on 1.13.7 too:

- Only LiveKit 1.13.5 to 1.13.9 give padding a payload. Only there can the
  flowing scenarios catch padding that starts the flowing state.
- Only LiveKit before 1.14 sends the recorder blank video frames.

```sh
LIVEKIT_SERVER_BIN=/path/to/livekit-server-1.13.7 E2E_FFMPEG_REQUIRED=1 \
  go test -tags e2e -timeout 25m -run 'H264|VP9|AV1|Flowing|TestStartResponseNamesTheCodec' -count=3 -v ./tests/e2e/...

# Chromium's OpenH264, libvpx and libaom, in browser mode
E2E_BROWSER=1 E2E_FFMPEG_REQUIRED=1 \
  go test -tags e2e -timeout 25m -run '^TestBrowser(H264|VP9|AV1)' -v ./tests/e2e/...
```

### Artifacts

Each test writes to `<run>/<Test>-<n>/`. With `E2E_ARTIFACTS` set, `<run>`
is `$E2E_ARTIFACTS/<stamp>-<pid>`. Otherwise it is a new private directory,
`$TMPDIR/bwr-e2e-*`, and a passing test's directory is removed. A directory
holds:

```
bbb-webrtc-recorder.{yml,log}  livekit-server.{yaml,log}  redis-server.log  lksdk-test-process.log
pubsub.ndjson                                    # every Redis message sent and received
browser-<n>.log  browser-<n>-rpc.ndjson          # browser mode: each runner's log, its requests and replies
publisher.<identity>.<trackSID>[.<rid>].{sent.ndjson.gz,summary.json}  # rid: a simulcast layer
recorder/recordings/<room>/<trackSID>-<session>.{webm,mkv}      # .mkv holds H.264
                          /<trackSID>-<session>.<trackSID>.trace.ndjson.gz
                          /<trackSID>-<session>-stats.json
                          /<trackSID>-<session>.summary.json
                          /<trackSID>-<session>.archive.{webm,mkv}       # the ffmpeg checks' remux
```

Most test runs take under 1 MB, a browser screen share 3 to 6 MB.

### The H.264 clip

`testdata/h264-cbp-640x360-15fps.h264` is 4 s of x264 output: 640x360 at
15 fps, constrained baseline, one slice per frame. An IDR comes every 15
frames, with its SPS and PPS. ffmpeg 4.2.7 made it:

```sh
ffmpeg -f lavfi -i testsrc=size=640x360:rate=15 -t 4 -c:v libx264 \
  -profile:v baseline -level 3.1 -pix_fmt yuv420p -bf 0 -g 15 \
  -x264-params keyint=15:min-keyint=15:scenecut=0 \
  -b:v 150k -maxrate 150k -bufsize 150k -f h264 h264-cbp-640x360-15fps.h264
```

x264 output differs from run to run, so a new clip has other bytes. The
tests depend only on its profile, size, frame count and IDR interval, and
on each slice being over `clipMTU` bytes.

### The VP9 clip

`testdata/vp9-640x360-15fps.ivf` is 4 s of libvpx output: 640x360 at 15 fps,
profile 0. A key frame comes every 15 frames. At `clipMTU`, key frames take
several packets, and most other frames one. ffmpeg 4.2.7 made it, with
options that leave out hidden frames:

```sh
ffmpeg -f lavfi -i testsrc=size=640x360:rate=15 -t 4 -c:v libvpx-vp9 \
  -pix_fmt yuv420p -deadline realtime -cpu-used 5 \
  -lag-in-frames 0 -auto-alt-ref 0 -g 15 -b:v 60k -f ivf vp9-640x360-15fps.ivf
```

### The AV1 clip

`testdata/av1-640x360-15fps.ivf` is 4 s of libaom output: 640x360 at 15 fps,
profile 0, 60 temporal units. A key unit comes every 15 units.

libaom's good usage looks ahead. It codes some frames hidden, before their
turn, and shows most of them later. The clip holds 24 hidden frames, in 15
units that also hold a shown frame. Another 19 units are only a
`show_existing_frame` header, which shows one of the hidden frames.

Ubuntu 24.04's ffmpeg 6.1.1, with libaom 3.8.2, made it:

```sh
ffmpeg -f lavfi -i testsrc2=size=640x360:rate=15 -t 4 -c:v libaom-av1 \
  -usage good -cpu-used 6 -threads 1 -row-mt 0 -g 15 -keyint_min 15 \
  -pix_fmt yuv420p -b:v 150k -f ivf av1-640x360-15fps.ivf
```

With one thread and no row threading, two runs gave the same bytes. The
tests depend on its size, unit count and key unit interval, and on the
hidden frames and `show_existing_frame` headers. At `clipMTU`, some OBU must
take several packets, both in the key units and in the others.

### The NACK scenario (root)

The NACK scenario builds two network namespaces and three veth links, with
addresses from three /30s in `198.18.0.0/15` derived from the test's PID:
- the server namespace runs `livekit-server` and `redis-server`, which
  listen on both of its addresses;
- the recorder namespace runs the recorder;
- host <-> server: the test's publisher and Redis driver reach the servers
  here;
- host <-> recorder: only the test's scrape of the recorder's metrics;
- server <-> recorder: the recorder's signalling, Redis and media. netem
  drops 3% of the server end's egress, so only what the servers send the
  recorder is lost.

Every connection that enters the host namespace is opened from the host, and
the replies to it are established traffic; the publisher's own ICE checks
set that up for LiveKit's media. The NACK scenario therefore does not depend
on the host firewall, which may drop new inbound connections. It turns on no
forwarding, adds no route and changes no firewall rule. The publisher's
checks toward the servers' recorder-side address follow the host's default
route and are lost there, as that range is never routed.

The kernel needs the `sch_netem` module. Build both binaries as your user
into a private directory, then run only the test binary as root, with its
artifacts in that directory too:

```sh
d=$(mktemp -d) &&
  go build -o "$d/bwr" ./cmd/bbb-webrtc-recorder &&
  go test -c -tags e2e -o "$d/e2e.test" ./tests/e2e &&
  cd tests/e2e && sudo env "PATH=$PATH" "LIVEKIT_SERVER_BIN=$LIVEKIT_SERVER_BIN" \
    "REDIS_SERVER_BIN=$REDIS_SERVER_BIN" E2E_NETEM=1 E2E_RECORDER_BIN="$d/bwr" \
    E2E_ARTIFACTS="$d/artifacts" "$d/e2e.test" -test.run '^TestNACKRepairUnderLoss$' -test.v
```

`TestH264NACKRepairUnderLoss`, `TestVP9NACKRepairUnderLoss`,
`TestAV1NACKRepairUnderLoss` and `TestMediaTimestampsTakeOffAStartDelay` run
the same way, with their names in `-test.run`. The last builds the same
namespaces with no loss, and adds its own netem delay on the host's end of the
host <-> server link.

`go test -tags e2e -v -run TestNetemPlan ./tests/e2e/...` logs the exact
setup and teardown commands for a sample PID.

Do this only on a disposable machine: it changes the host's network
configuration while it runs. The test removes the namespaces and their
links when it ends, and at startup it removes any that a dead run left
behind.

The NACK scenario's bounds are derived from the loss rate, packets per frame
and the recorder's keyframe requests (see `netem_test.go`). Netem dropping a
packet and every retransmission of it is rare. Most unrepaired losses come
from LiveKit: after a subscriber's PLI, it stops retransmitting on that
downtrack until it forwards a key frame, and it does not forward a PLI
within 500 ms of the previous one. So a dropped request leaves one outage,
until the recorder's next request up to 1 s later. Frames are compared from
the first one written: when netem drops the first packet of the first key
frame, no NACK can name it, and the recording starts only once the jitter
buffer's 2 s have passed.

### The browser netem scenario (root)

`TestBrowserNetemKeepsPlacement` uses the NACK scenario's namespaces and
links, with no loss on the recorder's link, and adds a third namespace for
the browser:
- it runs the Node runner and Chromium, through
  `<artifacts>/browser-<n>-in-netns.sh`;
- its only link goes to the server namespace, and it has no default route.
  The page dials LiveKit on the servers' address on that link;
- netem sits on both ends of that link. The browser's end shapes what the
  browser sends: media, sender reports, signalling and ICE checks. The
  servers' end shapes what they send it: NACKs, PLIs, feedback and
  signalling.

The recorder's link, the test's link and the recorder's metrics are not
shaped, so the fault cannot impair the recorder's own traffic or the test's
measurements. Playwright drives Chromium over a pipe and the test drives
the runner over stdio, so the test can still call the page in a blackout.

A blackout is `tc qdisc change ... netem loss 100%` on both ends, the
browser's end first, and the same change back to the case's arguments.
No link goes down, so Chromium sees no `offline` event, which
livekit-client would act on.

Run it as the NACK scenario, with `-test.run '^TestBrowserNetemKeepsPlacement$'`
and two more variables in sudo's `env`: `E2E_BROWSER=1`, and
`"PLAYWRIGHT_BROWSERS_PATH=$HOME/.cache/ms-playwright"`, since under sudo
Playwright looks for its browsers under root's home. The `PATH` it passes
must hold Node.

Without sudo, run the test binary inside
`unshare --user --map-root-user --net --mount`, after mounting a tmpfs over
`/run/netns` and `ip link set lo up`.

The NACK scenario's warning holds: do this only on a disposable machine.
Chromium also runs as root here, without its sandbox.

The blackouts' lengths, in `browserNetemCases`, come from livekit-server
1.14.1's ICE and participant timers. A LiveKit bump must check them again.
The test logs livekit-server's ICE states and participant closes, and
livekit-client's reconnect events, to show which timer fired.

## CI

`.github/workflows/e2e.yml` runs:
- nightly;
- on demand (`workflow_dispatch`);
- on pull requests that touch the recorder (`internal/`, `cmd/`,
  `third_party/`, `tests/e2e/`, `go.mod`, `go.sum` or the workflow itself),
  when opened, pushed to or reopened;
- on any other pull request that carries the `e2e` label: when the label is
  added, on every later push, and when the PR is reopened.

A `changes` job lists the paths a PR changes, against the base it would
merge into. A newer run for a PR cancels the one in progress; a run skipped
for another label does not.

A separate `vet` job runs `go vet -tags e2e ./tests/e2e/...` on every pull
request, labelled or not, and on every other trigger, since the per-push
test workflow builds without the tag. The per-push golangci-lint job lints the
suite with it.

The e2e job runs on `ubuntu-24.04`, and fails unless its ffmpeg is 6.1, the one
BBB 4.0 and 4.1 run. It sets up Go from `go.mod` and downloads `livekit-server`
1.14.1 from
the official GitHub release, checking it against a pinned sha256. The tarball
is cached under that version and checksum, and checked again on a cache hit.
It installs `redis-server` and `ffmpeg` from apt, stops Redis's system
service, then runs two steps:
1. `go test -tags e2e -v -timeout 15m ./tests/e2e/...`, the whole suite
   unprivileged. The netem scenarios skip here.
2. The netem scenarios as root, as shown above, with
   `-test.run '^(TestNACKRepairUnderLoss|TestH264NACKRepairUnderLoss|TestVP9NACKRepairUnderLoss|TestAV1NACKRepairUnderLoss|TestMediaTimestampsTakeOffAStartDelay)$'`
   and `E2E_NETEM_REQUIRED=1`. A skip, or a scenario missing from what the
   pattern lists, fails the step. This step runs even if step 1 failed, but not if
   setup did, and has its own 10-minute limit. It loads `sch_netem`, and
   installs `linux-modules-extra` for the running kernel if the module is
   missing.

The plan and oracle tests of the browser netem scenario run in step 1.

The job runs three times on every trigger, as a matrix. The first two legs
run the steps above: once with the plain recorder, and once as
`Run E2E Tests (race)` with `E2E_RECORDER_RACE=1`,
where step 2 builds its recorder with `-race` too. A race report in
the recorder's log fails that leg. The race detector does not catch every
race on every run, so a race-leg failure that passes on a rerun is still a
race in the recorder, not a flake.

A third leg, `Run E2E Tests (browser)`, runs only the browser scenarios
(`-run '^TestBrowser'`), against the race-built recorder, with
`E2E_BROWSER=1` and `E2E_BROWSER_REQUIRED=1`, so a broken setup fails it
instead of skipping. It installs Node 26, the runner's packages and
Playwright's Chromium with its system libraries. The other two legs skip the
browser scenarios.

On the browser leg, step 1 runs `TestBrowserNetemControl`, and the browser
netem scenario skips there. Step 2 runs that scenario instead, with
`-test.run '^TestBrowserNetemKeepsPlacement$'` and `E2E_BROWSER_REQUIRED=1`,
and not after a failed browser install.

`E2E_ARTIFACTS` points at `$RUNNER_TEMP/e2e-artifacts`, so every test's
artifacts are kept. When the job fails or is cancelled (as a timeout does),
it uploads them (14-day retention), after a `chown`, because the netem
scenarios write them as root with mode 0600.

To bump LiveKit, change `LIVEKIT_VERSION` and `LIVEKIT_SHA256` together. The
checksum is the `linux_amd64` line of the release's `checksums.txt`.
