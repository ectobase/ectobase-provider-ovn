// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// learns waits until the hosts are told these DNS servers for a VPC, and its status says the same.
func (w *world) learns(v *ovnv1alpha1.VPC, want ...string) {
	w.Helper()
	eventually(w, fmt.Sprintf("the VMs of %s learn %q", v.Name, want), func() error {
		s := &dataplanev1alpha1.VPCState{}
		if err := errors.Join(w.own.Get(w.Context(), client.ObjectKeyFromObject(v), v), w.own.Get(w.Context(), client.ObjectKey{Name: string(v.UID)}, s)); err != nil {
			return err
		}
		if !slices.Equal(s.Spec.DNSServers, want) || !slices.Equal(v.Status.DNSServers, want) {
			return fmt.Errorf("the hosts are told %q, and the status says %q", s.Spec.DNSServers, v.Status.DNSServers)
		}
		return nil
	})
}

// told is the version of what the hosts are told of a VPC.
func (w *world) told(v *ovnv1alpha1.VPC) string {
	w.Helper()
	s := &dataplanev1alpha1.VPCState{}
	must(w, w.own.Get(w.Context(), client.ObjectKey{Name: string(v.UID)}, s))
	return s.ResourceVersion
}

// names changes the servers that a VPC has of its own.
func (w *world) names(v *ovnv1alpha1.VPC, servers ...string) {
	w.Helper()
	eventually(w, "the servers of "+v.Name, func() error {
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(v), v); err != nil {
			return err
		}
		v.Spec.DNSServers = servers
		return w.own.Update(w.Context(), v)
	})
}

// counts returns what the controller has written since then of the VPCs and of what the hosts are told of them.
func (w *world) counts() func() []string {
	var mu sync.Mutex
	var wrote []string
	look := func(_ int64, r *http.Request) error {
		if strings.Contains(r.URL.Path, "/vpcs/") || strings.Contains(r.URL.Path, "/vpcstates") {
			mu.Lock()
			defer mu.Unlock()
			wrote = append(wrote, r.Method+" "+r.URL.Path)
		}
		return nil
	}
	w.write.Store(&look)
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(wrote)
	}
}

// The servers are those of the VPC, and only its own. A change is one write for the hosts, however many Subnets there are, and no other VPC
// hears of it.
func TestDNSServers(t *testing.T) {
	w, v, _ := tenant(t)
	db, other := subnet("tenant", "db", "main", "10.0.1.0/24", ""), vpc("other", "main")
	w.create(db, other)
	w.ready(reasonAvailable, db, other)
	w.learns(v)
	w.learns(other)
	untouched := w.told(other)

	wrote := w.counts()
	w.names(v, "10.0.0.54", "fd00:0:0:1::53", "10.0.0.53")
	w.learns(v, "10.0.0.54", "fd00:0:0:1::53", "10.0.0.53")
	n := 0
	for _, s := range wrote() {
		if strings.Contains(s, "/vpcstates/") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("one change, and it wrote %q", wrote())
	}
	w.ready(reasonAvailable, v)
	if c := w.condition(v); c.ObservedGeneration != v.Generation || v.Generation < 2 {
		t.Errorf("generation %d, and Ready is about %d", v.Generation, c.ObservedGeneration)
	}
	w.names(v, "10.0.0.53")
	w.learns(v, "10.0.0.53")
	w.names(v)
	w.learns(v)
	if now := w.told(other); now != untouched {
		t.Error("the other VPC was written")
	}
}

// The operator's servers are for the VPCs without any of their own. A change of them counts after a restart, and one that changes nothing writes
// nothing.
func TestDefaultDNSServers(t *testing.T) {
	w := newWorld(t)
	w.elect = true
	w.dns = []string{"198.51.100.53", "2001:db8::53"}
	w.lead()
	plain, own := vpc("tenant", "plain"), vpc("tenant", "own")
	own.Spec.DNSServers = []string{"10.0.0.53"}
	w.create(plain, own)
	w.learns(plain, w.dns...)
	w.learns(own, "10.0.0.53") // and not the IPv6 one of the operator
	if len(plain.Spec.DNSServers) > 0 {
		t.Error("the default got into the spec")
	}

	w.names(own)
	w.learns(own, w.dns...)
	w.names(own, "10.0.0.53")
	w.learns(own, "10.0.0.53")
	w.names(plain, "10.0.0.54")
	w.learns(plain, "10.0.0.54")
	w.names(plain)
	w.learns(plain, w.dns...)
	w.ready(reasonAvailable, plain, own)

	// Once the next leader has made another VPC, it has looked at these two.
	w.stop()
	wrote := w.counts()
	w.lead()
	next := vpc("other", "next")
	w.create(next)
	w.learns(next, w.dns...)
	if again := slices.DeleteFunc(wrote(), func(s string) bool {
		return !strings.Contains(s, "/tenant/") && !strings.HasSuffix(s, string(plain.UID)) && !strings.HasSuffix(s, string(own.UID))
	}); len(again) > 0 {
		t.Errorf("a new leader with the same servers wrote %q", again)
	}

	w.dns = []string{"198.51.100.54"}
	before := w.told(own)
	w.stop()
	wrote = w.counts()
	w.lead()
	w.learns(plain, "198.51.100.54")
	w.learns(own, "10.0.0.53")
	told := slices.DeleteFunc(wrote(), func(s string) bool { return !strings.HasSuffix(s, "/vpcstates/"+string(plain.UID)) })
	if len(told) != 1 || w.told(own) != before {
		t.Errorf("other servers, and it wrote %q", wrote())
	}
	w.dns = nil
	w.lead()
	w.learns(plain)
	w.learns(own, "10.0.0.53")
}
