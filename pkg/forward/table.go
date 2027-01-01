// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"cmp"
	"fmt"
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
	// Public are all addresses that this forwarder passes on. What comes for one of them and is in no grain is dropped.
	Public []netip.Prefix
	// Grains say which host has a piece, by the number of its port at the switch public.
	Grains map[Grain]int32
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

func (g Grain) set() string {
	if g.Address.Is4() {
		return "pieces4"
	}
	return "pieces6"
}

func (t *Table) hosts() map[int32]bool {
	all := map[int32]bool{}
	for _, h := range t.Grains {
		all[h] = true
	}
	return all
}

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
	for g, h := range old.Grains {
		if now, there := t.Grains[g]; !there || now != h {
			gone[g.set()] = append(gone[g.set()], fmt.Sprintf("%s . %d", g.Address, g.First))
		}
	}
	for g, h := range t.Grains {
		if was, there := old.Grains[g]; !there || was != h {
			added[g.set()] = append(added[g.set()], fmt.Sprintf("%s . %d : %#x", g.Address, g.First, markOf(h)))
		}
	}
	s.elements("delete", macs, goneMAC)
	s.elements("delete", senders, goneSender)
	for _, set := range []string{"pieces4", "pieces6"} {
		s.elements("delete", inet+set, gone[set])
	}
	s.elements("add", macs, newMAC)
	s.elements("add", senders, newSender)
	for _, set := range []string{"pieces4", "pieces6"} {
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
		iifname $EDGE goto from_host
		# This machine may be a host too. What comes for a VM of it, and what a VM sends, is the translator's, also if it goes to a public address.
		iifname { $HOST, $WAYS } accept
		ip daddr @public4 goto from_outside
		ip6 daddr @public6 goto from_outside
	}
	# What this machine itself says about a packet, for example that it is too large.
	chain own { type route hook output priority raw; policy accept;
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
		jump port_from_host
		meta mark 0 counter name unsupported drop
		meta mark set ip saddr . meta mark map @pieces4 goto sender
		meta mark set ip6 saddr . meta mark map @pieces6 goto sender
		counter name wrong_sender drop
	}
	chain sender {
		ether saddr . meta mark != @senders counter name wrong_sender drop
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
		jump port_from_outside
		meta mark 0 counter name unsupported drop
		meta mark set ip daddr . meta mark map @pieces4 accept
		meta mark set ip6 daddr . meta mark map @pieces6 accept
		counter name no_piece drop
	}
	chain port_from_host {
$FROMHOST	}
	chain port_from_outside {
$FROMOUTSIDE	}
}
`)
}

// TableOf is the table of what the provider says. Ports that two hosts have are in no grain, and wrong names them: the
// provider never says so, and no packet may reach the wrong VM.
func TableOf(history string, pieces map[int32][]Piece, pools []netip.Prefix) (t *Table, wrong []Grain) {
	t = &Table{History: history, Grains: map[Grain]int32{}}
	single := map[netip.Addr]bool{}
	for host, all := range pieces {
		for _, p := range all {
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

// Piece are some ports of a public address.
type Piece struct {
	Address      netip.Addr
	First, Ports int32
}
