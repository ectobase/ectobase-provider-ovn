// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"fmt"
	"iter"
	"maps"
	"math"
	"net"
	"net/netip"
	"slices"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// The flows of the forwarder's bridge. It has two ports: one to OVN, where the hosts are, and edge0, where Linux has the way to the outside.
//
// No flow looks at the TTL, which Linux counts down. If one did, Open vSwitch would need a flow in the kernel for each value of it.

// The tables.
const (
	fromWhere uint8 = iota // where it comes from
	toHost                 // from Linux: which host has the address and port?
	fromHost               // from a host: has that one the address and port?
	wholeKind              // for a whole address: is it something that we pass on?
	goes                   // to the host in the register, or to Linux if that is 0
)

// What the flows are for.
const (
	passes    vswitch.Kind = iota + 1
	wrong                  // it drops, and is counted as WrongSender,
	nobodyHas              // as NoPiece,
	unknown                // and as Unsupported
	host                   // one for each host, with its number
	note                   // does nothing. It says from which life of the store the flows are
	answering              // is there while the hosts get answers to their looks
	piece                  // of TCP for a piece: its first port, and its host
	target                 // who gets what comes for a whole address
	owner                  // who may send as one
)

var reasonOf = map[vswitch.Kind]string{wrong: WrongSender, nobodyHas: NoPiece, unknown: Unsupported}

// fragments is the zone in which the parts of a packet are put together. Nothing stays in it. A host uses others.
const fragments = 65534

// The meters. Those of shared addresses begin at firstShared.
const (
	allPings    = 1
	allErrors   = 2
	firstShared = 16
)

// Limits are for the ICMP of shared addresses, which the agent has to look at, in packets a second. Somebody who floods us gets no more.
type Limits struct {
	// PingsEach is for the pings of each shared address, and Pings for those of all together. Both count requests and answers.
	PingsEach, Pings int
	// Errors is for ICMP errors, such as that a packet is too large.
	Errors int
}

// DefaultLimits are those without others.
var DefaultLimits = Limits{PingsEach: 200, Pings: 1000, Errors: 1000}

// Check says whether Open vSwitch can count that.
func (l Limits) Check() error {
	for _, n := range []int{l.PingsEach, l.Pings, l.Errors} {
		if n < 1 || n > math.MaxUint32 {
			return fmt.Errorf("a limit has to be from 1 to %d, and it is %d", math.MaxUint32, n)
		}
	}
	return nil
}

// rules are all of a bridge. Nobody changes them once they are made.
type rules struct {
	table   *Table
	limits  Limits
	answers bool                  // the hosts get answers to their looks
	meters  map[netip.Addr]uint32 // of each shared address
}

// rulesFor are those for a table. Each shared address keeps its meter of before.
func rulesFor(t *Table, limits Limits, answers bool, old *rules) *rules {
	r := &rules{table: t, limits: limits, answers: answers, meters: map[netip.Addr]uint32{}}
	shared, taken := map[netip.Addr]bool{}, map[uint32]bool{}
	for g := range t.Grains {
		shared[g.Address] = true
	}
	if old != nil {
		for a, m := range old.meters {
			if shared[a] {
				r.meters[a], taken[m] = m, true
			}
		}
	}
	next := uint32(firstShared)
	for _, a := range slices.SortedFunc(maps.Keys(shared), netip.Addr.Compare) {
		if r.meters[a] != 0 {
			continue
		}
		for taken[next] {
			next++
		}
		r.meters[a] = next
		next++
	}
	return r
}

func (r *rules) all() vswitch.Rules {
	return vswitch.Rules{Meters: r.allMeters(), Flows: func(yield func(vswitch.Flow) bool) {
		for _, part := range []iter.Seq[vswitch.Flow]{r.fixed(), r.changing(nil)} {
			for f := range part {
				if !yield(f) {
					return
				}
			}
		}
	}}
}

// since is what turns the rules of old into these.
func (r *rules) since(old *rules) vswitch.Change {
	c := vswitch.Change{Gone: old.changing(r), Added: r.changing(old), Meters: r.allMeters()}
	return c
}

func (r *rules) allMeters() []vswitch.Meter {
	all := []vswitch.Meter{{ID: allPings, Rate: uint32(r.limits.Pings)}, {ID: allErrors, Rate: uint32(r.limits.Errors)}} //nolint:gosec // Check looked
	for _, m := range slices.Sorted(maps.Values(r.meters)) {
		all = append(all, vswitch.Meter{ID: m, Rate: uint32(r.limits.PingsEach)}) //nolint:gosec // Check looked
	}
	return all
}

var icmpOf = map[vswitch.Field]uint8{vswitch.IPv4: vswitch.ICMP, vswitch.IPv6: vswitch.ICMPv6}

func macOf(number int32) net.HardwareAddr {
	mac, _ := net.ParseMAC(dataplane.PublicMAC(number)) // it is one
	return mac
}

func single(a netip.Addr) netip.Prefix { return netip.PrefixFrom(a, a.BitLen()) }

var linkLocal, multicast = netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("ff00::/8")

type fields = []vswitch.Field

// fixed are the flows that are always the same.
func (r *rules) fixed() iter.Seq[vswitch.Flow] {
	return func(yield func(vswitch.Flow) bool) {
		more := true
		flow := func(table uint8, priority uint16, kind vswitch.Kind, match fields, do ...vswitch.Action) {
			more = more && yield(vswitch.NewFlow(table, priority, kind, 0, match, do...))
		}
		ovn, linux := vswitch.InPort(ovnlocal.ForwarderToOVN), vswitch.InPort(ovnlocal.ForwarderToLinux)

		flow(fromWhere, 0, passes, nil)
		// What hosts and forwarders say to each other: looks, and their answers.
		near := func(in vswitch.Field) fields {
			return fields{in, vswitch.IPv6, vswitch.Protocol(vswitch.ICMPv6), vswitch.Destination(linkLocal)}
		}
		flow(fromWhere, 30, passes, near(ovn), vswitch.Output(ovnlocal.ForwarderToLinux))
		flow(fromWhere, 30, passes, near(linux), vswitch.Output(ovnlocal.ForwarderToOVN))
		// Linux asks for the MAC of a host, and OVN answers. All else that the kernel says to everybody at each device stays here.
		flow(fromWhere, 40, passes, fields{linux, vswitch.IPv6, vswitch.Protocol(vswitch.ICMPv6), vswitch.Destination(multicast), vswitch.ICMPType(vswitch.ICMPv6, 135)}, vswitch.Output(ovnlocal.ForwarderToOVN))
		flow(fromWhere, 30, passes, fields{linux, vswitch.IPv6, vswitch.Destination(multicast)})
		for _, t := range []uint8{toHost, fromHost} {
			flow(t, 0, unknown, nil)
		}
		flow(wholeKind, 0, unknown, nil)
		for family, icmp := range icmpOf {
			flow(fromWhere, 10, passes, fields{ovn, family}, vswitch.Goto(fromHost))
			flow(fromWhere, 10, passes, fields{linux, family}, vswitch.Goto(toHost))
			for t, kind := range map[uint8]vswitch.Kind{toHost: nobodyHas, fromHost: wrong} {
				// Only the first part of a packet has a port.
				flow(t, 150, passes, fields{family, vswitch.Fragment}, vswitch.Track(fragments, t))
				for _, k := range vswitch.Errors[icmp] {
					flow(t, 130, passes, fields{family, vswitch.Protocol(icmp), vswitch.ICMPType(icmp, k)}, vswitch.Limit(allErrors), vswitch.ToAgent())
				}
				for _, k := range vswitch.Pings[icmp] {
					flow(t, 50, kind, fields{family, vswitch.Protocol(icmp), vswitch.ICMPType(icmp, k)})
				}
				for _, p := range []uint8{vswitch.TCP, vswitch.UDP} {
					flow(t, 50, kind, fields{family, vswitch.Protocol(p)})
				}
			}
			for _, p := range []uint8{vswitch.TCP, vswitch.UDP} {
				flow(wholeKind, 10, passes, fields{family, vswitch.Protocol(p)}, vswitch.Goto(goes))
			}
			for _, k := range slices.Concat(vswitch.Pings[icmp], vswitch.Errors[icmp]) {
				flow(wholeKind, 10, passes, fields{family, vswitch.Protocol(icmp), vswitch.ICMPType(icmp, k)}, vswitch.Goto(goes))
			}
		}
		// A later part has no type. With IPv6, Open vSwitch does not even say of which protocol it is: without the first part nobody can do anything with it.
		flow(wholeKind, 20, passes, fields{vswitch.IPv4, vswitch.Protocol(vswitch.ICMP), vswitch.LaterFragment}, vswitch.Goto(goes))
		flow(wholeKind, 20, passes, fields{vswitch.IPv6, vswitch.Protocol(vswitch.FragmentHeader), vswitch.LaterFragment}, vswitch.Goto(goes))
		flow(goes, 10, passes, fields{vswitch.Register(0, 0)}, vswitch.Output(ovnlocal.ForwarderToLinux))
	}
}

// changing are the flows that other does not have, or has in another way. nil has none.
func (r *rules) changing(other *rules) iter.Seq[vswitch.Flow] {
	return func(yield func(vswitch.Flow) bool) {
		more := true
		flow := func(f vswitch.Flow) bool { more = more && yield(f); return more }
		if other == nil || other.table.History != r.table.History {
			// No packet has this number in the register.
			flow(vswitch.NewFlow(goes, 20, note, 0, fields{vswitch.Register(0, 0xffffffff)}, vswitch.Note(r.table.History)))
		}
		if other == nil || other.answers != r.answers {
			flow(r.look())
		}
		was := &Table{}
		meters := map[netip.Addr]uint32{}
		if other != nil {
			was, meters = other.table, other.meters
		}
		had := was.hosts()
		for h := range r.table.hosts() {
			if !had[h] && !flow(vswitch.NewFlow(goes, 10, host, uint64(h), fields{vswitch.Register(0, uint32(h))}, //nolint:gosec // up to dataplane.LastPort
				vswitch.Set(vswitch.EthDst(macOf(h))), vswitch.Output(ovnlocal.ForwarderToOVN))) {
				return
			}
		}
		for a, m := range r.meters {
			if meters[a] == m {
				continue
			}
			icmp := icmpOf[vswitch.Family(a)]
			for _, k := range vswitch.Pings[icmp] {
				for t, side := range map[uint8]vswitch.Field{toHost: vswitch.Destination(single(a)), fromHost: vswitch.Source(single(a))} {
					if !flow(vswitch.NewFlow(t, 125, passes, 0, fields{vswitch.Family(a), side, vswitch.Protocol(icmp), vswitch.ICMPType(icmp, k)},
						vswitch.Limit(m), vswitch.Limit(allPings), vswitch.ToAgent())) {
						return
					}
				}
			}
		}
		for a, w := range r.table.Whole {
			before := was.Whole[a]
			if w.To != 0 && w.To != before.To && !flow(vswitch.NewFlow(toHost, 200, target, uint64(w.To), fields{vswitch.Family(a), vswitch.Destination(single(a))},
				vswitch.Set(vswitch.Register(0, uint32(w.To))), vswitch.Goto(wholeKind))) { //nolint:gosec // as above
				return
			}
			for _, h := range w.From {
				if !slices.Contains(before.From, h) && !flow(vswitch.NewFlow(fromHost, 200, owner, uint64(h), fields{vswitch.EthSrc(macOf(h)), vswitch.Family(a), vswitch.Source(single(a))}, vswitch.Goto(wholeKind))) {
					return
				}
			}
		}
		const grid = uint16(0x10000 - dataplane.SmallestPiece)
		for g, h := range r.table.Grains {
			if was.Grains[g] == h {
				continue
			}
			for _, p := range []uint8{vswitch.TCP, vswitch.UDP} {
				kind := passes
				if p == vswitch.TCP {
					kind = piece
				}
				if !flow(vswitch.NewFlow(toHost, 100, kind, uint64(h)<<16|uint64(g.First), fields{vswitch.Family(g.Address), vswitch.Destination(single(g.Address)), vswitch.Protocol(p), vswitch.DestinationPort(p, g.First, grid)},
					vswitch.Set(vswitch.Register(0, uint32(h))), vswitch.Goto(goes))) || //nolint:gosec // as above
					!flow(vswitch.NewFlow(fromHost, 100, passes, 0, fields{vswitch.EthSrc(macOf(h)), vswitch.Family(g.Address), vswitch.Source(single(g.Address)), vswitch.Protocol(p), vswitch.SourcePort(p, g.First, grid)},
						vswitch.Output(ovnlocal.ForwarderToLinux))) {
					return
				}
			}
		}
	}
}

// look is the flow for a look of a host: Linux answers it only while this forwarder is ready.
func (r *rules) look() vswitch.Flow {
	match := fields{vswitch.InPort(ovnlocal.ForwarderToOVN), vswitch.IPv6, vswitch.Protocol(vswitch.ICMPv6), vswitch.Destination(linkLocal), vswitch.ICMPType(vswitch.ICMPv6, 128)}
	if !r.answers {
		return vswitch.NewFlow(fromWhere, 40, passes, 0, match)
	}
	return vswitch.NewFlow(fromWhere, 40, answering, 0, match, vswitch.Output(ovnlocal.ForwarderToLinux))
}
