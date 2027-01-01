// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	"context"
	"net"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func wants(t *testing.T, errs field.ErrorList, want string) {
	t.Helper()
	switch {
	case want == "" && len(errs) > 0:
		t.Errorf("refused: %v", errs)
	case want != "" && !strings.Contains(errs.ToAggregate().Error(), want):
		t.Errorf("want %q, got %v", want, errs)
	}
}

func TestMAC(t *testing.T) {
	for _, c := range []struct {
		subnet, port int32
		want         string
	}{
		{FirstNumber, RouterPort, "02:0f:42:40:00:01"},
		{FirstNumber + 1, FirstPort, "02:0f:42:41:00:02"},
		{LastNumber, LastPort, "02:fe:ff:ff:7f:ff"},
	} {
		got := MAC(c.subnet, c.port)
		if got != c.want {
			t.Errorf("MAC(%d, %d) = %s, want %s", c.subnet, c.port, got, c.want)
		}
		if hw, err := net.ParseMAC(got); err != nil || hw[0]&3 != 2 {
			t.Errorf("%s is not a unicast address of our own: %v", got, err)
		}
	}
}

func TestHostName(t *testing.T) {
	if got := HostName("cell-1", "node.a"); got != "cell-1.node.a" {
		t.Error(got)
	}
	if cell, host, ok := SplitHostName("cell-1.node.a"); cell != "cell-1" || host != "node.a" || !ok {
		t.Error(cell, host, ok)
	}
	for _, bad := range []string{"", "cell-1", ".node", "cell-1."} {
		if _, _, ok := SplitHostName(bad); ok {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestVPCState(t *testing.T) {
	good := &VPCState{Spec: VPCStateSpec{Number: FirstNumber, MTU: 1442, Subnets: []SubnetState{
		{UID: "s1", Number: FirstNumber + 1, IPv4: "10.0.1.0/24"},
		{UID: "s2", Number: FirstNumber + 2, IPv4: "10.0.2.0/24", IPv6: "fd00::/64"},
	}}}
	for name, c := range map[string]struct {
		change func(*VPCStateSpec)
		want   string
	}{
		"good":                  {func(*VPCStateSpec) {}, ""},
		"no subnets":            {func(s *VPCStateSpec) { s.Subnets = nil }, ""},
		"a number of OVN's own": {func(s *VPCStateSpec) { s.Number = 7 }, "spec.number"},
		"too high":              {func(s *VPCStateSpec) { s.Subnets[0].Number = LastNumber + 1 }, "spec.subnets[0].number"},
		"a number twice":        {func(s *VPCStateSpec) { s.Subnets[1].Number = FirstNumber }, "spec.subnets[1].number: Duplicate"},
		"a subnet twice":        {func(s *VPCStateSpec) { s.Subnets[1].UID = "s1" }, "spec.subnets[1].uid: Duplicate"},
		"no UID":                {func(s *VPCStateSpec) { s.Subnets[1].UID = "" }, "spec.subnets[1].uid: Required"},
		"no range":              {func(s *VPCStateSpec) { s.Subnets[0].IPv4 = "" }, "spec.subnets[0]"},
		"a bad range":           {func(s *VPCStateSpec) { s.Subnets[0].IPv4 = "10.0.1.1/24" }, "spec.subnets[0].ipv4"},
		"a way out":             {func(s *VPCStateSpec) { s.NAT = NATShared }, ""},
		"another way out":       {func(s *VPCStateSpec) { s.NAT = NATDedicated }, ""},
		"a way out unknown":     {func(s *VPCStateSpec) { s.NAT = "Other" }, "spec.nat: Unsupported"},
		"DNS servers":           {func(s *VPCStateSpec) { s.DNSServers = []string{"10.0.1.53", "fd00::53"} }, ""},
		"no DNS server":         {func(s *VPCStateSpec) { s.DNSServers = []string{"10.0.1.53", "::1"} }, "spec.dnsServers[1]: Invalid"},
		"too small an MTU":      {func(s *VPCStateSpec) { s.MTU = 1000 }, "spec.mtu"},
	} {
		t.Run(name, func(t *testing.T) {
			v := good.DeepCopy()
			c.change(&v.Spec)
			wants(t, v.Validate(context.Background()), c.want)
			wants(t, v.ValidateUpdate(context.Background(), v), c.want)
		})
	}
	other := good.DeepCopy()
	other.Spec.Number = FirstNumber + 9
	wants(t, other.ValidateUpdate(context.Background(), good), "immutable")
	other = good.DeepCopy()
	other.Spec.Subnets[0].Number = FirstNumber + 9
	wants(t, other.ValidateUpdate(context.Background(), good), "immutable")
	other = good.DeepCopy()
	other.Spec.NAT, other.Spec.DNSServers = NATShared, []string{"10.0.1.53"} // they come and go while VMs run
	wants(t, other.ValidateUpdate(context.Background(), good), "")
	wants(t, good.ValidateUpdate(context.Background(), other), "")
}

func TestEndpoint(t *testing.T) {
	good := &Endpoint{Spec: EndpointSpec{VPC: "v", Subnet: "s", Number: FirstPort, Holder: "m.eth0", Addresses: []string{"10.0.1.5", "fd00::5"}, Groups: []string{"web"}}}
	for name, c := range map[string]struct {
		change func(*EndpointSpec)
		want   string
	}{
		"nowhere":             {func(*EndpointSpec) {}, ""},
		"on a host":           {func(s *EndpointSpec) { s.Place = &Place{Host: "c.h", Attachment: "a"} }, ""},
		"no VPC":              {func(s *EndpointSpec) { s.VPC = "" }, "spec.vpc: Required"},
		"no subnet":           {func(s *EndpointSpec) { s.Subnet = "" }, "spec.subnet: Required"},
		"the router's number": {func(s *EndpointSpec) { s.Number = RouterPort }, "spec.number"},
		"a number for groups": {func(s *EndpointSpec) { s.Number = LastPort + 1 }, "spec.number"},
		"nobody's":            {func(s *EndpointSpec) { s.Holder = "" }, "spec.holder: Required"},
		"no address":          {func(s *EndpointSpec) { s.Addresses = nil }, "spec.addresses: Required"},
		"two of a family":     {func(s *EndpointSpec) { s.Addresses[1] = "10.0.1.6" }, "spec.addresses[1]"},
		"no address in there": {func(s *EndpointSpec) { s.Addresses[0] = "x" }, "spec.addresses[0]"},
		"a host without cell": {func(s *EndpointSpec) { s.Place = &Place{Host: "h", Attachment: "a"} }, "spec.place.host"},
		"without attachment":  {func(s *EndpointSpec) { s.Place = &Place{Host: "c.h"} }, "spec.place.attachment: Required"},
	} {
		t.Run(name, func(t *testing.T) {
			e := good.DeepCopy()
			c.change(&e.Spec)
			wants(t, e.Validate(context.Background()), c.want)
		})
	}
	for name, c := range map[string]struct {
		change func(*EndpointSpec)
		want   string
	}{
		"it moves":          {func(s *EndpointSpec) { s.Place = &Place{Host: "c.h2", Attachment: "b"} }, ""},
		"nobody's any more": {func(s *EndpointSpec) { s.Holder = "" }, "spec.holder: Required"},
		"it passes on":      {func(s *EndpointSpec) { s.Holder = "n.eth0"; s.Place = &Place{Host: "c.h2", Attachment: "b"} }, ""},
		"other groups":      {func(s *EndpointSpec) { s.Groups = []string{"db"} }, ""},
		"no groups":         {func(s *EndpointSpec) { s.Groups = nil }, ""},
		"a group twice":     {func(s *EndpointSpec) { s.Groups = []string{"db", "db"} }, "spec.groups[1]: Duplicate"},
		"a nameless group":  {func(s *EndpointSpec) { s.Groups = []string{""} }, "spec.groups[0]: Required"},
		"another VPC":       {func(s *EndpointSpec) { s.VPC = "w" }, "immutable"},
		"another subnet":    {func(s *EndpointSpec) { s.Subnet = "w" }, "immutable"},
		"another number":    {func(s *EndpointSpec) { s.Number++ }, "immutable"},
		"another address":   {func(s *EndpointSpec) { s.Addresses[0] = "10.0.1.9" }, "immutable"},
	} {
		t.Run(name, func(t *testing.T) {
			e := good.DeepCopy()
			c.change(&e.Spec)
			wants(t, e.ValidateUpdate(context.Background(), good), c.want)
		})
	}
	// It passes on only from nowhere: the place of the holder before goes first.
	placed := good.DeepCopy()
	placed.Spec.Place = &Place{Host: "c.h", Attachment: "a"}
	next := good.DeepCopy()
	next.Spec.Holder = "n.eth0"
	wants(t, next.ValidateUpdate(context.Background(), placed), "spec.holder")
	if got := good.SelectableFields().Get("spec.vpc"); got != "v" {
		t.Errorf("spec.vpc = %q", got)
	}
}

func TestTunnelHost(t *testing.T) {
	host := func(address string, dropped ...string) *TunnelHost {
		h := &TunnelHost{Spec: TunnelHostSpec{Address: address, DroppedFor: dropped}}
		h.Name = "c.h"
		return h
	}
	ctx := context.Background()
	wants(t, host("192.0.2.1").Validate(ctx), "")
	wants(t, host("2001:db8::1", "a").Validate(ctx), "")
	wants(t, host("").Validate(ctx), "spec.address")
	wants(t, host("192.0.2.1", "a", "a").Validate(ctx), "Duplicate")
	wants(t, host("192.0.2.1", "").Validate(ctx), "spec.droppedFor[0]: Required")
	bad := host("192.0.2.1")
	bad.Name = "h"
	wants(t, bad.Validate(ctx), "metadata.name")

	wants(t, host("192.0.2.1", "a").ValidateUpdate(ctx, host("192.0.2.1")), "")
	wants(t, host("192.0.2.1", "b", "a").ValidateUpdate(ctx, host("192.0.2.1", "a")), "")
	wants(t, host("192.0.2.1").ValidateUpdate(ctx, host("192.0.2.1", "a", "b")), "")
	// A host that is dropped for two is not taken back in by halves.
	wants(t, host("192.0.2.1", "b").ValidateUpdate(ctx, host("192.0.2.1", "a", "b")), "spec.droppedFor")
	wants(t, host("192.0.2.1", "c").ValidateUpdate(ctx, host("192.0.2.1", "a")), "spec.droppedFor")
	// The address belongs to what the others drop, so it changes only while the host takes part,
	// or in the write that takes it back in.
	wants(t, host("192.0.2.2").ValidateUpdate(ctx, host("192.0.2.1")), "")
	wants(t, host("192.0.2.2").ValidateUpdate(ctx, host("192.0.2.1", "a")), "")
	wants(t, host("192.0.2.2", "a").ValidateUpdate(ctx, host("192.0.2.1", "a")), "spec.address")
	wants(t, host("192.0.2.2", "a").ValidateUpdate(ctx, host("192.0.2.1")), "spec.address")
}

func TestHostState(t *testing.T) {
	ctx := context.Background()
	h := &HostState{Spec: HostStateSpec{VPCs: []types.UID{"v", "w"}, Close: []string{"a"}}}
	h.Name = "c.h"
	wants(t, h.Validate(ctx), "")
	said := h.DeepCopy()
	said.Status = HostStateStatus{TunnelAddress: "192.0.2.1", Closed: []string{"a"}, Applied: &Version{History: "x", ResourceVersion: "12"}, Ready: true}
	wants(t, said.ValidateUpdate(ctx, h), "")
	for name, c := range map[string]struct {
		change func(*HostState)
		want   string
	}{
		"a VPC twice":            {func(h *HostState) { h.Spec.VPCs[1] = "v" }, "spec.vpcs[1]: Duplicate"},
		"no version to catch up": {func(h *HostState) { h.Spec.CatchUp = &Version{History: "x", ResourceVersion: "new"} }, "spec.catchUp.resourceVersion"},
		"an order for nothing":   {func(h *HostState) { h.Spec.Close[0] = "" }, "spec.close[0]: Required"},
		"no address":             {func(h *HostState) { h.Status.TunnelAddress = "x" }, "status.tunnelAddress"},
		"no history":             {func(h *HostState) { h.Status.Applied.History = "" }, "status.applied.history: Required"},
		"no version":             {func(h *HostState) { h.Status.Applied.ResourceVersion = "new" }, "status.applied.resourceVersion"},
	} {
		t.Run(name, func(t *testing.T) {
			bad := said.DeepCopy()
			c.change(bad)
			wants(t, bad.ValidateUpdate(ctx, h), c.want)
		})
	}
}

func TestVersionReached(t *testing.T) {
	v := Version{History: "x", ResourceVersion: "100"}
	for name, c := range map[string]struct {
		has  *Version
		want bool
	}{
		"nothing said":    {nil, false},
		"before":          {&Version{"x", "99"}, false},
		"the same":        {&Version{"x", "100"}, true},
		"after":           {&Version{"x", "1000"}, true},
		"another history": {&Version{"y", "1000"}, false},
		"no number":       {&Version{"x", ""}, false},
	} {
		if got := v.ReachedBy(c.has); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestGroupState(t *testing.T) {
	ctx := context.Background()
	good := &GroupState{Spec: GroupStateSpec{VPC: "v", Group: "db", Ingress: []GroupRule{
		{Group: "web", Ports: []PortRange{{Protocol: "TCP", Port: 5432}, {Protocol: "ICMP"}}}, {Prefix: "fd00::/64"}},
		LimitsEgress: true}}
	good.Name = GroupStateName("v", "db")
	for name, c := range map[string]struct {
		change func(*GroupState)
		want   string
	}{
		"good":               {func(*GroupState) {}, ""},
		"no rules":           {func(g *GroupState) { g.Spec.Ingress, g.Spec.LimitsEgress = nil, false }, ""},
		"no VPC":             {func(g *GroupState) { g.Spec.VPC = "" }, "spec.vpc: Required"},
		"no group":           {func(g *GroupState) { g.Spec.Group = "" }, "spec.group: Required"},
		"another name":       {func(g *GroupState) { g.Name = "x" }, "metadata.name"},
		"from nobody":        {func(g *GroupState) { g.Spec.Ingress[0].Group = "" }, "spec.ingress[0]"},
		"from two":           {func(g *GroupState) { g.Spec.Ingress[0].Prefix = "10.0.0.0/8" }, "spec.ingress[0]"},
		"a bad prefix":       {func(g *GroupState) { g.Spec.Ingress[1].Prefix = "10.0.0.1/8" }, "spec.ingress[1].prefix"},
		"a bad port":         {func(g *GroupState) { g.Spec.Ingress[0].Ports[0].Port = 70000 }, "spec.ingress[0].ports[0].port"},
		"out to nobody":      {func(g *GroupState) { g.Spec.Egress = []GroupRule{{}} }, "spec.egress[0]"},
		"egress for nothing": {func(g *GroupState) { g.Spec.LimitsEgress, g.Spec.Egress = false, []GroupRule{{Group: "web"}} }, "spec.limitsEgress: Required"},
		"another protocol":   {func(g *GroupState) { g.Spec.Ingress[0].Ports[0].Protocol = "GRE" }, "spec.ingress[0].ports[0].protocol"},
	} {
		t.Run(name, func(t *testing.T) {
			g := good.DeepCopy()
			c.change(g)
			wants(t, g.Validate(ctx), c.want)
			wants(t, g.ValidateUpdate(ctx, g), c.want)
		})
	}
	other := good.DeepCopy()
	other.Spec.VPC, other.Name = "w", GroupStateName("w", "db")
	wants(t, other.ValidateUpdate(ctx, good), "immutable")
	if got := good.SelectableFields().Get("spec.vpc"); got != "v" {
		t.Errorf("spec.vpc = %q", got)
	}
}

func TestLeftOut(t *testing.T) {
	ctx := context.Background()
	h := &HostState{Status: HostStateStatus{LeftOut: []LeftOut{{Group: "v.db", Peers: []string{"web", "10.0.0.0/8"}}}}}
	h.Name = "c.h"
	wants(t, h.ValidateUpdate(ctx, h), "")
	h.Status.LeftOut = append(h.Status.LeftOut, LeftOut{Group: "v.db", Peers: []string{"x"}})
	wants(t, h.ValidateUpdate(ctx, h), "status.leftOut[1].group: Duplicate")
	h.Status.LeftOut = []LeftOut{{Peers: []string{""}}}
	wants(t, h.ValidateUpdate(ctx, h), "status.leftOut[0].group: Required")
	wants(t, h.ValidateUpdate(ctx, h), "status.leftOut[0].peers[0]: Required")
}

func TestBalancerState(t *testing.T) {
	ctx := context.Background()
	check := Check{Family: "IPv4", Protocol: "TCP", Port: 8443}
	good := &BalancerState{Spec: BalancerStateSpec{VPC: "v", Subnet: "s", Addresses: []string{"10.0.0.5", "fd00::5"},
		Ports: []BalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}}, CheckPort: 10256,
		Sources: []CheckSource{{Subnet: "s", Addresses: []string{"10.0.0.6"}}},
		Targets: []BalancerTarget{{Endpoint: "a", Attachment: "x", Healthy: []Check{check}}, {}, {}, {Endpoint: "b"}}}}
	for name, c := range map[string]struct {
		change func(*BalancerStateSpec)
		want   string
	}{
		"good":                     {func(*BalancerStateSpec) {}, ""},
		"no targets":               {func(s *BalancerStateSpec) { s.Targets, s.Sources = nil, nil }, ""},
		"no VPC":                   {func(s *BalancerStateSpec) { s.VPC = "" }, "spec.vpc: Required"},
		"no subnet":                {func(s *BalancerStateSpec) { s.Subnet = "" }, "spec.subnet: Required"},
		"no address":               {func(s *BalancerStateSpec) { s.Addresses = nil }, "spec.addresses: Required"},
		"no port":                  {func(s *BalancerStateSpec) { s.Ports = nil }, "spec.ports: Required"},
		"a bad port to check":      {func(s *BalancerStateSpec) { s.CheckPort = 70000 }, "spec.checkPort"},
		"checks from nowhere":      {func(s *BalancerStateSpec) { s.Sources[0].Addresses = nil }, "spec.sources[0].addresses: Required"},
		"a target at two places":   {func(s *BalancerStateSpec) { s.Targets[1].Endpoint = "a" }, "spec.targets[1].endpoint: Duplicate"},
		"a check twice":            {func(s *BalancerStateSpec) { s.Targets[0].Healthy = []Check{check, check} }, "spec.targets[0].healthy[1]: Duplicate"},
		"as many places as it may": {func(s *BalancerStateSpec) { s.Targets = make([]BalancerTarget, MaxPlaces) }, ""},
		"too many places":          {func(s *BalancerStateSpec) { s.Targets = make([]BalancerTarget, MaxPlaces+1) }, "spec.targets: Too many"},
	} {
		t.Run(name, func(t *testing.T) {
			b := good.DeepCopy()
			c.change(&b.Spec)
			wants(t, b.Validate(ctx), c.want)
			wants(t, b.ValidateUpdate(ctx, b), c.want)
		})
	}
	for name, change := range map[string]func(*BalancerStateSpec){
		"spec.vpc":       func(s *BalancerStateSpec) { s.VPC = "w" },
		"spec.subnet":    func(s *BalancerStateSpec) { s.Subnet = "w" },
		"spec.addresses": func(s *BalancerStateSpec) { s.Addresses = s.Addresses[:1] },
	} {
		b := good.DeepCopy()
		change(&b.Spec)
		wants(t, b.ValidateUpdate(ctx, good), name)
	}
	if got := good.SelectableFields(); got.Get("spec.vpc") != "v" || got.Get("spec.public") != "false" {
		t.Errorf("one can select by %v", got)
	}
}

func TestPublicBalancerState(t *testing.T) {
	ctx := context.Background()
	check := Check{Family: "IPv4", Protocol: "TCP", Port: 8443}
	good := &BalancerState{Spec: BalancerStateSpec{VPC: "v", Public: true, Addresses: []string{"198.51.100.7", "2001:db8::7"},
		Ports: []BalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}},
		Targets: []BalancerTarget{{Endpoint: "a", Attachment: "x", Healthy: []Check{check}, Host: "c.h", MAC: MAC(1_000_001, 2)},
			{Endpoint: "b", Host: "c.h", MAC: MAC(1_000_001, 3), Leaving: true}, {Endpoint: "c"}}}}
	for name, c := range map[string]struct {
		change func(*BalancerStateSpec)
		want   string
	}{
		"good":                       {func(*BalancerStateSpec) {}, ""},
		"no targets":                 {func(s *BalancerStateSpec) { s.Targets = nil }, ""},
		"of a Subnet":                {func(s *BalancerStateSpec) { s.Subnet = "s" }, "spec.subnet: Forbidden"},
		"an empty place":             {func(s *BalancerStateSpec) { s.Targets[2].Endpoint = "" }, "spec.targets[2].endpoint: Required"},
		"a host without a MAC":       {func(s *BalancerStateSpec) { s.Targets[2].Host = "c.h" }, "spec.targets[2]: Invalid"},
		"a MAC without a host":       {func(s *BalancerStateSpec) { s.Targets[2].MAC = MAC(1_000_001, 4) }, "spec.targets[2]: Invalid"},
		"a host that is none":        {func(s *BalancerStateSpec) { s.Targets[0].Host = "h" }, "spec.targets[0].host"},
		"a MAC that is none":         {func(s *BalancerStateSpec) { s.Targets[0].MAC = "02:0f" }, "spec.targets[0].mac"},
		"another form of a MAC":      {func(s *BalancerStateSpec) { s.Targets[0].MAC = "02-0f-42-41-00-02" }, "spec.targets[0].mac"},
		"it leaves, and gets more":   {func(s *BalancerStateSpec) { s.Targets[0].Leaving = true }, "spec.targets[0].healthy: Forbidden"},
		"it is nowhere, and healthy": {func(s *BalancerStateSpec) { s.Targets[2].Healthy = []Check{check} }, "spec.targets[2].healthy: Forbidden"},
		"inside a VPC": {func(s *BalancerStateSpec) {
			s.Public, s.Subnet, s.Targets = false, "s", []BalancerTarget{{Endpoint: "a", Leaving: true}}
		}, "spec.targets[0]: Forbidden"},
	} {
		t.Run(name, func(t *testing.T) {
			b := good.DeepCopy()
			c.change(&b.Spec)
			wants(t, b.Validate(ctx), c.want)
		})
	}
	inside := good.DeepCopy()
	inside.Spec.Public, inside.Spec.Subnet, inside.Spec.Targets = false, "s", nil
	wants(t, inside.ValidateUpdate(ctx, good), "spec.public")
	moved := good.DeepCopy()
	moved.Spec.Targets[0].Host = "c.i"
	wants(t, moved.ValidateUpdate(ctx, good), "")
	if got := good.SelectableFields().Get("spec.public"); got != "true" {
		t.Errorf("spec.public = %q", got)
	}
}

func TestChecked(t *testing.T) {
	ctx := context.Background()
	h := &HostState{Status: HostStateStatus{Refused: []types.UID{"b"}, Checked: []Checked{
		{Endpoint: "a", Attachment: "x", Healthy: []Check{{Family: "IPv4", Protocol: "TCP", Port: 80}}}, {Endpoint: "b", Attachment: "y"}}}}
	h.Name = "c.h"
	wants(t, h.ValidateUpdate(ctx, h), "")
	h.Status.Checked[1] = Checked{Endpoint: "a"}
	wants(t, h.ValidateUpdate(ctx, h), "status.checked[1].endpoint: Duplicate")
	wants(t, h.ValidateUpdate(ctx, h), "status.checked[1].attachment: Required")
	h.Status.Refused = []types.UID{"b", "b"}
	wants(t, h.ValidateUpdate(ctx, h), "status.refused[1]: Duplicate")
}

func TestWayOutStatus(t *testing.T) {
	x := WithoutWayOut{Endpoint: "e", Family: "IPv4", Attachment: "a", Reason: "NoBlock"}
	y := x
	y.Family = "IPv6"
	h := &HostState{Status: HostStateStatus{WayOut: &WayOutStatus{Blocks: []WayOutBlocks{{Family: "IPv4", Total: 32, Free: 30}, {Family: "IPv6", Total: 32}}, Without: []WithoutWayOut{x, y}}}}
	h.Name = "a.b"
	if errs := h.Validate(context.Background()); len(errs) != 0 {
		t.Errorf("a good one: %v", errs)
	}
	h.Status.WayOut.Without = []WithoutWayOut{x, x}
	if errs := h.Validate(context.Background()); len(errs) != 1 {
		t.Errorf("one that is there twice: %v", errs)
	}
	h.Status.WayOut.Without = []WithoutWayOut{{}}
	if errs := h.Validate(context.Background()); len(errs) != 4 {
		t.Errorf("an empty one: %v", errs)
	}
}
