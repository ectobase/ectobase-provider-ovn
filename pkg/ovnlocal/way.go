// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The way out of a VPC: what its router has no other route for goes over a switch of its own to a port of another bridge,
// where a nat.Translator takes it. The switch is only on this host, so OVN chooses its number itself: it takes one
// below those that the provider gives out.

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

// The bridge of the ways out is between the VPCs of a host and the outside. A nat.Translator writes its flows, and without flows nothing passes. Each VPC has the port there that is its number,
// joined with its own in the bridge of OVN. The others are these:
const (
	NATBridge = "br-nat"

	NATDevice  = "nat0"    // to Linux, for what leaves with an address of the host
	NATRefuser = "refuse0" // to Linux too, which answers there what is refused
	// PublicHost is the third device there, by which this host looks at the forwarders.

	NATToLinux      uint32 = nat.MaxVPCs + 1
	NATRefuses      uint32 = nat.MaxVPCs + 2
	NATLooks        uint32 = nat.MaxVPCs + 3
	NATToForwarders uint32 = nat.MaxVPCs + 4 // the switch public
)

// The two ends of what joins that bridge and the switch public.
const natToPublic, publicToNAT = "nat-to-public", "public-to-nat"

// largest is the largest packet that may come to a VPC from outside, or 0 if no VPC has a way out.
func largest(s State) int32 {
	most := s.Public.Host.MTU
	for _, v := range s.VPCs {
		if v.WayOut != 0 {
			most = max(most, v.MTU)
		}
	}
	return most
}

// natDevices are those of the bridge, by name.
func natDevices(self string, s State) map[string]device {
	all := map[string]device{}
	most := int(largest(s))
	if most == 0 {
		return all
	}
	internal := func(name string, number uint32, mac string) {
		n, mtu := int(number), most
		all[name] = device{NATBridge, ovsInterface{Name: name, Type: "internal", MAC: &mac, MTU: &mtu, Number: &n}}
	}
	join := func(there, here string, number uint32, port string) {
		n := int(number)
		all[there] = device{NATBridge, ovsInterface{Name: there, Type: "patch", Number: &n, Options: map[string]string{"peer": here}}}
		all[here] = device{ovnBridge, ovsInterface{Name: here, Type: "patch", Options: map[string]string{"peer": there}, ExternalIDs: map[string]string{"iface-id": port}}}
	}
	internal(NATDevice, NATToLinux, nat.LinuxMAC)
	internal(NATRefuser, NATRefuses, nat.RefuserMAC)
	if p := s.Public.Host; p.Number != 0 {
		internal(PublicHost, NATLooks, dataplane.PublicMAC(p.Number))
		join(natToPublic, publicToNAT, NATToForwarders, publicHostPort(self))
	}
	for vpc, v := range s.VPCs {
		if v.WayOut != 0 {
			join(fmt.Sprintf("nat%d-out", v.WayOut), nat.Port(v.WayOut), uint32(v.WayOut), wayHostPort(vpc)) //nolint:gosec // up to nat.MaxVPCs
		}
	}
	return all
}

// device is an interface that we want, and its bridge.
type device struct {
	bridge string
	ovsInterface
}

// ours is what of a row is ours, but for the MTU: that one can change while packets pass.
func (i ovsInterface) ours() string {
	number := 0
	if i.Number != nil {
		number = *i.Number
	}
	return fmt.Sprintf("%s %s %s %d %s", i.Type, text(i.MAC), i.ExternalIDs["iface-id"], number, i.Options["peer"])
}

func (i ovsInterface) mtu() int {
	if i.MTU == nil {
		return 0
	}
	return *i.MTU
}

// applyWays has OVN and Open vSwitch ready for the zones of the ways out.
func (l *Local) applyWays(ctx context.Context, want map[types.UID]VPC) error {
	if !goesOut(want) {
		return nil
	}
	if err := l.keepZones(ctx); err != nil {
		return err
	}
	ops, err := l.dnsZones(ctx, want)
	if err == nil {
		_, err = transact(ctx, l.ovs, ops)
	}
	return err
}

// OVN gives each port a zone in the kernel's table of connections, from 1 on. In one zone, a connection of a VPC may be
// taken for that of another one. So OVN keeps below FirstDNSZone, and a Translator has those from there on: for each VPC one from FirstZone on, and one from FirstDNSZone on for what
// its VMs ask DNS servers by blocks of public addresses.
const (
	FirstDNSZone = 63488
	FirstZone    = 64512
)

// dnsTimeout is for how many seconds such a question holds its port. By itself the kernel would keep it for 30, and a VM with a small block could not ask more than twice a second.
const dnsTimeout = 5

// dnsZones says that to Open vSwitch, for each VPC that it does not have yet. The rows of VPCs that are gone stay, as another one soon gets the number. ovn-controller changes only those of its own zones.
func (l *Local) dnsZones(ctx context.Context, want map[types.UID]VPC) ([]ovsdb.Operation, error) {
	root, err1 := one[ovsRoot](ctx, l.ovs)
	datapaths, err2 := byUUID(ctx, l.ovs, func(d ovsDatapath) string { return d.UUID })
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	const kind = "system"
	t := changes{c: l.ovs}
	path, there := datapaths[root.Datapaths[kind]]
	zones := map[int]string{}
	for _, v := range want {
		zone := FirstDNSZone - 1 + v.WayOut
		if v.WayOut == 0 || path.Zones[zone] != "" {
			continue
		}
		policy := &ovsTimeouts{UUID: t.name(), Timeouts: map[string]int{"udp_first": dnsTimeout, "udp_single": dnsTimeout, "udp_multiple": dnsTimeout}}
		row := &ovsZone{UUID: t.name(), Timeouts: &policy.UUID}
		t.create(policy)
		t.create(row)
		zones[zone] = row.UUID
	}
	if len(zones) == 0 {
		return nil, t.err
	}
	if there {
		t.add(l.ovs.Where(&path).Mutate(&path, model.Mutation{Field: &path.Zones, Mutator: ovsdb.MutateOperationInsert, Value: zones}))
	} else {
		path = ovsDatapath{UUID: t.name(), Zones: zones}
		t.create(&path)
		t.add(l.ovs.Where(&root).Mutate(&root, model.Mutation{Field: &root.Datapaths, Mutator: ovsdb.MutateOperationInsert, Value: map[string]string{kind: path.UUID}}))
	}
	return t.ops, t.err
}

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
	want := fmt.Sprintf("1-%d", FirstDNSZone-1)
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
			if n, err := strconv.Atoi(zone); strings.HasPrefix(id, "ct-zone-") && err == nil && n >= FirstDNSZone {
				return false, nil
			}
		}
		return true, nil
	})
}

// narrow notes in each VPC with a way out whether packets may come that are too large for it. Only then its router looks: that costs each packet a little, and a network card may not do it.
func narrow(s State) map[types.UID]VPC {
	all, most := maps.Clone(s.VPCs), largest(s)
	for id, v := range all {
		if v.arrives = 0; v.WayOut != 0 && v.MTU < most {
			v.arrives = most
		}
		all[id] = v
	}
	return all
}
