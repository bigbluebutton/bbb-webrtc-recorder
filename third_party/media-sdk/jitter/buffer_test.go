// Copyright 2025 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Modified for bbb-webrtc-recorder: adds tests of the local changes, which
// third_party/README.md lists.

package jitter

import (
	"math"
	"math/rand"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"
)

const testBufferLatency = 800 * time.Millisecond

func chanFunc(t testing.TB, out chan<- []ExtPacket) PacketFunc {
	return func(packets []ExtPacket) {
		select {
		case out <- packets:
		default:
			t.Error("buffer is full")
		}
	}
}

func TestJitterBuffer(t *testing.T) {
	out := make(chan []ExtPacket, 100)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	i := 0
	for ; i < 100; i++ {
		b.Push(s.gen(true, true))
		checkSample(t, out, 1)
	}

	checkStats(t, b, &BufferStats{
		PacketsPushed:  100,
		PacketsLost:    0,
		PacketsDropped: 0,
		PacketsPopped:  100,
		SamplesPopped:  100,
	})
}

func TestSamples(t *testing.T) {
	out := make(chan []ExtPacket, 100)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	i := 0
	for ; i < 50; i++ {
		b.Push(s.gen(true, false))
		checkSample(t, out, 0)

		b.Push(s.gen(false, true))
		checkSample(t, out, 2)
	}

	checkStats(t, b, &BufferStats{
		PacketsPushed:  100,
		PacketsLost:    0,
		PacketsDropped: 0,
		PacketsPopped:  100,
		SamplesPopped:  50,
	})
}

func TestJitter(t *testing.T) {
	out := make(chan []ExtPacket, 100)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	i := 0
	for ; i < 17; i++ {
		b.Push(s.gen(true, true))
		checkSample(t, out, 1)
	}

	ooo := []*rtp.Packet{
		s.gen(true, true),
		s.gen(true, true),
		s.gen(true, true),
	}
	b.Push(ooo[1])
	b.Push(ooo[2])
	checkSample(t, out, 0)

	b.Push(ooo[0])
	checkSample(t, out, 1)
	checkSample(t, out, 1)
	checkSample(t, out, 1)

	checkStats(t, b, &BufferStats{
		PacketsPushed:  20,
		PacketsLost:    0,
		PacketsDropped: 0,
		PacketsPopped:  20,
		SamplesPopped:  20,
	})
}

func TestDiscontinuity(t *testing.T) {
	out := make(chan []ExtPacket, 100)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	i := 0
	for ; i < 50; i++ {
		b.Push(s.gen(true, true))
		checkSample(t, out, 1)
	}
	s.discont()
	for ; i < 100; i++ {
		b.Push(s.gen(true, true))
		checkSample(t, out, 1)
	}

	checkStats(t, b, &BufferStats{
		PacketsPushed:  100,
		PacketsLost:    0,
		PacketsDropped: 0,
		PacketsPopped:  100,
		SamplesPopped:  100,
	})
}

func TestLostPackets(t *testing.T) {
	out := make(chan []ExtPacket, 100)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	i := 0
	for ; i < 10; i++ {
		b.Push(s.gen(true, true))
		checkSample(t, out, 1)
	}

	// packet loss
	_ = s.gen(true, true)

	for ; i < 20; i++ {
		b.Push(s.gen(true, true))
		checkSample(t, out, 0)
	}

	// latency
	time.Sleep(time.Second)
	for range 10 {
		checkSample(t, out, 1)
	}

	checkStats(t, b, &BufferStats{
		PacketsPushed:  20,
		PacketsLost:    1,
		PacketsDropped: 0,
		PacketsPopped:  20,
		SamplesPopped:  20,
	})
}

func TestDroppedPackets(t *testing.T) {
	out := make(chan []ExtPacket, 100)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	i := 0
	for ; i < 10; i++ {
		b.Push(s.gen(true, false))
		b.Push(s.gen(false, true))
		checkSample(t, out, 2)
	}

	// packet loss - missing head
	_ = s.gen(true, false)
	b.Push(s.gen(false, true))
	checkSample(t, out, 0)

	for ; i < 20; i++ {
		b.Push(s.gen(true, false))
		b.Push(s.gen(false, true))
		checkSample(t, out, 0)
	}

	time.Sleep(time.Millisecond * 500)

	// packet loss - missing tail
	b.Push(s.gen(true, false))
	_ = s.gen(false, true)
	checkSample(t, out, 0)

	for ; i < 30; i++ {
		b.Push(s.gen(true, false))
		b.Push(s.gen(false, true))
		checkSample(t, out, 0)
	}

	time.Sleep(time.Millisecond * 500)

	// first incomplete sample expired
	for range 10 {
		checkSample(t, out, 2)
	}
	checkSample(t, out, 0)

	time.Sleep(time.Millisecond * 500)

	// second incomplete sample expired
	for range 10 {
		checkSample(t, out, 2)
	}

	checkStats(t, b, &BufferStats{
		PacketsPushed:  62,
		PacketsLost:    2,
		PacketsDropped: 2,
		PacketsPopped:  60,
		SamplesPopped:  30,
	})
}

func TestFlushDropsIncomplete(t *testing.T) {
	out := make(chan []ExtPacket, 10)
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
	s := newTestStream()

	// incomplete sample at the head blocks later complete samples
	b.Push(s.gen(true, false))
	_ = s.gen(true, true) // simulate lost packet (seq gap), keeps head incomplete
	b.Push(s.gen(true, false))
	b.Push(s.gen(false, true))
	checkSample(t, out, 0)

	b.Flush()

	checkSample(t, out, 2)
	checkStats(t, b, &BufferStats{
		PacketsPushed:  3,
		PacketsLost:    0,
		PacketsDropped: 1,
		PacketsPopped:  2,
		SamplesPopped:  1,
	})
}

func TestFlushReportsLoss(t *testing.T) {
	out := make(chan []ExtPacket, 10)
	losses := 0
	b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out), WithPacketLossHandler(func(_, _ uint64) {
		losses++
	}))
	s := newTestStream()

	// first sample passes through normally
	b.Push(s.gen(true, false))
	b.Push(s.gen(false, true))
	checkSample(t, out, 2)

	// simulate a missing packet between samples
	_ = s.gen(true, true)

	// next sample should be released on flush and counted as loss
	b.Push(s.gen(true, false))
	b.Push(s.gen(false, true))
	checkSample(t, out, 0)

	b.Flush()

	checkSample(t, out, 2)
	require.Equal(t, 1, losses)
	checkStats(t, b, &BufferStats{
		PacketsPushed:  4,
		PacketsLost:    1,
		PacketsDropped: 0,
		PacketsPopped:  4,
		SamplesPopped:  2,
	})
}

// Under synctest the timer fires with the clock exactly at the deadline. If
// the incomplete head is not dropped then, the timer re-arms for zero and the
// bubble's clock never advances again, so real time bounds the wait.
func TestIncompleteExpiresAtDeadline(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		synctest.Test(t, func(t *testing.T) {
			dropped := make(chan struct{}, 1)
			b := NewBuffer(&testDepacketizer{}, testBufferLatency, func([]ExtPacket) {},
				WithPacketLossHandler(func(_, _ uint64) {
					select {
					case dropped <- struct{}{}:
					default:
					}
				}))
			defer b.Close()
			s := newTestStream()

			start := time.Now()
			b.PushAt(s.gen(true, false), start) // the tail never arrives
			<-dropped
			require.Equal(t, testBufferLatency, time.Since(start))
			require.Equal(t, uint64(1), b.Stats().PacketsDropped)
		})
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "incomplete sample never expired")
	}
}

// A sample with a duplicate packet is released whole, without the duplicate.
func TestDuplicateOfABufferedPacketIsDropped(t *testing.T) {
	for _, tt := range []struct {
		name    string
		packets int // in the sample
		dup     int // the index of the packet pushed twice
	}{
		{"first packet", 3, 0},
		{"last packet buffered", 3, 1},
		{"packet far from the last", 3100, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := make(chan []ExtPacket, 1)
			b := NewBuffer(&testDepacketizer{}, testBufferLatency, chanFunc(t, out))
			defer b.Close()
			s := newTestStream()
			sample := make([]*rtp.Packet, tt.packets)
			for i := range sample {
				sample[i] = s.gen(i == 0, i == len(sample)-1)
			}

			for _, p := range sample[:len(sample)-1] {
				b.Push(p)
			}
			b.Push(sample[tt.dup])
			b.Push(sample[len(sample)-1])
			checkSample(t, out, tt.packets)
			require.Zero(t, b.Size())
		})
	}
}

// With no marker, any packet can start a sample that never ends. The first
// one stays at the head until it expires, with every packet behind it. A
// push must not walk all of them.
func TestPushCostDoesNotGrowWithBufferedPackets(t *testing.T) {
	pushCost := func(buffered int) time.Duration {
		b := NewBuffer(&testDepacketizer{}, time.Hour, func([]ExtPacket) {})
		defer b.Close()
		s := newTestStream()
		const pushes, rounds = 100, 5
		packets := make([]*rtp.Packet, buffered+pushes*rounds)
		for i := range packets {
			packets[i] = s.gen(true, false)
		}

		for _, p := range packets[:buffered] {
			b.Push(p)
		}
		best := time.Duration(math.MaxInt64)
		for r := range rounds {
			start := time.Now()
			for _, p := range packets[buffered+r*pushes:][:pushes] {
				b.Push(p)
			}
			best = min(best, time.Since(start))
		}
		return best / pushes
	}

	few, many := pushCost(500), pushCost(16000)
	require.Less(t, many, 4*few, "a push costs %v with 500 packets buffered, %v with 16000", few, many)
}

func TestPopHeadPassesTheRunOn(t *testing.T) {
	b := NewBuffer(&testDepacketizer{}, time.Hour, func([]ExtPacket) {})
	defer b.Close()
	s := newTestStream()
	for range 10 {
		b.Push(s.gen(true, false))
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	require.False(t, b.head.isComplete())
	require.Same(t, b.tail, b.head.scan)
	b.popHead()
	require.Same(t, b.tail, b.head.scan)
}

// isComplete answers as a walk through every packet would. The pushes
// reorder, repeat and leave out packets, and some packets expire.
func TestIsCompleteMatchesAFullWalk(t *testing.T) {
	walk := func(p *packet) bool {
		if !p.start {
			return false
		}
		if p.end {
			return true
		}
		for c := p; c.next != nil; c = c.next {
			if c.next.extPacket.SequenceNumber != c.extPacket.SequenceNumber+1 {
				return false
			}
			if c.next.end {
				return true
			}
		}
		return false
	}

	for seed := range int64(20) {
		synctest.Test(t, func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			b := NewBuffer(&testDepacketizer{}, 100*time.Millisecond, func([]ExtPacket) {})
			defer b.Close()
			base := uint16(rng.Uint32())

			for i := range 2000 {
				p := &rtp.Packet{
					Header: rtp.Header{
						SequenceNumber: base + uint16(i/2+rng.Intn(24)),
						Marker:         rng.Intn(8) == 0,
					},
					Payload: make([]byte, len(headerBytes)),
				}
				if rng.Intn(3) == 0 {
					copy(p.Payload, headerBytes)
				}
				b.PushAt(p, time.Now())

				b.mu.Lock()
				for c := b.head; c != nil; c = c.next {
					if c.isComplete() != walk(c) {
						b.mu.Unlock()
						require.FailNow(t, "isComplete differs from a walk", "seed %d, push %d", seed, i)
					}
				}
				b.mu.Unlock()
				if rng.Intn(8) == 0 {
					time.Sleep(time.Duration(rng.Intn(60)) * time.Millisecond)
				}
			}
		})
	}
}

// A sample's slice holds its own packets, not room for every packet buffered.
// Behind a gap, a buffer can release thousands of samples at once.
func TestReleasingABacklogAllocatesPerSample(t *testing.T) {
	const backlog = 2000
	b := NewBuffer(&testDepacketizer{}, time.Hour, func([]ExtPacket) {})
	defer b.Close()
	s := newTestStream()
	b.Push(s.gen(true, true))
	missing := s.gen(true, true)
	for range backlog {
		b.Push(s.gen(true, true))
	}
	require.Equal(t, backlog, b.Size())

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	b.Push(missing)
	runtime.ReadMemStats(&after)
	require.Zero(t, b.Size())
	allocated := after.TotalAlloc - before.TotalAlloc
	require.Less(t, allocated, uint64(backlog*256), "%d bytes for %d one-packet samples", allocated, backlog+1)
}

func checkSample(t *testing.T, out chan []ExtPacket, expected int) {
	select {
	case sample := <-out:
		if expected == 0 {
			t.Fatal("received unexpected sample")
		} else {
			require.Equal(t, expected, len(sample))
		}
	default:
		if expected > 0 {
			t.Fatal("expected to receive sample")
		}
	}
}

func checkStats(t *testing.T, b *Buffer, expected *BufferStats) {
	stats := b.Stats()
	require.Equal(t, expected.PacketsPushed, stats.PacketsPushed)
	require.Equal(t, expected.PacketsLost, stats.PacketsLost)
	require.Equal(t, expected.PacketsDropped, stats.PacketsDropped)
	require.Equal(t, expected.PacketsPopped, stats.PacketsPopped)
	require.Equal(t, expected.SamplesPopped, stats.SamplesPopped)
}

type stream struct {
	seq uint16
}

func newTestStream() *stream {
	return &stream{
		seq: uint16(rand.Uint32()),
	}
}

func (s *stream) gen(head, tail bool) *rtp.Packet {
	p := &rtp.Packet{
		Header: rtp.Header{
			Marker:         tail,
			SequenceNumber: s.seq,
		},
		Payload: make([]byte, defaultPacketSize),
	}
	if head {
		copy(p.Payload, headerBytes)
	}
	s.seq++
	return p
}

func (s *stream) discont() {
	s.seq += math.MaxUint16 / 2
}

const defaultPacketSize = 200

var headerBytes = []byte{0xaa, 0xaa}

type testDepacketizer struct{}

func (d *testDepacketizer) Unmarshal(r []byte) ([]byte, error) {
	return r, nil
}

func (d *testDepacketizer) IsPartitionHead(payload []byte) bool {
	if headerBytes == nil || len(payload) < len(headerBytes) {
		return false
	}
	for i, b := range headerBytes {
		if payload[i] != b {
			return false
		}
	}
	return true
}

func (d *testDepacketizer) IsPartitionTail(marker bool, _ []byte) bool {
	return marker
}
