// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

func at4(ids string) (all []dataplanev1alpha1.BalancerTarget) {
	for _, id := range ids {
		t := dataplanev1alpha1.BalancerTarget{}
		if id != '.' {
			t.Endpoint = types.UID(string(id))
		}
		all = append(all, t)
	}
	return all
}

func idsOf(s string) (ids []types.UID) {
	for _, id := range s {
		ids = append(ids, types.UID(string(id)))
	}
	return ids
}

func TestPlaces(t *testing.T) {
	for name, c := range map[string]struct{ was, ids, want string }{
		"the first ones":                       {"", "abc", "abc"},
		"the order of the names counts not":    {"cab", "abc", "cab"},
		"one goes from the middle":             {"abc", "ac", "a.c"},
		"one goes from the end":                {"abc", "ab", "ab"},
		"a new one takes the free place":       {"a.c", "acx", "axc"},
		"the first of two free ones":           {"a..d", "adx", "ax.d"},
		"one goes as another one comes":        {"abc", "acx", "axc"},
		"all at the end go":                    {"ab.d", "ab", "ab"},
		"half of them may be free":             {"abcdef", "aef", "a...ef"},
		"more may not: the last one moves":     {"abcdef", "af", "af"},
		"only as many as have to":              {"abcdefghi", "abhi", "abi....h"},
		"nobody is left":                       {"abc", "", ""},
		"nobody is left, and a new one begins": {"abc", "x", "x"},
	} {
		if got := places(at4(c.was), idsOf(c.ids)); !slices.EqualFunc(got, at4(c.want), func(a, b dataplanev1alpha1.BalancerTarget) bool { return a.Endpoint == b.Endpoint }) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	ids := make([]types.UID, ovn.MaxTargets+2)
	for i := range ids {
		ids[i] = types.UID(fmt.Sprint(i))
	}
	full := places(nil, ids)
	if len(full) != ovn.MaxTargets || full[ovn.MaxTargets-1].Endpoint != ids[ovn.MaxTargets-1] {
		t.Errorf("%d places of %d", len(full), len(ids))
	}
	// One goes, and the first of those that waited comes in.
	if next := places(full, ids[1:]); len(next) != ovn.MaxTargets || next[0].Endpoint != ids[ovn.MaxTargets] {
		t.Errorf("%d places, and the first has %v", len(next), next[0])
	}
}

// Targets come and go for long. Nobody loses the place while he stays, but for the last one in a
// list with more holes than targets, and the list never grows beyond that.
func TestPlacesForLong(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	var list []dataplanev1alpha1.BalancerTarget
	now, next := []types.UID(nil), 0
	for range 5000 {
		for range r.Intn(4) {
			if n := len(now); n > 0 && r.Intn(2) == 0 {
				i := r.Intn(n)
				now = slices.Delete(now, i, i+1)
			} else {
				next++
				now = append(now, types.UID(fmt.Sprint(next)))
			}
		}
		if r.Intn(50) == 0 { // most of them at once
			now = now[:len(now)/5]
		}
		was := list
		list = places(was, now)
		has := sets.New[types.UID]()
		moved, holes := 0, 0
		for i, p := range list {
			if p.Endpoint == "" {
				holes++
				continue
			}
			has.Insert(p.Endpoint)
			if j := slices.IndexFunc(was, func(w dataplanev1alpha1.BalancerTarget) bool { return w.Endpoint == p.Endpoint }); j >= 0 && j != i {
				moved++
				if j < len(list) {
					t.Fatalf("%s moved from %d to %d, and the list has %d places", p.Endpoint, j, i, len(list))
				}
			}
		}
		if holes > len(now) || !has.Equal(sets.New(now...)) || len(list) > dataplane.MaxPlaces {
			t.Fatalf("%d targets have %d places, and %d of them are free", len(now), len(list), holes)
		}
	}
}

var (
	check4 = dataplanev1alpha1.Check{Family: "IPv4", Protocol: "TCP", Port: 8443}
	check6 = dataplanev1alpha1.Check{Family: "IPv6", Protocol: "TCP", Port: 8443}
)

// balancer selects by the label app.
func balancer(name, app string, addresses ...string) *ovnv1alpha1.LoadBalancer {
	return &ovnv1alpha1.LoadBalancer{ObjectMeta: at("tenant", name), Spec: ovnv1alpha1.LoadBalancerSpec{
		VPCRef: ovnv1alpha1.LocalReference{Name: "main"}, SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Addresses: addresses,
		Ports: []ovnv1alpha1.LoadBalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}}, Targets: metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}}}
}

func labelled(name, app string) *ovnv1alpha1.NetworkInterface {
	i := nic("tenant", name, "web")
	i.Labels = map[string]string{"app": app}
	return i
}

// hears waits until the hosts are told this of a load balancer: the names of the interfaces at their places,
// "" for a free one, with an exclamation mark for one that does not pass all checks.
func (w *world) hears(b *ovnv1alpha1.LoadBalancer, want ...string) *dataplanev1alpha1.BalancerStateSpec {
	w.Helper()
	s := &dataplanev1alpha1.BalancerState{}
	eventually(w, fmt.Sprintf("the hosts have the targets %q of %s", want, b.Name), func() error {
		if err := w.own.Get(w.Context(), client.ObjectKey{Name: string(b.UID)}, s); err != nil {
			return err
		}
		l := &ovnv1alpha1.NetworkInterfaceList{}
		if err := w.own.List(w.Context(), l, client.InNamespace("tenant")); err != nil {
			return err
		}
		has := []string{}
		for _, t := range s.Spec.Targets {
			name := ""
			if i := find(l.Items, func(i ovnv1alpha1.NetworkInterface) bool { return i.Status.ID == t.Endpoint }); t.Endpoint != "" && i != nil {
				name = i.Name
				if len(t.Healthy) < len(s.Spec.ChecksOf(i.Status.Addresses)) {
					name += "!"
				}
			}
			has = append(has, name)
		}
		if !slices.Equal(has, want) {
			return fmt.Errorf("they have %q", has)
		}
		return nil
	})
	return &s.Spec
}

func TestBalancer(t *testing.T) {
	w, v, s := tenant(t)
	keep := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "api-v4"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: "10.0.0.50"}}
	b, one := balancer("api", "api"), balancer("one", "api", "api-v4")
	w.create(keep, b, one)
	w.ready("NoTarget", b, one)
	w.says(b, "refused")
	if len(b.Status.Addresses) != 2 || !slices.Equal(one.Status.Addresses, []string{"10.0.0.50"}) {
		t.Fatalf("they have %v and %v", b.Status.Addresses, one.Status.Addresses)
	}

	// The targets keep their places, whatever the others do.
	x, y, z := labelled("x", "api"), labelled("y", "api"), labelled("z", "web")
	w.create(x)
	w.hears(b, "x!")
	w.ready("NoHealthyTarget", b)
	w.create(y, z)
	w.hears(b, "x!", "y!")
	m := map[string]*vm{}
	for name, h := range map[string]string{"x": "h1", "y": "h2", "z": "h1"} {
		m[name] = w.up("tenant", name, kindInterface, name, "a", h)
	}
	spec := w.hears(b, "x", "y")
	w.ready(reasonAvailable, b, one)
	if b.Status.Targets != 2 || len(b.Status.Unhealthy) > 0 {
		t.Errorf("%+v", b.Status)
	}
	source4, source6 := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "web.health.ipv4")}, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "web.health.ipv6")}
	w.ready(reasonAvailable, source4, source6)
	if spec.VPC != v.Status.ID || spec.Subnet != s.Status.ID || !slices.Equal(spec.Addresses, b.Status.Addresses) || spec.CheckPort != 0 || spec.ClientIP ||
		len(spec.Sources) != 1 || spec.Sources[0].Subnet != s.Status.ID || !slices.Equal(spec.Sources[0].Addresses, []string{source4.Status.Address, source6.Status.Address}) ||
		!slices.Equal(spec.Ports, []dataplanev1alpha1.BalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}}) {
		t.Errorf("the hosts have %+v, the health checks come from %s and %s", spec, source4.Status.Address, source6.Status.Address)
	}
	if u := source4.Status.UsedBy; u == nil || u.Kind != kindSubnet || u.Name != "web" {
		t.Errorf("the source of the health checks is used by %+v", u)
	}
	if one := w.hears(one, "x", "y"); len(one.Sources) != 1 || len(one.Sources[0].Addresses) != 1 || len(one.Targets[0].Healthy) != 1 {
		t.Errorf("a load balancer with an IPv4 address only has %+v", one)
	}

	// A target gets ill, and well again.
	w.ail(x, check6)
	w.hears(b, "x!", "y")
	w.hears(one, "x", "y") // which has no IPv6
	w.ready(reasonAvailable, b)
	if !slices.Equal(b.Status.Unhealthy, []string{"x"}) {
		t.Errorf("unhealthy: %v", b.Status.Unhealthy)
	}
	w.ail(y, check6)
	w.ready("NoHealthyTarget", b)
	w.says(b, "TCP ["+b.Status.Addresses[1]+"]:443")
	if strings.Contains(w.message(b), b.Status.Addresses[0]) {
		t.Errorf("it says of IPv4 too: %s", w.message(b))
	}
	w.ail(x)
	w.ail(y)
	w.ready(reasonAvailable, b)

	// The labels say whose target it is.
	edit(w, x, func(i *ovnv1alpha1.NetworkInterface) { i.Labels = nil })
	w.hears(b, "", "y")
	edit(w, z, func(i *ovnv1alpha1.NetworkInterface) { i.Labels["app"] = "api" })
	w.hears(b, "z", "y")
	edit(w, x, func(i *ovnv1alpha1.NetworkInterface) { i.Labels = map[string]string{"app": "api"} })
	w.hears(b, "z", "y", "x")
	edit(w, b, func(b *ovnv1alpha1.LoadBalancer) {
		b.Spec.HealthCheck, b.Spec.SessionAffinity = &ovnv1alpha1.HealthCheck{Port: 10256}, ovnv1alpha1.SessionAffinityClientIP
		b.Spec.Ports = append(b.Spec.Ports, ovnv1alpha1.LoadBalancerPort{Protocol: "UDP", Port: 53})
	})
	w.ready(reasonAvailable, b)
	if spec := w.hears(b, "z", "y", "x"); spec.CheckPort != 10256 || !spec.ClientIP || len(spec.Ports) != 2 || spec.Ports[1].TargetPort != 53 {
		t.Errorf("the hosts have %+v", spec)
	}

	// The VM goes, and its interface stays a target.
	m["y"].off()
	w.hears(b, "z", "y!", "x")
	m["y"].down()
	must(t, w.own.Delete(t.Context(), y))
	w.hears(b, "z", "", "x")

	// A load balancer goes. The address that the user made stays, and somebody else can have it.
	must(t, w.own.Delete(t.Context(), b))
	must(t, w.own.Delete(t.Context(), one))
	w.gone(&dataplanev1alpha1.BalancerState{ObjectMeta: at("", string(b.UID))}, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "api.loadbalancer.ipv4")}, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "api.loadbalancer.ipv6")})
	again := nic("tenant", "again", "web", "api-v4")
	w.create(again)
	w.ready(reasonAvailable, again, keep)
	for _, o := range []client.Object{again, keep, x, z, s, v} {
		must(t, w.own.Delete(t.Context(), o))
	}
	m["x"].down()
	m["z"].down()
	w.nothing()
}

// What only the host of a target knows moves with it, and what another host said counts for nothing.
func TestBalancerMoves(t *testing.T) {
	w, _, _ := tenant(t)
	x, b := labelled("x", "api"), balancer("api", "api")
	w.create(x, b)
	m := w.up("tenant", "x", kindInterface, "x", "a", "h1")
	w.hears(b, "x")

	// A live move: until the new host has a verdict, that of the old one counts.
	h2 := w.cells["a"].hosts["h2"]
	h2.mute.Store(true)
	m.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	m.promote(3)
	eventually(t, "it is on the network at h2", func() error { return m.on(3) })
	m.stop(2)
	time.Sleep(time.Second)
	w.hears(b, "x")
	w.ail(x, check4, check6)
	h2.mute.Store(false)
	w.hears(b, "x!")
	w.ail(x)
	w.hears(b, "x")

	// It stops there, and starts again: nothing of before counts, also what the host said of it.
	h2.mute.Store(true)
	m.stop(3)
	w.hears(b, "x!")
	m.start(4, "h2", active)
	eventually(t, "it is on the network again", func() error { return m.on(4) })
	hs := &dataplanev1alpha1.HostState{}
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: h2.name}, hs))
	if len(hs.Status.Checked) != 1 || len(hs.Status.Checked[0].Healthy) != 2 {
		t.Fatalf("the host says %+v, and should still say that the old attachment is healthy", hs.Status.Checked)
	}
	time.Sleep(time.Second)
	w.hears(b, "x!")
	h2.mute.Store(false)
	w.hears(b, "x")
	m.down()
}

// A host that is dropped takes its targets along, and a host that only says nothing does not.
func TestBalancerLostHost(t *testing.T) {
	w, _, _ := tenant(t)
	x, y, b := labelled("x", "api"), labelled("y", "api"), balancer("api", "api")
	w.create(x)
	w.ready(reasonAvailable, x)
	w.create(y, b)
	m := w.up("tenant", "x", kindInterface, "x", "a", "h1")
	other := w.up("tenant", "y", kindInterface, "y", "a", "h1")
	w.hears(b, "x", "y")
	h := w.cells["a"].hosts["h1"]
	h.silent.Store(true)
	time.Sleep(3 * time.Second) // longer than ContactTimeout
	w.hears(b, "x", "y")
	m.fence(2)
	w.hears(b, "x!", "y!") // y is not fenced yet, but nobody sends to that host
	w.ready("NoHealthyTarget", b)
	m.start(3, "h2", active)
	w.hears(b, "x", "y!")
	h.silent.Store(false)
	w.hears(b, "x", "y")
	m.down()
	other.down()
}

// The user reads why a load balancer takes no connections.
func TestBalancerNotReady(t *testing.T) {
	w, _, _ := tenant(t)
	w.create(vpc("tenant", "second"), subnet("tenant", "far", "second", "10.1.0.0/24", ""), subnet("tenant", "v4", "main", "10.2.0.0/24", ""),
		&ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "a"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: "10.0.0.9"}}, nic("tenant", "has", "web", "a"))
	w.ready(reasonAvailable, nic("tenant", "has", ""))
	for name, c := range map[string]struct {
		change       func(*ovnv1alpha1.LoadBalancer)
		reason, says string
	}{
		"no-vpc":     {func(b *ovnv1alpha1.LoadBalancer) { b.Spec.VPCRef.Name = "none" }, reasonMissing, "no VPC none"},
		"no-subnet":  {func(b *ovnv1alpha1.LoadBalancer) { b.Spec.SubnetRef.Name = "none" }, reasonMissing, "no Subnet none"},
		"far-subnet": {func(b *ovnv1alpha1.LoadBalancer) { b.Spec.SubnetRef.Name = "far" }, reasonWrong, "of the VPC second"},
		"no-address": {func(b *ovnv1alpha1.LoadBalancer) { b.Spec.Addresses = []string{"none"} }, reasonMissing, "no IPAddress none"},
		"taken":      {func(b *ovnv1alpha1.LoadBalancer) { b.Spec.Addresses = []string{"a"} }, reasonTaken, "NetworkInterface has"},
	} {
		b := balancer(name, "api")
		c.change(b)
		w.create(b)
		w.ready(c.reason, b)
		w.says(b, c.says)
		if err := isGone(t.Context(), w.own, &dataplanev1alpha1.BalancerState{ObjectMeta: at("", string(b.UID))}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A target in a Subnet without IPv6 gets no connections there. One of another VPC is none.
	near, far := labelled("near", "api"), labelled("far", "api")
	near.Spec.SubnetRef.Name, far.Spec.SubnetRef.Name = "v4", "far"
	b := balancer("api", "api")
	w.create(near, far, b)
	m := w.up("tenant", "near", kindInterface, "near", "a", "h1")
	w.hears(b, "near")
	w.ready("NoHealthyTarget", b)
	if err := errors.Join(isGone(t.Context(), w.own, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "far.health.ipv4")}),
		isGone(t.Context(), w.own, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "v4.health.ipv6")})); err != nil {
		t.Error(err)
	}
	if len(b.Status.Unhealthy) > 0 {
		t.Errorf("unhealthy: %v", b.Status.Unhealthy)
	}
	m.down()
}

// A host has no room for a load balancer.
func TestBalancerRefused(t *testing.T) {
	w, _, _ := tenant(t)
	x, b := labelled("x", "api"), balancer("api", "api")
	w.create(x, b)
	m := w.up("tenant", "x", kindInterface, "x", "a", "h1")
	w.ready(reasonAvailable, b)
	w.cells["a"].hosts["h2"].refused.Store(&[]types.UID{b.UID})
	w.ready("TooLarge", b)
	w.says(b, "1 hosts")
	w.cells["a"].hosts["h2"].refused.Store(nil)
	w.ready(reasonAvailable, b)
	m.down()
}

// The places are in the backup, and so nothing moves with it. What the backup does not know is what VMs
// have now.
func TestBalancerRestored(t *testing.T) {
	w, _, s := tenant(t)
	x, y, b := labelled("x", "api"), labelled("y", "api"), balancer("api", "api")
	fixed := balancer("fixed", "api")
	fixed.Spec.Addresses = []string{"kept"}
	kept := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "kept"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: s.Name}, Address: "10.0.0.99"}}
	w.create(y, b, kept, fixed)
	w.hears(b, "y!")
	time.Sleep(time.Second) // a new load balancer goes by the age, which is in seconds
	w.create(x)
	m := []*vm{w.up("tenant", "x", kindInterface, "x", "a", "h1"), w.up("tenant", "y", kindInterface, "y", "b", "h1")}
	before := w.hears(b, "y", "x")
	w.ready(reasonAvailable, b, fixed)
	old := w.backup()

	w.restore(old)
	w.lead()
	w.served()
	time.Sleep(time.Second)
	if after := w.hears(b, "y", "x"); !slices.Equal(after.Addresses, before.Addresses) || !slices.Equal(after.Sources[0].Addresses, before.Sources[0].Addresses) {
		t.Errorf("it was %+v, and is %+v", before, after)
	}

	// The backup has not the load balancer, but what the hosts had of it: that goes.
	w.restore(old.without("loadbalancers"))
	w.lead()
	w.served()
	w.gone(&dataplanev1alpha1.BalancerState{ObjectMeta: at("", string(b.UID))}, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "api.loadbalancer.ipv4")})

	// After the backup the load balancer went, and VMs got its address and that of its health checks. They keep them.
	w.restore(old)
	w.lead()
	w.served()
	w.ready(reasonAvailable, b)
	must(t, w.own.Delete(t.Context(), b))
	must(t, w.own.Delete(t.Context(), fixed))
	w.gone(fixed, &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "api.loadbalancer.ipv4")})
	source := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "web.health.ipv4")}
	w.ready(reasonAvailable, source)
	wipe(t, w.own, source) // nobody can do that
	var takers []*vm
	for i, address := range []string{before.Addresses[0], before.Sources[0].Addresses[0]} {
		name := fmt.Sprintf("taker-%d", i)
		a := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", name), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: s.Name}, Address: address}}
		w.create(a, nic("tenant", name, "web", name))
		w.ready(reasonAvailable, a)
		takers = append(takers, w.up("tenant", name, kindInterface, name, "a", "h2"))
	}
	w.create(nic("tenant", "taker-2", "web", "kept"))
	takers = append(takers, w.up("tenant", "taker-2", kindInterface, "taker-2", "a", "h2"))
	w.restore(old)
	w.lead()
	w.served()
	for i := range takers {
		w.ready(reasonAvailable, nic("tenant", fmt.Sprintf("taker-%d", i), ""))
	}
	w.ready(reasonNotReady, b)
	w.says(b, "api.loadbalancer.ipv4")
	w.ready(reasonTaken, fixed)
	next := balancer("next", "api")
	w.create(next)
	w.hears(next, "y", "x")
	w.ready(reasonAvailable, next, source)
	if source.Status.Address == before.Sources[0].Addresses[0] {
		t.Errorf("the health checks come from %s, which a VM has", source.Status.Address)
	}
	w.gone(&dataplanev1alpha1.BalancerState{ObjectMeta: at("", string(b.UID))}, &dataplanev1alpha1.BalancerState{ObjectMeta: at("", string(fixed.UID))})
	for _, v := range append(m, takers...) {
		v.down()
	}
}

// The controller is killed after a few writes each, all the time that a load balancer lives.
func TestBalancerInSteps(t *testing.T) {
	w := newWorld(t)
	ended, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ended:
				return
			default:
				w.life(1 + rand.Int63n(4))
			}
		}
	}()
	defer func() { close(ended); <-done }()
	v, s := vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64")
	x, b := labelled("x", "api"), balancer("api", "api")
	w.create(s, v, x, b)
	w.ready(reasonAvailable, v, s, x)
	m := w.up("tenant", "x", kindInterface, "x", "a", "h1")
	w.hears(b, "x")
	w.ready(reasonAvailable, b)
	m.down()
	w.hears(b, "x!")
	for _, o := range []client.Object{b, x, s, v} {
		must(t, w.own.Delete(t.Context(), o))
	}
	w.nothing()
}
