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

// Modified for bbb-webrtc-recorder: third_party/README.md lists the changes.

package jitter

import (
	"time"

	"github.com/pion/rtp"
)

type packet struct {
	extPacket  ExtPacket
	prev, next *packet
	start, end bool
	discont    bool
	// scan is the last packet isComplete found to follow this one with no
	// gap and no end. The next call starts there, so that a push does not
	// walk the same packets again. It stays valid: packets leave only from
	// the head, and push drops duplicates, so no packet lands inside a run.
	scan *packet
}

func (b *Buffer) newPacket(pkt *rtp.Packet, receivedAt time.Time) *packet {
	b.size++

	p := b.pool
	if p == nil {
		p = &packet{}
	}
	b.pool = p.next

	p.prev = nil
	p.next = nil
	p.discont = false
	p.scan = nil
	p.start = b.depacketizer.IsPartitionHead(pkt.Payload)
	p.end = b.depacketizer.IsPartitionTail(pkt.Marker, pkt.Payload)
	p.extPacket = ExtPacket{receivedAt, pkt}

	return p
}

// isComplete checks if the packet is the start of a complete sample
func (p *packet) isComplete() bool {
	if !p.start {
		return false
	}
	if p.end {
		return true
	}

	c := p
	for {
		if c.scan != nil {
			c = c.scan
		}
		follows := c.next != nil && c.next.extPacket.SequenceNumber == c.extPacket.SequenceNumber+1
		if !follows || c.next.end {
			p.scan = c
			return follows
		}
		c = c.next
	}
}

func (b *Buffer) free(pkt *packet) {
	b.size--

	pkt.prev = nil
	pkt.extPacket = ExtPacket{}
	pkt.next = b.pool

	b.pool = pkt
}
