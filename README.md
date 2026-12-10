# bbb-webrtc-recorder

### Installation

Install `.deb` package using `apt` or `apt-get`:

```
apt update
apt install ./bbb-webrtc-recorder_x.x-x_amd64.deb
```

It depends on `redis` package which will be installed automatically.

### Configuration

Default configuration file:

```
/etc/bbb-webrtc-recorder/bbb-webrtc-recorder.yml
```

```yaml
log:
  level: INFO  # TRACE, DEBUG, INFO, WARN, ERROR, FATAL

recorder:
  # Directory where the recorder will save files
  directory: /var/lib/bbb-webrtc-recorder
  # File mode permissions for the recording directories (octal)
  dirFileMode: 0700
  # File mode permissions for the recording files (octal)
  fileMode: 0700
  # Whether to write to /dev/null instead of a file (for testing)
  writeToDevNull: false
  # Whether an IVF copy of VP8 recordings should be generated
  writeIVFCopy: false
  # Write a stats file for each recording
  writeStatsFile: false
  videoPacketQueueSize: 256
  audioPacketQueueSize: 32
  useCustomSampler: true

pubsub:
  channels:
    # PubSub channel where the recorder will receive messages
    subscribe: to-bbb-webrtc-recorder
    # PubSub channel where the recorder will send messages
    publish: from-bbb-webrtc-recorder
  # The adapter which will be used for PubSub connection
  adapter: redis
  # PubSub adapter-specific configuration
  adapters:
    redis:
      address: :6379
      network: tcp
      #password: foobared

webrtc:
  # UDP port range to be used
  rtcMinPort: 24577
  rtcMaxPort: 32768
  # Jitter Buffer size
  jitterBuffer: 512
  # List of IceServers used for RTC
  iceServers:
    - urls:
        - stun:stun.l.google.com:19302
# Example turn server
#    - urls:
#        - turn:turnserver.example.org:1234
#      username: webrtc
#      credential: turnpassword

# HTTP server for testing
# (should be disabled in production)
http:
  port: 8080
  enable: true

constraints:
  # Caps the video quality of LiveKit captures while the recordings
  # filesystem is low on free space.
  diskPressure:
    enable: false
    # Filesystem to watch; empty means recorder.directory
    path: ""
    checkInterval: 15s
    # Engage when free space is below EITHER level; 0 disables a criterion.
    # Levels are whole numbers: MiB, and percents of the filesystem size.
    engageFreeMiB: 20480     # MiB
    engageFreePercent: 10    # percent of the filesystem size
    # Release when free space is at or above EVERY enabled release level
    releaseFreeMiB: 25600    # MiB
    releaseFreePercent: 15   # percent of the filesystem size
    # LOW | MEDIUM | HIGH
    videoQuality: LOW
    # LiveKit track sources to cap: camera, screen_share
    sources: [camera]
```

Default `env` file used by SystemD service:
    * Note: all environment variables must be prefixed with `BBBRECORDER_`
    * Note: all environment variables must be upper case
    * Note: nested objects are separated by `_` (underscore)
        - Example: `BBBRECORDER_RECORDER_DIRECTORY=/var/lib/bbb-webrtc-recorder` (equivalent of `recorder.directory` in config file)
    * Note: lists are comma-separated
        - Example: `BBBRECORDER_CONSTRAINTS_DISKPRESSURE_SOURCES=camera,screen_share` (equivalent of `constraints.diskPressure.sources` in config file)

```
/etc/default/bbb-webrtc-recorder
```

Systemd service:

```
systemctl enable --now bbb-webrtc-recorder
systemctl status bbb-webrtc-recorder
```

Make sure to start `redis`:

```
systemctl enable --now redis
systemctl status redis
```

### Codecs and file formats

| Track | Codec | Adapters | File format |
|---|---|---|---|
| Audio | Opus | mediasoup, LiveKit | WebM or Matroska, as the session's video |
| Video | VP8 | mediasoup, LiveKit | WebM (`.webm`); Matroska (`.mkv`) with an H.264 backup |
| Video | VP9 | LiveKit | WebM (`.webm`); Matroska (`.mkv`) with an H.264 backup |
| Video | AV1 | LiveKit | WebM (`.webm`); Matroska (`.mkv`) with an H.264 backup |
| Video | H.264 | LiveKit | Matroska (`.mkv`) |

The recorder picks the file format, and so the extension, when the session starts. A LiveKit session is Matroska
when a requested publication lists H.264, as primary or backup, and WebM otherwise (see `startRecordingResponse`
below). Matroska holds all four video codecs. A microphone published with RED, as BBB's client does, is recorded as
Opus: LiveKit sends the recorder the Opus inside it.

An H.264 track is written as `V_MPEG4/ISO/AVC`. Its `CodecPrivate` comes from the first key frame's SPS and PPS,
and every key frame keeps its own SPS and PPS in the file. A simulcast layer switch or an encoder resolution
change therefore plays back, although the track header keeps the first size. The IVF copy is written for VP8
only.

A VP9 track is written as `V_VP9`, with no `CodecPrivate`. With scalable video coding (SVC), a VP9 picture holds
the same image at several sizes, its spatial layers. The recorder writes the picture as one block that shows only
the largest layer it got.

The recorder does not write H.264 video wider or taller than 8192 pixels, VP9 video past 16384, or AV1 video wider
than 16384 or taller than 8704. Nor does it write VP8 video past 8192, unless `recorder.useCustomSampler` is off. It
also refuses an H.264, VP9 or AV1 frame with more pixels than the codec's Level 6.2 allows, about 8192x4352.

To record H.264 or VP9 cameras and screen shares on a BBB server that uses LiveKit:

- LiveKit must allow the codec, or the client publishes VP8, with no error. Add `video/h264` or `video/vp9` to
  `room.enabled_codecs` in `/etc/bigbluebutton/livekit.yaml`. That list replaces the packaged one, so repeat the
  codecs to keep. Keep `video/vp8`, for the clients that cannot publish or play the other codec:

  ```yaml
  room:
    enabled_codecs:
      - mime: audio/opus
      - mime: audio/red
      - mime: video/vp8
      - mime: video/vp9
      - mime: video/rtx
  ```
- The client must publish the codec. Set its `publishOptions` in `/etc/bigbluebutton/bbb-html5.yml`. For VP9:

  ```yaml
  public:
    media:
      livekit:
        camera:
          publishOptions:
            videoCodec: 'vp9'
            scalabilityMode: 'L1T3'
        screenshare:
          publishOptions:
            videoCodec: 'vp9'
            scalabilityMode: 'L1T3'
  ```

  For H.264, set `videoCodec: 'h264'` and leave `scalabilityMode` out.
- Apply both settings with `sudo bbb-conf --restart`.
- The requester must write the `fileName` that `startRecordingResponse` returns into the recording events, since
  H.264 recordings, and VP9 ones with an H.264 backup, end in `.mkv`.

Some clients publish VP8 anyway, with no error, because LiveKit or its client library keeps them from using the
codec. Chromium-based browsers publish VP9; Firefox and recent Safari versions do not. LiveKit 1.13.7 and earlier
do not let Firefox on Linux publish H.264.

`scalabilityMode: 'L1T3'` publishes VP9 without spatial layers. It has two costs:

- An `hd` camera takes more upload. With `L1T3`, as in VP8, a camera is several streams: up to 300, 800 or 1500
  kbps in all with BBB's `medium`, `high` or `hd` profile. With SVC, the limit is 200, 500 or 800 kbps, but Chrome
  adds padding if the connection has room. In a test, SVC then took about 500, 1100 and 1100 kbps of upload.
- BBB's default settings do not list `scalabilityMode`. BBB logs it as unknown and applies it, but
  `bbb-apps-akka` does not start if `clientSettingsOverrideStrictValidation=true` is set.

Without `scalabilityMode`, VP9 is recorded too, with these limits:

- A camera is published with SVC, and its profile's bitrate covers every layer. Chrome then leaves out the largest
  ones: `medium` is recorded at 320x240 instead of 640x480, and `high` and `hd` at 640x360 instead of 1280x720.
- LiveKit drops the better of a screen share's two streams. Its viewers and the recorder get at most 5 frames a
  second, and 1 to 3 when a detailed screen keeps changing.

Some viewers' browsers cannot play VP9 or H.264: old Safari versions cannot play VP9, for example. LiveKit sends
those viewers VP8, which can cause a codec regression. The recording then stops, as `recordingStopped` below
describes. From two kinds of track, those viewers get no video at all:

- a screen share;
- a camera in `medium`, BBB's default profile, in H.264 or in VP9 with `scalabilityMode: 'L1T3'`.

Screen shares have two limits:

- The recorder drops a key frame that takes more than 2 s to arrive, and asks for another one. Some key frames of a
  screen full of small text take that long, mostly from 2560x1440 up or when the presenter's upload is slow. H.264
  reaches this limit most often, since its key frames are the largest. The recording can then show screen changes
  late, by several seconds, or miss short ones.

  On a slow upload, key frames can also lose packets, and a screen full of small text may not be recorded at all:
  for example, at 2560x1600 with 2 Mbps.
- Each key frame the recorder asks for is a full-size key frame that the presenter's browser sends to every
  viewer. Even without these requests, the browser may send only key frames, a second or more apart, on a slow
  upload or at 3840x2160.

A smaller capture size, in `public.media.livekit.screenshare.constraints`, makes smaller key frames. On a slow
upload, that may not be enough.

### Debugging

Examples of how to print out config values:

```
bbb-webrtc-recorder [-c config.yml] --dump http
bbb-webrtc-recorder [-c config.yml] --dump http.port
bbb-webrtc-recorder [-c config.yml] --dump recorder.directory
bbb-webrtc-recorder [-c config.yml] --dump constraints.diskPressure
```

Viewing SystemD logs:

```
journalctl -u bbb-webrtc-recorder -f
```

[Trials and tribulations](docs/trials-and-tribulations.md) covers recording
scenarios that are hard to get right, such as a microphone whose media clock
runs slow. For each one, it says what goes wrong, what the recorder does,
where to look and its known limits.

### PubSub events/calls

`startRecording` (SFU -> Recorder)

```json5
{
    id: 'startRecording',
    recordingSessionId: <String>, // requester-defined - error out if collision
    fileName: <String>, // file name WITHOUT extension: the recorder adds .webm or .mkv (a trailing .webm or .mkv is ignored)
    adapter: <String>, // "mediasoup" or "livekit" - defaults to "mediasoup" if not specified
    adapterOptions: {
        // mediasoup-specific options
        mediasoup?: {
            sdp: <String>, // required for mediasoup adapter if legacy sdp is not provided
        },
        // LiveKit-specific options
        livekit?: {
            room: <String>, // required for livekit adapter
            trackIds: <String[]>, // required for livekit adapter - array of track IDs to record
        }
    },
    // Legacy field for backward compatibility
    sdp?: <String>, // offer - required for mediasoup adapter if adapterOptions.mediasoup.sdp is not provided
    metadata?: <Object>, // Opaque, client-defined metadata. Returned in startRecordingResponse and getRecordingsResponse
}
```

`startRecordingResponse` (Recorder -> SFU)

```json5
{
    id: "startRecordingResponse",
    recordingSessionId: <String>, // file name,
    status: "ok" | "failed",
    error: undefined | <String>,
    sdp: <String | undefined>, // answer
    fileName: <String | undefined>, // full path to recording, with the extension the recorder picked
    codecs: <String[] | undefined>, // lowercase MIME types, e.g. ["video/h264"]; see below
    metadata: <Object | undefined>, // Opaque metadata from the original startRecording request
}
```

The recorder picks the container when the session starts, before any media flows (see
[Codecs and file formats](#codecs-and-file-formats)). The `fileName` in the response is final, and its extension,
not `codecs`, tells the container.

For LiveKit, `codecs` lists each publication's primary codec, in the order of `trackIds`. A requested track that
the room does not have when the session starts, or whose publication lists no codec, gets no entry. The list is
then shorter than `trackIds`.

A LiveKit start fails with the error `unsupported codec` when the primary codec of a requested track is one the
recorder cannot write, such as H.265. If the publication lists no codec, the session starts. It then stops as
`failed` if LiveKit sends that track in such a codec.

The stats file's per-track `mimeType` names the codec the recorder writes. The metrics' `mime` label stays the
publication's MIME type, except on `recorder_active_tracks`, which names the codec sent. So a microphone
published with RED reads `audio/opus` in the stats file and `audio/red` in the other metrics.

A codec regression can make LiveKit send the backup codec instead. A session that starts after one records the
backup, and the stats file names it. A regression mid-session ends the session, as `recordingStopped` below
describes.

For mediasoup, `codecs` lists the codecs the SDP answer accepts: `video/vp8`, `audio/opus` or both.

A session whose answer accepts no section records nothing. Its response has status `ok` but no `codecs`.

`recordingRtpStatusChanged` (Recorder -> SFU)

```json5
{
    id: "recordingRtpStatusChanged", // media started or stopped flowing
    status: "flowing" | "not_flowing",
    recordingSessionId: <String>, // file name
    timestampUTC: <String>, // when the event was built, RFC 3339
    timestampHR: <Number>, // LiveKit: ms since the session began; mediasoup: the WebM's media time
}
```

`recordingMediaStarted` (Recorder -> SFU), LiveKit sessions only

```json5
{
    id: "recordingMediaStarted", // once the media start is settled, or 4.5 s old
    recordingSessionId: <String>,
    mediaStartUTC: <Number>, // when the first frame written arrived, less any backlog (at most 1 s), epoch ms
    mediaStartHR: <Number>, // the same time on the host's CLOCK_MONOTONIC, ms
}
```

See [Media timestamps](#media-timestamps).

`stopRecording` (SFU -> Recorder)

```json5
{
    id: "stopRecording",
    recordingSessionId: <String>, // file name
}
```

`recordingStopped` (Recorder -> SFU)

```json5
{
    id: "recordingStopped",
    recordingSessionId: <String>, // file name
    reason: <String>,
    timestampUTC: <String>, // when the event was built, RFC 3339
    timestampHR?: <Number>, // the file's video duration, ms; absent without video
    // LiveKit sessions that wrote a frame
    mediaStartUTC?: <Number>, // as in recordingMediaStarted, unless the start moved after it was sent
    mediaStartHR?: <Number>,
    mediaEndUTC?: <Number>, // mediaStart plus the media written, to the end of the last frame
    mediaEndHR?: <Number>,
}
```

A LiveKit session stops as `closed` at a codec regression. With the Go SDK the recorder uses, LiveKit does not
change a subscription's codec in place: it closes the subscription and subscribes again in the new codec. The
publisher is still live, so a requester should start a new recording.

`getRecorderStatus` (* -> Recorder)
```JSON5
{
	id: 'getRecorderStatus',
}
```

`recorderStatus` (Recorder -> *)

```JSON5
{
	id: 'recorderStatus', // Triggered by getRecorderStatus
	appVersion: <String>, // version of the recorder
	instanceId: <String>, // unique instance id
	timestamp: <Number>, // event generation timestamp
	capabilities: <String[]>, // "mediaTimestamps": see recordingMediaStarted
}
```

`getRecordings` (* -> Recorder)
```json5
{
    "id": "getRecordings",
    "requestId": "<String>" // requester-defined - for request/response correlation
}
```

`getRecordingsResponse` (Recorder -> *)
```json5
{
    "id": "getRecordingsResponse",
    "requestId": "<String>", // Mirrors the requestId from the getRecordings request
    "recordings": [
        {
            "recordingSessionId": "<String>",
            "fileName": "<String>",
            "codecs": ["<String>"], // as in startRecordingResponse
            "adapter": "<String>", // "mediasoup" or "livekit"
            "metadata": { ... }, // Opaque metadata from the original startRecording request
            "adapterOptions": {
                // mediasoup-specific options
                "mediasoup": {
                    "sdp": "<String>"
                },
                // LiveKit-specific options
                "livekit": {
                    "room": "<String>",
                    "trackIds": ["<String>"]
                }
            },
            "startTimeUTC": "<Number | undefined>", // epoch ms at the first flowing event
            "startTimeHR": "<Number | undefined>", // LiveKit: ns from the session's start to that event; mediasoup: the WebM's media time
            "mediaStartUTC": "<Number | undefined>", // LiveKit: as in recordingMediaStarted, once sent
            "mediaStartHR": "<Number | undefined>"
        }
    ]
}
```

A session is listed as soon as the recorder takes its `startRecording`. Its `fileName` and `codecs` are final
once its `startRecordingResponse` is sent. Before that, `codecs` is absent, and a LiveKit session that writes
Matroska can be listed with a `.webm` name.

#### Media timestamps

record-and-playback places the first frame of each recorded file at the
`timestamp` of its start event, then follows the file's own timestamps. That
field is the host's CLOCK_MONOTONIC in milliseconds, the clock akka-apps and
bbb-webrtc-sfu use for every recording event. For LiveKit sessions, the
recorder measures that time so the controller does not have to guess it:

- `mediaStart` is when the first frame written reached the recorder: the
  arrival of its earliest packet, before the jitter buffer.

  The first reads can find frames that waited in the receive buffers, and a
  camera can send its first frames late and catch up. So a frame that
  arrived sooner than its timestamp implies moves `mediaStart` back, by at
  most 1 s. Only frames written within a track's first 2 s of media can do
  this. A delay on the path that lasts longer stays in `mediaStart`, and the
  file plays that much late.

  A step over 120 ms between a microphone's frames closes that window
  early. A video track's steps do not: a camera catching up can send frames
  700 ms apart.
- `mediaEnd` is `mediaStart` plus the media written after the first frame, to
  the end of the last frame. So `mediaEnd - mediaStart` is the file's
  duration.

Each comes as epoch ms (`*UTC`) and CLOCK_MONOTONIC ms (`*HR`) for the same
instant. The older `timestampUTC`, `timestampHR`, `startTimeUTC` and
`startTimeHR` fields keep their form for older controllers. None of them is in
the recording events' clock.
