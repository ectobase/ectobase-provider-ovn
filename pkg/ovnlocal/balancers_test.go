// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// balanced is a VPC with a VM on h1 and one on h2, and a load balancer for both: TCP 443 to 8443, and UDP 53.
func balanced() VPC {
	v := vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{"here": member("h1", 2), "there": member("h2", 3)})
	all := []v1alpha1.Check{{Family: "IPv4", Protocol: "TCP", Port: 8443}, {Family: "IPv4", Protocol: "UDP", Port: 53}, {Family: "IPv6", Protocol: "TCP", Port: 8443}, {Family: "IPv6", Protocol: "UDP", Port: 53}}
	v.Balancers = map[types.UID]v1alpha1.BalancerStateSpec{"lb": {
		Subnet: "web", Addresses: []string{"10.0.1.50", "fd00:0:0:1::50"},
		Ports:   []v1alpha1.BalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}, {Protocol: "UDP", Port: 53, TargetPort: 53}},
		Sources: []v1alpha1.CheckSource{{Subnet: "web", Addresses: []string{"10.0.1.254", "fd00:0:0:1::fe"}}},
		Targets: []v1alpha1.BalancerTarget{{Endpoint: "here", Healthy: all}, {}, {Endpoint: "there", Healthy: all}},
	}}
	return v
}

func TestBalancerRows(t *testing.T) {
	const here4, there4, here6, there6 = "10.0.1.2:8443", "10.0.1.3:8443", "[fd00:0:0:1::2]:8443", "[fd00:0:0:1::3]:8443"
	for name, c := range map[string]struct {
		change      func(*VPC, *v1alpha1.BalancerStateSpec)
		refused     []types.UID
		four, six   string
		fields4     string
		withoutUDP4 bool
	}{
		"a free place is filled": {four: here4 + "," + there4 + "," + there4, six: here6 + "," + there6 + "," + there6},
		"one is ill": {change: func(_ *VPC, b *v1alpha1.BalancerStateSpec) { b.Targets[0].Healthy = nil },
			four: there4 + "," + there4 + "," + there4, six: there6 + "," + there6 + "," + there6, withoutUDP4: true},
		"one is ill with IPv4": {change: func(_ *VPC, b *v1alpha1.BalancerStateSpec) { b.Targets[2].Healthy = b.Targets[2].Healthy[2:] },
			four: here4 + "," + here4 + "," + here4, six: here6 + "," + there6 + "," + there6},
		"one is not here yet": {change: func(v *VPC, _ *v1alpha1.BalancerStateSpec) { delete(v.Endpoints, "there") },
			four: here4 + "," + here4 + "," + here4, six: here6 + "," + here6 + "," + here6},
		"nobody is healthy":  {change: func(_ *VPC, b *v1alpha1.BalancerStateSpec) { b.Targets[0].Healthy, b.Targets[2].Healthy = nil, nil }},
		"there is no target": {change: func(_ *VPC, b *v1alpha1.BalancerStateSpec) { b.Targets = nil }},
		"it is too large":    {refused: []types.UID{"lb"}},
		"by the client": {change: func(_ *VPC, b *v1alpha1.BalancerStateSpec) { b.ClientIP = true }, fields4: "ip_src ip_dst",
			four: here4 + "," + there4 + "," + there4, six: here6 + "," + there6 + "," + there6},
	} {
		v := balanced()
		b := v.Balancers["lb"]
		b.Targets = slices.Clone(b.Targets)
		if c.change != nil {
			c.change(&v, &b)
		}
		v.Balancers["lb"] = b
		rows := balancersOf("h1", "v", v, c.refused, balancerRows{})
		if len(rows.all) != 4 || rows.group == nil {
			t.Fatalf("%s: %d rows", name, len(rows.all))
		}
		four, six := rows.all["lb IPv4 TCP"], rows.all["lb IPv6 TCP"]
		if !maps.Equal(four.Vips, map[string]string{"10.0.1.50:443": c.four}) || !maps.Equal(six.Vips, map[string]string{"[fd00:0:0:1::50]:443": c.six}) {
			t.Errorf("%s: %v and %v", name, four.Vips, six.Vips)
		}
		if c.fields4 == "" {
			c.fields4 = "ip_src ip_dst tp_src tp_dst"
		}
		if got := strings.Join(four.SelectionFields, " "); got != c.fields4 || strings.Join(six.SelectionFields, " ") != strings.ReplaceAll(got, "ip_", "ipv6_") {
			t.Errorf("%s: OVN chooses by %q and %q", name, four.SelectionFields, six.SelectionFields)
		}
		for _, r := range rows.all {
			if r.Options["reject"] != "true" || len(r.IPPortMappings) > 0 {
				t.Errorf("%s: %+v", name, r)
			}
		}
	}
}

// Only the host of a VM checks it, and nothing that began with one attachment goes on with another.
func TestBalancerChecks(t *testing.T) {
	v := balanced()
	rows := balancersOf("h1", "v", v, nil, balancerRows{})
	if len(rows.checks) != 4 || len(rows.again) > 0 {
		t.Fatalf("%d rows for the checks, and %v begin again", len(rows.checks), rows.again)
	}
	six := rows.checks["v checks IPv6 TCP"]
	if !maps.Equal(six.Vips, map[string]string{"[2001:db8::1]:1": "[fd00:0:0:1::2]:8443"}) || !maps.Equal(six.IPPortMappings, map[string]string{"[fd00:0:0:1::2]": "here:[fd00:0:0:1::fe]"}) ||
		six.ExternalIDs["here"] != "x" || six.ExternalIDs[checksID] != "IPv6" || *six.Protocol != "tcp" {
		t.Errorf("%+v", six)
	}
	if four := rows.checks["v checks IPv4 TCP"]; !maps.Equal(four.IPPortMappings, map[string]string{"10.0.1.2": "here:10.0.1.254"}) {
		t.Errorf("%+v", four)
	}

	// Two load balancers with the same check have it once.
	other := v.Balancers["lb"]
	other.Addresses, other.CheckPort = []string{"10.0.1.51"}, 8443
	v.Balancers["other"] = other
	if four := balancersOf("h1", "v", v, nil, balancerRows{}).checks["v checks IPv4 TCP"]; four.Vips["192.0.2.1:1"] != "10.0.1.2:8443" {
		t.Errorf("%+v", four)
	}
	other.CheckPort = 10256
	v.Balancers["other"] = other
	if four := balancersOf("h1", "v", v, nil, balancerRows{}).checks["v checks IPv4 TCP"]; four.Vips["192.0.2.1:1"] != "10.0.1.2:8443,10.0.1.2:10256" {
		t.Errorf("%+v", four)
	}
	delete(v.Balancers, "other")

	e := v.Endpoints["here"]
	e.Place = at("h1", "y")
	v.Endpoints["here"] = e
	next := balancersOf("h1", "v", v, nil, rows)
	if len(next.checks) != 0 || !slices.Contains(next.again, "here") {
		t.Errorf("after a restart of the VM: %v, and %v begin again", next.checks, next.again)
	}
	if next = balancersOf("h1", "v", v, nil, next); len(next.checks) != 4 || len(next.again) > 0 || next.checks["v checks IPv4 UDP"].ExternalIDs["here"] != "y" {
		t.Errorf("and then: %v, and %v begin again", next.checks, next.again)
	}
	// Without an address to check from there is nothing to say.
	b := v.Balancers["lb"]
	b.Sources = nil
	v.Balancers["lb"] = b
	if r := balancersOf("h1", "v", v, nil, balancerRows{}); len(r.checks) != 0 {
		t.Errorf("checks from nowhere: %v", r.checks)
	}
}

// The load balancers of a VPC share the bound with its groups. The router answers for their addresses, and a VM
// with groups gets itself.
func TestBalancerBeside(t *testing.T) {
	v := balanced()
	small := v.Balancers["lb"]
	small.Addresses, small.Ports = []string{"10.0.1.40"}, small.Ports[:1]
	v.Balancers["small"] = small
	e := v.Endpoints["here"]
	e.Groups = []string{"db"}
	v.Endpoints["here"] = e
	for i := range int32(10) {
		v.Endpoints["m"+string(rune('0'+i))] = member("h2", 10+i, "web")
	}
	v.Groups = map[string]v1alpha1.GroupStateSpec{"db": {Ingress: []v1alpha1.GroupRule{from("web")}}, "web": {}}
	large, little := balancerFlows(v.Balancers["lb"], 1), balancerFlows(small, 1)
	if large != 4*7 || little != 7 {
		t.Errorf("they take %d and %d flows", large, little)
	}
	_, room, _, _ := fit(rulesOfAll(v), "v", 1000)
	rules := 1000 - room
	if rules <= large {
		t.Fatalf("the rules take %d flows", rules)
	}
	for most, want := range map[int]struct {
		left    int
		refused []types.UID
	}{0: {}, rules + large + little: {}, large + little: {left: 1}, little: {1, []types.UID{"lb"}}, 1: {1, []types.UID{"lb", "small"}}} {
		rows, left, refused := groupsOf("h1", "v", v, most)
		if len(left) != want.left || !slices.Equal(refused, want.refused) {
			t.Errorf("of %d flows: %v is left out and %v refused", most, left, refused)
		}
		self := rows.ports[groupName("self", "v", "")]
		if self == nil || !slices.Equal(self.members, []string{"here"}) || len(self.acls) != 2 {
			t.Fatalf("of %d flows: who gets itself is %+v", most, self)
		}
		for _, a := range self.acls {
			if a.Priority != inRule || !strings.Contains(a.Match, "ip4.src == {10.0.1.40, 10.0.1.50}") && !strings.Contains(a.Match, "ip6.src == {fd00:0:0:1::50}") {
				t.Errorf("the rule %+v", a)
			}
		}
	}
	rows, err := rowsOf("h1", "v", v, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rows.switches["web"].ports["switch-web"].Options[proxyOption]; got != "10.0.1.40 10.0.1.50 fd00:0:0:1::50" {
		t.Errorf("the router answers for %q", got)
	}
}
