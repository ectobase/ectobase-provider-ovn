// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
)

// The tests of public load balancers, in the world of dedicated NAT. At the end of each, no packet was for a VM of another VPC.

// outsideWorld has clients anywhere, and the names of the Endpoints of the targets.
type outsideWorld struct {
	*natWorld
	ids map[string]types.UID
}

func outside(t *testing.T) *outsideWorld {
	o := &outsideWorld{dedicated(t), map[string]types.UID{}}
	g := group("clients", "main")
	for _, r := range []string{"0.0.0.0/0", "::/0"} {
		g.Spec.Ingress = append(g.Spec.Ingress, ovnv1alpha1.IngressRule{From: ovnv1alpha1.Peer{Prefix: r}, Ports: []ovnv1alpha1.PortRange{{Protocol: "TCP", Port: 8443}}})
	}
	o.create(g)
	return o
}

// balancer makes one with addresses of the pool wan, whose targets have a label app.
func (o *outsideWorld) balancer(name, app string, drain int32, addresses ...string) *ovnv1alpha1.LoadBalancer {
	o.Helper()
	b := balancer(name, app, addresses...)
	b.Spec.SubnetRef, b.Spec.PoolRef, b.Spec.DrainSeconds = ovnv1alpha1.LocalReference{}, ovnv1alpha1.LocalReference{Name: "wan"}, ptr.To(drain)
	o.create(b)
	return b
}

// target is a VM whose interface has a label app, and lets clients in.
func (o *outsideWorld) target(name, app, host string) *vm {
	o.Helper()
	i := labelled(name, app)
	i.Spec.SecurityGroups = []string{"clients"}
	o.create(i)
	m, id := o.runs(name, host)
	o.ids[name] = id
	o.net.Together("main", id)
	return m
}

func (o *outsideWorld) labels(name, app string) {
	o.Helper()
	edit(o.world, nic("tenant", name, ""), func(i *ovnv1alpha1.NetworkInterface) { i.Labels = map[string]string{"app": app} })
}

// serves waits until new connections to a load balancer go to these targets, by each address and each forwarder that hears, and get there.
func (o *outsideWorld) serves(b *ovnv1alpha1.LoadBalancer, names ...string) {
	o.Helper()
	want := sets.New[types.UID]()
	for _, name := range names {
		want.Insert(o.ids[name])
	}
	eventually(o.world, fmt.Sprintf("%s serves by %v", b.Name, names), func() error {
		if err := o.own.Get(o.Context(), client.ObjectKeyFromObject(b), b); err != nil {
			return err
		}
		if len(b.Status.Addresses) == 0 {
			return fmt.Errorf("it has no address: %s", o.message(b))
		}
		for _, a := range b.Status.Addresses {
			for name, f := range o.forwarders {
				if f.cut.Load() {
					continue
				}
				if to, lost := o.net.Serves(name, a); !want.Equal(sets.New(to...)) || len(lost) > 0 {
					return fmt.Errorf("%s by %s goes to %v, and not to %v, and %v of them do not get it: it says %s, and on record is %+v", a, name, to, want.UnsortedList(), lost, o.message(b), o.records())
				}
			}
		}
		return nil
	})
}

// goes says whether packets of open connections to a target get there, by all addresses and forwarders.
func (o *outsideWorld) goes(b *ovnv1alpha1.LoadBalancer, name string) bool {
	for _, a := range b.Status.Addresses {
		for f := range o.forwarders {
			if !o.net.Goes(f, a, o.ids[name]) {
				return false
			}
		}
	}
	return true
}

// keeps has open connections to a target, and returns what ends the look at them and says for how long they went on.
func (o *outsideWorld) keeps(b *ovnv1alpha1.LoadBalancer, name string) (lasted func() time.Duration) {
	o.Helper()
	if !o.goes(b, name) {
		o.Errorf("nothing is open to %s", name)
	}
	began, stop, last := time.Now(), make(chan struct{}), make(chan time.Duration, 1)
	go func() {
		for {
			select {
			case <-stop:
				last <- time.Hour
				return
			case <-time.After(5 * time.Millisecond):
				if !o.goes(b, name) {
					last <- time.Since(began)
					return
				}
			}
		}
	}()
	return func() time.Duration { close(stop); return <-last }
}

// gap looks at open connections to a target, and returns what ends that and says for how long at most nothing got there.
func (o *outsideWorld) gap(b *ovnv1alpha1.LoadBalancer, name string) (longest func() time.Duration) {
	stop, most := make(chan struct{}), make(chan time.Duration, 1)
	go func() {
		m, last := time.Duration(0), time.Now()
		for {
			select {
			case <-stop:
				most <- max(m, time.Since(last)-5*time.Millisecond)
				return
			case <-time.After(5 * time.Millisecond):
				if o.goes(b, name) {
					m, last = max(m, time.Since(last)-5*time.Millisecond), time.Now()
				}
			}
		}
	}()
	return func() time.Duration { close(stop); return <-most }
}

// state is what the hosts and the forwarders are told of it.
func (o *outsideWorld) state(b *ovnv1alpha1.LoadBalancer) *dataplanev1alpha1.BalancerStateSpec {
	o.Helper()
	s := &dataplanev1alpha1.BalancerState{}
	must(o, o.own.Get(o.Context(), client.ObjectKey{Name: string(b.UID)}, s))
	return &s.Spec
}

// at waits until these hosts have an address of it, with a ! if that waits.
func (o *outsideWorld) at(b *ovnv1alpha1.LoadBalancer, hosts ...string) {
	o.Helper()
	must(o, o.own.Get(o.Context(), client.ObjectKeyFromObject(b), b))
	for _, a := range b.Status.Addresses {
		var want []string
		for _, h := range hosts {
			name, waits := strings.CutSuffix(h, "!")
			want = append(want, "a."+name+"/"+string(b.UID)+map[bool]string{true: "!"}[waits])
		}
		o.held(a, want...)
	}
}

func balancerMetric(name string) (healthy, ill, leaving float64) {
	of := func(state string) float64 {
		return testutil.ToFloat64(balancerTargets.WithLabelValues("tenant", name, state))
	}
	return of("healthy"), of("ill"), of("leaving")
}

// Targets join, get ill and leave. One that left gets nothing new, and its open connections go on for drainSeconds.
func TestPublicBalancer(t *testing.T) {
	o := outside(t)
	h1 := o.cells["a"].hosts["h1"]
	b := o.balancer("shop", "shop", 4)
	o.ready(reasonNoTarget, b)
	if len(b.Status.Addresses) != 2 {
		t.Fatalf("it has %v", b.Status.Addresses)
	}
	h1.mute.Store(true)
	o.target("x", "shop", "h1")
	o.ready(reasonUnhealthy, b)
	o.serves(b)
	h1.mute.Store(false)
	o.serves(b, "x")
	o.ready(reasonAvailable, b)
	mx := o.target("y", "shop", "h2")
	o.serves(b, "x", "y")
	o.at(b, "h1", "h2")

	s, v := o.state(b), vpc("tenant", "main")
	must(t, o.own.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	if !s.Public || s.Subnet != "" || s.VPC != v.Status.ID || !slices.Equal(s.Addresses, b.Status.Addresses) || len(s.Sources) != 1 || len(s.Targets) != 2 || s.Targets[0].Endpoint > s.Targets[1].Endpoint {
		t.Errorf("they are told %+v", s)
	}
	vs := &dataplanev1alpha1.VPCState{}
	must(t, o.own.Get(t.Context(), client.ObjectKey{Name: string(v.Status.ID)}, vs))
	for _, x := range s.Targets {
		e := &dataplanev1alpha1.Endpoint{}
		must(t, o.own.Get(t.Context(), client.ObjectKey{Name: string(x.Endpoint)}, e))
		if x.Host != e.Spec.Place.Host || x.MAC != dataplane.MAC(vs.Spec.Subnets[0].Number, e.Spec.Number) || x.Leaving || len(x.Healthy) != 2 {
			t.Errorf("the target %+v is at %+v", x, e.Spec)
		}
	}
	for _, r := range o.records() {
		if r.Owner != string(b.UID) || r.Object != "LoadBalancer/tenant/shop" || slices.ContainsFunc(r.Pieces, func(x recordv1alpha1.AddressPiece) bool { return x.First != 0 || x.Ports != dataplane.AllPorts }) {
			t.Errorf("on record is %+v", r)
		}
	}
	hp := &dataplanev1alpha1.HostPorts{}
	must(t, o.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, hp))
	for _, x := range hp.Spec.Pieces {
		if x.Balancer != b.UID || x.Endpoint != "" || x.State != dataplanev1alpha1.PieceOpen {
			t.Errorf("%s has %+v", h1.name, x)
		}
	}

	// Ill and well. Nothing that is open ends.
	xs, ys := o.keeps(b, "x"), o.keeps(b, "y")
	o.ail(nic("tenant", "x", ""), check4, check6)
	o.serves(b, "y")
	o.ready(reasonAvailable, b)
	if healthy, ill, leaving := balancerMetric("shop"); healthy != 1 || ill != 1 || leaving != 0 || !slices.Equal(b.Status.Unhealthy, []string{"x"}) {
		t.Errorf("%v are healthy, %v ill, %v leaving, by the metric, and the status is %+v", healthy, ill, leaving, b.Status)
	}
	o.ail(nic("tenant", "x", ""))
	o.serves(b, "x", "y")

	// One leaves. The other one gets all that is new, and its host has the address as long as there may be connections.
	began := time.Now()
	o.labels("x", "other")
	o.serves(b, "y")
	if d := time.Since(began); d > 3*time.Second || !o.goes(b, "x") {
		t.Errorf("after %v it is told", d)
	}
	o.ready(reasonAvailable, b)
	if healthy, ill, leaving := balancerMetric("shop"); healthy != 1 || ill != 0 || leaving != 1 || b.Status.Targets != 1 {
		t.Errorf("%v are healthy, %v ill, %v leaving, by the metric, and the status is %+v", healthy, ill, leaving, b.Status)
	}
	o.at(b, "h1", "h2")
	// It comes back, and leaves again: that is a new time.
	o.labels("x", "shop")
	o.serves(b, "x", "y")
	time.Sleep(4*time.Second - time.Since(began))
	o.labels("x", "other")
	o.serves(b, "y")
	began = time.Now()
	o.at(b, "h1!", "h2")
	if d := time.Since(began); d < 3*time.Second || d > 8*time.Second {
		t.Errorf("its host closed the address %v after it left", d)
	}
	if d := xs(); d > 20*time.Second {
		t.Errorf("connections to a target that left went on for %v", d)
	}
	if s := o.state(b); len(s.Targets) != 1 {
		t.Errorf("it is told %+v", s.Targets)
	}
	// The same host has it again, while what it had waits: that is the same load balancer.
	began = time.Now()
	o.labels("x", "shop")
	o.serves(b, "x", "y")
	if d := time.Since(began); d > portsWait/2 {
		t.Errorf("the load balancer waited %v for itself", d)
	}

	// Its VM is gone: there is nothing to wait for. Nor if the user says 0.
	edit(o.world, b, func(b *ovnv1alpha1.LoadBalancer) { b.Spec.DrainSeconds = ptr.To[int32](600) })
	if d := ys(); d != time.Hour {
		t.Errorf("the connections to y ended after %v", d)
	}
	o.labels("y", "other")
	o.serves(b, "x")
	o.at(b, "h1", "h2")
	mx.off()
	o.held(b.Status.Addresses[0], h1.name+"/"+string(b.UID))
	eventually(t, "it is not in the list any more", func() error {
		if s := o.state(b); len(s.Targets) != 1 || s.Targets[0].Endpoint != o.ids["x"] {
			return fmt.Errorf("it is told %+v", s.Targets)
		}
		return nil
	})
	edit(o.world, b, func(b *ovnv1alpha1.LoadBalancer) { b.Spec.DrainSeconds = ptr.To[int32](0) })
	o.labels("x", "other")
	o.serves(b)
	o.held(b.Status.Addresses[0])
	o.ready(reasonNoTarget, b)
}

// A live move ends nothing: the new host has the address before the switch.
func TestPublicBalancerMoves(t *testing.T) {
	o := outside(t)
	b := o.balancer("shop", "shop", 600)
	m := o.target("x", "shop", "h1")
	o.serves(b, "x")
	o.ready(reasonAvailable, b)
	m.start(3, "h2", target)
	o.at(b, "h1", "h2")
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	o.serves(b, "x")
	// Between the switch and the word of it, packets are lost. Nobody is told that it is ill.
	gap, stop, ended := o.gap(b, "x"), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				for _, x := range o.state(b).Targets {
					if len(x.Healthy) != 2 {
						t.Errorf("it is told to be ill while it moves: %+v", x)
						return
					}
				}
			}
		}
	}()
	m.promote(3)
	eventually(t, "it is on the network at h2", func() error { return m.on(3) })
	o.at(b, "h1!", "h2")
	o.serves(b, "x")
	close(stop)
	<-ended
	if d := gap(); d > time.Second {
		t.Errorf("nothing got there for %v", d)
	}
	o.ready(reasonAvailable, b)
	// One that is leaving moves too, and keeps what is open.
	o.labels("x", "other")
	o.serves(b)
	m.stop(2)
	m.start(4, "h1", target)
	o.held(b.Status.Addresses[0], "a.h1/"+string(b.UID), "a.h2/"+string(b.UID))
	eventually(t, "the target is on record", func() error { return m.committed(4) })
	m.promote(4)
	eventually(t, "open connections get there", func() error {
		if s := o.state(b).Targets; len(s) != 1 || s[0].Host != "a.h1" || !s[0].Leaving || !o.goes(b, "x") {
			return fmt.Errorf("it is told %+v", s)
		}
		return nil
	})
}

// A host is lost, and comes back. Another one is deleted. This load balancer waits for neither, and the next user of its address for both.
func TestPublicBalancerOfALostHost(t *testing.T) {
	o := outside(t)
	h1, h2 := o.cells["a"].hosts["h1"], o.cells["a"].hosts["h2"]
	b := o.balancer("shop", "shop", 600)
	mx, my := o.target("x", "shop", "h1"), o.target("y", "shop", "h2")
	o.serves(b, "x", "y")
	h1.silent.Store(true)
	time.Sleep(time.Second)
	o.serves(b, "x", "y") // silence says nothing of a VM
	mx.fence(2)
	o.serves(b, "y")
	o.ready(reasonAvailable, b)
	delete(mx.runs, 2)
	mx.start(3, "h2", active)
	o.serves(b, "x", "y")
	o.at(b, "h1", "h2")
	h1.silent.Store(false)
	o.at(b, "h1!", "h2")
	o.at(b, "h2")
	// Deleted.
	h2.ports.Off()
	o.cells["a"].leaves("h2")
	mx.fence(3)
	my.fence(2)
	mx.stop(3)
	my.stop(2)
	mx.start(4, "h1", active)
	o.at(b, "h1", "h2!")
	o.serves(b, "x")
	o.at(b, "h1")
}

// The load balancer is deleted. Its address is somebody else's only after each host closed it and the wait, and one of the same name is there at once.
func TestPublicBalancerEnds(t *testing.T) {
	o := outside(t)
	h1 := o.cells["a"].hosts["h1"]
	o.reserve("keep")
	b, c := o.balancer("shop", "shop", 600), o.balancer("named", "shop", 600, "keep")
	o.target("x", "shop", "h1")
	o.target("y", "shop", "h2")
	o.serves(b, "x", "y")
	o.serves(c, "x", "y")
	if keep := o.address("keep"); !slices.Equal(c.Status.Addresses, []string{keep}) {
		t.Errorf("it has %v, and not %s", c.Status.Addresses, keep)
	}
	old, kept := b.Status.Addresses, c.Status.Addresses[0]
	h1.silent.Store(true)
	time.Sleep(200 * time.Millisecond)
	must(t, o.own.Delete(t.Context(), b))
	must(t, o.own.Delete(t.Context(), c))
	again := o.balancer("shop", "shop", 600)
	began := time.Now()
	eventually(t, "the one of the same name has addresses", func() error {
		if err := o.own.Get(t.Context(), client.ObjectKeyFromObject(again), again); err != nil || len(again.Status.Addresses) != 2 {
			return fmt.Errorf("%s %w", o.message(again), err)
		}
		return nil
	})
	if d := time.Since(began); d > portsWait/2 {
		t.Errorf("it has them after %v", d)
	}
	for _, a := range old {
		if slices.Contains(again.Status.Addresses, a) {
			t.Errorf("it has %s, which is still somebody's", a)
		}
	}
	// Another one of the same VPC waits for the address too, and says for whom.
	next := o.balancer("next", "shop", 600, "keep")
	o.ready(reasonNotReady, next)
	o.says2(next, kept+": a LoadBalancer had it, and a.h1 did not close it yet")
	time.Sleep(portsWait + time.Second)
	o.held(kept, h1.name+"/"+string(c.UID))
	for _, a := range old {
		o.held(a, h1.name+"/"+string(b.UID))
	}
	began = time.Now()
	h1.silent.Store(false)
	o.says2(next, "It is free at 2")
	o.serves(next, "x", "y")
	if d := time.Since(began); d < portsWait {
		t.Errorf("another one has it after %v", d)
	}
	o.serves(again, "x", "y")
	for _, a := range old {
		o.held(a)
	}
	o.ready(reasonAvailable, next)

	// An interface waits for it as well, and a load balancer for an interface.
	must(t, o.own.Delete(t.Context(), next))
	z := o.interfaceWith("z", "web", "keep")
	_, id := o.runs("z", "h2")
	o.net.Together("main", id)
	o.says(z, reasonWaiting, "a LoadBalancer had it")
	o.reached(kept, id)
	o.names(z)
	o.held(kept, "a.h2/"+string(id)+"!")
	last := o.balancer("last", "shop", 600, "keep")
	o.says2(last, "a VM had it. It is free at 2")
	o.serves(last, "x", "y")
	// Everything goes.
	for _, b := range []*ovnv1alpha1.LoadBalancer{last, again} {
		must(t, o.own.Delete(t.Context(), b))
		o.gone(&dataplanev1alpha1.BalancerState{ObjectMeta: at("", string(b.UID))})
	}
	o.gone(publicAddress("tenant", "shop.loadbalancer.ipv4", "", "", ""), publicAddress("tenant", "shop.loadbalancer.ipv6", "", "", ""))
	for _, a := range append(again.Status.Addresses, kept) {
		o.held(a)
	}
	if _, loaded := gathered("last"); loaded {
		t.Error("the metric of a load balancer that is gone stays")
	}
}

// gathered is the metric of a load balancer, if there is one.
func gathered(name string) (n int, there bool) {
	n = balancerTargets.DeletePartialMatch(map[string]string{"name": name})
	return n, n > 0
}

// says2 waits until the message of Ready has these words.
func (o *outsideWorld) says2(b *ovnv1alpha1.LoadBalancer, words string) {
	o.Helper()
	eventually(o.world, fmt.Sprintf("%s says %q", b.Name, words), func() error {
		must(o, o.own.Get(o.Context(), client.ObjectKeyFromObject(b), b))
		if m := o.message(b); !strings.Contains(m, words) {
			return fmt.Errorf("it says %s: %q", o.condition(b).Reason, m)
		}
		return nil
	})
}

// What is wrong is in its condition, and what the customer or the operator does about it counts without more ado.
func TestPublicBalancerSays(t *testing.T) {
	o := outside(t)
	h1 := o.cells["a"].hosts["h1"]
	o.create(pool("secret", "203.0.113.0/28"), publicAddress("tenant", "far", "secret", "", ovnv1alpha1.IPv4))
	change := func(s *ovnv1alpha1.AddressPoolSpec) { s.Namespaces = nil }
	p := pool("secret")
	must(t, o.own.Get(t.Context(), client.ObjectKeyFromObject(p), p))
	o.address("far")
	o.change(p, change)
	nowhere, hidden := balancer("nowhere", "shop"), balancer("hidden", "shop")
	for b, pool := range map[*ovnv1alpha1.LoadBalancer]string{nowhere: "nothing", hidden: "secret"} {
		b.Spec.SubnetRef, b.Spec.PoolRef.Name = ovnv1alpha1.LocalReference{}, pool
		o.create(b)
		o.ready(reasonMissing, b)
		o.says2(b, "there is no AddressPool "+pool+" for this namespace")
	}
	wrong := o.balancer("wrong", "shop", 0, "far")
	o.ready(reasonWrong, wrong)
	o.says2(wrong, "the IPAddress far is not of the AddressPool wan")

	b := o.balancer("shop", "shop", 0)
	o.target("x", "shop", "h1")
	o.ready(reasonAvailable, b)
	edit(o.world, group("clients", ""), func(g *ovnv1alpha1.SecurityGroup) { g.Spec.Ingress = nil })
	o.ready(reasonNoRule, b)
	o.serves(b, "x") // the condition only says so: the packets get to the host all the same
	// One that is made now gets all that it needs too, and a rule is all that is missing.
	before := o.balancer("before", "shop", 0)
	o.ready(reasonNoRule, before)
	o.serves(before, "x")
	o.at(before, "h1")
	edit(o.world, nic("tenant", "x", ""), func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = []string{"new"} })
	g := group("new", "main")
	// One range of a partner is from outside, one within the VPC is not, and nor is another port.
	g.Spec.Ingress = []ovnv1alpha1.IngressRule{{From: ovnv1alpha1.Peer{Prefix: "10.0.0.0/25"}},
		{From: ovnv1alpha1.Peer{Prefix: "192.0.2.0/24"}, Ports: []ovnv1alpha1.PortRange{{Protocol: "TCP", Port: 443}}}}
	o.create(g)
	time.Sleep(500 * time.Millisecond)
	o.ready(reasonNoRule, b, before)
	edit(o.world, g, func(g *ovnv1alpha1.SecurityGroup) { g.Spec.Ingress[1].Ports[0].Port = 8443 })
	o.ready(reasonAvailable, b, before)
	edit(o.world, nic("tenant", "x", ""), func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = nil })
	o.ready(reasonNoRule, b)
	edit(o.world, nic("tenant", "x", ""), func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = []string{"new"} })
	o.ready(reasonAvailable, b)

	for name := range o.forwarders {
		must(t, o.own.Delete(t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	o.ready(reasonNoForwarder, b)
	o.says2(b, "nobody reaches it from outside")
	o.forward("e3", "192.0.2.3")
	o.ready(reasonAvailable, b)

	// The pool is not for this namespace any more: what it has it keeps, and a new one gets nothing.
	w := pool("wan")
	must(t, o.own.Get(t.Context(), client.ObjectKeyFromObject(w), w))
	o.change(w, change)
	late := o.balancer("late", "shop", 0)
	o.ready(reasonMissing, late)
	edit(o.world, b, func(b *ovnv1alpha1.LoadBalancer) { b.Spec.DrainSeconds = ptr.To[int32](5) })
	o.ready(reasonAvailable, b)
	o.change(w, func(s *ovnv1alpha1.AddressPoolSpec) {
		s.Namespaces, s.Ranges = &metav1.LabelSelector{}, []string{"198.51.100.0/28"} // and has no IPv6 any more
	})
	o.ready(reasonAvailable, late, b)
	if len(late.Status.Addresses) != 1 || len(b.Status.Addresses) != 2 {
		t.Errorf("they have %v and %v", late.Status.Addresses, b.Status.Addresses)
	}

	// A host that takes nothing new.
	h1.silent.Store(true)
	time.Sleep(200 * time.Millisecond)
	slow := o.balancer("slow", "shop", 0)
	o.ready(reasonNotReady, slow)
	o.says2(slow, "no host of a healthy target has taken "+slow.Status.Addresses[0]+" yet")
	h1.silent.Store(false)
	o.ready(reasonAvailable, slow)
}

// After a restore the load balancer goes on with what the backup says. Nobody gets an address before the forwarders have the new table.
func TestPublicBalancerAfterRestore(t *testing.T) {
	o := outside(t)
	b := o.balancer("shop", "shop", 600)
	o.target("x", "shop", "h1")
	o.target("y", "shop", "h2")
	o.target("z", "other", "h2")
	o.serves(b, "x", "y")
	o.ready(reasonAvailable, b)
	eventually(o.world, "all forwarders have said that they have a table", func() error {
		all := &ovnv1alpha1.ForwarderList{}
		must(t, o.own.List(t.Context(), all))
		for _, f := range all.Items {
			if f.Status.Applied == nil {
				return fmt.Errorf("%s has none", f.Name)
			}
		}
		return nil
	})
	o.labels("y", "other") // it is leaving in the backup
	o.serves(b, "x")
	saved, had := o.backup(), b.Status.Addresses
	later := o.balancer("later", "other", 600) // the backup does not know it
	o.serves(later, "y", "z")
	xs, ys := o.gap(b, "x"), o.gap(b, "y")
	o.restore(saved)
	for writes := range int64(4) {
		o.life(1 + writes) // it is killed in the middle of it
	}
	o.lead()
	o.served()
	o.serves(b, "x")
	o.ready(reasonAvailable, b)
	if !slices.Equal(b.Status.Addresses, had) {
		t.Errorf("it had %v, and has %v", had, b.Status.Addresses)
	}
	for name, longest := range map[string]func() time.Duration{"x": xs, "y": ys} {
		// The hosts get other numbers in the tunnels, and a forwarder has to read them first.
		if d := longest(); d > 3*time.Second {
			t.Errorf("nothing got to %s for %v", name, d)
		} else {
			t.Logf("nothing got to %s for %v at most", name, d)
		}
	}
	for _, x := range o.state(b).Targets {
		if x.Host == "" || x.Leaving != (x.Endpoint == o.ids["y"]) {
			t.Errorf("after the restore it is told %+v", x)
		}
	}
	for _, a := range later.Status.Addresses {
		o.held(a)
	}
	o.at(b, "h1", "h2")
}

// One that leads no more and does not know it yet takes no address for a load balancer, and gives it to no host.
func TestPublicBalancerOfTwoLeaders(t *testing.T) {
	o := outside(t)
	o.stop()
	own, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
	must(t, err)
	must(t, client.IgnoreNotFound(own.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: at(DefaultNamespace, LeaderElectionID)})))
	o.elect = true
	o.lead()
	b := o.balancer("shop", "shop", 600)
	o.target("x", "shop", "h1")
	o.serves(b, "x")
	old := &network{c: own, live: own, central: o.central, log: slog.New(slog.DiscardHandler), book: newBook(own, own), tables: &tables{over: true}, ports: o.nat,
		lease: client.ObjectKey{Namespace: DefaultNamespace, Name: LeaderElectionID}, identity: "old"}
	must(t, old.book.load(t.Context()))
	old.served.Store(true)
	const lead = "another controller leads"
	if _, err := old.reconcileBalancer(t.Context(), client.ObjectKeyFromObject(b)); err == nil || !strings.Contains(err.Error(), lead) {
		t.Errorf("it sees to a load balancer: %v", err)
	}
	if _, err := old.reconcileOwn(t.Context(), b.Status.Addresses[0]); err == nil || err.Error() != lead {
		t.Errorf("it sees to an address: %v", err)
	}
	o.serves(b, "x")
}

// The controller is killed after each few writes, and the next one goes on from what is stored.
func TestPublicBalancerInManyLives(t *testing.T) {
	o := outside(t)
	v, far := vpc("tenant", "far"), subnet("tenant", "far", "far", "10.0.0.0/24", "")
	o.create(v, far)
	o.ready(reasonAvailable, v, far)
	o.reserve("keep")
	a, h2 := o.address("keep"), o.cells["a"].hosts["h2"]
	other := o.interfaceWith("other", "far")
	_, otherID := o.runs("other", "h1")
	o.net.Together("far", otherID)
	m := o.target("x", "shop", "h1")
	o.target("y", "shop", "h2")
	ended, done, lives := make(chan struct{}), make(chan struct{}), map[int64]int{}
	go func() {
		defer close(done)
		for {
			select {
			case <-ended:
				o.write.Store(nil)
				o.lead()
				return
			default:
				writes := 1 + rand.Int64N(4)
				o.life(writes)
				lives[writes]++
			}
		}
	}()
	b := o.balancer("shop", "shop", 600, "keep")
	o.serves(b, "x", "y")
	o.labels("y", "other")
	o.serves(b, "x")
	if !o.goes(b, "y") {
		t.Error("connections to one that is leaving end")
	}
	o.labels("y", "shop")
	o.serves(b, "x", "y")
	edit(o.world, b, func(b *ovnv1alpha1.LoadBalancer) { b.Spec.DrainSeconds = ptr.To[int32](0) })
	o.labels("y", "other")
	o.serves(b, "x")
	o.held(a, "a.h1/"+string(b.UID))
	// A live move, a lost host that comes back, and the end.
	m.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	m.promote(3)
	eventually(t, "it is on the network at h2", func() error { return m.on(3) })
	o.serves(b, "x")
	m.stop(2)
	h2.silent.Store(true)
	m.fence(3)
	o.serves(b)
	m.start(4, "h1", active)
	o.serves(b, "x")
	h2.silent.Store(false)
	o.held(a, "a.h1/"+string(b.UID))
	must(t, o.own.Delete(t.Context(), b))
	o.names(other, "keep")
	o.reached(a, otherID)
	o.held(a, "a.h1/"+string(otherID))
	o.names(other)
	close(ended)
	<-done
	t.Logf("lives by how many writes each had: %v", slices.Collect(maps.Values(lives)))
	o.held(a)
}

// Who leaves stays in the list for a while, and never in the way of a target.
func TestWithLeaving(t *testing.T) {
	now := time.Now()
	n, b := &network{}, &ovnv1alpha1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{UID: "b"}}
	var list []dataplanev1alpha1.BalancerTarget
	show := func() (s string) {
		for _, t := range list {
			if s += string(t.Endpoint); t.Leaving {
				s += "-"
			}
		}
		return s
	}
	is := func(after time.Duration, ids, want string, next time.Duration) {
		t.Helper()
		var in time.Duration
		if list, in = n.withLeaving(b, list, idsOf(ids), now.Add(after)); show() != want || in != next {
			t.Errorf("after %v with %s it is %s for %v, and not %s for %v", after, ids, show(), in, want, next)
		}
	}
	is(0, "cab", "abc", 0)
	is(10*time.Second, "ab", "abc-", 300*time.Second)
	is(20*time.Second, "b", "bc-a-", 290*time.Second)
	is(30*time.Second, "bd", "bdc-a-", 280*time.Second)
	is(40*time.Second, "bdc", "bcda-", 280*time.Second)
	is(50*time.Second, "bd", "bda-c-", 270*time.Second)
	// A new leader knows who left first, and not when.
	n = &network{}
	is(60*time.Second, "bd", "bda-c-", 300*time.Second)
	b.Spec.DrainSeconds = ptr.To[int32](60)
	is(119*time.Second, "bd", "bda-c-", time.Second)
	had := list
	is(120*time.Second, "bd", "bd", 0)
	list = had // the write failed
	is(121*time.Second, "bd", "bd", 0)
	b.Spec.DrainSeconds = ptr.To[int32](0)
	is(122*time.Second, "b", "b", 0)

	// A full group is replaced twice. Of those that left, the last ones stay, and no target waits.
	b.Spec.DrainSeconds, list = nil, nil
	batch := func(k int) (ids []types.UID) {
		for i := range ovn.MaxTargets {
			ids = append(ids, types.UID(fmt.Sprintf("%d-%03d", k, i)))
		}
		return ids
	}
	for k := range 4 {
		// Half of them first, as an update does it.
		for _, ids := range [][]types.UID{slices.Concat(batch(k)[:125], batch(max(k-1, 0))[125:]), batch(k)} {
			list, _ = n.withLeaving(b, list, ids, now)
			in := sets.New[types.UID]()
			for i, x := range list {
				if x.Leaving != (i >= ovn.MaxTargets) {
					t.Fatalf("%d of %d: %+v", i, len(list), x)
				}
				if !x.Leaving {
					in.Insert(x.Endpoint)
				}
			}
			if !in.Equal(sets.New(ids...)) || len(list) > dataplane.MaxPlaces {
				t.Fatalf("%d of %d targets are in the list of %d", len(in), len(ids), len(list))
			}
		}
		if k > 0 {
			left := sets.New[types.UID]()
			for _, x := range list[ovn.MaxTargets:] {
				left.Insert(x.Endpoint)
			}
			if !left.Equal(sets.New(batch(k - 1)...)) {
				t.Errorf("after group %d, those that are leaving are not all of the one before", k)
			}
		}
	}
	// More than there is room for are selected: who is a target stays one.
	before := list[:ovn.MaxTargets]
	list, _ = n.withLeaving(b, list, append(batch(9), batch(3)...), now)
	for i, x := range before {
		if list[i].Endpoint != x.Endpoint {
			t.Fatalf("%s lost its place", x.Endpoint)
		}
	}
}
