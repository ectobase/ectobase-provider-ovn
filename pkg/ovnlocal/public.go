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

// The switch public joins hosts and forwarders. A host has the port pub0 there and a forwarder edge0, and a machine that is
// both has both, each a device of its Linux. A host knows only the forwarders, and a forwarder only the hosts: nothing goes from one
// host to another here. OVN answers for all of them when Linux asks for a neighbour.

// PublicHost and PublicForwarder are the devices of a host and of a forwarder at the switch public.
const PublicHost, PublicForwarder = "pub0", "edge0"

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
func publicRows(self string, s State) (*switchRows, map[string]ovsInterface) {
	devices := map[string]ovsInterface{}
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
	for _, own := range []struct {
		PublicPort
		port, device string
	}{{s.Public.Host, publicHostPort(self), PublicHost}, {s.Public.Forwarder, publicForwarderPort(self), PublicForwarder}} {
		if own.Number != 0 {
			add(own.port, self, own.Number)
			mac, mtu := dataplane.PublicMAC(own.Number), int(own.MTU)
			devices[own.device] = ovsInterface{Name: own.device, Type: "internal", MAC: &mac, MTU: &mtu, ExternalIDs: map[string]string{"iface-id": own.port}}
		}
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
	missing, wrong, err2 := l.wrongDevices(ctx, publicID, devices)
	return len(ops)+len(missing)+len(wrong) > 0, errors.Join(err1, err2)
}

// wrongDevices are the devices that are missing, by their names in want, and the ports with this mark that nobody wants, or not as they are.
func (l *Local) wrongDevices(ctx context.Context, mark string, want map[string]ovsInterface) (missing, wrong []string, err error) {
	ports, err1 := list[ovsPort](ctx, l.ovs)
	interfaces, err2 := byUUID(ctx, l.ovs, func(i ovsInterface) string { return i.UUID })
	if err := errors.Join(err1, err2); err != nil {
		return nil, nil, err
	}
	right := map[string]bool{}
	for _, p := range ports {
		id := p.ExternalIDs[mark]
		if id == "" {
			continue
		}
		if w, wanted := want[id]; wanted && p.Name == w.Name && len(p.Interfaces) == 1 && interfaces[p.Interfaces[0]].device() == w.device() {
			right[id] = true
		} else {
			wrong = append(wrong, p.UUID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(want)) {
		if !right[id] {
			missing = append(missing, id)
		}
	}
	return missing, wrong, nil
}

// applyDevices brings the devices with this mark to want. Those that go are gone before new ones come, as another one may have got the
// name.
func (l *Local) applyDevices(ctx context.Context, mark string, want map[string]ovsInterface) error {
	missing, wrong, err := l.wrongDevices(ctx, mark, want)
	if err != nil {
		return err
	}
	if len(wrong) > 0 {
		if err := l.changePorts(ctx, func(t *changes, br *ovsBridge) { t.refer(br, &br.Ports, ovsdb.MutateOperationDelete, wrong) }); err != nil {
			return err
		}
		if err := l.vswitchdFollowed(ctx); err != nil {
			return err
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return l.changePorts(ctx, func(t *changes, br *ovsBridge) {
		var added []string
		for _, id := range missing {
			i := want[id]
			i.UUID = t.name()
			row := &ovsPort{UUID: t.name(), Name: i.Name, Interfaces: []string{i.UUID}, ExternalIDs: map[string]string{mark: id}}
			t.create(&i)
			t.create(row)
			added = append(added, row.UUID)
		}
		t.refer(br, &br.Ports, ovsdb.MutateOperationInsert, added)
	})
}
