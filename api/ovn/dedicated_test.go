// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestForwarder(t *testing.T) {
	ctx := context.Background()
	at := func(address, host string) *Forwarder {
		return &Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge-1"}, Spec: ForwarderSpec{Address: address, Host: host}}
	}
	wants(t, at("192.0.2.1", "").Validate(ctx), "")
	wants(t, at("2001:db8::1", "").Validate(ctx), "")
	wants(t, at("", "cell-1.node.a").Validate(ctx), "")
	wants(t, at("", "").Validate(ctx), "spec: Required")
	wants(t, at("192.0.2.1", "cell-1.a").Validate(ctx), "spec: Invalid")
	wants(t, at("192.0.2", "").Validate(ctx), "spec.address")
	wants(t, at("127.0.0.1", "").Validate(ctx), "spec.address")
	wants(t, at("224.0.0.1", "").Validate(ctx), "spec.address")
	wants(t, at("", "node-a").Validate(ctx), "spec.host")
	// Its TunnelHost has the same name, and one with a dot is that of a host.
	dot := at("192.0.2.1", "")
	dot.Name = "cell-1.a"
	wants(t, dot.Validate(ctx), "metadata.name")
	wants(t, at("192.0.2.1", "").ValidateUpdate(ctx, at("192.0.2.1", "")), "")
	wants(t, at("192.0.2.2", "").ValidateUpdate(ctx, at("192.0.2.1", "")), "spec: Invalid")
	f := at("192.0.2.1", "")
	f.Status.Conditions = []metav1.Condition{{Type: "Ready"}}
	for want, a := range map[string]*ForwarderTable{"": {History: "life", ResourceVersion: "7"}, "status.applied.history: Required": {ResourceVersion: "7"},
		"status.applied.resourceVersion": {History: "life", ResourceVersion: "x"}} {
		says := at("192.0.2.1", "")
		says.Status.Applied = a
		wants(t, says.ValidateUpdate(ctx, at("192.0.2.1", "")), want)
	}
	if f.PrepareForCreate(ctx); f.Status.Conditions != nil {
		t.Errorf("a new one has the status %v", f.Status)
	}
}

func dedicated(change func(*NATGatewaySpec)) *NATGateway {
	g := &NATGateway{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: NATGatewaySpec{VPCRef: LocalReference{Name: "main"}, Type: NATGatewayDedicated,
		Addresses: []string{"out-1", "out-2"}, DrainSeconds: ptr.To[int32](60)}}
	change(&g.Spec)
	return g
}

func TestDedicatedNATGateway(t *testing.T) {
	ctx := context.Background()
	many := make([]string, MaxNATAddresses+1)
	for i := range many {
		many[i] = fmt.Sprintf("out-%d", i)
	}
	for name, c := range map[string]struct {
		change           func(*NATGatewaySpec)
		create, onUpdate string
	}{
		"all of it":           {func(*NATGatewaySpec) {}, "", ""},
		"another address":     {func(s *NATGatewaySpec) { s.Addresses = []string{"out-2", "out-3"} }, "", ""},
		"no time given":       {func(s *NATGatewaySpec) { s.DrainSeconds = nil }, "", ""},
		"at once":             {func(s *NATGatewaySpec) { s.DrainSeconds = ptr.To[int32](0) }, "", ""},
		"a negative time":     {func(s *NATGatewaySpec) { s.DrainSeconds = ptr.To[int32](-1) }, "spec.drainSeconds", "spec.drainSeconds"},
		"more than a day":     {func(s *NATGatewaySpec) { s.DrainSeconds = ptr.To[int32](86401) }, "spec.drainSeconds", "spec.drainSeconds"},
		"no address":          {func(s *NATGatewaySpec) { s.Addresses = nil }, "spec.addresses: Required", "spec.addresses: Required"},
		"twice the same":      {func(s *NATGatewaySpec) { s.Addresses = []string{"out-1", "out-1"} }, "spec.addresses[1]: Duplicate", "spec.addresses[1]: Duplicate"},
		"no name":             {func(s *NATGatewaySpec) { s.Addresses = []string{""} }, "spec.addresses[0]", "spec.addresses[0]"},
		"too many":            {func(s *NATGatewaySpec) { s.Addresses = many }, "spec.addresses: Too many", "spec.addresses: Too many"},
		"shared, all of it":   {func(s *NATGatewaySpec) { *s = NATGatewaySpec{VPCRef: s.VPCRef, Type: NATGatewayShared} }, "", "spec.type"},
		"shared, with those":  {func(s *NATGatewaySpec) { s.Type, s.DrainSeconds = NATGatewayShared, nil }, "spec.addresses: Forbidden", "spec.type"},
		"shared, with a time": {func(s *NATGatewaySpec) { s.Type, s.Addresses = NATGatewayShared, nil }, "spec.drainSeconds: Forbidden", "spec.type"},
	} {
		t.Run(name, func(t *testing.T) {
			wants(t, dedicated(c.change).Validate(ctx), c.create)
			wants(t, dedicated(c.change).ValidateUpdate(ctx, dedicated(func(*NATGatewaySpec) {})), c.onUpdate)
		})
	}
}

func TestPublicAddresses(t *testing.T) {
	ctx := context.Background()
	with := func(names ...string) *NetworkInterface {
		return &NetworkInterface{Spec: NetworkInterfaceSpec{SubnetRef: LocalReference{Name: "web"}, Addresses: []string{"web-1"}, PublicAddresses: names}}
	}
	for name, c := range map[string]struct {
		names []string
		want  string
	}{
		"none":       {nil, ""},
		"one":        {[]string{"web-v4"}, ""},
		"two":        {[]string{"web-v4", "web-v6"}, ""},
		"three":      {[]string{"a", "b", "c"}, "spec.publicAddresses: Too many"},
		"twice":      {[]string{"web-v4", "web-v4"}, "spec.publicAddresses[1]: Duplicate"},
		"an address": {[]string{"2001:db8::7"}, "spec.publicAddresses[0]: Invalid"},
		"no name":    {[]string{""}, "spec.publicAddresses[0]: Invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			wants(t, with(c.names...).Validate(ctx), c.want)
			wants(t, with(c.names...).ValidateUpdate(ctx, with()), c.want)
			wants(t, with(c.names...).ValidateUpdate(ctx, with("old")), c.want)
		})
	}
}

func aPublicBalancer() *LoadBalancer {
	b := aBalancer()
	b.Spec.SubnetRef, b.Spec.PoolRef, b.Spec.DrainSeconds = LocalReference{}, LocalReference{Name: "internet"}, ptr.To[int32](60)
	return b
}

func TestPublicBalancer(t *testing.T) {
	ctx := context.Background()
	defer func(was bool) { OffersPublicBalancers = was }(OffersPublicBalancers)
	OffersPublicBalancers = true
	for name, c := range map[string]struct {
		change           func(*LoadBalancerSpec)
		create, onUpdate string
	}{
		"all of it":           {func(*LoadBalancerSpec) {}, "", ""},
		"no time given":       {func(s *LoadBalancerSpec) { s.DrainSeconds = nil }, "", ""},
		"at once":             {func(s *LoadBalancerSpec) { s.DrainSeconds = ptr.To[int32](0) }, "", ""},
		"a day":               {func(s *LoadBalancerSpec) { s.DrainSeconds = ptr.To[int32](86400) }, "", ""},
		"a negative time":     {func(s *LoadBalancerSpec) { s.DrainSeconds = ptr.To[int32](-1) }, "spec.drainSeconds: Invalid", "spec.drainSeconds: Invalid"},
		"more than a day":     {func(s *LoadBalancerSpec) { s.DrainSeconds = ptr.To[int32](86401) }, "spec.drainSeconds: Invalid", "spec.drainSeconds: Invalid"},
		"no address by name":  {func(s *LoadBalancerSpec) { s.Addresses = nil }, "", "spec.addresses"},
		"another pool":        {func(s *LoadBalancerSpec) { s.PoolRef.Name = "other" }, "", "spec.poolRef"},
		"a name that is none": {func(s *LoadBalancerSpec) { s.PoolRef.Name = "a b" }, "spec.poolRef.name: Invalid", "spec.poolRef"},
		"a Subnet too":        {func(s *LoadBalancerSpec) { s.SubnetRef.Name = "front" }, "spec.poolRef: Forbidden", "spec.subnetRef"},
		"neither":             {func(s *LoadBalancerSpec) { s.PoolRef, s.DrainSeconds = LocalReference{}, nil }, "spec.subnetRef.name: Required", "spec.poolRef"},
		"a Subnet in place": {func(s *LoadBalancerSpec) {
			s.SubnetRef.Name, s.PoolRef, s.DrainSeconds = "front", LocalReference{}, nil
		}, "", "spec.poolRef"},
		"a Subnet, and the time": {func(s *LoadBalancerSpec) { s.SubnetRef.Name, s.PoolRef = "front", LocalReference{} }, "spec.drainSeconds: Forbidden", "spec.poolRef"},
	} {
		t.Run(name, func(t *testing.T) {
			b := aPublicBalancer()
			c.change(&b.Spec)
			wants(t, b.Validate(ctx), c.create)
			wants(t, b.ValidateUpdate(ctx, aPublicBalancer()), c.onUpdate)
		})
	}
	// The provider makes those that a load balancer does not name.
	a := &IPAddress{Spec: IPAddressSpec{PoolRef: LocalReference{Name: "internet"}, Family: IPv4, Ephemeral: true}}
	wants(t, a.Validate(ctx), "")
}

// Nothing passes packets on for them yet.
func TestPublicBalancersAreNotOffered(t *testing.T) {
	ctx := context.Background()
	const want = "spec.poolRef: Forbidden: this version does not offer public load balancers yet"
	wants(t, aPublicBalancer().Validate(ctx), want)
	wants(t, aPublicBalancer().ValidateUpdate(ctx, aPublicBalancer()), want)
}
