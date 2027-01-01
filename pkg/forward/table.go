// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"cmp"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Table is what a forwarder goes by.
type Table struct {
	// History is the life of the provider's store that it is from.
	History string
	// Public are all addresses that this forwarder passes on. What comes for one of them and is in no grain, and not for a whole one, is dropped.
	Public []netip.Prefix
	// Grains say which host has a piece, by the number of its port at the switch public.
	Grains map[Grain]int32
	// Whole are the addresses that one interface has for itself. They are asked before the grains.
	Whole map[netip.Addr]Whole
}

// Whole says where such an address is, by the numbers of the hosts. In the moment of a live move several have it.
type Whole struct {
	// To is the one that gets what comes from outside. 0: nobody.
	To int32
	// From are those that may send as it, the lowest first.
	From []int32
}

// Grain is the smallest piece of an address: dataplane.SmallestPiece ports from First on. The kernel finds the one of a packet with one
// look, whatever the size of the piece is.
type Grain struct {
	Address netip.Addr
	First   uint16
}

const tableName = "ectobase-forwarder"

// Mark marks what goes to edge0, and the routing table that sends it there has this number. Others see that mark, and may use the bits of it that are not in markMask: so it
// says nothing about the host. Only once all of their rules are over, the mark becomes Mark and the number of the host.
const Mark, markMask = 0x5f000000, 0xff000000

func markOf(host int32) uint32 { return Mark | uint32(host) } //nolint:gosec // up to dataplane.LastPort

// nobody is the address of the neighbour that all goes to. The last chain gives each packet the MAC of its host.
var nobody, nobodyMAC = dataplane.PublicAddress(0), dataplane.PublicMAC(0)

// of is the name of a set for the family of an address.
func of(a netip.Addr, set string) string {
	if a.Is4() {
		return set + "4"
	}
	return set + "6"
}

func (t *Table) hosts() map[int32]bool {
	all := map[int32]bool{}
	for _, h := range t.Grains {
		all[h] = true
	}
	for _, w := range t.Whole {
		for _, h := range w.From {
			all[h] = true
		}
	}
	return all
}

// Hosts are the numbers of those that have something, the lowest first.
func (t *Table) Hosts() []int32 { return slices.Sorted(maps.Keys(t.hosts())) }

// Entries is how many the kernel has for all of it.
func (t *Table) Entries() int {
	n := len(t.Grains)
	for _, w := range t.Whole {
		n += len(w.From)
		if w.To != 0 {
			n++
		}
	}
	return n
}

// elementsOf are those of all pieces, by their set. In a map, the value is what the key leads to.
func (t *Table) elementsOf() map[string]map[string]string {
	all := map[string]map[string]string{}
	for _, set := range pieceSets {
		all[set] = map[string]string{}
	}
	for g, h := range t.Grains {
		all[of(g.Address, "pieces")][fmt.Sprintf("%s . %d", g.Address, g.First)] = fmt.Sprintf(" : %#x", markOf(h))
	}
	for a, w := range t.Whole {
		for _, h := range w.From {
			all[of(a, "owners")][fmt.Sprintf("%s . %s", a, dataplane.PublicMAC(h))] = ""
		}
		if w.To != 0 {
			all[of(a, "whole")][a.String()] = fmt.Sprintf(" : %#x", markOf(w.To))
		}
	}
	return all
}

// pieceSets are the sets that say who has which addresses and ports.
var pieceSets = []string{"pieces4", "pieces6", "whole4", "whole6", "owners4", "owners6"}

// script collects changes of elements.
type script struct{ strings.Builder }

// elements writes those of one set, many in each line: one line with all of them takes nft no longer.
func (s *script) elements(verb, set string, all []string) {
	slices.Sort(all)
	for some := range slices.Chunk(all, 10000) {
		_, _ = fmt.Fprintf(s, "%s element %s { %s }\n", verb, set, strings.Join(some, ", "))
	}
}

const (
	inet    = "inet " + tableName + " "
	netdev  = "netdev " + tableName + " "
	macs    = netdev + "mac"
	senders = inet + "senders"
)

// since is the script that turns old into t, in one transaction: a packet meets the old table or the new one. answers is only for a whole
// new table: whether the hosts get answers to their looks.
func (t *Table) since(old *Table, answers bool) string {
	if t == old {
		return ""
	}
	s := &script{}
	whole := old == nil || old.History != t.History
	if whole {
		s.WriteString(t.rules(answers))
		old = &Table{}
	}
	goneMAC, goneSender, newMAC, newSender := []string{}, []string{}, []string{}, []string{}
	had, has := old.hosts(), t.hosts()
	for h := range had {
		if !has[h] {
			goneMAC, goneSender = append(goneMAC, fmt.Sprintf("%#x", markOf(h))), append(goneSender, fmt.Sprintf("%s . %#x", dataplane.PublicMAC(h), markOf(h)))
		}
	}
	for h := range has {
		if !had[h] {
			newMAC, newSender = append(newMAC, fmt.Sprintf("%#x : %s", markOf(h), dataplane.PublicMAC(h))), append(newSender, fmt.Sprintf("%s . %#x", dataplane.PublicMAC(h), markOf(h)))
		}
	}
	gone, added := map[string][]string{}, map[string][]string{}
	before, now := old.elementsOf(), t.elementsOf()
	for _, set := range pieceSets {
		for key, to := range before[set] {
			if is, there := now[set][key]; !there || is != to {
				gone[set] = append(gone[set], key)
			}
		}
		for key, to := range now[set] {
			if was, there := before[set][key]; !there || was != to {
				added[set] = append(added[set], key+to)
			}
		}
	}
	s.elements("delete", macs, goneMAC)
	s.elements("delete", senders, goneSender)
	for _, set := range pieceSets {
		s.elements("delete", inet+set, gone[set])
	}
	s.elements("add", macs, newMAC)
	s.elements("add", senders, newSender)
	for _, set := range pieceSets {
		s.elements("add", inet+set, added[set])
	}
	if whole || !slices.Equal(old.Public, t.Public) {
		if !whole {
			_, _ = fmt.Fprintf(s, "flush set %s\nflush set %s\n", inet+"public4", inet+"public6")
		}
		var v4, v6 []string
		for _, p := range t.Public {
			if p.Addr().Is4() {
				v4 = append(v4, p.String())
			} else {
				v6 = append(v6, p.String())
			}
		}
		s.elements("add", inet+"public4", v4)
		s.elements("add", inet+"public6", v6)
	}
	return s.String()
}

// Why a packet was dropped.
const (
	// WrongSender: a host sent something from an address or a port that is not its own.
	WrongSender = "wrong_sender"
	// NoPiece: something came for a port that no host has.
	NoPiece = "no_piece"
	// Unsupported: it is neither TCP nor UDP nor a ping, nor an error about one of these.
	Unsupported = "unsupported"
)

// Reasons are all of them.
var Reasons = []string{WrongSender, NoPiece, Unsupported}

// portOf are the rules that write the grain of a packet's own port into its mark: that at the host. It is the source of what a host
// sends, and the destination of what comes for it. With a ping it is the ID, and with an error the port of the packet inside, which went the
// other way. The mark stays 0 if there is none.
func portOf(from string) string {
	grid := fmt.Sprintf("& %#x", 0x10000-dataplane.SmallestPiece)
	port, inner := "sport", 16 // the packet inside has it as its destination
	if from == "outside" {
		port, inner = "dport", 0
	}
	s := &strings.Builder{}
	p := func(format string, args ...any) { fmt.Fprintf(s, "\t\t"+format+"\n", args...) }
	p("meta l4proto { tcp, udp } meta mark set th %s %s return", port, grid)
	p("icmp type { echo-request, echo-reply } meta mark set icmp id %s return", grid)
	p("icmpv6 type { echo-request, echo-reply } meta mark set icmpv6 id %s return", grid)
	// Offsets in bits, from the header of ICMP on: 8 bytes, and then the packet inside. That of IPv4 has a header without options, and is
	// no later fragment, or there is no port in it.
	const v4 = "icmp type { destination-unreachable, time-exceeded, parameter-problem } @th,64,8 0x45 @th,112,16 & 0x1fff == 0"
	p("%s @th,136,8 { 6, 17 } meta mark set @th,%d,16 %s return", v4, 224+inner, grid)
	p("%s @th,136,8 1 @th,224,8 { 0, 8 } meta mark set @th,256,16 %s return", v4, grid)
	const v6 = "icmpv6 type { destination-unreachable, packet-too-big, time-exceeded, parameter-problem }"
	p("%s @th,112,8 { 6, 17 } meta mark set @th,%d,16 %s return", v6, 384+inner, grid)
	p("%s @th,112,8 58 @th,384,8 { 128, 129 } meta mark set @th,416,16 %s return", v6, grid)
	// The same with the header of a first fragment before that.
	const first = v6 + " @th,112,8 44 @th,400,16 & 0xfff8 == 0"
	p("%s @th,384,8 { 6, 17 } meta mark set @th,%d,16 %s return", first, 448+inner, grid)
	p("%s @th,384,8 58 @th,448,8 { 128, 129 } meta mark set @th,480,16 %s", first, grid)
	return s.String()
}

// rules are both tables without what is in their sets.
func (t *Table) rules(answers bool) string {
	ready := ""
	if answers {
		ready = fmt.Sprintf(" elements = { %q };", ovnlocal.PublicForwarder)
	}
	return strings.NewReplacer("$T", tableName, "$MASK", fmt.Sprintf("%#x", uint32(markMask)), "$MARK", fmt.Sprintf("%#x", uint32(Mark)), "$HISTORY", fmt.Sprintf("%q", t.History), "$EDGE", fmt.Sprintf("%q", ovnlocal.PublicForwarder), "$READY", ready, "$HOST", fmt.Sprintf("%q", ovnlocal.PublicHost), "$WAYS", fmt.Sprintf("%q", nat.PortPrefix+"*"), "$NOBODY", nobodyMAC,
		"$FROMHOST", portOf("host"), "$FROMOUTSIDE", portOf("outside")).Replace(`table inet $T
delete table inet $T
table netdev $T
delete table netdev $T
table netdev $T {
	comment $HISTORY
	map mac { type mark : ether_addr; }
	# All goes to one neighbour, and gets the MAC of its host here. Open vSwitch would take the mark for its own.
	chain last { type filter hook egress device $EDGE priority filter; policy accept;
		ether daddr $NOBODY ether daddr set meta mark map @mac
		ether daddr $NOBODY drop
		meta mark set 0
	}
}
table inet $T {
	map pieces4 { type ipv4_addr . mark : mark; }
	map pieces6 { type ipv6_addr . mark : mark; }
	set senders { type ether_addr . mark; }
	# Whole addresses: who gets what comes for one, and who may send as it.
	map whole4 { type ipv4_addr : mark; }
	map whole6 { type ipv6_addr : mark; }
	set owners4 { type ipv4_addr . ether_addr; }
	set owners6 { type ipv6_addr . ether_addr; }
	set public4 { type ipv4_addr; flags interval; auto-merge; }
	set public6 { type ipv6_addr; flags interval; auto-merge; }
	set answers { type ifname;$READY }
	counter wrong_sender { }
	counter no_piece { }
	counter unsupported { }
	# These rules never match. As they are there, the kernel puts fragments together before all of this: only the first one has a port. A rule with ct would do too,
	# but then the kernel would keep the connections of all that this router passes on for others.
	chain whole { type filter hook prerouting priority -350; policy accept;
		ip daddr 0.0.0.0 udp dport 0 tproxy ip to :1
		ip6 daddr :: udp dport 0 tproxy ip6 to :1
	}
	chain first { type filter hook prerouting priority raw; policy accept;
		# The tunnels have another port for each connection in them, so each would take two places of the kernel's table.
		udp dport 6081 fib daddr type local notrack
		iifname $EDGE goto from_host
		# This machine may be a host too. What comes for a VM of it, and what a VM sends, is the translator's, also if it goes to a public address.
		iifname { $HOST, $WAYS } accept
		ip daddr @public4 goto from_outside
		ip6 daddr @public6 goto from_outside
	}
	# What this machine itself says about a packet, for example that it is too large.
	chain own { type route hook output priority raw; policy accept;
		udp dport 6081 notrack
		ip daddr @public4 goto from_outside
		ip6 daddr @public6 goto from_outside
		# An error about a packet from outside has the mark of that packet if fwmark_reflect is on, and would go to the host. The NAT of a host turns it on.
		meta mark & $MASK == $MARK meta mark set 0
	}
	chain neighbours {
		icmpv6 type echo-request iifname != @answers drop
		accept
	}
	chain from_host {
		ip6 daddr { fe80::/10, ff00::/8 } goto neighbours
		notrack
		meta mark set 0
		ip saddr . ether saddr @owners4 goto owner
		ip6 saddr . ether saddr @owners6 goto owner
		jump port_from_host
		meta mark 0 jump supported
		meta mark set ip saddr . meta mark map @pieces4 goto sender
		meta mark set ip6 saddr . meta mark map @pieces6 goto sender
		counter name wrong_sender drop
	}
	chain sender {
		ether saddr . meta mark != @senders counter name wrong_sender drop
		goto onwards
	}
	chain owner {
		jump supported
		goto onwards
	}
	chain onwards {
		meta mark set 0
		ip daddr @public4 goto from_outside
		ip6 daddr @public6 goto from_outside
	}
	# It goes to edge0. Which host gets it, and whether any, is for the chain who.
	chain from_outside {
		notrack
		meta mark set $MARK
		accept
	}
	# After all others, as they use bits of the mark too: Calico sets one of them in all that this machine passes on, and Cilium some in what it says itself. Another number would be
	# another host, or none.
	chain who { type filter hook postrouting priority 1000; policy accept;
		oifname != $EDGE accept
		meta mark & $MASK == $MARK goto find
	}
	chain find {
		meta mark set 0
		meta mark set ip daddr map @whole4 goto to_owner
		meta mark set ip6 daddr map @whole6 goto to_owner
		jump port_from_outside
		meta mark 0 jump supported
		meta mark set ip daddr . meta mark map @pieces4 accept
		meta mark set ip6 daddr . meta mark map @pieces6 accept
		counter name no_piece drop
	}
	chain to_owner {
		jump supported
		accept
	}
	# For a whole address it does not matter which port it is, but it has to be something with one. The ports below 64 have the mark 0 as well, and are in no piece.
	chain supported {
		meta l4proto { tcp, udp } return
		icmp type { echo-request, echo-reply, destination-unreachable, time-exceeded, parameter-problem } return
		icmpv6 type { echo-request, echo-reply, destination-unreachable, packet-too-big, time-exceeded, parameter-problem } return
		counter name unsupported drop
	}
	chain port_from_host {
$FROMHOST	}
	chain port_from_outside {
$FROMOUTSIDE	}
}
`)
}

// TableOf is the table of what the provider says. Ports that two hosts have are in no grain, and wrong names them: the
// provider never says so, and no packet may reach the wrong VM. Two hosts may have the same whole address, and then the one with the
// highest giving of those where it is open gets what comes. Two with the same giving, or ports of a whole address, are wrong too.
func TableOf(history string, pieces map[int32][]Piece, pools []netip.Prefix) (t *Table, wrong []Grain) {
	t = &Table{History: history, Grains: map[Grain]int32{}, Whole: map[netip.Addr]Whole{}}
	single, givings, twins := map[netip.Addr]bool{}, map[netip.Addr]int64{}, map[netip.Addr]bool{}
	for host, all := range pieces {
		for _, p := range all {
			if p.Ports == dataplane.AllPorts {
				w := t.Whole[p.Address]
				w.From = append(w.From, host)
				if g := givings[p.Address]; p.Open && (w.To == 0 || p.Giving > g) {
					w.To, givings[p.Address], twins[p.Address] = host, p.Giving, false
				} else if p.Open && p.Giving == g {
					twins[p.Address] = true
				}
				t.Whole[p.Address], single[p.Address] = w, true
				continue
			}
			for at := p.First; at < p.First+p.Ports; at += dataplane.SmallestPiece {
				g := Grain{p.Address, uint16(at)} //nolint:gosec // validated by the API server
				if _, twice := t.Grains[g]; twice {
					wrong = append(wrong, g)
				}
				t.Grains[g] = host
			}
			single[p.Address] = true
		}
	}
	for a, w := range t.Whole {
		slices.Sort(w.From)
		if w.From = slices.Compact(w.From); twins[a] {
			w.To, wrong = 0, append(wrong, Grain{Address: a})
		}
		t.Whole[a] = w
	}
	for g := range t.Grains {
		if _, whole := t.Whole[g.Address]; whole {
			wrong = append(wrong, g)
		}
	}
	for _, g := range wrong {
		delete(t.Grains, g)
	}
	t.Public = slices.Clone(pools)
	for a := range single {
		if !slices.ContainsFunc(pools, func(p netip.Prefix) bool { return p.Contains(a) }) {
			t.Public = append(t.Public, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	slices.SortFunc(t.Public, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	t.Public = slices.Compact(t.Public)
	return t, wrong
}

// Piece are some ports of a public address, or all of it.
type Piece struct {
	Address      netip.Addr
	First, Ports int32
	// Only for a whole one: what comes from outside goes to the host where it is Open, and of several to that with the highest Giving.
	Giving int64
	Open   bool
}
