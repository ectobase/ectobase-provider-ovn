// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch_test

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// What pkg/forward tests with whole packets is not here again: only what has an unusual header, or too little of it.
func TestICMPEnds(t *testing.T) {
	a4, b4, a6, b6 := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("2001:db8::2")
	four := func(from, to netip.Addr, protocol, options, offset byte, body ...byte) []byte {
		b := slices.Concat([]byte{0x45 + options, 0, 0, 0, 0, 0, 0x20, offset, 64, protocol, 0, 0}, from.AsSlice(), to.AsSlice(), make([]byte, 4*options))
		return append(b, body...)
	}
	six := func(from, to netip.Addr, protocol byte, body ...byte) []byte {
		return append(slices.Concat([]byte{0x60, 0, 0, 0, 0, 0, protocol, 64}, from.AsSlice(), to.AsSlice()), body...)
	}
	frame := func(ip []byte) []byte { return append(make([]byte, 14), ip...) }
	ping4, ping6 := []byte{8, 0, 0, 0, 0x12, 0x34, 0, 1}, []byte{128, 0, 0, 0, 0x12, 0x34, 0, 1}
	udp := []byte{0, 53, 0x12, 0x34, 0, 8, 0, 0}
	failure := func(kind byte, inner []byte) []byte { return append([]byte{kind, 0, 0, 0, 0, 0, 0, 0}, inner...) }
	first, later := []byte{58, 0, 0, 1, 0, 0, 0, 0}, []byte{58, 0, 0, 9, 0, 0, 0, 0}

	for name, c := range map[string]struct {
		packet []byte
		want   vswitch.Ends
	}{
		"options of IPv4":                   {four(b4, a4, 1, 2, 0, ping4...), vswitch.Ends{Source: b4, Destination: a4, SourcePort: 0x1234, DestinationPort: 0x1234, Protocol: 1}},
		"options of the packet inside":      {four(b4, a4, 1, 0, 0, failure(3, four(a4, b4, 17, 1, 0, udp...))...), vswitch.Ends{Source: b4, Destination: a4, SourcePort: 0x1234, DestinationPort: 53, Protocol: 17}},
		"the first fragment of a ping":      {six(b6, a6, 44, append(first, ping6...)...), vswitch.Ends{Source: b6, Destination: a6, SourcePort: 0x1234, DestinationPort: 0x1234, Protocol: 58}},
		"an error about a first fragment":   {six(b6, a6, 58, failure(2, six(a6, b6, 44, append([]byte{17, 0, 0, 1, 0, 0, 0, 0}, udp...)...))...), vswitch.Ends{Source: b6, Destination: a6, SourcePort: 0x1234, DestinationPort: 53, Protocol: 17}},
		"a later fragment of IPv6":          {six(b6, a6, 44, append(later, ping6...)...), vswitch.Ends{}},
		"a later fragment of IPv4":          {four(b4, a4, 1, 0, 1, ping4...), vswitch.Ends{}},
		"an error about a later fragment":   {four(b4, a4, 1, 0, 0, failure(3, four(a4, b4, 17, 0, 1, udp...))...), vswitch.Ends{}},
		"ICMPv6 in IPv4":                    {four(b4, a4, 58, 0, 0, ping6...), vswitch.Ends{}},
		"an error about the other family":   {four(b4, a4, 1, 0, 0, failure(3, six(a6, b6, 17, udp...))...), vswitch.Ends{}},
		"a question for a neighbour":        {six(b6, a6, 58, 135, 0, 0, 0, 0, 0, 0, 0), vswitch.Ends{}},
		"a header that says it is too long": {four(b4, a4, 1, 10, 0)[:30], vswitch.Ends{}},
		"no version of IP":                  {make([]byte, 60), vswitch.Ends{}},
	} {
		got, ok := vswitch.ICMPEnds(frame(c.packet))
		if ok != (c.want != vswitch.Ends{}) || ok && got != c.want {
			t.Errorf("%s: %+v, %v", name, got, ok)
		}
		for n := range len(c.packet) + 14 { // a shorter one never ends the agent
			vswitch.ICMPEnds(frame(c.packet)[:n])
		}
	}
}
