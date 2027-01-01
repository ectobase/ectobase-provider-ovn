// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// A host has a port at the switch public only if a VPC here gets out by it, and somebody is there.
func TestPublicPort(t *testing.T) {
	self, edge := v1alpha1.TunnelHostSpec{Number: 2}, v1alpha1.TunnelHostSpec{Forwarder: "edge", ForwarderNumber: 3}
	both := v1alpha1.TunnelHostSpec{Number: 2, Forwarder: "edge", ForwarderNumber: 4}
	is := ovnlocal.PublicPort{Number: 2, MTU: 1422}
	for _, c := range []struct {
		name  string
		nat   v1alpha1.NATType
		hosts map[string]v1alpha1.TunnelHostSpec
		want  ovnlocal.PublicPort
	}{
		{"isolated", "", map[string]v1alpha1.TunnelHostSpec{"h": self, "edge": edge}, ovnlocal.PublicPort{}},
		{"shared NAT", v1alpha1.NATShared, map[string]v1alpha1.TunnelHostSpec{"h": self, "edge": edge}, ovnlocal.PublicPort{}},
		{"no forwarder", v1alpha1.NATDedicated, map[string]v1alpha1.TunnelHostSpec{"h": self, "other": {Number: 9}}, ovnlocal.PublicPort{}},
		{"no number yet", v1alpha1.NATDedicated, map[string]v1alpha1.TunnelHostSpec{"h": {}, "edge": edge}, ovnlocal.PublicPort{}},
		{"dedicated NAT", v1alpha1.NATDedicated, map[string]v1alpha1.TunnelHostSpec{"h": self, "edge": edge}, is},
		{"the forwarder sends larger packets", v1alpha1.NATDedicated, map[string]v1alpha1.TunnelHostSpec{"h": self, "edge": {Forwarder: "edge", ForwarderNumber: 3, ForwarderMTU: 1442}}, ovnlocal.PublicPort{Number: 2, MTU: 1442}},
		{"the only forwarder is itself", v1alpha1.NATDedicated, map[string]v1alpha1.TunnelHostSpec{"h": both}, is},
	} {
		s := ovnlocal.State{Hosts: c.hosts, VPCs: map[types.UID]ovnlocal.VPC{
			"v": {VPCStateSpec: v1alpha1.VPCStateSpec{NAT: c.nat, MTU: 1422}}, "w": {VPCStateSpec: v1alpha1.VPCStateSpec{MTU: 1300}}}}
		if got := publicPort("h", s, nil); got != c.want {
			t.Errorf("%s: %+v, not %+v", c.name, got, c.want)
		}
		// With an address of its own, one interface is enough, whatever its VPC is.
		v := s.VPCs["v"]
		v.Endpoints = map[string]v1alpha1.EndpointSpec{"i": {}}
		s.VPCs["v"] = v
		want := c.want
		if c.nat != v1alpha1.NATDedicated {
			want = is
		}
		if got := publicPort("h", s, map[types.UID]bool{"i": true}); got != want {
			t.Errorf("%s, and an interface has an address of its own: %+v, not %+v", c.name, got, want)
		}
		if got := publicPort("h", s, map[types.UID]bool{"j": true}); got != c.want {
			t.Errorf("%s, and an interface of a VPC that is not here has one: %+v, not %+v", c.name, got, c.want)
		}
	}
}
