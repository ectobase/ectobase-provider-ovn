// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package vswitch

import (
	"encoding/binary"
	"net/netip"
)

// Ends are the two sides of a packet: addresses and ports. Protocol is that of the connection that it belongs to, so with an error that of the packet inside.
type Ends struct {
	Source, Destination         netip.Addr
	SourcePort, DestinationPort uint16
	Protocol                    uint8
}

// ICMPEnds are those of a ping or an ICMP error, from its Ethernet header on. A flow cannot find the ports of these: with a ping both are its ID, and with an error
// they are those of the packet inside, which went the other way. ok is false if it says none.
func ICMPEnds(packet []byte) (e Ends, ok bool) {
	const ethernet = 14
	if len(packet) < ethernet {
		return e, false
	}
	outer, ok := ipOf(packet[ethernet:])
	if !ok {
		return e, false
	}
	e.Source, e.Destination = outer.source, outer.destination
	b := outer.body
	if len(b) < 8 || outer.protocol != icmpOf(e.Source) {
		return e, false
	}
	e.Protocol = outer.protocol
	switch what(e.Source, b[0]) {
	case ping:
		e.SourcePort = binary.BigEndian.Uint16(b[4:])
		e.DestinationPort = e.SourcePort
		return e, true
	case failure:
		inner, ok := ipOf(b[8:])
		if !ok || len(inner.body) < 8 || inner.source.Is4() != e.Source.Is4() {
			return e, false
		}
		e.Protocol = inner.protocol
		switch inner.protocol {
		case TCP, UDP:
			e.SourcePort, e.DestinationPort = binary.BigEndian.Uint16(inner.body[2:]), binary.BigEndian.Uint16(inner.body)
			return e, true
		case icmpOf(e.Source):
			if what(e.Source, inner.body[0]) != ping {
				return e, false
			}
			e.SourcePort = binary.BigEndian.Uint16(inner.body[4:])
			e.DestinationPort = e.SourcePort
			return e, true
		}
	}
	return e, false
}

func icmpOf(a netip.Addr) uint8 {
	if a.Is4() {
		return ICMP
	}
	return ICMPv6
}

// The types of ICMP that belong to a connection, for each family: pings, and errors about something else.
var (
	Pings  = map[uint8][]uint8{ICMP: {0, 8}, ICMPv6: {128, 129}}
	Errors = map[uint8][]uint8{ICMP: {3, 11, 12}, ICMPv6: {1, 2, 3, 4}}
)

const (
	ping = iota + 1
	failure
)

func what(a netip.Addr, kind uint8) int {
	for _, k := range Pings[icmpOf(a)] {
		if k == kind {
			return ping
		}
	}
	for _, k := range Errors[icmpOf(a)] {
		if k == kind {
			return failure
		}
	}
	return 0
}

type ip struct {
	source, destination netip.Addr
	protocol            uint8
	body                []byte
}

// ipOf reads a header of IP. ok is false for a later fragment, which has no ports.
func ipOf(b []byte) (p ip, ok bool) {
	if len(b) < 20 {
		return p, false
	}
	switch b[0] >> 4 {
	case 4:
		head := int(b[0]&15) * 4
		if head < 20 || len(b) < head || binary.BigEndian.Uint16(b[6:])&0x1fff != 0 {
			return p, false
		}
		p.source, p.destination = netip.AddrFrom4([4]byte(b[12:])), netip.AddrFrom4([4]byte(b[16:]))
		p.protocol, p.body = b[9], b[head:]
		return p, true
	case 6:
		const head, fragment = 40, 44
		if len(b) < head {
			return p, false
		}
		p.source, p.destination = netip.AddrFrom16([16]byte(b[8:])), netip.AddrFrom16([16]byte(b[24:]))
		p.protocol, p.body = b[6], b[head:]
		if p.protocol == fragment { // the header of a first fragment
			if len(p.body) < 8 || binary.BigEndian.Uint16(p.body[2:])&0xfff8 != 0 {
				return p, false
			}
			p.protocol, p.body = p.body[0], p.body[8:]
		}
		return p, true
	}
	return p, false
}
