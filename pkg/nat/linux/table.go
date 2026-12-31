// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

const tableName = "ectobase-nat"

// Mark is what the marks and the routing tables of the VPCs begin at. The number of the VPC is in the last 10 bits.
const Mark, markMask = 0x5ec00000, 0xfffffc00

func markOf(vpc int) uint32 { return Mark | uint32(vpc) }           //nolint:gosec // up to nat.MaxVPCs
func zoneOf(vpc int) int    { return ovnlocal.FirstZone - 1 + vpc } // up to 65511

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

func family[T any](all []T, addr func(T) netip.Addr, v4 bool) (out []T) {
	for _, a := range all {
		if addr(a).Is4() == v4 {
			out = append(out, a)
		}
	}
	return out
}

func joined[T any](all []T, f func(T) string) string {
	var s []string
	for _, a := range all {
		s = append(s, f(a))
	}
	return strings.Join(s, ", ")
}

// table is the script for nft that replaces our table, in one transaction. No packet meets a part of it, and open
// connections go on: what they are translated to is with the kernel's connections.
//
// "accept" ends only our own chain: whatever another table drops is dropped. And "drop" here is final.
func (t *Translator) table(want nat.State) string {
	s := &strings.Builder{}
	p := func(format string, args ...any) { fmt.Fprintf(s, format+"\n", args...) }
	set := func(name, kind string, elements string) {
		if elements != "" {
			elements = " elements = { " + elements + " };"
		}
		p("\tset %s { type %s;%s }", name, kind, elements)
	}
	vpcs, mappings := slices.Sorted(slices.Values(want.VPCs)), slices.Clone(want.Mappings)
	slices.SortFunc(mappings, func(a, b nat.Mapping) int { return cmp.Or(cmp.Compare(a.VPC, b.VPC), a.Inner.Compare(b.Inner)) })
	never := slices.Clone(want.Never)
	slices.SortFunc(never, netip.Addr.Compare)
	never = slices.Compact(never)
	all, out := fmt.Sprintf("%q", nat.PortPrefix+"*"), fmt.Sprintf("%q", t.Interface)

	p("table inet %s\ndelete table inet %s\ntable inet %s {", tableName, tableName, tableName)
	for _, v4 := range []bool{true, false} {
		n, kind, l3, world := "4", "ipv4_addr", "ip", ""
		if !v4 {
			n, kind, l3 = "6", "ipv6_addr", "ip6"
			world = joined(world6, netip.Prefix.String)
		}
		mine := family(mappings, func(m nat.Mapping) netip.Addr { return m.Inner }, v4)
		var public []netip.Addr
		for _, m := range mine {
			public = append(public, m.Address)
		}
		slices.SortFunc(public, netip.Addr.Compare)
		set("vms"+n, "ifname . "+kind, joined(mine, func(m nat.Mapping) string { return fmt.Sprintf("%q . %s", nat.Port(m.VPC), m.Inner) }))
		set("known"+n, "mark . "+kind, joined(mine, func(m nat.Mapping) string { return fmt.Sprintf("%#x . %s", markOf(m.VPC), m.Inner) }))
		set("public"+n, kind, joined(slices.Compact(public), netip.Addr.String))
		set("never"+n, kind, joined(family(never, func(a netip.Addr) netip.Addr { return a }, v4), netip.Addr.String))
		set("open"+n, kind+"; flags interval", joined(family(t.AllowPrivate, netip.Prefix.Addr, v4), netip.Prefix.String))
		set("closed"+n, kind+"; flags interval", joined(family(append(slices.Clone(closed4), closed6...), netip.Prefix.Addr, v4), netip.Prefix.String))
		if world != "" {
			set("world6", kind+"; flags interval", world)
		}
		p("\tct timeout dns%s { protocol udp; l3proto %s; policy = { unreplied : 5s, replied : 5s }; }", n, l3)
	}

	// Each VPC has a zone of its own for what its VMs send, as they may have the same addresses. An answer comes to the
	// host's address, of which each port belongs to one VM only. This is before the kernel puts fragments together (-400):
	// else those of two VPCs would get into one packet.
	p("\tchain zones { type filter hook prerouting priority -450; policy accept;")
	if len(vpcs) > 0 {
		p("\t\tct original zone set iifname map { %s }", joined(vpcs, func(v int) string { return fmt.Sprintf("%q : %d", nat.Port(v), zoneOf(v)) }))
	}
	p("\t}")
	// The mark says of which VPC a packet is, for the policy routes.
	p("\tchain marks { type filter hook prerouting priority mangle; policy accept;")
	if len(vpcs) > 0 {
		p("\t\tmeta mark set iifname map { %s }", joined(vpcs, func(v int) string { return fmt.Sprintf("%q : %#x", nat.Port(v), markOf(v)) }))
		p("\t\tiifname != %s ct direction reply meta mark set ct original zone map { %s }", all, joined(vpcs, func(v int) string { return fmt.Sprintf("%d : %#x", zoneOf(v), markOf(v)) }))
	}
	// An answer to a VPC that is gone: its connections are about to end. Without a mark it would take the way of the host.
	p("\t\tiifname != %s ct direction reply ct original zone >= %d meta mark & %#x != %#x drop", all, ovnlocal.FirstZone, uint32(markMask), uint32(Mark))
	p("\t}")
	// With TCP a reset, as Linux sends few ICMP errors to one address.
	// What the host itself says about a packet has the mark of that one (fwmark_reflect), so it gets to the VM. Only one goes
	// the way of the host, translated like the connection that it is about: that an answer from the outside is too large for
	// the VPC. A refusal to a VM without a block must not go that way.
	p("\tchain errors { type filter hook output priority -450; policy accept;")
	if len(vpcs) > 0 {
		p("\t\tct original zone set meta mark map { %s }", joined(vpcs, func(v int) string { return fmt.Sprintf("%#x : %d", markOf(v), zoneOf(v)) }))
	}
	p("\t}")
	outwards := fmt.Sprintf("meta mark & %#x == %#x meta mark set 0", uint32(markMask), uint32(Mark))
	p("\tchain outwards { type route hook output priority mangle; policy accept;")
	p("\t\ticmp type destination-unreachable icmp code frag-needed ct state related meta mark . ip daddr != @known4 %s", outwards)
	p("\t\ticmpv6 type packet-too-big ct state related meta mark . ip6 daddr != @known6 %s", outwards)
	p("\t}")
	p("\tchain refuse {\n\t\tmeta l4proto tcp reject with tcp reset\n\t\treject with icmpx admin-prohibited\n\t}")
	// Nothing of a VPC is for the host itself: not what a VM sends, and not an answer to a VM that has an address which the
	// host has too, as Linux looks for its own addresses first.
	p("\tchain input { type filter hook input priority filter; policy accept;")
	p("\t\tiifname %s goto refuse", all)
	p("\t\tmeta mark & %#x == %#x drop", uint32(markMask), uint32(Mark))
	p("\t}")
	p("\tchain forward { type filter hook forward priority filter; policy accept;")
	p("\t\tiifname != %s oifname %s ct direction reply ct state established,related accept", all, all)
	p("\t\tiifname != %s oifname %s drop", all, all)
	p("\t\tiifname != %s accept", all)
	if t.Interface == "" { // it is switched off
		p("\t\tgoto refuse")
	} else {
		p("\t\toifname != %s goto refuse", out)
	}
	p("\t\tiifname . ip saddr != @vms4 goto refuse")
	p("\t\tiifname . ip6 saddr != @vms6 goto refuse")
	p("\t\tjump destination")
	p("\t\tct state established,related accept")
	p("\t\tct state invalid drop")
	// A connection that the VM had on another host, or before its block was another one.
	p("\t\ttcp flags & (syn | ack | rst) == ack reject with tcp reset")
	p("\t\ttcp flags & (fin | syn | rst | ack) != syn drop")
	p("\t\tmeta nfproto ipv4 udp dport 53 ct timeout set \"dns4\"")
	p("\t\tmeta nfproto ipv6 udp dport 53 ct timeout set \"dns6\"")
	p("\t\tmeta l4proto { tcp, udp } accept")
	p("\t\ticmp type echo-request accept")
	p("\t\ticmpv6 type echo-request accept")
	p("\t\tgoto refuse")
	p("\t}")
	p("\tchain destination {")
	// Another table changed where it goes, for example to a Service of Kubernetes or a published port of Docker.
	p("\t\tct status dnat goto refuse")
	p("\t\tip daddr @never4 goto refuse")
	p("\t\tip6 daddr @never6 goto refuse")
	// Geneve and VXLAN, whose receivers believe the address of the sender. To another host this packet comes from this
	// host, so it would take it for one of the tunnel, with whatever VPC it names. This does not depend on the addresses
	// of the hosts, which may be news.
	p("\t\tudp dport { 4789, 6081, 8472 } goto refuse")
	p("\t\tip daddr @open4 return")
	p("\t\tip6 daddr @open6 return")
	p("\t\tip daddr @closed4 goto refuse")
	p("\t\tip6 daddr != @world6 goto refuse")
	p("\t\tip6 daddr @closed6 goto refuse")
	p("\t}")
	// Before the chains of others, such as the masquerade of Docker or Kubernetes: the first one that translates counts,
	// and theirs would take a port of somebody else's block.
	p("\tchain translate { type nat hook postrouting priority srcnat - 1; policy accept;")
	for _, m := range mappings {
		l3, protocols, to := "ip", "tcp, udp, icmp", m.Address.String()
		if m.Inner.Is6() {
			l3, protocols, to = "ip6", "tcp, udp, icmpv6", "["+to+"]"
		}
		p("\t\tiifname %q %s saddr %s meta l4proto { %s } snat %s to %s:%d-%d", nat.Port(m.VPC), l3, m.Inner, protocols, l3, to, m.First, m.Last)
	}
	p("\t}")
	// Whatever went wrong above: nothing leaves with an inner address. And Open vSwitch gets no mark, as it would look for
	// the way of its tunnels by it.
	p("\tchain last { type filter hook postrouting priority srcnat + 50; policy accept;")
	p("\t\toifname %s meta mark set 0 accept", all)
	p("\t\tiifname != %s accept", all)
	p("\t\tip saddr @public4 accept")
	p("\t\tip6 saddr @public6 accept")
	p("\t\tdrop")
	p("\t}\n}")
	return s.String()
}
