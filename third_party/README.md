# Third-party module copies

The recorder needs local changes to these modules. A `replace` directive in
`go.mod` points each module at its copy.

## media-sdk

`media-sdk/` holds the `jitter` package of `github.com/livekit/media-sdk`
v0.1.1, the only media-sdk package the recorder imports, plus the
module's `go.mod`, `go.sum` and `LICENSE`.

Remove the copy and the `replace` directive once a media-sdk release
carries the local changes below.

Local changes:

- `jitter/buffer.go`, `dropIncomplete`: an incomplete head packet that
  arrived exactly at the expiry counts as expired, as it already does for
  complete frames in `popReady` (`TestIncompleteExpiresAtDeadline` in
  `jitter/buffer_test.go`). Without it, a timer that fires exactly
  at the deadline drops nothing and re-arms itself for zero, which never
  ends under `testing/synctest`.
- `jitter/packet.go`, `newPacket`: upstream's 1420485, applied verbatim. A
  recycled packet entry starts with its `discont` flag cleared, so a frame
  behind an open gap is not released as the start of a new stream.
- `jitter/buffer.go`, `push`: a duplicate of a packet the buffer holds is
  dropped (`TestDuplicateOfABufferedPacketIsDropped`). Upstream keeps it,
  and its sample then expires incomplete.
- `jitter/packet.go`, `isComplete`, and `jitter/buffer.go`, `popHead`: a
  packet keeps how far `isComplete` found its run, and the next call
  starts there (`TestPushCostDoesNotGrowWithBufferedPackets`,
  `TestPopHeadPassesTheRunOn`,
  `TestIsCompleteMatchesAFullWalk`). Upstream walks the whole run at each
  push. With no marker to end a sample, that run is every packet
  buffered.
- `jitter/buffer.go`, `popSample`: a sample's slice grows with its own
  packets (`TestReleasingABacklogAllocatesPerSample`). Upstream sizes it
  for every packet buffered, so a backlog of one-packet samples released
  at once allocates in proportion to the square of its length.

## samplebuilder

`samplebuilder/` holds `github.com/jech/samplebuilder` at
v0.0.0-20221109182433-6cbba09fc1c9: its package, tests, `go.mod`, `go.sum`
and `LICENCE`.

Remove the copy and the `replace` directive once a samplebuilder release
carries the local changes below.

Local changes:

- `samplebuilder.go`, `Push`: when making room for a packet drops every
  packet the builder holds, the packet goes in as the first one. Without
  it, the packet lands `count` slots after the reset head, and the tail
  stays on an empty slot.
