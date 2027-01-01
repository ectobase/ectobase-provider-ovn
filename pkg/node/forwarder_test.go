// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
)

// Three bad looks to leave, ten good ones to come back, each in a row.
func TestSteady(t *testing.T) {
	s := steady{}
	for i, c := range []struct {
		looks string // + good, - bad
		want  bool
	}{
		{"+++++++++", false}, {"-", false}, {"+++++++++", false}, {"+", true},
		{"--", true}, {"+", true}, {"--", true}, {"-", false}, {"+++++++++-", false}, {"++++++++++", true},
	} {
		for _, l := range c.looks {
			s.look(l == '+', DefaultProbes)
		}
		if s.ready != c.want {
			t.Fatalf("after step %d (%s) it is ready: %v", i+1, c.looks, s.ready)
		}
	}
}

func TestFate(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		k    known
		want fate
	}{
		"it did not hear anything yet":               {known{table: "one"}, goesOn},
		"it has its object":                          {known{life: "one", object: true, table: "one"}, goesOn},
		"restored, with its object":                  {known{life: "two", object: true, table: "one"}, goesOn},
		"deleted just now":                           {known{life: "one", table: "one", gone: now}, drains},
		"deleted 9 s ago":                            {known{life: "one", table: "one", gone: now.Add(-9 * time.Second)}, drains},
		"deleted 10 s ago":                           {known{life: "one", table: "one", gone: now.Add(-10 * time.Second)}, stops},
		"restored without its object":                {known{life: "two", table: "one", gone: now}, stops},
		"deleted, and restored before the 10 s over": {known{life: "two", table: "one", gone: now.Add(-time.Second)}, stops},
		"it never was a forwarder":                   {known{life: "one", gone: now}, stops},
	} {
		if got := c.k.fate(now); got != c.want {
			t.Errorf("%s: %v, not %v", name, got, c.want)
		}
	}
}

// Whom to look at: the one that answered last, and others in turn, so that each has its turn.
func TestSome(t *testing.T) {
	all := []int32{2, 3, 4, 5, 6, 7, 8, 9}
	if got := some(all, 7, 0); !slices.Equal(got, []int32{7, 2, 3, 4, 5}) {
		t.Error(got)
	}
	if got := some(all, 7, 1); !slices.Equal(got, []int32{7, 6, 8, 9, 2}) {
		t.Error(got)
	}
	if got := some(all, 77, 0); !slices.Equal(got, []int32{2, 3, 4, 5}) { // it is gone
		t.Error(got)
	}
	if got := some([]int32{2}, 2, 5); !slices.Equal(got, []int32{2}) {
		t.Error(got)
	}
	if got := some(nil, 2, 5); len(got) != 0 {
		t.Error(got)
	}
	seen := map[int32]bool{}
	for round := range 2 {
		for _, n := range some(all, 2, round) {
			seen[n] = true
		}
	}
	if len(seen) != len(all) {
		t.Errorf("two rounds see only %v", seen)
	}
}

func TestForwarderTable(t *testing.T) {
	host := func(name string, number int32, dropped ...string) *v1alpha1.TunnelHost {
		return &v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.TunnelHostSpec{Number: number, DroppedFor: dropped}}
	}
	ports := func(name string, pieces ...v1alpha1.HostPiece) *v1alpha1.HostPorts {
		return &v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.HostPortsSpec{Pieces: pieces}}
	}
	piece := func(a string, first, n int32, state v1alpha1.PieceState) v1alpha1.HostPiece {
		return v1alpha1.HostPiece{Address: a, First: first, Ports: n, State: state}
	}
	pool := &ovnv1alpha1.AddressPool{Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"198.51.100.0/24", "2001:db8:a::/64"}}}
	table, wrong := forwarderTable("one",
		[]*v1alpha1.TunnelHost{host("a.h1", 2), host("a.h2", 3, "x"), host("a.h3", 4), host("a.h4", 0)},
		[]*v1alpha1.HostPorts{
			ports("a.h1", piece("198.51.100.1", 1024, 128, v1alpha1.PieceOpen), piece("2001:db8:a::1", 1024, 64, v1alpha1.PieceResting), piece("203.0.113.9", 2048, 64, v1alpha1.PieceClosing)),
			ports("a.h2", piece("198.51.100.1", 2048, 64, v1alpha1.PieceOpen)), // dropped
			ports("a.h3", piece("198.51.100.1", 1088, 64, v1alpha1.PieceOpen)), // the provider gave it twice
			ports("a.h4", piece("198.51.100.1", 4096, 64, v1alpha1.PieceOpen)), // no number yet
			ports("a.h5", piece("198.51.100.1", 8192, 64, v1alpha1.PieceOpen)), // no TunnelHost
		}, []*ovnv1alpha1.AddressPool{pool})
	got := map[string]int32{}
	for g, h := range table.Grains {
		got[forwardText(g)] = h
	}
	want := map[string]int32{"198.51.100.1 1024": 2, "2001:db8:a::1 1024": 2, "203.0.113.9 2048": 2}
	if len(got) != len(want) {
		t.Errorf("the table is %v", got)
	}
	for k, h := range want {
		if got[k] != h {
			t.Errorf("%s is at %d, not %d", k, got[k], h)
		}
	}
	if wrong == nil {
		t.Error("nobody hears that two hosts have the same ports")
	}
	var public []string
	for _, p := range table.Public {
		public = append(public, p.String())
	}
	// An address that is in no pool any more has a route of its own, also one of a host that is dropped.
	if !slices.Equal(public, []string{"198.51.100.0/24", "203.0.113.9/32", "2001:db8:a::/64"}) {
		t.Errorf("it passes on %v", public)
	}
}

// A whole address is at two hosts in the moment of a live move. A host that is dropped counts for nothing.
func TestForwarderTableWhole(t *testing.T) {
	const a = "198.51.100.9"
	hosts := []*v1alpha1.TunnelHost{{ObjectMeta: metav1.ObjectMeta{Name: "a.h1"}, Spec: v1alpha1.TunnelHostSpec{Number: 2}}, {ObjectMeta: metav1.ObjectMeta{Name: "a.h2"}, Spec: v1alpha1.TunnelHostSpec{Number: 3}}}
	table := func(one, two v1alpha1.PieceState) forward.Whole {
		t.Helper()
		var ports []*v1alpha1.HostPorts
		for i, state := range []v1alpha1.PieceState{one, two} {
			ports = append(ports, &v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: hosts[i].Name}, Spec: v1alpha1.HostPortsSpec{Pieces: []v1alpha1.HostPiece{{Address: a, Ports: dataplane.AllPorts, Giving: int64(7 + i), State: state}}}})
		}
		table, err := forwarderTable("one", hosts, ports, nil)
		must(t, err)
		return table.Whole[netip.MustParseAddr(a)]
	}
	for _, c := range []struct {
		one, two v1alpha1.PieceState
		to       int32
	}{{v1alpha1.PieceOpen, v1alpha1.PieceResting, 2}, {v1alpha1.PieceOpen, v1alpha1.PieceOpen, 3}, {v1alpha1.PieceClosing, v1alpha1.PieceOpen, 3}, {v1alpha1.PieceClosing, v1alpha1.PieceResting, 0}} {
		if got := table(c.one, c.two); got.To != c.to || !slices.Equal(got.From, []int32{2, 3}) {
			t.Errorf("%s and %s: %+v", c.one, c.two, got)
		}
	}
	hosts[1].Spec.DroppedFor = []string{"x"}
	if got := table(v1alpha1.PieceOpen, v1alpha1.PieceOpen); got.To != 2 || !slices.Equal(got.From, []int32{2}) {
		t.Errorf("the second one is dropped: %+v", got)
	}
}

func forwardText(g forward.Grain) string {
	return g.Address.String() + " " + strconv.Itoa(int(g.First))
}
