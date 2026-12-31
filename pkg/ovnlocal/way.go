// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The way out of a VPC: what its router has no other route for goes over a switch of its own to a port of the host,
// where a nat.Translator takes it. The switch is only on this host, so OVN chooses its number itself: it takes one
// below those that the provider gives out.

// wayID marks a port in Open vSwitch as the way out of a VPC, and says of which.
const wayID = "ovn.ectobase.dev/way-out"

func waySwitch(vpc types.UID) string   { return "out-" + string(vpc) }
func wayHostPort(vpc types.UID) string { return "host-out-" + string(vpc) }

func (r *vpcRows) addWay(vpc types.UID) {
	port := &logicalRouterPort{Name: "router-out-" + string(vpc), MAC: nat.RouterMAC, Networks: []string{nat.Router4 + "/30", nat.Router6 + "/64"}}
	r.routerPorts[port.Name] = port
	peer := &logicalSwitchPort{Name: "switch-out-" + string(vpc), Type: "router", Addresses: []string{"router"}, Options: map[string]string{"router-port": port.Name}}
	host := &logicalSwitchPort{Name: wayHostPort(vpc), Addresses: []string{strings.Join([]string{nat.HostMAC, nat.Host4, nat.Host6}, " ")}, Options: map[string]string{}}
	r.switches[waySwitch(vpc)] = &switchRows{
		row:   &logicalSwitch{Name: waySwitch(vpc), ExternalIDs: map[string]string{vpcID: string(vpc)}, OtherConfig: map[string]string{}},
		ports: map[string]*logicalSwitchPort{peer.Name: peer, host.Name: host},
		acls:  map[string]*acl{}, qos: map[string]*qos{},
	}
	for prefix, next := range map[string]string{"0.0.0.0/0": nat.Host4, "::/0": nat.Host6} {
		r.routes[prefix] = &staticRoute{Prefix: prefix, Nexthop: next, OutputPort: &port.Name}
	}
}

func (r *staticRoute) columns() []any { return []any{&r.Prefix, &r.Nexthop, &r.OutputPort} }
func (r *staticRoute) key() string {
	return fmt.Sprintf("%s %s %s", r.Prefix, r.Nexthop, text(r.OutputPort))
}

// wayRow is that of the port in Open vSwitch, a device of the host.
func wayRow(vpc types.UID, v VPC) ovsInterface {
	mac, mtu := nat.HostMAC, int(v.MTU)
	return ovsInterface{Name: nat.Port(v.WayOut), Type: "internal", MAC: &mac, MTU: &mtu, ExternalIDs: map[string]string{"iface-id": wayHostPort(vpc)}}
}

// way is what of a row is ours.
func (i ovsInterface) way() string {
	mtu := 0
	if i.MTU != nil {
		mtu = *i.MTU
	}
	return fmt.Sprintf("%s %s %d %s", i.Type, text(i.MAC), mtu, i.ExternalIDs["iface-id"])
}

// wrongWays are the VPCs whose port is missing, and the ports that nobody wants, or not as they are.
func (l *Local) wrongWays(ctx context.Context, want map[types.UID]VPC) (missing []types.UID, wrong []string, err error) {
	ports, err1 := list[ovsPort](ctx, l.ovs)
	interfaces, err2 := byUUID(ctx, l.ovs, func(i ovsInterface) string { return i.UUID })
	if err := errors.Join(err1, err2); err != nil {
		return nil, nil, err
	}
	right := map[types.UID]bool{}
	for _, p := range ports {
		vpc := types.UID(p.ExternalIDs[wayID])
		if vpc == "" {
			continue
		}
		v := want[vpc]
		if v.WayOut != 0 && p.Name == nat.Port(v.WayOut) && len(p.Interfaces) == 1 && interfaces[p.Interfaces[0]].way() == wayRow(vpc, v).way() {
			right[vpc] = true
		} else {
			wrong = append(wrong, p.UUID)
		}
	}
	for vpc, v := range want {
		if v.WayOut != 0 && !right[vpc] {
			missing = append(missing, vpc)
		}
	}
	return missing, wrong, nil
}

// applyWays brings the ports of the ways out to want. Those that go are gone before new ones come, as another VPC may
// have got the number.
func (l *Local) applyWays(ctx context.Context, want map[types.UID]VPC) error {
	if goesOut(want) {
		if err := l.keepZones(ctx); err != nil {
			return err
		}
	}
	missing, wrong, err := l.wrongWays(ctx, want)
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
		for _, vpc := range missing {
			i := wayRow(vpc, want[vpc])
			i.UUID = t.name()
			row := &ovsPort{UUID: t.name(), Name: i.Name, Interfaces: []string{i.UUID}, ExternalIDs: map[string]string{wayID: string(vpc)}}
			t.create(&i)
			t.create(row)
			added = append(added, row.UUID)
		}
		t.refer(br, &br.Ports, ovsdb.MutateOperationInsert, added)
	})
}

func (l *Local) changePorts(ctx context.Context, f func(*changes, *ovsBridge)) error {
	l.ports.Lock()
	defer l.ports.Unlock()
	br, err := l.bridge(ctx)
	if err != nil {
		return err
	}
	t := changes{c: l.ovs}
	if f(&t, br); t.err != nil {
		return t.err
	}
	_, err = transact(ctx, l.ovs, t.ops)
	return err
}

// OVN gives each port a zone in the kernel's table of connections, from 1 on. In one zone, a connection of a VPC may be
// taken for that of another one. So OVN keeps below FirstZone, and a Translator has those from there on.
const FirstZone = 64512

func goesOut(vpcs map[types.UID]VPC) bool {
	for _, v := range vpcs {
		if v.WayOut != 0 {
			return true
		}
	}
	return false
}

// keepZones tells OVN which zones it may take. zonesKept waits until it has no other.
func (l *Local) keepZones(ctx context.Context) error {
	const name = "ct-zone-range"
	want := fmt.Sprintf("1-%d", FirstZone-1)
	root, err := one[ovsRoot](ctx, l.ovs)
	if err != nil {
		return err
	}
	if root.ExternalIDs[name] == want {
		return nil
	}
	gone, err1 := ovsdb.NewOvsSet([]string{name})
	now, err2 := ovsdb.NewOvsMap(map[string]string{name: want})
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	_, err = transact(ctx, l.ovs, []ovsdb.Operation{{Op: ovsdb.OperationMutate, Table: "Open_vSwitch",
		Where: []ovsdb.Condition{ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, ovsdb.UUID{GoUUID: root.UUID})},
		Mutations: []ovsdb.Mutation{
			*ovsdb.NewMutation("external_ids", ovsdb.MutateOperationDelete, gone),
			*ovsdb.NewMutation("external_ids", ovsdb.MutateOperationInsert, now),
		}}})
	return err
}

func (l *Local) zonesKept(ctx context.Context) error {
	return until(ctx, "ovn-controller has a zone of the way out", func() (bool, error) {
		br, err := l.bridge(ctx)
		if err != nil {
			return false, err
		}
		for id, zone := range br.ExternalIDs {
			if n, err := strconv.Atoi(zone); strings.HasPrefix(id, "ct-zone-") && err == nil && n >= FirstZone {
				return false, nil
			}
		}
		return true, nil
	})
}
