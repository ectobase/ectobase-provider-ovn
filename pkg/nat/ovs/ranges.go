// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"encoding/binary"
	"net/netip"
)

var (
	// closed4 are the ranges that are not the outside: private, shared and link-local ones, those of the host, and
	// multicast with all above.
	closed4 = prefixes("0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/3")
	// world6 is the outside with IPv6: public addresses, and IPv4 behind a NAT64. So all else is closed, among it
	// private, link-local and multicast ones, and IPv4 addresses that are mapped. closed6 are the parts of it that lead
	// to one of closed4: by NAT64, and by 6to4.
	world6  = prefixes("2000::/3", "64:ff9b::/96")
	closed6 = carrying(closed4)
)

func prefixes(all ...string) (out []netip.Prefix) {
	for _, s := range all {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

func carrying(v4 []netip.Prefix) (out []netip.Prefix) {
	for _, p := range v4 {
		a := p.Addr().As4()
		nat64 := netip.MustParseAddr("64:ff9b::").As16()
		copy(nat64[12:], a[:])
		sixToFour := [16]byte{}
		binary.BigEndian.PutUint16(sixToFour[:], 0x2002)
		copy(sixToFour[2:], a[:])
		out = append(out, netip.PrefixFrom(netip.AddrFrom16(nat64), 96+p.Bits()), netip.PrefixFrom(netip.AddrFrom16(sixToFour), 16+p.Bits()))
	}
	return out
}
