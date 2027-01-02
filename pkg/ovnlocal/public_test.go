// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

func TestPublic(t *testing.T) {
	hosts := map[string]v1alpha1.TunnelHostSpec{
		"a.h1": {Address: "10.0.0.1", Number: 2},
		"a.h2": {Address: "10.0.0.2", Number: 3, Forwarder: "both", ForwarderNumber: 4},
		"a.h3": {Address: "10.0.0.3", Number: 5, DroppedFor: []string{"x"}},
		"a.h4": {Address: "10.0.0.4"}, // the controller did not give it a number yet
		"edge": {Address: "10.0.0.5", Forwarder: "edge", ForwarderNumber: 300},
		"lost": {Address: "10.0.0.6", Forwarder: "lost", ForwarderNumber: 7, DroppedFor: []string{"x"}},
	}
	host, forwarder := PublicPort{Number: 2, MTU: 1422}, PublicPort{Number: 300, MTU: 1400}
	for _, c := range []struct {
		name, self string
		public     Public
		ports      []string // of the switch
		devices    []string
	}{
		{"it takes no part", "a.h1", Public{}, nil, nil},
		{"a host has only the forwarders", "a.h1", Public{Host: host}, []string{"edge-a.h2", "edge-edge", "pub-a.h1"}, []string{"nat-to-public", "nat0", "pub0", "public-to-nat", "refuse0"}},
		{"a forwarder has only the hosts", "edge", Public{Forwarder: forwarder}, []string{"edge-edge", "pub-a.h1", "pub-a.h2"}, []string{"edge-to-ovn", "edge0", "ovn-to-edge"}},
		{"both", "a.h2", Public{Host: PublicPort{3, 1422}, Forwarder: PublicPort{4, 1422}}, []string{"edge-a.h2", "edge-edge", "pub-a.h1", "pub-a.h2"}, []string{"edge-to-ovn", "edge0", "nat-to-public", "nat0", "ovn-to-edge", "pub0", "public-to-nat", "refuse0"}},
	} {
		s := State{Hosts: hosts, Public: c.public}
		rows, devices := publicRows(c.self, s), devicesOf(c.self, s)
		var ports []string
		if rows != nil {
			ports = slices.Sorted(maps.Keys(rows.ports))
			if rows.row.OtherConfig["requested-tnl-key"] != "16711680" {
				t.Errorf("%s: the switch is %+v", c.name, rows.row)
			}
		}
		if got := slices.Sorted(maps.Keys(devices)); !slices.Equal(ports, c.ports) || !slices.Equal(got, c.devices) {
			t.Errorf("%s: the ports %v and the devices %v, not %v and %v", c.name, ports, got, c.ports, c.devices)
		}
	}

	s := State{Hosts: hosts, Public: Public{Host: host}, VPCs: map[types.UID]VPC{
		"v": {VPCStateSpec: v1alpha1.VPCStateSpec{MTU: 1400}, WayOut: 7}, "same": {VPCStateSpec: v1alpha1.VPCStateSpec{MTU: 1422}, WayOut: 8}, "closed": {VPCStateSpec: v1alpha1.VPCStateSpec{MTU: 1300}},
	}}
	rows, devices := publicRows("a.h1", s), devicesOf("a.h1", s)
	for _, want := range []*logicalSwitchPort{
		{Name: "pub-a.h1", Addresses: []string{"02:ff:00:00:00:02 fe80::ff:ff:fe00:2"}, Options: map[string]string{"requested-tnl-key": "2", "requested-chassis": "a.h1"}},
		{Name: "edge-edge", Type: "remote", Addresses: []string{"02:ff:00:00:01:2c fe80::ff:ff:fe00:12c"},
			Options: map[string]string{"requested-tnl-key": "300", "requested-chassis": "edge", "receive_multicast": "false"}},
	} {
		if got := rows.ports[want.Name]; !reflect.DeepEqual(got, want) {
			t.Errorf("%+v, not\n%+v", got, want)
		}
	}
	if d := devices["pub0"]; d.bridge != "br-nat" || d.Type != "internal" || *d.MAC != "02:ff:00:00:00:02" || *d.MTU != 1422 || d.ExternalIDs["iface-id"] != "" {
		t.Errorf("the device is %+v", d)
	}
	for a, b := range map[string]struct {
		peer, port string
		number     int
	}{"nat-to-public": {"public-to-nat", "pub-a.h1", 1004}, "nat7-out": {"ovnout7", "host-out-v", 7}} {
		if x, y := devices[a], devices[b.peer]; x.bridge != "br-nat" || *x.Number != b.number || x.Options["peer"] != b.peer || y.bridge != "br-int" || y.Options["peer"] != a || y.ExternalIDs["iface-id"] != b.port {
			t.Errorf("%s is %+v, and its other end %+v", a, x, y)
		}
	}
	// Only the router of the VPC with the smaller MTU has to look.
	for id, v := range narrow(s) {
		r, err := rowsOf("a.h1", id, VPC{VPCStateSpec: v1alpha1.VPCStateSpec{MTU: v.MTU, Subnets: []subnet{{UID: "s", IPv4: "10.0.1.0/24"}}}, WayOut: v.WayOut, arrives: v.arrives}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.routerPorts[routerPortName("s")].Options["gateway_mtu"]; got != map[types.UID]string{"v": "1400"}[id] {
			t.Errorf("the router of %s takes packets up to %q", id, got)
		}
	}
	devices = devicesOf("edge", State{Hosts: hosts, Public: Public{Forwarder: forwarder}})
	if d := devices["edge0"]; d.bridge != "br-edge" || *d.Number != 2 || *d.MAC != "02:ff:00:00:01:2c" || d.ExternalIDs["iface-id"] != "" {
		t.Errorf("edge0 is %+v", d)
	}
	if a, b := devices["edge-to-ovn"], devices["ovn-to-edge"]; a.bridge != "br-edge" || *a.Number != 1 || a.Options["peer"] != b.Name ||
		b.bridge != "br-int" || b.Options["peer"] != a.Name || b.ExternalIDs["iface-id"] != "edge-edge" {
		t.Errorf("the way to OVN is %+v and %+v", a, b)
	}
}
