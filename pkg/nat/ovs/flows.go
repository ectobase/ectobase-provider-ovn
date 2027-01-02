// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"encoding/binary"
	"fmt"
	"maps"
	"math/bits"
	"net"
	"net/netip"
	"slices"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// The flows of the bridge that is between the VPCs of a host and the outside (ovnlocal.NATBridge).
//
//	VM <-> router of its VPC <-> [this bridge] <-> OVN <-> tunnel <-> forwarder      with a public address
//	                                           <-> nat0 <-> Linux <-> uplink          with an address of the host
//
// Each VPC has a zone of its own in the kernel's table of connections, as two of them may have the same addresses. What a connection is translated to is there, and it
// says which way a packet goes. So a VM whose way changes goes on with what it has open.
//
// No flow looks at the TTL. The router of the VPC counts it down, and Linux.

// The tables.
const (
	fromWhere uint8 = iota // where it comes from
	mayGo                  // from a VPC: is it for the outside?
	sender                 // is it from a VM with a way out?
	going                  // is it of a connection, or does it begin one?
	begins                 // it begins one: by which address?
	leaves                 // by that address: to a forwarder, or to Linux?
	arrives                // from a forwarder or from Linux: for which VPC?
	coming                 // is it of a connection, or may it begin one?
	itsVM                  // is it now for the VM that has this address?
	intoVPC                // to the router of the VPC
	refused                // the VM is told
)

// The registers: the number of the VPC, the zone, and for what arrives the number of the VM that has the address and the port.
const inVPC, inZone, inVM = 0, 1, 2

// What a connection has as its mark (ct_mark), which Open vSwitch writes as it begins: who began it, and by which block, as nobody can tell that from the addresses. The VPC chooses those of its VMs, and may take one that
// is public, or that a VM has on the host. The block is there as its first and its last port, in pieces of 64.
const (
	byVM      = 1 << 20
	byOutside = 1 << 21
	blockMask = 1<<20 - 1
)

func blockOf(b nat.Block) uint32 { return uint32(b.First/64) | uint32(b.Last/64)<<10 }

// What the flows are for.
const (
	plain  vswitch.Kind = iota + 1
	counts              // what the VM begins, with the number of its VPC
	shared              // pings and ICMP errors for an address that several VMs share
)

// The meters, for what the agent has to look at.
const (
	allPings  = 1
	allErrors = 2
)

// forwarders is the group that takes one of them. Those of the VMs come after it.
const forwarders = 1

// Limits are for the ICMP of shared public addresses, which the agent has to look at, in packets a second.
type Limits struct{ Pings, Errors int }

// fragments is the zone in which the parts of a packet from outside are put together. Nothing stays in it. A forwarder uses another one.
const fragments = 65533

// sentByVMs is the zone of what VMs send by an address of the host, for the half of Linux. The answers have none.
const sentByVMs = 65532

// Each VPC has two zones. quick is for what its VMs ask DNS servers by blocks of public addresses: there an entry ends soon, as each holds a port of a small block (ovnlocal.DNSZone).
func zoneOf(vpc int) uint16 { return uint16(ovnlocal.FirstZone - 1 + vpc) }    //nolint:gosec // up to nat.MaxVPCs
func quick(vpc int) uint16  { return uint16(ovnlocal.FirstDNSZone - 1 + vpc) } //nolint:gosec // as above

// The MACs. OVN has those of the VPC's side, and Linux that of nat0.
var router, host, linux = mac(nat.RouterMAC), mac(nat.HostMAC), mac(nat.LinuxMAC)

func mac(s string) net.HardwareAddr {
	m, err := net.ParseMAC(s)
	if err != nil {
		panic(err)
	}
	return m
}

// refusedOf says of which VPC a packet is that we refuse. The answer goes to this MAC.
func refusedOf(vpc int) net.HardwareAddr {
	return binary.BigEndian.AppendUint16([]byte{0x02, 0x0e, 0, 0}, uint16(vpc)) //nolint:gosec // up to nat.MaxVPCs
}

func single(a netip.Addr) netip.Prefix { return netip.PrefixFrom(a, a.BitLen()) }

type fields = []vswitch.Field

// rules are all of a bridge. Nobody changes them once they are made.
type rules struct {
	flows  map[vswitch.Flow]bool
	groups map[uint32]vswitch.Group
	of     map[nat.From]uint32 // the number of each VM, which is also that of its group for when it has several blocks
	begins int                 // how many VMs may begin something
	limits Limits
	locals nat.Locals
}

func (r *rules) add(table uint8, priority uint16, kind vswitch.Kind, value uint64, match fields, do ...vswitch.Action) {
	r.flows[vswitch.NewFlow(table, priority, kind, value, match, do...)] = true
}

// toZone looks a packet up in the zone of the register, and goes on.
func toZone(vpc int, zone uint16, next uint8) []vswitch.Action {
	return []vswitch.Action{
		vswitch.Set(vswitch.Register(inVPC, uint32(vpc))), vswitch.Set(vswitch.Register(inZone, uint32(zone))), //nolint:gosec // up to nat.MaxVPCs
		vswitch.TrackAs(vswitch.ZoneOf(zone), vswitch.Translate{}, next),
	}
}

// toVM does the same with what arrives for an address and a port that this VM has.
func toVM(vm uint32, vpc int, zone uint16) []vswitch.Action {
	return append([]vswitch.Action{vswitch.Set(vswitch.Register(inVM, vm))}, toZone(vpc, zone, coming)...)
}

var (
	families = []struct {
		v4     bool
		is     vswitch.Field
		icmp   uint8
		echo   uint8
		closed []netip.Prefix // what is not the outside
		world  []netip.Prefix // nil: all else is
	}{
		{true, vswitch.IPv4, vswitch.ICMP, 8, closed4, nil},
		{false, vswitch.IPv6, vswitch.ICMPv6, 128, closed6, world6},
	}
	withPorts = []uint8{vswitch.TCP, vswitch.UDP}
)

const (
	everySyn = vswitch.SYN | vswitch.ACK | vswitch.RST | vswitch.FIN
	dns      = 53
)

// rulesFor are those for a state. Each VM keeps its number of before.
func (t *Translator) rulesFor(want nat.State, old *rules) *rules {
	r := &rules{flows: map[vswitch.Flow]bool{}, groups: map[uint32]vswitch.Group{}, of: map[nat.From]uint32{}, limits: t.Limits, locals: t.Locals}
	r.fixed(t.AllowPrivate, want)
	for _, v := range want.VPCs {
		port := uint32(v) //nolint:gosec // up to nat.MaxVPCs
		r.add(intoVPC, 10, plain, 0, fields{vswitch.Register(inVPC, port)}, vswitch.Set(vswitch.EthSrc(host)), vswitch.Set(vswitch.EthDst(router)), vswitch.Output(port))
		r.add(refused, 10, plain, 0, fields{vswitch.Register(inVPC, port)}, vswitch.Set(vswitch.EthSrc(refusedOf(v))), vswitch.Output(ovnlocal.NATRefuses))
		for _, f := range families {
			r.add(fromWhere, 10, plain, 0, fields{vswitch.InPort(port), f.is}, vswitch.Set(vswitch.Register(inVPC, port)), vswitch.Goto(mayGo))
			r.add(fromWhere, 10, plain, 0, fields{vswitch.InPort(ovnlocal.NATRefuses), vswitch.EthDst(refusedOf(v)), f.is}, vswitch.Set(vswitch.Register(inVPC, port)), vswitch.Goto(intoVPC))
			// The parts of a packet are put together before anything asks for its ports.
			r.add(sender, 100, plain, 0, fields{vswitch.Register(inVPC, port), f.is, vswitch.Fragment}, vswitch.Track(zoneOf(v), sender))
			// An error of a VM, or of its router, as when a packet from outside is too large for the VPC. Only one about a connection gets further (going). It is translated at once: if that came in a later step, the
			// kernel would not know any more what the first one is about, as that goes by the agent of Open vSwitch in between.
			for _, k := range vswitch.Errors[f.icmp] {
				r.add(sender, 15, plain, 0, fields{vswitch.Register(inVPC, port), f.is, vswitch.Protocol(f.icmp), vswitch.ICMPType(f.icmp, k)}, vswitch.Set(vswitch.Register(inZone, uint32(zoneOf(v)))),
					vswitch.RememberAbout(vswitch.ZoneOf(zoneOf(v)), going))
			}
		}
	}
	if len(want.Public.Forwarders) > 0 {
		g := vswitch.Group{ID: forwarders}
		for _, f := range want.Public.Forwarders {
			g.Buckets = append(g.Buckets, vswitch.Bucket{Weight: 1, Do: []vswitch.Action{vswitch.Set(vswitch.EthDst(mac(f.MAC))), vswitch.Output(ovnlocal.NATToForwarders)}})
		}
		r.groups[g.ID] = g
	}
	taken := map[uint32]bool{}
	if old != nil {
		r.of = maps.Clone(old.of)
		for _, id := range r.of {
			taken[id] = true
		}
	}
	vms := vmsOf(want.Mappings)
	maps.DeleteFunc(r.of, func(f nat.From, _ uint32) bool {
		return !slices.ContainsFunc(vms, func(m vm) bool { return m.From == f })
	})
	next := uint32(forwarders + 1)
	for _, m := range vms {
		if r.of[m.From] == 0 {
			for taken[next] {
				next++
			}
			r.of[m.From] = next
			next++
		}
		r.vm(m, want.Public)
	}
	return r
}

// fixed are the flows that are the same for all VPCs.
func (r *rules) fixed(private []netip.Prefix, want nat.State) {
	for t := fromWhere; t <= refused; t++ {
		if t == mayGo || t == sender || t == going || t == begins {
			r.add(t, 0, plain, 0, nil, vswitch.Goto(refused))
		} else {
			r.add(t, 0, plain, 0, nil)
		}
	}
	// What this host and the forwarders say to each other: looks, and their answers.
	ovn, looks := vswitch.InPort(ovnlocal.NATToForwarders), vswitch.InPort(ovnlocal.NATLooks)
	linkLocal, multicast := netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("ff00::/8")
	// Linux cuts an answer if it remembers a smaller MTU on the way.
	for _, near := range []fields{{vswitch.Protocol(vswitch.ICMPv6)}, {vswitch.Protocol(vswitch.FragmentHeader), vswitch.LaterFragment}} {
		near = append(near, vswitch.Destination(linkLocal))
		r.add(fromWhere, 30, plain, 0, append(fields{ovn, vswitch.IPv6}, near...), vswitch.Output(ovnlocal.NATLooks))
		r.add(fromWhere, 30, plain, 0, append(fields{looks, vswitch.IPv6}, near...), vswitch.Output(ovnlocal.NATToForwarders))
	}
	who := fields{looks, vswitch.IPv6, vswitch.Protocol(vswitch.ICMPv6), vswitch.Destination(multicast), vswitch.ICMPType(vswitch.ICMPv6, 135)}
	r.add(fromWhere, 30, plain, 0, who, vswitch.Output(ovnlocal.NATToForwarders)) // who has this address?

	for _, f := range families {
		from := func(in uint32) fields { return fields{vswitch.InPort(in), f.is} }
		r.add(fromWhere, 10, plain, 0, from(ovnlocal.NATToForwarders), vswitch.Goto(arrives))
		r.add(fromWhere, 10, plain, 0, from(ovnlocal.NATToLinux), vswitch.Goto(arrives))

		// Not the hosts, whatever else is open, and not the ports of their tunnels: the receiver believes the address of the sender, and that is this host.
		of := func(a netip.Addr) bool { return a.Is4() == f.v4 }
		for _, a := range want.Never {
			if of(a) {
				r.add(mayGo, 50, plain, 0, fields{f.is, vswitch.Destination(single(a))}, vswitch.Goto(refused))
			}
		}
		local := r.locals.Of(f.v4)
		r.add(mayGo, 50, plain, 0, fields{f.is, vswitch.Destination(local)}, vswitch.Goto(refused))
		for _, port := range []uint16{4789, 6081, 8472} {
			tunnel := fields{f.is, vswitch.Protocol(vswitch.UDP), vswitch.DestinationPort(vswitch.UDP, port, 0xffff)}
			r.add(mayGo, 40, plain, 0, tunnel, vswitch.Goto(refused))
			r.add(going, 90, plain, 0, tunnel) // it came in parts
		}
		for _, p := range private {
			if of(p.Addr()) {
				r.add(mayGo, 30, plain, 0, fields{f.is, vswitch.Destination(p)}, vswitch.Goto(sender))
			}
		}
		for _, p := range f.closed {
			r.add(mayGo, 20, plain, 0, fields{f.is, vswitch.Destination(p)}, vswitch.Goto(refused))
		}
		world := []fields{{f.is}}
		if f.world != nil {
			world = nil
			for _, p := range f.world {
				world = append(world, fields{f.is, vswitch.Destination(p)})
			}
		}
		for _, w := range world {
			r.add(mayGo, 10, plain, 0, w, vswitch.Goto(sender))
		}

		// It goes on, or begins. TCP gets a reset for what belongs to a connection that the VM had somewhere else, or before its block was another one.
		state := func(is, not vswitch.State, more ...vswitch.Field) fields {
			return append(fields{f.is, vswitch.Is(is|vswitch.Tracked, not)}, more...)
		}
		for table, next := range map[uint8]uint8{going: leaves, coming: itsVM} {
			r.add(table, 80, plain, 0, state(vswitch.Invalid, 0))
			r.add(table, 70, plain, 0, state(vswitch.Established, 0), vswitch.Goto(next))
		}
		r.add(going, 70, plain, 0, state(vswitch.Related, 0), vswitch.Goto(leaves))
		r.add(coming, 70, plain, 0, state(vswitch.Related, 0), vswitch.RememberAbout(vswitch.ZoneIn(inZone), itsVM))
		// What the VM began and nobody answered stays as it is, also if the VM has another way by now. If the agent ends it at that moment, what begins has no block, so nothing of it leaves, and the agent ends it too.
		r.add(going, 75, plain, 0, state(vswitch.New, 0, vswitch.Mark(byVM, byVM)), vswitch.RememberStill(vswitch.ZoneIn(inZone), byVM, leaves))
		tcp := vswitch.Protocol(vswitch.TCP)
		r.add(going, 50, plain, 0, state(vswitch.New, 0, tcp, vswitch.Flags(vswitch.ACK, vswitch.SYN|vswitch.RST)), vswitch.Goto(refused))
		r.add(going, 40, plain, 0, state(vswitch.New, 0, tcp, vswitch.Flags(vswitch.SYN, everySyn&^vswitch.SYN)), vswitch.Goto(begins))
		r.add(going, 30, plain, 0, state(vswitch.New, 0, tcp))
		r.add(going, 30, plain, 0, state(vswitch.New, 0, vswitch.Protocol(vswitch.UDP)), vswitch.Goto(begins))
		r.add(going, 30, plain, 0, state(vswitch.New, 0, vswitch.Protocol(f.icmp), vswitch.ICMPType(f.icmp, f.echo)), vswitch.Goto(begins))
		// An error about nothing that we know, which is never answered.
		r.add(going, 20, plain, 0, state(vswitch.New, 0, vswitch.Protocol(f.icmp)))

		// From outside. Of the packets in parts only the first has the ports, and Linux cuts them again for its device. A ping in parts gets no answer at a shared address, so nobody puts it together for us. The flows of
		// whole addresses come before this one.
		r.add(arrives, 35, plain, 0, fields{f.is, vswitch.Protocol(f.icmp), vswitch.Fragment})
		r.add(arrives, 30, plain, 0, fields{f.is, vswitch.Fragment}, vswitch.Track(fragments, arrives))
	}
}

// vm are the flows of a VM.
func (r *rules) vm(m vm, public nat.Public) {
	f := families[0]
	if m.Inner.Is6() {
		f = families[1]
	}
	own, open := m.own(), withRoom(m.opens())
	zone, inner := zoneOf(m.VPC), vswitch.Source(single(m.Inner))
	of := vswitch.Register(inVPC, uint32(m.VPC)) //nolint:gosec // up to nat.MaxVPCs
	r.add(sender, 10, plain, 0, fields{of, f.is, inner}, toZone(m.VPC, zone, going)...)
	if own == nil && len(open) > 0 && open[0].Public {
		r.add(sender, 20, plain, 0, fields{of, f.is, inner, vswitch.Protocol(vswitch.UDP), vswitch.DestinationPort(vswitch.UDP, dns, 0xffff)}, toZone(m.VPC, quick(m.VPC), going)...)
	}

	// A connection says by itself where it goes, and may be of the VM that had the address before: ovs-vswitchd may have sent on a late packet of that one, after the agent ended all that it had.
	r.add(itsVM, 10, plain, 0, fields{of, vswitch.Register(inVM, r.of[m.From]), f.is, vswitch.Destination(single(m.Inner))}, vswitch.Goto(intoVPC))

	// What it begins. The zone is that of its packet.
	by := func(b nat.Mapping) vswitch.Action {
		to, mark := vswitch.To{Address: b.Address}, byVM|blockOf(b.Block)
		switch {
		case !b.Public && !b.Whole():
			to.Address, mark = r.locals.Address(b.Local, f.v4), byVM // and Linux knows its blocks
		case !b.Whole():
			to.First, to.Last = b.First, b.Last
		}
		return vswitch.Remember(vswitch.ZoneIn(inZone), vswitch.Translate{Source: &to}, mark, leaves)
	}
	begin := func(do vswitch.Action) {
		r.begins++
		r.add(begins, 10, counts, uint64(m.VPC), fields{of, f.is, inner}, do) //nolint:gosec // as above
	}
	switch {
	case own != nil:
		if len(public.Forwarders) > 0 {
			begin(by(*own))
		}
		// It goes on with a connection that only another host knows: it is translated to the same there. So after a live move such a packet must not get the reset.
		r.add(going, 60, plain, 0, fields{of, f.is, inner, vswitch.Is(vswitch.New|vswitch.Tracked, 0), vswitch.Protocol(vswitch.TCP), vswitch.Flags(vswitch.ACK, everySyn&^vswitch.ACK)}, by(*own))
	case len(open) == 0:
	case open[0].Public && len(public.Forwarders) == 0:
	case !open[0].Public || len(open) == 1:
		begin(by(open[0]))
	default:
		g := vswitch.Group{ID: r.of[m.From]}
		for i, weight := range weights(open) {
			g.Buckets = append(g.Buckets, vswitch.Bucket{Weight: weight, Do: []vswitch.Action{by(open[i])}})
		}
		r.groups[g.ID] = g
		begin(vswitch.ToGroup(g.ID))
	}

	// Its addresses. Out of this bridge gets only what has a block that is the VM's now, whatever connections there are still. For what the outside began nobody can say which VM it is, but only which VPC.
	leave := func(a netip.Addr, who, by uint32, is vswitch.State, more fields, do []vswitch.Action) {
		r.add(leaves, 10, plain, 0, append(fields{of, f.is, vswitch.Source(single(a)), vswitch.Is(is|vswitch.Tracked, vswitch.Invalid), vswitch.Mark(who|by, who|blockMask)}, more...), do...)
	}
	// An ICMP error about what the VM began needs its own: Open vSwitch often does not say who began that.
	leaveBegun := func(a netip.Addr, by uint32, do ...vswitch.Action) {
		leave(a, byVM, by, 0, fields{vswitch.Began(m.Inner)}, do)
		leave(a, byVM, by, vswitch.Related, nil, do)
	}
	for _, b := range m.blocks {
		if !b.Public && !b.Whole() {
			at := r.locals.Address(b.Local, f.v4)
			local := single(at)
			leaveBegun(at, 0, vswitch.Set(vswitch.EthSrc(host)), vswitch.Set(vswitch.EthDst(linux)), vswitch.Output(ovnlocal.NATToLinux))
			r.add(arrives, 40, plain, 0, fields{vswitch.InPort(ovnlocal.NATToLinux), f.is, vswitch.Destination(local)}, toVM(r.of[m.From], m.VPC, zone)...)
			continue
		}
		from := vswitch.InPort(ovnlocal.NATToForwarders)
		to := fields{from, f.is, vswitch.Destination(single(b.Address))}
		if len(public.Forwarders) > 0 {
			do := []vswitch.Action{vswitch.Set(vswitch.EthSrc(mac(public.MAC))), vswitch.ToGroup(forwarders)}
			leaveBegun(b.Address, blockOf(b.Block), do...)
			if b.Whole() {
				leave(b.Address, byOutside, blockOf(b.Block), 0, nil, do)
			}
		}
		if b.Whole() {
			r.add(arrives, 40, plain, 0, to, toVM(r.of[m.From], m.VPC, zone)...)
			if b.In {
				r.lets(m, b, f.is, f.icmp, f.echo)
			}
			continue
		}
		for _, p := range ports(b.First, b.Last) {
			for _, protocol := range withPorts {
				at := slices.Concat(to, fields{vswitch.Protocol(protocol), vswitch.DestinationPort(protocol, p.first, p.mask)})
				r.add(arrives, 20, plain, 0, at, toVM(r.of[m.From], m.VPC, zone)...)
				if protocol == vswitch.UDP {
					r.add(arrives, 25, plain, 0, slices.Concat(to, fields{vswitch.Protocol(protocol), vswitch.SourcePort(protocol, dns, 0xffff), vswitch.DestinationPort(protocol, p.first, p.mask)}), toVM(r.of[m.From], m.VPC, quick(m.VPC))...)
				}
			}
		}
		for meter, types := range map[uint32][]uint8{allPings: vswitch.Pings[f.icmp], allErrors: vswitch.Errors[f.icmp]} {
			for _, k := range types {
				r.add(arrives, 20, shared, 0, slices.Concat(to, fields{vswitch.Protocol(f.icmp), vswitch.ICMPType(f.icmp, k)}), vswitch.Limit(meter), vswitch.ToAgent())
			}
		}
	}
}

// withRoom are those that are not full, or all if all are.
func withRoom(open []nat.Mapping) []nat.Mapping {
	full := func(m nat.Mapping) bool { return m.Share == 1 }
	if !slices.ContainsFunc(open, func(m nat.Mapping) bool { return !full(m) }) {
		return open
	}
	return slices.DeleteFunc(slices.Clone(open), full)
}

// weights are how often each of these blocks is taken, next to the others. Open vSwitch has the kernel choose only if none gets less than a 64th. Else each connection would cost a cached flow.
func weights(open []nat.Mapping) []uint16 {
	total, all := 0, make([]int, len(open))
	for i, b := range open {
		if all[i] = b.Share; all[i] == 0 {
			all[i] = b.Size()
		}
		total += all[i]
	}
	for range all { // what is lifted makes the total larger
		for i, w := range all {
			if least := (total + 63) / 64; w < least {
				total += least - w
				all[i] = least
			}
		}
	}
	w := make([]uint16, len(all))
	for i := range all {
		w[i] = uint16(min(all[i], 0xffff)) //nolint:gosec // as large as that
	}
	return w
}

// lets has a VM get what begins outside, for its own address. Whether the VM lets it in is up to its groups, in OVN.
func (r *rules) lets(m vm, b nat.Mapping, family vswitch.Field, icmp, echo uint8) {
	for _, what := range []fields{{vswitch.Protocol(vswitch.TCP)}, {vswitch.Protocol(vswitch.UDP)}, {vswitch.Protocol(icmp), vswitch.ICMPType(icmp, echo)}} {
		match := slices.Concat(fields{vswitch.Register(inVPC, uint32(m.VPC)), family, vswitch.Destination(single(b.Address)), vswitch.Is(vswitch.New|vswitch.Tracked, 0)}, what) //nolint:gosec // up to nat.MaxVPCs
		r.add(coming, 10, plain, 0, match, vswitch.Remember(vswitch.ZoneOf(zoneOf(m.VPC)), vswitch.Translate{Destination: &vswitch.To{Address: m.Inner}}, byOutside|blockOf(b.Block), itsVM))
	}
}

func (r *rules) all() vswitch.Rules {
	return vswitch.Rules{Flows: maps.Keys(r.flows), Groups: maps.Values(r.groups), Meters: r.meters()}
}

// same: nothing differs, but perhaps the meters, which never do.
func (r *rules) same(o *rules) bool {
	return maps.Equal(r.flows, o.flows) && maps.EqualFunc(r.groups, o.groups, func(a, b vswitch.Group) bool { return fmt.Sprint(a) == fmt.Sprint(b) })
}

func (r *rules) meters() []vswitch.Meter {
	return []vswitch.Meter{{ID: allPings, Rate: uint32(r.limits.Pings)}, {ID: allErrors, Rate: uint32(r.limits.Errors)}} //nolint:gosec // Check looked
}

// since is what turns the rules of old into these.
func (r *rules) since(old *rules) vswitch.Change {
	without := func(a, b map[vswitch.Flow]bool) func(func(vswitch.Flow) bool) {
		return func(yield func(vswitch.Flow) bool) {
			for f := range a {
				if !b[f] && !yield(f) {
					return
				}
			}
		}
	}
	return vswitch.Change{Gone: without(old.flows, r.flows), Added: without(r.flows, old.flows), Meters: r.meters(),
		NewGroups: func(yield func(vswitch.Group) bool) {
			for id, g := range r.groups {
				if was, there := old.groups[id]; (!there || fmt.Sprint(was) != fmt.Sprint(g)) && !yield(g) {
					return
				}
			}
		},
		GoneGroups: func(yield func(vswitch.Group) bool) {
			for id, g := range old.groups {
				if _, there := r.groups[id]; !there && !yield(g) {
					return
				}
			}
		},
	}
}

// some are ports that have the same bits under a mask.
type some struct{ first, mask uint16 }

// ports are first to last in as few of those as it takes.
func ports(first, last uint16) (all []some) {
	for at, end := uint32(first), uint32(last)+1; at < end; {
		size := uint32(1) << 16
		if at != 0 {
			size = at & -at
		}
		size = min(size, uint32(1)<<(bits.Len32(end-at)-1))
		all = append(all, some{uint16(at), uint16(0x10000 - size)}) //nolint:gosec // both below 1<<16
		at += size
	}
	return all
}
