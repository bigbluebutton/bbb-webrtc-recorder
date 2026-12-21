# Changelog

All notable changes to this project will be documented in this file.

### v0.20.0

* feat(livekit): mark the jitter samples that follow the last one
* feat(recorder): write codecs with frames of their own
* feat(server): pick the file extension from the published codecs
* feat(livekit): pass whole samples to a codec that takes them
* feat(recorder): parse H.264 SPS and build the avcC record
* feat(recorder): depacketize H.264 access units from RTP
* feat(recorder): write H.264 access units to Matroska
* feat(livekit): name the codec written in the stats file
* feat(livekit): record H.264 tracks
* feat(livekit): capture H.264 track traces
* feat(recorder): read VP9 frame headers
* feat(recorder): join a VP9 picture's frames in a superframe
* feat(recorder): read VP9 pictures from RTP
* feat(livekit): record VP9 tracks
* feat(livekit): capture VP9 track traces
* feat(recorder): count a frame refused over the size limit as too large
* feat(recorder): read AV1 temporal units from RTP
* feat(recorder): check AV1 sequence headers
* feat(recorder): read the frame size from AV1 frame headers
* feat(recorder): write AV1 temporal units as blocks
* feat(livekit): record AV1 tracks
* feat(livekit): capture AV1 track traces
* fix(appstats): name the stats file after any recording extension
* fix(livekit): read the connection state callback under the lock
* fix(livekit): end a track whose codec changes in place
* fix(recorder): flag VP8 key frames that span packets
* fix(recorder): write the Opus identification header
* fix(appstats): add the VP8 picture ID series only for VP8 tracks
* fix(appstats): write each capture metric once, for its track's kind
* fix(recorder): log an H.264 sequence gap as routine
* fix(recorder): log LiveKit's blank VP8 key frames at Debug
* fix(recorder): return a copy of the stats from GetStats
* fix(recorder): count discarded video frames by reason
* fix(recorder): count a VP8 frame cut with no packet lost as routine
* fix(livekit): fail a start in a codec the recorder cannot write
* fix(recorder): stop a divide by zero in GetStats' gap averages
* fix(server): recover from a panic while a session stops
* fix(recorder): fail the recording, not the process, on a write error
* fix(livekit): drop a duplicate of a packet the jitter buffer holds
* fix(livekit): walk a jitter run once, not at every push
* fix(livekit): size a jitter sample by its own packets
* fix(recorder): refuse an H.264 unit with more parameter sets than avcC
* fix(recorder): find each frame's arrival in one pass over a sample
* build(deps): bump actions/setup-go from 7.0.0 to 7.1.0
* build: bump server-sdk-go to 2.20.1 and pion/webrtc to 4.2.30
* ci: install ffmpeg for the e2e job and require its checks
* ci: install ffmpeg for the unit tests
* ci: test with Ubuntu 24.04's ffmpeg, the one BBB runs
* ci(e2e): give the browser scenarios more time
* ci(e2e): run livekit-server 1.14.1
* refactor(livekit): pick track codecs from a recorder registry
* refactor(recorder): build the file header from track configs
* refactor(recorder): move the VP8 paths into vp8.go
* refactor(recorder): share the choice of the loss to report
* refactor(corpus): share the code of seeds other codecs can have
* refactor(recorder): give each recording its own frames function

### v0.19.1

* build(recorder): build jech/samplebuilder from a local copy
* fix(recorder): keep the samplebuilder valid when making room empties it
* fix(recorder): keep closing a recording whose audio flush panics
* ci: stop publishing the single-arch 0 Docker tag

### v0.19.0

* feat(e2e): publish from a live browser
* ci(e2e): run the browser scenarios
* feat(recorder): time the written media by packet arrival
* feat(livekit): report the media start from packet arrivals
* feat(server): send the media start and end of LiveKit recordings
* ci: run the browser netem scenario as root
* feat(livekit): turn audio clock sync on by default
* ci: bump GitHub Actions and pin them to commit SHAs
* ci: drop the second Go cache from the test workflow

### v0.18.0

* fix(app): shut down gracefully on SIGTERM too
* feat(corpus): model senders whose media clock runs slow
* fix(webm): skip an Opus frame whose timestamp goes back
* fix(livekit): keep microphone recordings on the wall clock
* feat(appstats): export the microphones' media clock

### v0.17.0

* build(livekit): build media-sdk's jitter package from a local copy
* fix(livekit): drop an expired incomplete frame at its deadline
* refactor(livekit): run a track's read loop from a method
* fix(livekit): look up the flow state under the lock on a read error
* fix(livekit): keep the flow check running while a track is read
* fix(livekit): write one RTP dump file per track
* feat(corpus): stream traces and record reader events
* feat(livekit): capture each track's reads as a trace
* fix(livekit): clear the discont flag of a recycled jitter packet
* ci: run the LiveKit end-to-end suite nightly and on recorder PRs
* fix(livekit): do not report flowing on LiveKit's padding
* fix(mediasoup): guard the keyframe request state with the adapter lock
* fix(server): do not close a session's command channel on stop
* ci: run the unit tests with the race detector
* build: pin golangci-lint and commit its configuration
* build: add a Makefile
* fix(livekit): deliver flow events without holding the adapter lock
* fix(app): order the shutdown handler's reads after Run's setup
* ci: run the e2e suite with a race-enabled recorder too
* fix(webm): write the held audio frames when the recorder closes
* fix(livekit): close the recorder after the track readers end
* fix(server): take the LiveKit stats after the recorder closes

### v0.16.0

* fix(webm): skip audio frames that do not advance the timestamp
* fix(webm): check a VP8 payload's length before its frame header
* fix(mediasoup): recover from a panic in a track's handler
* fix(livekit): request a keyframe as soon as a gap goes unrepaired
* build: bump Go to 1.26.0
* build: bump server-sdk-go to v2.18.1
* build(livekit): port the jitter buffer to media-sdk v0.1.1

### v0.15.0

* feat(livekit): support quality constraints on captures
* feat: add disk pressure guard for LiveKit captures
* fix(livekit): read stats maps from locked copies
* ci: set up Go from go.mod

### v0.14.0

* feat: add docker matrix build to support arm64
* fix(webm): split seqnum tracking for A/V, muffle discont logs
* build(docker): remove QEMU setup from publish Docker workflow

### v0.13.1

* fix: panic when stopping a mediasoup adapter recording
* fix: unnecessary init of LK adapter fields when using mediasoup
* build(docker): bump golang from 1.24 to 1.25

### v0.13.0

* feat: add getRecordings API
* feat: add support for opaque session metadata
* feat: new Histogram metric `livekit_connect_duration_seconds`
* feat: new Histogram metric `livekit_subscribe_duration_seconds`

### v0.12.0

* feat: new Histogram metric `request_duration_seconds`
* feat: new counter metric `session_errors_total`
* fix: command processing is inefficient and causes lockups, rework it
* fix: don't emit stop event for sessions that have not started
* test: add double (trailing) start/stop tests to server.go
* test: regression test for stop events for non-started sessions

### v0.11.0

* feat(livekit): generation of rtpdump files for recorded tracks
* fix(mediasoup): stop event triggered by flowing=false if adapter is closed

### v0.10.0

* feat: boot sequence health check and Prometheus health metrics
* feat: report readiness via sd_notify
* build: upgrade to Pion v4 (fixes periodic freezes/tuple restarts)

### v0.9.4

* feat(livekit): add Prom counters for reconnects and sub failures
* fix(livekit): guarantee cleanup on start recording failures
* fix(livekit): fix deadlock with jitterbuffer usage
* fix(livekit): handle track subscription failures
* fix(livekit): use tokens for connecting to a room
* fix(livekit): handle track EOF errors
* fix(livekit): reject requests when no track is available
* fix(livekit): reject requests when not all tracks are subscribed

### v0.9.3

* fix(livekit): add panic recovery when pushing packets
* fix(livekit): copy audio pkts before pushing to samplebuilder
* build(deps): bump actions/setup-go from 4 to 5

### v0.9.2

* fix(livekit): prevent duplicate stop events

### v0.9.1

* fix(livekit): deadlock on GetStats call
* fix: inconsistent active_tracks metric

### v0.9.0

* feat: extend RPCs to support different recording adapters
* feat(livekit): initial support for recording LiveKit tracks (audio, video, screen)
* feat(livekit): implement RTP status change events
* feat: write capture stats to file
* feat(livekit): add writer-level stats
* feat(livekit): add extended Prometheus metrics for adapter/recorder stats
* feat: implement active_tracks Prom metric
* feat: implement in/out/invalid request metrics
* fix: failing jitterbuffer tests
* fix: startRecording did not reject unknown adapters
* fix: add graceful shutdown
* fix: retry Redis reconn if it drops
* fix(livekit): properly handle RTP read errors, add metrics for them
* fix: normalize webrtc.go to use receivers as pointers
* fix: errcheck and log config unmarshal failures
* build: remove ebml-go mirror, use upstream v0.17.1
* build: add basic golangci-lint workflow
* build: add a workflow for `go test`
* refactor: make log.level configurable, remove debug var

### v0.8.1

* build: Automatic build pipeline for docker images
* build: update Dockerfile to match bigbluebutton/docker's
* build: remove broken package workflow

### v0.8.0

* fix: multiple adjusments to VP8 sample building in the WebM recorder
* fix: multiple adjustments to packet loss handling
* fix: better pts generation for video samples
* fix: edge case adjusments to RTP jitter buffer and receive log
* chore: change default JB size
* feat: add option to write IVF copies of recorded streams
* feat: add option to use alternative video sample builder
* feat: make jb packet timeout configurable
* feat: make EBML max write queue sizes configurable
* build: use Galene's samplebuilder instead of Pion's
* build: sync ebml-go with upstream (4b8f657f0)

### v0.7.0

* fix: panic due to invalid OPUS samples pushed to builder
* build(docker): go 1.21
* build: bump pion/webrtc/v3 to v3.2.24

### v0.6.0

* feat: recorder.writeToDevNull option to write files to /dev/null (testing)
* fix: panic due to negative seqnums in sequence unwrapper

### v0.5.2

* fix: lock EBML write and close ops
  - Fixes a crash
* build(docker): separate build and run stages, add APP version arg

### v0.5.1

* fix: add onStart param to Subscribe call in http module

### v0.5.0

* feat: add getRecorderStatus/recorderStatus RPCs

### v0.4.1

* fix: change file mode of rec dir in nfpm scripts to 0700
* fix: change to working env prefix BBBRECORDER_, add docs on env vars
* fix: split dir and file modes, make the configs string

### v0.4.0

* feat: add recorder.fileMode config

### v0.3.1

* fix: create media files with perm 0700
* fix: only generate audio tracks if peer has audio

### v0.3.0

* feat: add basic Prometheus instrumentation
* fix: CPU lock when reading packets from JB
* build: add basic Dockerfile

### v0.2.0

* First release
