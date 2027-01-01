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

// Mark is what the marks and the routing tables of the VPCs begin at. The number of the VPC is in the last 10 bits. What goes by the forwarders, out or in, has
// byEdge in its mark as well: in one VPC, some VMs may leave by the host and others by an address of their own. markMask leaves the number and that out.
const Mark, byEdge, numbers, markMask = 0x5ec00000, 0x10000, 0x3ff, 0xfffefc00

// forwarders is the mark, and the table, of what goes to the forwarders. No VPC has this number.
const forwarders = Mark | 1023

func markOf(vpc int) uint32 { return Mark | uint32(vpc) }           //nolint:gosec // up to nat.MaxVPCs
func edgeOf(vpc int) uint32 { return markOf(vpc) | byEdge }         // of the same VPC, by the forwarders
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

// vm is an address in a VPC, with all its blocks.
type vm struct {
	nat.From
	blocks []nat.Mapping
}

func vmsOf(all []nat.Mapping) (vms []vm) {
	all = slices.Clone(all)
	slices.SortFunc(all, func(a, b nat.Mapping) int {
		return cmp.Or(cmp.Compare(a.VPC, b.VPC), a.Inner.Compare(b.Inner), a.Address.Compare(b.Address), cmp.Compare(a.First, b.First))
	})
	for _, m := range all {
		if len(vms) == 0 || vms[len(vms)-1].From != m.From() {
			vms = append(vms, vm{From: m.From()})
		}
		last := &vms[len(vms)-1]
		last.blocks = append(last.blocks, m)
	}
	return vms
}

// own is its whole address, or nil.
func (m vm) own() *nat.Mapping {
	for i := range m.blocks {
		if m.blocks[i].Whole() {
			return &m.blocks[i]
		}
	}
	return nil
}

// turned: its new connections go by ports of an address behind the forwarders.
func (m vm) turned() bool {
	return m.own() == nil && slices.ContainsFunc(m.blocks, func(b nat.Mapping) bool { return b.Public && !b.Rests })
}

// chain is the name of the one that translates for it.
func (m vm) chain() string {
	return fmt.Sprintf("vpc%d-%s", m.VPC, strings.ReplaceAll(m.Inner.String(), ":", "_"))
}

// ports are those for new connections.
func (m vm) ports() (n int) {
	for _, b := range m.blocks {
		if !b.Rests {
			n += b.Size()
		}
	}
	return n
}

// byChance are the rules that take one of the blocks, each as often as its share. The largest is first, so most connections
// meet one or two of them. One rule with a map would do, but nft has none for IPv6 with an address and ports.
func (m vm) byChance(l3 string) (rules []string) {
	if own := m.own(); own != nil {
		return []string{fmt.Sprintf("snat %s to %s", l3, own.Address)}
	}
	open := slices.DeleteFunc(slices.Clone(m.blocks), func(b nat.Mapping) bool { return b.Rests })
	left := 0
	for i, b := range open {
		if b.Share == 0 {
			open[i].Share = b.Size()
		}
		left += open[i].Share
	}
	slices.SortStableFunc(open, func(a, b nat.Mapping) int { return cmp.Compare(b.Share, a.Share) })
	for i, b := range open {
		chance, to := "", b.Address.String()
		if i < len(open)-1 {
			chance = fmt.Sprintf("numgen random mod %d < %d ", left, b.Share)
		}
		if b.Address.Is6() {
			to = "[" + to + "]"
		}
		rules = append(rules, fmt.Sprintf("%ssnat %s to %s:%d-%d", chance, l3, to, b.First, b.Last))
		left -= b.Share
	}
	return rules
}

// busyAt is with how many new connections somebody is busy who has this many ports: so few that between two looks at all connections
// (nat.Look) nobody uses more than 0.41 of them without being busy.
func busyAt(ports int) (rate, burst int) { return max(1, ports/64), max(1, ports/4) }

// table is our table as nft reads it. Each address of a VPC has a chain, and all else is before those or after them.
type table struct {
	before, after string
	chains        []chain
}

type chain struct{ name, rules string }

const headline = "table inet " + tableName

// whole is the script that replaces our table, in one transaction. No packet meets a part of it, and open connections go on: what they
// are translated to is with the kernel's connections.
func (t *table) whole() string {
	s := &strings.Builder{}
	fmt.Fprintf(s, "%s\ndelete %s\n%s {\n%s", headline, headline, headline, t.before)
	for _, c := range t.chains {
		fmt.Fprintf(s, "\tchain %s {\n%s\t}\n", c.name, c.rules)
	}
	s.WriteString(t.after + "}\n")
	return s.String()
}

// since is the script for a table that is as old says. If only blocks of VMs differ, it changes only their chains: with 1,000 VMs
// the whole takes the kernel a third of a second, and it would forget who is busy.
func (t *table) since(old *table) string {
	if old == nil || t.before != old.before || t.after != old.after || !slices.EqualFunc(t.chains, old.chains, func(a, b chain) bool { return a.name == b.name }) {
		return t.whole()
	}
	flush, fill := &strings.Builder{}, &strings.Builder{}
	for i, c := range t.chains {
		if c.rules != old.chains[i].rules {
			fmt.Fprintf(flush, "flush chain inet %s %s\n", tableName, c.name)
			fmt.Fprintf(fill, "\tchain %s {\n%s\t}\n", c.name, c.rules)
		}
	}
	if fill.Len() == 0 {
		return ""
	}
	return fmt.Sprintf("%s%s {\n%s}\n", flush, headline, fill)
}

// table says how it has to be. "accept" ends only our own chain: whatever another table drops is dropped. And "drop" here is final.
func (t *Translator) table(want nat.State) *table {
	r, s := &table{}, &strings.Builder{}
	p := func(format string, args ...any) { fmt.Fprintf(s, format+"\n", args...) }
	set := func(name, kind string, elements string) {
		if elements != "" {
			elements = " elements = { " + elements + " };"
		}
		p("\tset %s { type %s;%s }", name, kind, elements)
	}
	vpcs, vms := slices.Sorted(slices.Values(want.VPCs)), vmsOf(want.Mappings)
	never := slices.Clone(want.Never)
	slices.SortFunc(never, netip.Addr.Compare)
	never = slices.Compact(never)
	all, public := fmt.Sprintf("%q", nat.PortPrefix+"*"), fmt.Sprintf("%q", want.Public.Device)
	shared, dedicated := kinds(want)
	// edged are those with something that goes by the forwarders. On a host without one, all is as if there were no such thing. mixed are the shared ones of them.
	edged := byForwarders(want)
	mixed := slices.DeleteFunc(slices.Clone(edged), func(v int) bool { return slices.Contains(dedicated, v) })
	theirs := "{ " + joined(edged, func(v int) string { return fmt.Sprintf("%#x", edgeOf(v)) }) + " }"
	zones := func(of []int, mark func(int) uint32) string {
		return joined(of, func(v int) string { return fmt.Sprintf("%d : %#x", zoneOf(v), mark(v)) })
	}
	devices := func(of []int, mark func(int) uint32) []string {
		var all []string
		for _, v := range of {
			all = append(all, fmt.Sprintf("%q : %#x", nat.Port(v), mark(v)))
		}
		return all
	}
	// The marks that packets of a VPC may have.
	marksOf := func(vpc int) (all []uint32) {
		if slices.Contains(shared, vpc) {
			all = append(all, markOf(vpc))
		}
		if slices.Contains(edged, vpc) {
			all = append(all, edgeOf(vpc))
		}
		return all
	}
	hasPublic := want.Public.Device != ""
	var owners []vm // those with a whole address
	for _, m := range vms {
		if m.own() != nil {
			owners = append(owners, m)
		}
	}
	// own is a map for the owners of a family, or "": from key to value.
	own := func(v4 bool, all []vm, key, value func(vm) string) string {
		of := family(all, func(m vm) netip.Addr { return m.Inner }, v4)
		if len(of) == 0 {
			return ""
		}
		return "{ " + joined(of, func(m vm) string { return key(m) + " : " + value(m) }) + " }"
	}
	at := func(m vm) string { return fmt.Sprintf("%q . %s", nat.Port(m.VPC), m.Inner) }
	address := func(m vm) string { return m.own().Address.String() }
	zone := func(m vm) string { return fmt.Sprint(zoneOf(m.VPC)) }
	edge := func(m vm) string { return fmt.Sprintf("%#x", edgeOf(m.VPC)) }
	both := []struct {
		v4     bool
		l3, to string
	}{{true, "ip", "4"}, {false, "ip6", "6"}}
	// A VPC that goes over from the one way to the other has both for a while, and so may a VM of it. What is new goes by the way of the VM, and what it has open by that of the
	// connection (also UDP without an answer, which is not established): turned are the VMs whose way is by the forwarders, and edges and ours the addresses of each way.
	between := func(f func(nat.Mapping) bool) []nat.Mapping {
		return slices.DeleteFunc(slices.Clone(want.Mappings), func(m nat.Mapping) bool { return !slices.Contains(mixed, m.VPC) || m.Whole() || !f(m) })
	}
	edges, ours := between(func(m nat.Mapping) bool { return m.Public }), between(func(m nat.Mapping) bool { return !m.Public })
	if len(edges) == 0 {
		ours = nil
	}
	turned := slices.DeleteFunc(slices.Clone(vms), func(m vm) bool { return !slices.Contains(mixed, m.VPC) || !m.turned() })
	var rest []vm // those that only keep what they have open
	for _, m := range vms {
		if m.ports() == 0 {
			rest = append(rest, m)
		}
	}

	// One set for all: with one in each rule, the time to write them would grow with the square of their number.
	p("\tset protocols { type inet_proto; elements = { tcp, udp, icmp, icmpv6 }; }")
	for _, v4 := range []bool{true, false} {
		n, kind, l3, world := "4", "ipv4_addr", "ip", ""
		if !v4 {
			n, kind, l3 = "6", "ipv6_addr", "ip6"
			world = joined(world6, netip.Prefix.String)
		}
		mine := family(vms, func(m vm) netip.Addr { return m.Inner }, v4)
		var public []netip.Addr
		for _, m := range mine {
			for _, b := range m.blocks {
				public = append(public, b.Address)
			}
		}
		slices.SortFunc(public, netip.Addr.Compare)
		set("vms"+n, "ifname . "+kind, joined(mine, at))
		set("known"+n, "mark . "+kind, joined(mine, func(m vm) string {
			return joined(marksOf(m.VPC), func(mark uint32) string { return fmt.Sprintf("%#x . %s", mark, m.Inner) })
		}))
		if len(owners) > 0 {
			set("owners"+n, "ifname . "+kind, joined(family(owners, func(m vm) netip.Addr { return m.Inner }, v4), at))
		}
		if len(edges) > 0 {
			of := func(all []nat.Mapping) string {
				var addresses []netip.Addr
				for _, m := range family(all, func(m nat.Mapping) netip.Addr { return m.Address }, v4) {
					addresses = append(addresses, m.Address)
				}
				slices.SortFunc(addresses, netip.Addr.Compare)
				return joined(slices.Compact(addresses), netip.Addr.String)
			}
			set("turned"+n, "ifname . "+kind, joined(family(turned, func(m vm) netip.Addr { return m.Inner }, v4), at))
			set("edges"+n, kind, of(edges))
			set("ours"+n, kind, of(ours))
		}
		// Who opens many connections (busy). It is there for two looks of the agent.
		p("\tset busy%s { type mark . %s; flags dynamic, timeout; timeout 1s; size 65536; }", n, kind)
		set("public"+n, kind, joined(slices.Compact(public), netip.Addr.String))
		if len(rest) > 0 {
			set("resting"+n, "ifname . "+kind, joined(family(rest, func(m vm) netip.Addr { return m.Inner }, v4), at))
		}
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
	// With a whole address both directions are in that zone. So a packet of its VM belongs to a connection that came from outside, or to any that the VM opened,
	// by this address or by another one. The first zone that is set counts.
	p("\tchain zones { type filter hook prerouting priority -450; policy accept;")
	for _, f := range both {
		if all := own(f.v4, owners, at, zone); all != "" {
			p("\t\tct zone set iifname . %s saddr map %s", f.l3, all)
		}
		if all := own(f.v4, owners, address, zone); all != "" && hasPublic {
			p("\t\tiifname %s ct zone set %s daddr map %s", public, f.l3, all)
		}
	}
	if len(vpcs) > 0 {
		p("\t\tct original zone set iifname map { %s }", joined(vpcs, func(v int) string { return fmt.Sprintf("%q : %d", nat.Port(v), zoneOf(v)) }))
	}
	p("\t}")
	// The mark says of which VPC a packet is, for the policy routes.
	p("\tchain marks { type filter hook prerouting priority mangle; policy accept;")
	if len(vpcs) > 0 {
		p("\t\tmeta mark set iifname map { %s }", strings.Join(append(devices(shared, markOf), devices(dedicated, edgeOf)...), ", "))
	}
	if len(mixed) > 0 {
		p("\t\tct reply zone >= %d meta mark set iifname map { %s }", ovnlocal.FirstZone, strings.Join(devices(mixed, edgeOf), ", "))
	}
	if len(edges) > 0 {
		to := func(mark func(int) uint32) string { return strings.Join(devices(mixed, mark), ", ") }
		for _, f := range both {
			p("\t\tiifname . %s saddr @turned%s meta mark set iifname map { %s }", f.l3, f.to, to(edgeOf))
			p("\t\tct status confirmed ct reply %s daddr @edges%s meta mark set iifname map { %s }", f.l3, f.to, to(edgeOf))
			p("\t\tct status confirmed ct reply %s daddr @ours%s meta mark set iifname map { %s }", f.l3, f.to, to(markOf))
		}
	}
	if hasPublic {
		// A forwarder may have an old table, and then this is for a connection that nobody has here. Only the looks of the forwarders, and the answers
		// to ours, are for the host itself.
		p("\t\tiifname %s meta mark set 0", public)
		p("\t\tiifname %s icmpv6 type { echo-request, echo-reply, nd-neighbor-solicit, nd-neighbor-advert } ip6 saddr fe80::/10 accept", public)
		if len(edged) > 0 {
			p("\t\tiifname %s ct direction reply ct state established,related meta mark set ct original zone map { %s }", public, zones(edged, edgeOf))
		}
		// And what somebody outside began: with an address that is open here, or a connection that is.
		for _, f := range both {
			open := slices.DeleteFunc(slices.Clone(owners), func(m vm) bool { return !m.own().In })
			shut := slices.DeleteFunc(slices.Clone(owners), func(m vm) bool { return m.own().In })
			if all := own(f.v4, open, address, edge); all != "" {
				p("\t\tiifname %s ct direction original meta mark set %s daddr map %s", public, f.l3, all)
			}
			if all := own(f.v4, shut, address, edge); all != "" {
				p("\t\tiifname %s ct direction original ct state established,related meta mark set %s daddr map %s", public, f.l3, all)
			}
		}
		p("\t\tiifname %s meta mark 0 drop", public)
		p("\t\tiifname %s accept", public)
	}
	if len(shared) > 0 {
		p("\t\tiifname != %s ct direction reply meta mark set ct original zone map { %s }", all, zones(shared, markOf))
	}
	// An answer to a VPC that is gone: its connections are about to end. Without a mark it would take the way of the host.
	p("\t\tiifname != %s ct direction reply ct original zone >= %d meta mark & %#x != %#x drop", all, ovnlocal.FirstZone, uint32(markMask), uint32(Mark))
	p("\t}")
	// With TCP a reset, as Linux sends few ICMP errors to one address.
	// What the host itself says about a packet has the mark of that one (fwmark_reflect), so it gets to the VM. Only one goes
	// the way of the host, translated like the connection that it is about: that an answer from the outside is too large for
	// the VPC. A refusal to a VM without a block must not go that way.
	p("\tchain errors { type filter hook output priority -450; policy accept;")
	zoned := func(vpc int) string {
		return joined(marksOf(vpc), func(mark uint32) string { return fmt.Sprintf("%#x : %d", mark, zoneOf(vpc)) })
	}
	with := slices.DeleteFunc(slices.Clone(vpcs), func(v int) bool { return !slices.ContainsFunc(owners, func(m vm) bool { return m.VPC == v }) })
	if len(with) > 0 {
		p("\t\tct zone set meta mark map { %s }", joined(with, zoned))
	}
	if len(vpcs) > 0 {
		p("\t\tct original zone set meta mark map { %s }", joined(vpcs, zoned))
	}
	p("\t}")
	outwards := fmt.Sprintf("meta mark & %#x == %#x meta mark set 0", uint32(markMask), uint32(Mark))
	p("\tchain outwards { type route hook output priority mangle; policy accept;")
	if hasPublic && len(edged) > 0 {
		p("\t\ticmp type destination-unreachable icmp code frag-needed ct state related meta mark . ip daddr != @known4 meta mark %s meta mark set %#x accept", theirs, forwarders)
		p("\t\ticmpv6 type packet-too-big ct state related meta mark . ip6 daddr != @known6 meta mark %s meta mark set %#x accept", theirs, forwarders)
	}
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
	if len(owners) > 0 && hasPublic {
		// For a whole address, which the chain inwards has changed to that of its VM. Whether the VM lets it in is up to its groups, in OVN.
		p("\t\tiifname %s oifname . ip daddr @owners4 goto arrives", public)
		p("\t\tiifname %s oifname . ip6 daddr @owners6 goto arrives", public)
	}
	p("\t\tiifname != %s oifname %s drop", all, all)
	p("\t\tiifname != %s accept", all)
	// Each kind leaves by its own way, or not at all.
	not := func(device string) string {
		if device == "" {
			return "" // there is none
		}
		return fmt.Sprintf("oifname != %q ", device)
	}
	if len(edged) == 0 {
		p("\t\t%sgoto refuse", not(t.Interface))
	} else {
		p("\t\tmeta mark %s %sgoto refuse", theirs, not(want.Public.Device))
		p("\t\tmeta mark != %s %sgoto refuse", theirs, not(t.Interface))
	}
	p("\t\tiifname . ip saddr != @vms4 goto refuse")
	p("\t\tiifname . ip6 saddr != @vms6 goto refuse")
	p("\t\tjump destination")
	p("\t\tct state established,related accept")
	p("\t\tct state invalid drop")
	// With an address of its own, a VM goes on with a connection that only another host knows: it is translated to the same there. So after a live
	// move such a packet must not get the reset. Public load balancers will put their rules there too.
	p("\t\tjump middle")
	// A connection that the VM had on another host, or before its block was another one.
	p("\t\ttcp flags & (syn | ack | rst) == ack reject with tcp reset")
	p("\t\ttcp flags & (fin | syn | rst | ack) != syn drop")
	if len(rest) > 0 {
		p("\t\tiifname . ip saddr @resting4 goto refuse")
		p("\t\tiifname . ip6 saddr @resting6 goto refuse")
	}
	p("\t\tmeta nfproto ipv4 udp dport 53 ct timeout set \"dns4\"")
	p("\t\tmeta nfproto ipv6 udp dport 53 ct timeout set \"dns6\"")
	p("\t\tmeta l4proto { tcp, udp } accept")
	p("\t\ticmp type echo-request accept")
	p("\t\ticmpv6 type echo-request accept")
	p("\t\tgoto refuse")
	p("\t}")
	p("\tchain middle {")
	if len(owners) > 0 {
		for _, f := range both {
			p("\t\tiifname . %s saddr @owners%s tcp flags & (fin | syn | rst | ack) == ack accept", f.l3, f.to)
		}
	}
	p("\t}")
	if len(owners) > 0 && hasPublic {
		p("\tchain arrives {")
		p("\t\tct state established,related accept")
		p("\t\tct state invalid drop")
		p("\t\tmeta l4proto { tcp, udp } accept")
		p("\t\ticmp type echo-request accept")
		p("\t\ticmpv6 type echo-request accept")
		p("\t\tdrop")
		p("\t}")
		// Before the chains of others, as with translate.
		p("\tchain inwards { type nat hook prerouting priority dstnat - 1; policy accept;")
		for _, f := range both {
			if all := own(f.v4, slices.DeleteFunc(slices.Clone(owners), func(m vm) bool { return !m.own().In }), address, func(m vm) string { return m.Inner.String() }); all != "" {
				p("\t\tiifname %s meta l4proto @protocols dnat %s to %s daddr map %s", public, f.l3, f.l3, all)
			}
		}
		p("\t}")
	}
	p("\tchain destination {")
	// Another table changed where it goes, for example to a Service of Kubernetes or a published port of Docker. An answer to somebody outside has that from us.
	p("\t\tct direction original ct status dnat goto refuse")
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
	r.before = s.String()
	for _, m := range vms {
		l3, n := "ip", "4"
		if m.Inner.Is6() {
			l3, n = "ip6", "6"
		}
		s.Reset()
		// It sees only the first packet of each connection.
		if ports := m.ports(); m.own() == nil && (ports < t.MaxPorts || slices.Contains(dedicated, m.VPC) || m.turned()) { // of a public address, only the provider knows the most
			rate, burst := busyAt(ports)
			p("\t\tlimit rate over %d/second burst %d packets update @busy%s { meta mark . %s saddr }", rate, burst, n, l3)
		}
		for _, rule := range m.byChance(l3) {
			p("\t\tmeta l4proto @protocols %s", rule)
		}
		r.chains = append(r.chains, chain{m.chain(), s.String()})
	}
	s.Reset()
	p("\tchain translate { type nat hook postrouting priority srcnat - 1; policy accept;")
	for _, v4 := range []bool{true, false} {
		l3 := map[bool]string{true: "ip", false: "ip6"}[v4]
		if mine := family(vms, func(m vm) netip.Addr { return m.Inner }, v4); len(mine) > 0 {
			p("\t\tiifname . %s saddr vmap { %s }", l3, joined(mine, func(m vm) string { return fmt.Sprintf("%q . %s : goto %s", nat.Port(m.VPC), m.Inner, m.chain()) }))
		}
	}
	p("\t}")
	// Whatever went wrong above: nothing leaves with an inner address. And Open vSwitch gets no mark, as it would look for
	// the way of its tunnels by it.
	p("\tchain last { type filter hook postrouting priority srcnat + 50; policy accept;")
	if hasPublic {
		p("\t\toifname %s meta mark set 0", public)
	}
	p("\t\toifname %s meta mark set 0 accept", all)
	p("\t\tiifname != %s accept", all)
	p("\t\tip saddr @public4 accept")
	p("\t\tip6 saddr @public6 accept")
	p("\t\tdrop")
	p("\t}")
	r.after = s.String()
	return r
}

// byForwarders are the VPCs with something that goes by the forwarders: all of it, or only some VMs.
func byForwarders(want nat.State) []int {
	_, all := kinds(want)
	for _, m := range want.Mappings {
		if (m.Whole() || m.Public) && !slices.Contains(all, m.VPC) {
			all = append(all, m.VPC)
		}
	}
	slices.Sort(all)
	return all
}

// kinds are the numbers of the VPCs, by how they leave.
func kinds(want nat.State) (shared, dedicated []int) {
	for _, v := range slices.Sorted(slices.Values(want.VPCs)) {
		if slices.Contains(want.Dedicated, v) {
			dedicated = append(dedicated, v)
		} else {
			shared = append(shared, v)
		}
	}
	return shared, dedicated
}
