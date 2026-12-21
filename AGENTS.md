# AGENTS.md

How to build, test and verify changes to bbb-webrtc-recorder, and the pitfalls the code does not show. `CLAUDE.md` is a symlink to this file.

## Project Overview

bbb-webrtc-recorder is a Go service for BigBlueButton that records WebRTC media streams (audio/video) to WebM or Matroska files. It supports two WebRTC adapters: **mediasoup** (direct pion/webrtc peer connection) and **LiveKit** (via LiveKit server-sdk-go). The service communicates via Redis pub/sub for session control (start/stop recording, status queries).

## Build & Run

`make` lists the targets. The Makefile is the entry point; the commands behind each target are in it.

```bash
make build    # build/bbb-webrtc-recorder, version from ./VERSION
make run      # run with config/bbb-webrtc-recorder.yml (CONFIG= overrides); needs Redis

# Dev build with debug symbols
go build -o bbb-webrtc-recorder -gcflags=all="-N -l" ./cmd/bbb-webrtc-recorder

# Dump config values
./build/bbb-webrtc-recorder [-c config.yml] --dump recorder.directory
```

## Testing

```bash
# Unit tests with -race, plus the vendored copies in third_party/, each its own
# module (go.mod `replace`) that ./... skips. The copies run twice: with the versions
# in their own go.mod, and with those the recorder builds them with. CI runs the same,
# so a race fails the job.
# Recorder tests that call requireFFmpeg need ffmpeg and ffprobe on PATH.
# The AV1 decode test also needs ffmpeg's libdav1d decoder (oracle.AV1Decoder).
# They skip without them unless FFMPEG_REQUIRED=1, which CI sets. CI runs these
# and the e2e suite on Ubuntu 24.04. Its ffmpeg, 6.1.1, is the one BBB 4.0 and
# 4.1 run, and the install step fails unless ffmpeg is 6.1.
make test

# A single test
go test -v -run TestName ./internal/path/to/package/

# CI (.github/workflows/test.yml) sets BBBRECORDER_* (log level, recorder
# directory and modes, pubsub adapter, Redis address) to mirror a runtime config.
# No test reads them: tests build config.Config directly and write to temp dirs.
```

Write new tests with testify (`assert`, `require`), not `testing.T.Error/Fatal/Fail`; lint (`forbidigo`) flags those in new code. Older tests (appstats, pubsub/events, server, webrtc/utils) still use raw `testing.T` calls.

- LiveKit adapter unit tests: `setupMockLK()` (`livekit_test.go`) builds an adapter without a room; an empty `&lksdk.RemoteTrackPublication{}` is enough for `GetStats`. lksdk has no public setter for TrackInfo, so `remotePub` (`codecs_test.go`) makes a publication through `Room.OnParticipantUpdate`.
- E2E suite (`tests/e2e/`, `e2e` build tag): the recorder binary against its own `livekit-server` and `redis-server` on loopback, no Docker. `tests/e2e/README.md` has "Adding a scenario".
  - Run: `LIVEKIT_SERVER_BIN=/usr/bin/livekit-server make test-e2e`
  - The ffmpeg checks need ffmpeg and ffprobe on PATH, and the AV1 ones ffmpeg's libdav1d decoder. They skip without them unless `E2E_FFMPEG_REQUIRED=1`, which CI sets.
  - The NACK scenarios (`Test*NACKRepairUnderLoss`), `TestMediaTimestampsTakeOffAStartDelay` and `TestBrowserNetemKeepsPlacement` need root and `E2E_NETEM=1`; the last also needs browser mode (README: "The browser netem scenario (root)"). Without sudo, run them inside `unshare --user --map-root-user --net --mount` with a tmpfs over `/run/netns` and `ip link set lo up`.
  - CI (`.github/workflows/e2e.yml`): PRs touching `internal/`, `cmd/`, `third_party/`, `tests/e2e/`, `go.mod`/`go.sum`, or labelled `e2e`.
  - `E2E_RECORDER_RACE=1` builds the recorder with `-race`; a race report in its log fails the test. CI runs the e2e suite with and without it.
  - Browser mode: `TestBrowser*` scenarios publish from Chromium, which Playwright drives through the Node runner in `tests/e2e/browser`. They skip unless `E2E_BROWSER=1`; setup is in the README's "Browser mode".
- In-process replay corpus: `internal/webrtc/livekit/testdata/corpus/README.md` covers adding a seed. `go run ./internal/corpus/seedgen` regenerates the traces (`TestCorpusMatchesGenerator` guards drift); `go test ./internal/webrtc/livekit/ -run 'TestReplayTraces$' -v -args -corpus.replay=<abs trace>` replays a capture with no expect file. The timed livekit tests run under `testing/synctest`.

## Linting

```bash
make lint       # issues new since the merge base with develop (LINT_BASE= overrides)
make lint-all   # the whole tree, including issues that predate a change
make format     # gofmt and goimports, per .golangci.yml
```

golangci-lint runs from `tools/go.mod` through `go tool`, so no global install is needed and its dependencies stay out of the main module. CI (`golangci-lint-action`, `only-new-issues`, `--build-tags=e2e`) pins the same version in `.github/workflows/golangci-lint.yml`; bump both together.

`.golangci.yml` is a baseline: v2's standard linters (errcheck, govet, ineffassign, staticcheck, unused), `forbidigo` for the testify rule, and the gofmt and goimports formatters. The tree still has issues that predate it, which is why lint reports only new ones. Stricter linters are added one at a time, each with its cleanup.

**Conventions lint does not enforce yet:** outside `cmd/`, no `fmt.Print*`, stdlib `log.Print*/Fatal*/Panic*`, `os.Exit`, `panic` or `print/println`; use `logrus` (imported as `log`) for all logging. Use `any` instead of `interface{}`.

## Architecture

### Request Flow

1. **PubSub** (`internal/pubsub/`) - Redis adapter receives JSON messages on a subscribe channel
2. **Server** (`internal/server/server.go`) - Decodes events, dispatches by `id` field (`startRecording`, `stopRecording`, `getRecorderStatus`, `getRecordings`)
3. **Session** (`internal/server/session.go`) - Each recording session runs in its own goroutine with a command channel. Sessions manage lifecycle, callbacks, and coordinate between the adapter and recorder
4. **WebRTC Adapters** - Two paths:
   - **Mediasoup** (`internal/webrtc/webrtc.go`) - Direct pion/webrtc peer connection with SDP offer/answer, NACK handling, and PLI requests
   - **LiveKit** (`internal/webrtc/livekit/livekit.go`) - Connects to LiveKit room via server-sdk-go, subscribes to specific tracks by ID (track mute/unmute is only logged)
5. **Recorder** (`internal/webrtc/recorder/`) - `Recorder` interface with `WebmRecorder` implementation, writing WebM or Matroska with ebml-go. Opus and mediasoup's VP8 arrive per RTP packet (`PushAudioAt`/`PushVideoAt`). LiveKit video arrives per jitter-buffer sample (`PushVideoSample`), which VP8 takes one packet at a time

### Key Components

- **`internal/app/`** - Application bootstrap (init, signal handling, config loading). Uses Go `init()` pattern - importing the package starts the app
- **`internal/config/`** - Config struct definitions and loader. Supports YAML files + env vars prefixed with `BBBRECORDER_` (nested with `_`)
- **`internal/pubsub/events/`** - Event types for the pub/sub protocol (see README for full JSON5 schemas)
- **`internal/webrtc/utils/`** - Jitter buffer, send buffer, NACK pair generation, receive log, sequence unwrapper, connection state normalization
- **`packaging/`** - nfpm deb (`nfpm.yml`, systemd unit, env file); ships `config/bbb-webrtc-recorder.yml` as `/etc/bbb-webrtc-recorder/bbb-webrtc-recorder.yml` (also copied by the Dockerfile), so new config defaults go in `SetDefaults()` (`internal/config/config.go`) and are mirrored in that file
- **`internal/webrtc/recorder/webm.go`** - writer state, Opus through jech/samplebuilder, keyframe requests, stats. `vp8.go` holds both VP8 assemblers: the custom one (`recorder.useCustomSampler`, default on) and jech/samplebuilder
- **`internal/webrtc/recorder/codec.go`** - codec registry (`CodecFor`), one `Codec` per codec the recorder writes, with whether WebM may hold it; the track buffer reads its depacketizer and key-frame test. A codec with `newFrames` takes samples, through a frames function per recording that may keep state. `frames.go` is the writer they share: key-frame gating, PTS from RTP ticks, opening the file once. `container.go` writes the file header and picks the DocType
- **`internal/webrtc/recorder/h264.go`**, **`h264_sps.go`** - H.264 access units from a sample (single NAL, STAP-A, FU-A), written as AVCC with SPS and PPS in band. Also the key-frame rule (an IDR with its own SPS and PPS, at least 16x16), the SPS size parser and the avcC CodecPrivate
- **`internal/webrtc/recorder/vp9.go`**, **`vp9_header.go`**, **`vp9_superframe.go`** - VP9 pictures from a sample, the frame header parser, and the block for a picture. A picture of several spatial layers is written as one superframe that shows only its last shown frame. Where hiding the others could change how it decodes, the picture is refused
- **`internal/webrtc/recorder/av1.go`**, **`av1_obu.go`**, **`av1_sequence.go`**, **`av1_header.go`** - AV1 temporal units as blocks, the OBUs of a unit from its packets, the sequence header checks and CodecPrivate, and the frame header reader. `av1Track` keeps the last sequence header, to check later units against, and forgets it at a lost unit
- **`internal/webrtc/utils/mediaclock.go`** - per-track `MediaClock`: moves a LiveKit microphone's RTP timestamps forward by the media time its sender loses, by arrival times capped by the sender reports (`livekit.audioClockSync`), so the WebM keeps the wall clock. The read loop applies it before the jitter buffer; trace and RTP dump keep the sender's timestamps
- **`internal/webrtc/livekit/trackbuffer.go`** - per-track jitter buffer around media-sdk's `jitter`: early keyframe request when a gap stays open, duplicate filtering, padding handling. A sample is marked `follows` when every packet between it and the previous sample arrived and was padding or empty. `capture.go` is the opt-in `livekit.traceCapture`
- **`third_party/media-sdk/`**, **`third_party/samplebuilder/`** - vendored media-sdk `jitter` and jech/samplebuilder with local fixes (`go.mod` `replace`; changes listed in `third_party/README.md`)
- **`internal/corpus/`** - trace format, generators and mutations, WebM oracle (`oracle/`), and `seedgen` for the replay corpus
- **`internal/appstats/`** - Prometheus metrics and per-session stats file writing
- **`internal/webrtc/interfaces/`** - Interface definitions used as seams and for mocking (e.g. KeyframeRequester, LiveKitWebRTCInterface)
- **`web/`** - Embedded filesystem for HTTP test UI
- **`internal/diskpressure/`** - statfs monitor for the opt-in disk-pressure guard (`constraints.diskPressure`); every check is timed out
- **`internal/server/constraints.go`**, **`internal/webrtc/livekit/constraints.go`** - capture quality constraints: a server-side reconciler fans changes out to sessions; each LiveKit capture keeps a `constraintBook` (mediasoup sessions ignore constraints)

### Config Loading Order

1. Defaults set in `config.SetDefaults()`
2. ONE YAML file, first found wins (no merging): `-c <file>` or `./bbb-webrtc-recorder.yml`, then `/etc/bigbluebutton/bbb-webrtc-recorder.{yaml,yml}`, `/etc/bbb-webrtc-recorder/bbb-webrtc-recorder.{yaml,yml}` (packaged), `$HOME/.config/bbb-webrtc-recorder.{yaml,yml}`, `./bbb-webrtc-recorder.{yaml,yml}`. An override file under `/etc/bigbluebutton/` replaces the packaged file entirely.
3. Environment variables with `BBBRECORDER_` prefix override file config

### Supported Codecs

Opus (audio); VP8 and, for LiveKit only, H.264, VP9 and AV1 (video). The IVF copy is VP8 only.

The recorder adds the file extension, and ignores a trailing `.webm`/`.mkv` in `startRecording.fileName`. A LiveKit session is Matroska (`.mkv`) when a requested publication lists a registered codec whose `Codec.WebM` is false, primary or backup. A RED microphone counts as Opus. Other sessions, mediasoup ones included, are WebM (`.webm`).

`TestCorpusReplay` and `TestWebmRecorderFence` pin the bytes and keyframe requests of the files they write. Re-pin them with `-update` only for an intended change.

To add a LiveKit video codec: a registry entry in `codec.go` with its depacketizer, key-frame test and `newFrames`, then a corpus generator, seeds, oracle support and trace capture (`capture.go`). Video without `newFrames` goes to the VP8 assemblers. An audio codec needs more than a registry entry: `PushAudioAt` and the file header assume Opus. The mediasoup adapter negotiates only VP8 and Opus (`webrtc.go`).

## Key Conventions

- Logging: use `logrus` (`log` alias) with structured fields, especially `session` field for per-session context
- Config env vars: `BBBRECORDER_` prefix, uppercase, underscore-separated (e.g., `BBBRECORDER_RECORDER_DIRECTORY`)
- Version is in `./VERSION` file and injected via `-ldflags` at build time through `internal.AppVersion`
- `CHANGELOG.md` lists a release's commit titles by type: `feat`, `fix`, `build`, `ci`, then `refactor`. Within a type, oldest first
- Go version: the `go` directive in go.mod (1.26)

## Gotchas

- **Empty `main.go`**: The app bootstraps entirely via `init()` in `internal/app/app.go`, triggered by a side-effect import (`import _ "...internal/app"`). All startup, config loading, and the main loop happen in `init()`. Do not add logic to `main()`.
- **Docker build**: multi-stage `Dockerfile`, a `golang` builder (version in its `FROM`) and a `debian:bookworm-slim` runtime. Build with `docker build -t bbb-webrtc-recorder .`
- **LiveKit adapter lock order**: `Server.constraintsMu` → `LiveKitWebRTC.constraintMu` → `m`, and `WebmRecorder.m` → `m`. The recorder requests key frames from the adapter with its lock held, so the adapter calls the recorder with `m` released. Never hold `m` together with a jitter buffer's lock: buffers call their drop or loss handler under their own lock (with the media-sdk jitter buffer, also from its timer goroutine), so the handler only queues keyframe requests, and `GetStats` reads buffer stats after releasing `m` (guarded by `jitter_lock_test.go`). Where trace capture exists (`livekit.traceCapture`), the handler also records each request under `capturesMu`, which is kept apart from `m` for the same reason (`TestJitterLossHandlerWithCaptureDoesNotTakeAdapterLock`). No lksdk call that writes to the signal connection (e.g. `SetVideoQuality`, sent under `constraintMu` only) under `m`.
- **LiveKit 1.13.5-1.13.9 padding** reaches the recorder with `Padding` set and a 255-byte payload (`PaddingSize` 255 on top of it); 1.13.10 (#4993) sends it with none again. Identify it by `packet.Padding`, not `len(Payload) == 0`, in code and in test models, and reproduce padding bugs on 1.13.7, not on the e2e job's 1.14.1 or the host's `livekit-server`.
- **CI lint `typecheck` errors** such as "export data version 5 is greater than maximum supported version 2" mean the Go from go.mod (`setup-go` uses `go-version-file: go.mod`) writes export data newer than the pinned golangci-lint can read. Bump golangci-lint (`tools/go.mod` and the workflow's `version:`) together with Go; it is not a code error.

## Commit conventions

Conventional-commit title, lines capped at 72 characters, imperative mood, present tense for the status quo
("The action triggers a mute request", not "triggered a mute request"). Separate commits for logically separate
changes.

The body answers **what is wrong, why this change is better, and how it works** — and nothing else.
These three "answers" should be in separate textual blocks for easier reading.
Each block may be composed of multiple paragraphs, and no specific separator is required
between blocks - the idea is for the log to be readable as a decently readable narrative
for humans as well.

Be succinct; a body too long usually means the commit should be split or that
the log should be reworded or summarized further.

Write commit bodies and comments as described in "Writing style" below.

Leave out anything transient that a reader of the final tree cannot identify:
- how the defect was discovered ("found while auditing X", "reported from a deployment");
- What the code looked like mid-session
  * If an alternative implementation was considered, then discarded, this can be
    part of the commit log - but very briefly, and only if it helps the reader understand the final choice.
- tables or enumerations a reader can produce with one grep;
- restating what the diff plainly shows.

## Inline comments

Comment what is **not obvious from the code**, and say *why*, not *what*. A declaration that looks arbitrary or
wrong until you know the constraint deserves a comment; the rest does not.

Same exclusions as commit bodies: no incident narrative, no "this used to be", no explanation of a state that no
longer exists in the tree. Do not state the same fact in two comments.

## Writing style

Commit messages and comments are read once, by someone new to the code. Write for that reader:
- Plain words. Use the code's own names and common Go/WebRTC terms; do not coin phrases
  ("unrepaired loss", "the bound", "hands the frames to", "a subscription lands").
- Short sentences, one idea each. Say what happens, then why it matters.
- A sentence that needs a second read gets rewritten, even if it is accurate.

Example, a comment on a timeout:

```
Bad:  Readers end when lksdk closes the subscriber peer connection, which Disconnect starts
      in the background; a read deadline does not end them. A stop during a signal recovery
      waits the whole bound, since lksdk holds that close until the recovery ends.
Good: Track readers end when lksdk closes the subscriber peer connection; the read deadline
      alone does not end them. Close can take much longer while, e.g., the peer is
      reconnecting. This timeout limits that wait.
```
