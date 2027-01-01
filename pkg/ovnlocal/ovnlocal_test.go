// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// What OVN and Open vSwitch do with the rows is tested in test/ovn, with real ones.

func vpc(subnets []subnet, endpoints map[string]v1alpha1.EndpointSpec) VPC {
	return VPC{VPCStateSpec: v1alpha1.VPCStateSpec{Number: 1_000_000, MTU: 1400, Subnets: subnets}, Endpoints: endpoints}
}

func at(host, attachment string) *v1alpha1.Place {
	return &v1alpha1.Place{Host: host, Attachment: attachment}
}

var web = subnet{UID: "web", Number: 1_000_001, IPv4: "10.0.1.0/24", IPv6: "fd00:0:0:1::/64"}

func TestOpenPorts(t *testing.T) {
	for _, c := range []struct {
		name  string
		place *v1alpha1.Place
		taps  map[string]string
		want  []port
	}{
		{"its place", at("h1", "new"), map[string]string{"new": "tap1"}, []port{{"new", "tap1", "vm.eth0", Limit{Mbits: 5}}}},
		{"nowhere", nil, map[string]string{"new": "tap1"}, nil},
		{"on another host", at("h2", "new"), map[string]string{"new": "tap1"}, nil},
		{"another attachment is the place", at("h1", "new"), map[string]string{"old": "tap0"}, nil},
		{"both are here", at("h1", "new"), map[string]string{"old": "tap0", "new": "tap1"}, []port{{"new", "tap1", "vm.eth0", Limit{Mbits: 5}}}},
		{"it is closed, or of another boot", at("h1", "new"), nil, nil},
	} {
		s := State{Taps: c.taps, Limits: map[string]Limit{"new": {Mbits: 5}, "old": {Mbits: 7}}, VPCs: map[types.UID]VPC{"v": vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{
			"vm.eth0": {Subnet: "web", Number: 2, Place: c.place},
		})}}
		if got, err := openPorts("h1", s); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, %v, not %v", c.name, got, err, c.want)
		}
	}
	s := State{Taps: map[string]string{"new": "tap1"}, VPCs: map[types.UID]VPC{"v": vpc(nil, map[string]v1alpha1.EndpointSpec{
		"vm.eth0": {Subnet: "web", Number: 2, Place: at("h1", "new")},
	})}}
	if got, err := openPorts("h1", s); err == nil || len(got) > 0 {
		t.Errorf("a port without its subnet: %v, %v", got, err)
	}
}

func TestPeers(t *testing.T) {
	got := peersOf("h1", map[string]v1alpha1.TunnelHostSpec{
		"h1": {Address: "10.0.0.1"}, "h2": {Address: "10.0.0.2"}, "h3": {Address: "10.0.0.3", DroppedFor: []string{"x"}},
	})
	if want := map[string]string{"h2": "10.0.0.2"}; !maps.Equal(got, want) {
		t.Errorf("%v, not %v", got, want)
	}
}

func TestRows(t *testing.T) {
	both := []string{"fd00:0:0:1::2", "10.0.1.2"}
	four := web
	four.IPv6 = ""
	for _, c := range []struct {
		name string
		s    subnet
		e    v1alpha1.EndpointSpec
		want *logicalSwitchPort // nil: none
	}{
		{"here", web, v1alpha1.EndpointSpec{Addresses: both, Place: at("h1", "x")}, &logicalSwitchPort{
			Addresses:     []string{"02:0f:42:41:00:02 10.0.1.2 fd00:0:0:1::2"},
			PortSecurity:  []string{"02:0f:42:41:00:02 10.0.1.2 fd00:0:0:1::2 fe80::/64"},
			Options:       map[string]string{"requested-tnl-key": "2", "requested-chassis": "h1", "iface-id-ver": "x"},
			Dhcpv4Options: dhcpKey("web", "IPv4"), Dhcpv6Options: dhcpKey("web", "IPv6"),
		}},
		{"on another host", web, v1alpha1.EndpointSpec{Addresses: both, Place: at("h2", "x")}, &logicalSwitchPort{
			Type: "remote", Addresses: []string{"02:0f:42:41:00:02 10.0.1.2 fd00:0:0:1::2"},
			Options: map[string]string{"requested-tnl-key": "2", "requested-chassis": "h2", "receive_multicast": "false"},
		}},
		{"nowhere", web, v1alpha1.EndpointSpec{Addresses: both}, nil},
		{"IPv4 only", four, v1alpha1.EndpointSpec{Addresses: both[1:], Place: at("h1", "x")}, &logicalSwitchPort{
			Addresses: []string{"02:0f:42:41:00:02 10.0.1.2"}, PortSecurity: []string{"02:0f:42:41:00:02 10.0.1.2"},
			Options:       map[string]string{"requested-tnl-key": "2", "requested-chassis": "h1", "iface-id-ver": "x"},
			Dhcpv4Options: dhcpKey("web", "IPv4"),
		}},
	} {
		c.e.Subnet, c.e.Number = "web", 2
		rows, err := rowsOf("h1", "v", vpc([]subnet{c.s}, map[string]v1alpha1.EndpointSpec{"vm.eth0": c.e}), nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.want != nil {
			c.want.Name = "vm.eth0"
		}
		if got := rows.switches["web"].ports["vm.eth0"]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n%+v, not\n%+v", c.name, got, c.want)
		}
	}

	rows, err := rowsOf("h1", "v", vpc([]subnet{web, {UID: "four", Number: 1_000_002, IPv4: "10.0.2.0/24"}}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	router := rows.routerPorts[routerPortName("web")]
	if want := []string{"10.0.1.1/24", "fd00:0:0:1::1/64"}; !slices.Equal(router.Networks, want) || router.MAC != "02:0f:42:41:00:01" {
		t.Errorf("the gateway is %+v", router)
	}
	if router.Ipv6RaConfigs["mtu"] != "1400" || rows.dhcp[*dhcpKey("web", "IPv4")].Options["mtu"] != "1400" {
		t.Error("the VMs do not learn the MTU")
	}
	if ra := rows.routerPorts[routerPortName("four")].Ipv6RaConfigs; ra != nil || rows.dhcp[*dhcpKey("four", "IPv6")] != nil {
		t.Errorf("a subnet without IPv6 has router advertisements (%v), or DHCPv6", ra)
	}
	if _, err := rowsOf("h1", "v", vpc([]subnet{{UID: "bad", IPv4: "10.0.1.0"}}, nil), nil); err == nil {
		t.Error("a range that is none is taken")
	}
}

func TestLimit(t *testing.T) {
	for limit, want := range map[Limit][4]int{
		{}:                       {},
		{Mbits: 1000}:            {},
		{Kpackets: 1}:            {0, 0, 1, 1}, // a burst of 0 would be the default, 16
		{Mbits: 5, Kpackets: 20}: {0, 0, 20, 16},
	} {
		i := &ovsInterface{KbitRate: 1, KbitBurst: 2, KpacketRate: 3, KpacketBurst: 4}
		if limit.set(i); i.limits() != want {
			t.Errorf("%+v: %v, not %v", limit, i.limits(), want)
		}
	}
	limits := map[string]Limit{"a": {Mbits: 5}, "b": {Kpackets: 5}, "c": {Mbits: 5, Connections: 7}, "d": {Mbits: 10_000, Connections: 32_000}}
	e := func(host, attachment string) v1alpha1.EndpointSpec {
		return v1alpha1.EndpointSpec{Subnet: "web", Place: at(host, attachment)}
	}
	rows, err := rowsOf("h1", "v", vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{
		"five": e("h1", "a"), "packets": e("h1", "b"), "elsewhere": e("h2", "c"), "large": e("h1", "d"), "free": e("h1", "x"),
	}), limits)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, q := range rows.switches["web"].qos {
		got = append(got, fmt.Sprint(q.Match, q.Bandwidth))
	}
	slices.Sort(got)
	if want := []string{`inport == "five"map[burst:4000 rate:5000]`, `inport == "large"map[burst:4294967 rate:10000000]`}; !slices.Equal(got, want) {
		t.Errorf("the rules of OVN are %q, not %q", got, want)
	}
	for name, want := range map[string]string{"large": "32000", "five": "", "elsewhere": ""} {
		if got := rows.switches["web"].ports[name].Options["ct-zone-limit"]; got != want {
			t.Errorf("%s may have %q connections, not %q", name, got, want)
		}
	}
}

// Each subnet hands out the servers of its families, in their order. Without one its rows stay what they were, so an update of the
// provider writes none.
func TestDNSServers(t *testing.T) {
	subnets := []subnet{web, {UID: "four", Number: 1_000_002, IPv4: "10.0.2.0/24"}, {UID: "six", Number: 1_000_003, IPv6: "fd00:0:0:3::/64"}}
	for _, c := range []struct {
		name    string
		servers []string
		v4, v6  string
	}{
		{"none", nil, "", ""},
		{"both", []string{"10.0.1.54", "fd00::54", "10.0.1.53", "fd00::53"}, "{10.0.1.54, 10.0.1.53}", "{fd00::54, fd00::53}"},
		{"IPv4", []string{"10.0.1.53"}, "{10.0.1.53}", ""},
		{"IPv6", []string{"fd00::53"}, "", "{fd00::53}"},
	} {
		v := vpc(subnets, nil)
		v.DNSServers = c.servers
		rows, err := rowsOf("h1", "v", v, nil)
		if err != nil {
			t.Fatal(err)
		}
		four := map[string]string{"server_id": "10.0.2.1", "server_mac": "02:0f:42:42:00:01", "router": "10.0.2.1", "lease_time": "3600", "mtu": "1400"}
		six := map[string]string{"server_id": "02:0f:42:43:00:01"}
		if c.v4 != "" {
			four["dns_server"] = c.v4
		}
		if c.v6 != "" {
			six["dns_server"] = c.v6
		}
		if got := rows.dhcp[*dhcpKey("four", "IPv4")].Options; !maps.Equal(got, four) {
			t.Errorf("%s: with IPv4 only %q, not %q", c.name, got, four)
		}
		if got := rows.dhcp[*dhcpKey("six", "IPv6")].Options; !maps.Equal(got, six) {
			t.Errorf("%s: with IPv6 only %q, not %q", c.name, got, six)
		}
		if a, b := rows.dhcp[*dhcpKey("web", "IPv4")].Options["dns_server"], rows.dhcp[*dhcpKey("web", "IPv6")].Options["dns_server"]; len(rows.dhcp) != 4 || a != c.v4 || b != c.v6 {
			t.Errorf("%s: with both %q and %q, in %d rows", c.name, a, b, len(rows.dhcp))
		}
	}
}
