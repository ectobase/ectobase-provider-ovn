// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// A user changes the DNS servers of a VPC that is there, and only the provider says which ones count.
func TestDNSServers(t *testing.T) {
	c, user := env.controller(t), clientOf(t, env.user(t, "alice", "dev"))
	v := &v1alpha1.VPC{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dns"}, Spec: v1alpha1.VPCSpec{DNSServers: []string{"10.0.1.53", "::1"}}}
	if err := user.Create(t.Context(), v.DeepCopy()); !saysNo(err, "spec.dnsServers[1]: Invalid") {
		t.Errorf("a new VPC: %v", err)
	}
	v.Spec.DNSServers, v.Status.DNSServers = nil, []string{"10.0.1.99"}
	create(t, v)
	if v.Generation != 1 || len(v.Status.DNSServers) > 0 {
		t.Errorf("%+v", v)
	}
	// The order counts.
	servers := []string{"10.0.1.54", "fd00::53", "10.0.1.53"}
	v.Spec.DNSServers = servers
	if err := user.Update(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if v.Generation != 2 || !slices.Equal(v.Spec.DNSServers, servers) {
		t.Errorf("%+v", v)
	}
	v.Status.DNSServers = servers
	if err := user.Status().Update(t.Context(), v.DeepCopy()); !apierrors.IsForbidden(err) {
		t.Errorf("a user wrote the status: %v", err)
	}
	if err := c.Status().Update(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if v.Generation != 2 || !slices.Equal(v.Status.DNSServers, servers) {
		t.Errorf("%+v", v)
	}
	bad := v.DeepCopy()
	bad.Spec.DNSServers = []string{"10.0.1.53", "10.0.1.53"}
	if err := user.Update(t.Context(), bad); !saysNo(err, "spec.dnsServers[1]: Duplicate") {
		t.Errorf("a VPC that is there: %v", err)
	}

	s := vpcState("dns", 1000900)
	create(t, s)
	s.Spec.DNSServers = []string{"10.0.1.53", "x"}
	if err := c.Update(t.Context(), s.DeepCopy()); !saysNo(err, "spec.dnsServers[1]: Invalid") {
		t.Errorf("what the hosts are told: %v", err)
	}
	s.Spec.DNSServers = servers
	if err := c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(s), s); err != nil || !slices.Equal(s.Spec.DNSServers, servers) {
		t.Errorf("%+v %v", s.Spec, err)
	}
}
