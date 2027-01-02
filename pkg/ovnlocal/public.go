// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

// The switch public joins hosts and forwarders. A host has the port pub0 there, a device of its Linux. A forwarder has a bridge of its own there, and behind that its device edge0:
// pkg/forward writes the flows of that bridge, and without flows nothing passes. A machine that is both has both. A host knows only the forwarders, and a forwarder only the
// hosts: nothing goes from one host to another here. OVN answers for all of them when Linux asks for a neighbour.

// PublicHost and PublicForwarder are the devices of a host and of a forwarder at the switch public.
const PublicHost, PublicForwarder = "pub0", "edge0"

// ForwarderBridge is the bridge of a forwarder, and the others are the numbers of its two ports.
const (
	ForwarderBridge         = "br-edge"
	ForwarderToOVN   uint32 = 1
	ForwarderToLinux uint32 = 2 // edge0
)

// The two ends of what joins that bridge and the one of OVN.
const edgeToOVN, ovnToEdge = "edge-to-ovn", "ovn-to-edge"

// Public are the own ports of this machine at the switch public. Without any it has no such switch.
type Public struct{ Host, Forwarder PublicPort }

// PublicPort is a port with its number there. 0: there is none.
type PublicPort struct{ Number, MTU int32 }

// publicID marks the switch as ours, and a port in Open vSwitch as one of it.
const publicID = "ovn.ectobase.dev/public"

const publicSwitch = "public"

func publicHostPort(host string) string    { return "pub-" + host }
func publicForwarderPort(at string) string { return "edge-" + at }

// publicRows are the switch, or nil, and its devices by name.
func publicRows(self string, s State) (*switchRows, map[string]device) {
	devices := map[string]device{}
	if s.Public == (Public{}) {
		return nil, devices
	}
	rows := &switchRows{
		row: &logicalSwitch{Name: publicSwitch, ExternalIDs: map[string]string{publicID: publicSwitch}, OtherConfig: map[string]string{
			"requested-tnl-key": strconv.Itoa(int(dataplane.PublicNumber)),
		}},
		ports: map[string]*logicalSwitchPort{},
	}
	add := func(name, host string, number int32) *logicalSwitchPort {
		p := &logicalSwitchPort{Name: name, Addresses: []string{dataplane.PublicMAC(number) + " " + dataplane.PublicAddress(number).String()},
			Options: map[string]string{"requested-tnl-key": strconv.Itoa(int(number)), "requested-chassis": host}}
		rows.ports[name] = p
		return p
	}
	for name := range peersOf(self, s.Hosts) {
		h := s.Hosts[name]
		for _, other := range []struct {
			mine   PublicPort
			port   string
			number int32
		}{{s.Public.Host, publicForwarderPort(name), h.ForwarderNumber}, {s.Public.Forwarder, publicHostPort(name), h.Number}} {
			if other.mine.Number != 0 && other.number != 0 {
				p := add(other.port, name, other.number)
				p.Type, p.Options["receive_multicast"] = "remote", "false"
			}
		}
	}
	internal := func(name string, p PublicPort) ovsInterface {
		mac, mtu := dataplane.PublicMAC(p.Number), int(p.MTU)
		return ovsInterface{Name: name, Type: "internal", MAC: &mac, MTU: &mtu, ExternalIDs: map[string]string{}}
	}
	if p := s.Public.Host; p.Number != 0 {
		add(publicHostPort(self), self, p.Number)
		own := internal(PublicHost, p)
		own.ExternalIDs["iface-id"] = publicHostPort(self)
		devices[PublicHost] = device{ovnBridge, own}
	}
	if p := s.Public.Forwarder; p.Number != 0 {
		add(publicForwarderPort(self), self, p.Number)
		toOVN, toLinux := int(ForwarderToOVN), int(ForwarderToLinux)
		own := internal(PublicForwarder, p)
		own.Number = &toLinux
		devices[PublicForwarder] = device{ForwarderBridge, own}
		devices[edgeToOVN] = device{ForwarderBridge, ovsInterface{Name: edgeToOVN, Type: "patch", Number: &toOVN, Options: map[string]string{"peer": ovnToEdge}}}
		devices[ovnToEdge] = device{ovnBridge, ovsInterface{Name: ovnToEdge, Type: "patch", Options: map[string]string{"peer": edgeToOVN}, ExternalIDs: map[string]string{"iface-id": publicForwarderPort(self)}}}
	}
	return rows, devices
}

// publicChanges is what is to do for the switch.
func (l *Local) publicChanges(ctx context.Context, want *switchRows) ([]ovsdb.Operation, error) {
	switches, err1 := list[logicalSwitch](ctx, l.nb)
	ports, err2 := byUUID(ctx, l.nb, func(p logicalSwitchPort) string { return p.UUID })
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	t := changes{c: l.nb}
	var have *logicalSwitch
	for _, s := range switches {
		if s.ExternalIDs[publicID] == "" {
			continue
		}
		if want == nil || have != nil {
			t.remove(&s)
			continue
		}
		have = &s
	}
	if want == nil {
		return t.ops, t.err
	}
	old := map[string]*logicalSwitchPort{}
	if have == nil {
		want.row.UUID = t.name()
		t.create(want.row)
	} else {
		for _, id := range have.Ports {
			p := ports[id]
			old[p.Name] = &p
		}
		if want.row.UUID = have.UUID; want.row.key() != have.key() {
			t.update(want.row, want.row.columns()...)
		}
	}
	diff(&t, want.row, &want.row.Ports, old, want.ports, func(p *logicalSwitchPort) *string { return &p.UUID })
	return t.ops, t.err
}

// applyPublic brings the switch and its devices to want.
func (l *Local) applyPublic(ctx context.Context, want State) error {
	rows, devices := publicRows(l.Host, want)
	ops, err := l.publicChanges(ctx, rows)
	if err == nil {
		_, err = transact(ctx, l.nb, ops)
	}
	return errors.Join(err, l.applyDevices(ctx, publicID, devices))
}

// publicWrong says whether something of it is not as want has it.
func (l *Local) publicWrong(ctx context.Context, want State) (bool, error) {
	rows, devices := publicRows(l.Host, want)
	ops, err1 := l.publicChanges(ctx, rows)
	d, err2 := l.wrongDevices(ctx, publicID, devices)
	return len(ops) > 0 || d.any(), errors.Join(err1, err2)
}

// deviceChanges are the devices that are missing, by their names in what is wanted, the ports that nobody wants, or not as they are, and the interfaces that only have another MTU.
// A bridge of ours that has to go counts as wrong too.
type deviceChanges struct {
	missing, wrong []string
	resized        []ovsInterface
}

func (d deviceChanges) any() bool { return len(d.missing)+len(d.wrong)+len(d.resized) > 0 }

// wrongDevices compares the devices with this mark with want.
func (l *Local) wrongDevices(ctx context.Context, mark string, want map[string]device) (d deviceChanges, err error) {
	ports, err1 := list[ovsPort](ctx, l.ovs)
	interfaces, err2 := byUUID(ctx, l.ovs, func(i ovsInterface) string { return i.UUID })
	bridges, err3 := list[ovsBridge](ctx, l.ovs)
	if err := errors.Join(err1, err2, err3); err != nil {
		return d, err
	}
	in := map[string]string{} // by port
	for _, b := range bridges {
		for _, p := range b.Ports {
			in[p] = b.Name
		}
		if b.ExternalIDs[mark] != "" && !wants(want, b.Name) {
			d.wrong = append(d.wrong, b.UUID)
		}
	}
	right := map[string]bool{}
	for _, p := range ports {
		id := p.ExternalIDs[mark]
		if id == "" {
			continue
		}
		if w, wanted := want[id]; wanted && in[p.UUID] == w.bridge && p.Name == w.Name && len(p.Interfaces) == 1 && interfaces[p.Interfaces[0]].ours() == w.ours() {
			right[id] = true
			if i := interfaces[p.Interfaces[0]]; i.mtu() != w.mtu() {
				i.MTU = w.MTU
				d.resized = append(d.resized, i)
			}
		} else {
			d.wrong = append(d.wrong, p.UUID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(want)) {
		if !right[id] {
			d.missing = append(d.missing, id)
		}
	}
	return d, nil
}

func wants(want map[string]device, bridge string) bool {
	for _, d := range want {
		if d.bridge == bridge {
			return true
		}
	}
	return false
}

// applyDevices brings the devices with this mark to want, and the bridges that are only for them. Those that go are gone before new ones come, as another one may
// have got the name.
func (l *Local) applyDevices(ctx context.Context, mark string, want map[string]device) error {
	d, err := l.wrongDevices(ctx, mark, want)
	if err != nil {
		return err
	}
	if len(d.wrong) > 0 {
		if err := l.changeBridges(ctx, func(t *changes, root *ovsRoot, bridges map[string]*ovsBridge) {
			for _, br := range bridges {
				if slices.Contains(d.wrong, br.UUID) {
					t.refer(root, &root.Bridges, ovsdb.MutateOperationDelete, []string{br.UUID})
					continue
				}
				var gone []string
				for _, p := range br.Ports {
					if slices.Contains(d.wrong, p) {
						gone = append(gone, p)
					}
				}
				t.refer(br, &br.Ports, ovsdb.MutateOperationDelete, gone)
			}
		}); err != nil {
			return err
		}
		if err := l.vswitchdFollowed(ctx); err != nil {
			return err
		}
	}
	if len(d.missing)+len(d.resized) == 0 {
		return nil
	}
	return l.changeBridges(ctx, func(t *changes, root *ovsRoot, bridges map[string]*ovsBridge) {
		added := map[string][]string{}
		for _, i := range d.resized {
			t.update(&i, &i.MTU)
		}
		for _, id := range d.missing {
			w := want[id]
			i := w.ovsInterface
			i.UUID = t.name()
			row := &ovsPort{UUID: t.name(), Name: i.Name, Interfaces: []string{i.UUID}, ExternalIDs: map[string]string{mark: id}}
			t.create(&i)
			t.create(row)
			added[w.bridge] = append(added[w.bridge], row.UUID)
		}
		for name, ports := range added {
			if br := bridges[name]; br != nil {
				t.refer(br, &br.Ports, ovsdb.MutateOperationInsert, ports)
				continue
			}
			// Nothing passes before it has flows, and it is none of those that OVN looks after.
			secure := "secure"
			br := &ovsBridge{UUID: t.name(), Name: name, Ports: ports, FailMode: &secure, Protocols: []string{"OpenFlow15"}, ExternalIDs: map[string]string{mark: name}}
			t.create(br)
			t.refer(root, &root.Bridges, ovsdb.MutateOperationInsert, []string{br.UUID})
		}
	})
}

// changeBridges changes what is in our bridges and in that of OVN, which has to be there.
func (l *Local) changeBridges(ctx context.Context, f func(*changes, *ovsRoot, map[string]*ovsBridge)) error {
	l.ports.Lock()
	defer l.ports.Unlock()
	if _, err := l.bridge(ctx); err != nil {
		return err
	}
	root, err1 := one[ovsRoot](ctx, l.ovs)
	all, err2 := list[ovsBridge](ctx, l.ovs)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	bridges := map[string]*ovsBridge{}
	for _, b := range all {
		bridges[b.Name] = &b
	}
	t := changes{c: l.ovs}
	if f(&t, &root, bridges); t.err != nil {
		return t.err
	}
	_, err := transact(ctx, l.ovs, t.ops)
	return err
}
