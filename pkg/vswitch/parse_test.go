// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import "testing"

// Whatever Open vSwitch says, the agent does not end by it.
func TestWrongMessages(t *testing.T) {
	flow := make([]byte, seenHead)
	flow = append(flow, matchOf(InPort(1))...)
	flow = append(flow, 0, 0, 0, 16, 0x80, 2, 4<<1, 8, 0, 0, 0, 0, 0, 0, 0, 7)
	flow = append(flow, 0, 4, 0, 24, 0, 0, 0, 0)
	flow = append(flow, Note("one")...)
	if s, err := seenIn(flow); err != nil || s.Packets != 7 || s.Note != "one" {
		t.Fatalf("the right one is read as %+v, %v", s, err)
	}
	packet := append(make([]byte, 16), matchOf(InPort(2))...)
	packet = append(packet, 0, 0, 1, 2, 3)
	if p, ok := packetIn(packet); !ok || p.In != 2 || len(p.Data) != 3 {
		t.Fatalf("the right one is read as %+v, %v", p, ok)
	}
	for what, c := range map[string]struct {
		right []byte
		least int // as each says
		read  func([]byte)
	}{
		"a flow":   {flow, seenHead + 8, func(b []byte) { _, _ = seenIn(b) }},
		"a packet": {packet, 0, func(b []byte) { _, _ = packetIn(b) }},
	} {
		try := func(b []byte) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: %x: %v", what, b, r)
				}
			}()
			c.read(b)
		}
		for n := c.least; n < len(c.right); n++ {
			try(c.right[:n])
		}
		for i := range c.right {
			for v := range 256 {
				b := append([]byte{}, c.right...)
				b[i] = byte(v)
				try(b)
			}
		}
	}
}
