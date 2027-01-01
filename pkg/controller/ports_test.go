// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	clientv3 "go.etcd.io/etcd/client/v3"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/fabric"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The tests of dedicated NAT: the controller is the real one, and the hosts, the forwarders and the outside are those of porttest. At
// the end of each, no packet was for the wrong VM.

// portsWait is how long ports wait in these tests, and late how long after a packet its answer may come: that is less.
const portsWait, late = 4 * time.Second, 3 * time.Second

// forwarder is one that runs as a program would, until it is cut off.
type forwarder struct {
	*porttest.Forwarder
	cut atomic.Bool
}

type natWorld struct {
	*world
	forwarders map[string]*forwarder
	run        context.Context
	programs   sync.WaitGroup
}

// dedicated is a world in which NATGateways can be Dedicated, with the forwarders e1 and e2, and the VPC main.
func dedicated(t *testing.T) *natWorld {
	n := &natWorld{forwarders: map[string]*forwarder{}}
	for _, state := range []string{"open", "waiting", "not_open"} { // a controller is a process of its own, but for these tests
		publicGauge.WithLabelValues(state).Set(0)
	}
	n.world = newWorldWith(t, porttest.New(late))
	n.nat = nat.Config{StartPorts: 64, MaxPorts: 4096, Wait: portsWait}
	n.label("tenant", "yes")
	n.label("other", "yes")
	ctx, cancel := context.WithCancel(context.Background())
	n.run = ctx
	n.programs.Go(func() { every(ctx, 50*time.Millisecond, func() { n.net.Talk(time.Now()) }) })
	t.Cleanup(func() {
		cancel()
		n.programs.Wait()
		for _, wrong := range n.net.Wrong() {
			t.Error(wrong)
		}
	})
	n.create(pool("wan", "198.51.100.0/28", "2001:db8:1::/124"))
	n.lead()
	v, s := vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64")
	n.create(v, s)
	n.ready(reasonAvailable, v, s)
	n.forward("e1", "192.0.2.1")
	n.forward("e2", "192.0.2.2")
	eventually(n.world, "each host has begun", func() error { // the first look closes all that is there, and a VM would begin with two pieces
		all := &dataplanev1alpha1.HostStateList{}
		must(t, n.own.List(t.Context(), all))
		for _, hs := range all.Items {
			if hs.Status.Applied == nil {
				return fmt.Errorf("%s has not", hs.Name)
			}
		}
		return nil
	})
	return n
}

// forward has a new forwarder at an address.
func (n *natWorld) forward(name, address string) *forwarder {
	n.create(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: ovnv1alpha1.ForwarderSpec{Address: address}})
	return n.starts(name, address)
}

func (n *natWorld) starts(name, address string) *forwarder {
	f := &forwarder{Forwarder: n.net.Forwarder(name, address)}
	n.forwarders[name] = f
	n.programs.Go(func() {
		every(n.run, 50*time.Millisecond, func() {
			if !f.cut.Load() {
				n.down.RLock()
				defer n.down.RUnlock()
				_ = f.Step(n.run, n.own)
			}
		})
	})
	return f
}

// gateway makes a NATGateway with new addresses: name-0 and so on.
func (n *natWorld) gateway(name string, families ...ovnv1alpha1.IPFamily) *ovnv1alpha1.NATGateway {
	n.Helper()
	g := gateway(name, "main")
	g.Spec.Type = ovnv1alpha1.NATGatewayDedicated
	for i, f := range families {
		a := publicAddress("tenant", fmt.Sprintf("%s-%d", name, i), "wan", "", f)
		n.create(a)
		g.Spec.Addresses = append(g.Spec.Addresses, a.Name)
	}
	n.create(g)
	return g
}

// address is the one that an IPAddress has.
func (n *natWorld) address(name string) string {
	n.Helper()
	a := publicAddress("tenant", name, "", "", "")
	eventually(n.world, name+" has an address", func() error {
		if err := n.own.Get(n.Context(), client.ObjectKeyFromObject(a), a); err != nil || a.Status.Address == "" {
			return fmt.Errorf("%+v %w", a.Status, err)
		}
		return nil
	})
	return a.Status.Address
}

// update writes what f changes.
func (n *natWorld) update(g *ovnv1alpha1.NATGateway, f func(*ovnv1alpha1.NATGatewaySpec)) {
	n.Helper()
	eventually(n.world, "it is changed", func() error {
		if err := n.own.Get(n.Context(), client.ObjectKeyFromObject(g), g); err != nil {
			return err
		}
		f(&g.Spec)
		return n.own.Update(n.Context(), g)
	})
}

func (v *vm) endpoint() types.UID {
	v.w.Helper()
	l := &dataplanev1alpha1.EndpointList{}
	must(v.w, v.w.own.List(v.w.Context(), l))
	for epoch := range v.runs {
		for _, e := range l.Items {
			if e.Spec.Place != nil && e.Spec.Place.Attachment == v.runs[epoch].BackendAttachmentID() {
				return types.UID(e.Name)
			}
		}
	}
	v.w.Fatalf("%s is nowhere", v.m.Name)
	return ""
}

// out waits until a VM gets out by a host.
func (n *natWorld) out(vm types.UID, h *agent, v4 bool) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("%s gets out by %s", vm, h.name), func() error {
		if !n.net.Passes(h.ports, vm, v4) {
			return fmt.Errorf("it has %+v, and on record is %+v", h.ports.Held(), n.records())
		}
		return porttest.Check(n.Context(), n.own)
	})
}

func (n *natWorld) records() (all []recordv1alpha1.AddressPortsSpec) {
	l := &recordv1alpha1.AddressPortsList{}
	must(n.world, n.own.List(n.Context(), l))
	for _, o := range l.Items {
		all = append(all, o.Spec)
	}
	return all
}

// pieces are those on record of a VM.
func (n *natWorld) pieces(vm types.UID) (all []recordv1alpha1.AddressPiece) {
	for _, r := range n.records() {
		for _, x := range r.Pieces {
			if x.Endpoint == vm {
				all = append(all, x)
			}
		}
	}
	return all
}

func ports(all []recordv1alpha1.AddressPiece) (open, waiting int32) {
	for _, x := range all {
		if x.Waits {
			waiting += x.Ports
		} else {
			open += x.Ports
		}
	}
	return open, waiting
}

func (n *natWorld) has(vm types.UID, open, waiting int32) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("%s has %d ports, and %d wait", vm, open, waiting), func() error {
		if a, b := ports(n.pieces(vm)); a != open || b != waiting {
			return fmt.Errorf("it has %d and %d: %+v", a, b, n.pieces(vm))
		}
		return nil
	})
}

// The first piece comes by itself, one of each family. More comes to who says so, and once for each word. What is closed waits, and then
// somebody else gets it: that is the lowest one again.
func TestPorts(t *testing.T) {
	n := dedicated(t)
	g := n.gateway("out", ovnv1alpha1.IPv4, ovnv1alpha1.IPv6)
	n.ready(reasonAvailable, g)
	h1 := n.cells["a"].hosts["h1"]
	one := n.up("tenant", "one", kindSubnet, "web", "a", "h1")
	id := one.endpoint()
	n.out(id, h1, true)
	n.out(id, h1, false)
	n.has(id, 128, 0)
	for _, x := range n.pieces(id) {
		if x.First != firstPiecePort || x.Ports != 64 || x.Host != h1.name {
			t.Errorf("%+v is not the first piece", x)
		}
	}
	// Twice as many each time, up to the most.
	h1.ports.Hungry(id, true)
	n.has(id, 2*4096, 0)
	h1.ports.Hungry(id, false)
	eventually(n.world, "all are open", func() error {
		sum := int32(0)
		for _, x := range h1.ports.Held() {
			if x.First%x.Ports != 0 {
				t.Errorf("%+v does not begin at a multiple of its size", x)
			}
			sum += x.Ports
		}
		if sum != 2*4096 {
			return fmt.Errorf("%d are open", sum)
		}
		return porttest.Check(n.Context(), n.own)
	})
	eventually(n.world, "the status has the numbers", func() error {
		must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(g), g))
		if len(g.Status.Addresses) != 2 {
			return fmt.Errorf("%+v", g.Status)
		}
		for i, a := range g.Status.Addresses {
			name := fmt.Sprintf("out-%d", i)
			if want := (ovnv1alpha1.NATGatewayAddress{Name: name, Address: n.address(name), InUse: 4096, Free: 64512 - 4096}); a != want {
				return fmt.Errorf("%+v is not %+v", a, want)
			}
		}
		return nil
	})
	// What it does not need goes back.
	h1.ports.Idle(id, true)
	n.has(id, 128, 2*(4096-64))
	n.has(id, 128, 0)
	h1.ports.Idle(id, false)

	// Another VM gets the ports of the first one, but only after the wait.
	one.off()
	n.has(id, 0, 128)
	began := time.Now()
	two := n.up("tenant", "two", kindSubnet, "web", "a", "h1")
	n.out(two.endpoint(), h1, true)
	if time.Since(began) < portsWait && n.pieces(two.endpoint())[0].First == firstPiecePort {
		t.Error("the ports of one VM are those of the next one at once")
	}
	n.has(id, 0, 0)
	n.up("tenant", "three", kindSubnet, "web", "b", "h2")
	eventually(n.world, "the lowest ones are used again", func() error {
		for _, r := range n.records() {
			if !slices.ContainsFunc(r.Pieces, func(x recordv1alpha1.AddressPiece) bool { return x.First == firstPiecePort }) {
				return fmt.Errorf("%+v", r)
			}
		}
		return nil
	})
}

// What a host closed once says nothing of the same ports that the VM was given again.
func TestOldWord(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	h1 := n.cells["a"].hosts["h1"]
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, h1, true)
	h1.silent.Store(true)
	time.Sleep(200 * time.Millisecond) // its last look is over
	h, had := &dataplanev1alpha1.HostPorts{}, n.pieces(id)
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, h))
	h.Status.Closed = []dataplanev1alpha1.ClosedPiece{{Address: n.address("out-0"), First: had[0].First, Giving: had[0].Giving - 1}}
	must(t, n.own.Status().Update(t.Context(), h))
	time.Sleep(time.Second)
	if now := n.pieces(id); !slices.Equal(now, had) {
		t.Errorf("it had %+v, and has %+v", had, now)
	}
	h1.silent.Store(false)
	n.out(id, h1, true)
}

// A public address has no other user while somebody has ports of it, also if its IPAddress is gone.
func TestAddressWithPortsIsUsed(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	a := n.address("out-0")
	n.out(n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint(), n.cells["a"].hosts["h1"], true)
	n.stop()
	c := &recordv1alpha1.Claim{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: record.ClaimName(record.ScopePublic, a)}, c))
	c.Spec.Owner = "of an IPAddress that is gone"
	nw := &network{c: n.own, live: n.own}
	if used, err := nw.claimUsed(t.Context(), c); !used || err != nil {
		t.Errorf("the address is free, although somebody has ports of it: %v", err)
	}
	must(t, n.own.Delete(t.Context(), &recordv1alpha1.AddressPorts{ObjectMeta: metav1.ObjectMeta{Name: record.AddressPortsName(a)}}))
	if used, err := nw.claimUsed(t.Context(), c); used || err != nil {
		t.Errorf("nobody has ports of the address, and it is not free: %v", err)
	}
}

// A host without a HostState is not gone while central has it, as after a restore. And nobody gets its number while the others still know it.
func TestHostWithoutState(t *testing.T) {
	n := dedicated(t)
	h1 := n.cells["a"].hosts["h1"]
	eventually(n.world, "all have their numbers", func() error { return n.numbered(6) })
	n.stop()
	th := &dataplanev1alpha1.TunnelHost{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, th))
	c := &recordv1alpha1.Claim{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: record.ClaimName(record.ScopePorts, fmt.Sprint(th.Spec.Number))}, c))
	must(t, n.own.Delete(t.Context(), &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: h1.name}}))
	p := &pass{n: &network{c: n.own, live: n.own, central: n.central}, gone: map[string]bool{}}
	for name, want := range map[string]bool{h1.name: false, "a.h9": true, "nowhere.h1": true} {
		if gone, err := p.hostGone(t.Context(), name); gone != want || err != nil {
			t.Errorf("%s is gone: %v, %v", name, gone, err)
		}
	}
	if used, err := p.n.claimUsed(t.Context(), c); !used || err != nil {
		t.Errorf("the number of %s is free, and the others still know it: %v", h1.name, err)
	}
	must(t, n.own.Delete(t.Context(), th))
	if used, err := p.n.claimUsed(t.Context(), c); used || err != nil {
		t.Errorf("nobody knows the number any more, and it is not free: %v", err)
	}
}

// leaves has central say that a cell has a host no more. Whoever does that says that it is off.
func (c *cell) leaves(name string) {
	c.w.Helper()
	c.hosts[name].silent.Store(true)
	eventually(c.w, name+" is deleted", func() error {
		if err := c.w.central.Get(c.w.Context(), client.ObjectKeyFromObject(c.cc), c.cc); err != nil {
			return err
		}
		c.cc.Status.Hosts = slices.DeleteFunc(c.cc.Status.Hosts, func(h computev1alpha1.CellHost) bool { return h.Name == name })
		return c.w.central.Status().Update(c.w.Context(), c.cc)
	})
	must(c.w, client.IgnoreNotFound(c.Delete(c.w.Context(), &runtimev1alpha1.HostProviderStatus{ObjectMeta: metav1.ObjectMeta{Name: name}})))
}

// A VM that moves gets other ports, and those at the old host wait once that closed them. A host that says nothing keeps what it has for as long as
// that is so. One that is deleted is off: then they wait.
func TestPortsOfALostHost(t *testing.T) {
	n := dedicated(t)
	g := n.gateway("out", ovnv1alpha1.IPv4)
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	m := n.up("tenant", "one", kindSubnet, "web", "a", "h1")
	id := m.endpoint()
	n.out(id, h1, true)
	h1.silent.Store(true) // it still passes packets on
	m.fence(2)
	delete(m.runs, 2)
	m.start(3, "h2", runtimev1alpha1.GrantModeActive)
	eventually(n.world, "it runs elsewhere", func() error { return m.on(3) })
	n.out(id, h2, true)
	time.Sleep(portsWait + time.Second)
	at := func(host string, waits bool) (c int) {
		for _, x := range n.pieces(id) {
			if x.Host == host && x.Waits == waits {
				c++
			}
		}
		return c
	}
	if at(h1.name, false) != 1 || at(h2.name, false) != 1 {
		t.Fatalf("on record is %+v", n.pieces(id))
	}
	eventually(n.world, "the status counts the silent host", func() error {
		must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(g), g))
		if len(g.Status.Addresses) != 1 || g.Status.Addresses[0].Silent != 64 || g.Status.Addresses[0].InUse != 128 {
			return fmt.Errorf("%+v", g.Status.Addresses)
		}
		return nil
	})
	h1.ports.Off()
	n.cells["a"].leaves("h1")
	for _, waits := range []int{1, 0} { // and then they are free
		eventually(n.world, fmt.Sprintf("%d of its pieces wait", waits), func() error {
			if at(h1.name, true) != waits || at(h1.name, false) != 0 {
				return fmt.Errorf("%+v", n.pieces(id))
			}
			return nil
		})
	}
	n.gone(&dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: h1.name}})
}

// After a host was off, nothing of before is open there. A VM that is still there gets the same ports again at once, by a new giving: no answer
// for them is for anybody else.
func TestPortsAfterPowerLoss(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	h1 := n.cells["a"].hosts["h1"]
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, h1, true)
	had := n.pieces(id)[0]
	h1.ports.Off()
	h1.ports.On()
	eventually(n.world, "it has the same ports again", func() error {
		if all := n.pieces(id); len(all) != 1 || all[0].Waits || all[0].First != had.First || all[0].Giving <= had.Giving {
			return fmt.Errorf("it had %+v, and has %+v", had, all)
		}
		return nil
	})
	n.out(id, h1, true)
}

// An address that a NATGateway names no more serves its connections for drainSeconds, and gives no new ports. Its owner cannot give it back,
// and nobody else gets it, before the last of its ports has waited.
func TestAddressLeaves(t *testing.T) {
	n := dedicated(t)
	g := n.gateway("out", ovnv1alpha1.IPv4, ovnv1alpha1.IPv4)
	h1 := n.cells["a"].hosts["h1"]
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, h1, true)
	held, name := h1.ports.Held()[0].Address, "out-0"
	if held != n.address(name) {
		name = "out-1"
	}
	old := publicAddress("tenant", name, "", "", "")
	all := slices.Clone(g.Spec.Addresses)
	rest := slices.DeleteFunc(slices.Clone(all), func(s string) bool { return s == name })
	names := func(names []string) { n.update(g, func(s *ovnv1alpha1.NATGatewaySpec) { s.Addresses = names }) }
	state := func(want dataplanev1alpha1.PieceState) {
		t.Helper()
		eventually(n.world, "its ports are "+string(want), func() error {
			for _, x := range h1.ports.Held() {
				if x.Address == held && x.State == want {
					return nil
				}
			}
			return fmt.Errorf("%+v", h1.ports.Held())
		})
	}
	names(rest)
	state(dataplanev1alpha1.PieceResting)
	time.Sleep(2 * time.Second) // without a time in the spec, this goes on for minutes
	state(dataplanev1alpha1.PieceResting)
	names(all) // a mistake of the owner: nothing happened
	state(dataplanev1alpha1.PieceOpen)
	n.update(g, func(s *ovnv1alpha1.NATGatewaySpec) { s.DrainSeconds = ptr.To[int32](5) })
	names(rest)
	began := time.Now()
	state(dataplanev1alpha1.PieceResting)
	must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(old), old))
	if u := old.Status.UsedBy; u == nil || u.Kind != kindGateway || u.UID != g.UID {
		t.Errorf("the address is used by %+v", u)
	}
	must(t, n.own.Delete(t.Context(), old))
	eventually(n.world, "the status says that it leaves", func() error {
		must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(g), g))
		for _, a := range g.Status.Addresses {
			if a.Address == held && a.Draining && a.Free == 0 && a.InUse == 64 && a.Name == name {
				return nil
			}
		}
		return fmt.Errorf("%+v", g.Status.Addresses)
	})
	// The next customer waits for just this one.
	next := publicAddress("other", "next", "wan", held, ovnv1alpha1.IPv4)
	n.create(next)
	eventually(n.world, "the VM has ports of the other address", func() error {
		for _, x := range h1.ports.Held() {
			if x.Address != held {
				return nil
			}
		}
		return fmt.Errorf("%+v", h1.ports.Held())
	})
	n.ready(reasonAvailable, next)
	if d := time.Since(began); d < 5*time.Second+portsWait {
		t.Errorf("somebody else has it after %v", d)
	}
	if slices.ContainsFunc(n.records(), func(r recordv1alpha1.AddressPortsSpec) bool { return r.Address == held }) {
		t.Errorf("on record is %+v", n.records())
	}
	n.gone(old)
}

// A NATGateway that is made anew with the same name and addresses is another one: the connections of the first one end at once, and
// nobody gets its ports before they waited.
func TestGatewayMadeAnew(t *testing.T) {
	n := dedicated(t)
	g := n.gateway("out", ovnv1alpha1.IPv4)
	h1 := n.cells["a"].hosts["h1"]
	m := n.up("tenant", "one", kindSubnet, "web", "a", "h1")
	id := m.endpoint()
	n.out(id, h1, true)
	had := n.records()[0]
	must(t, n.own.Delete(t.Context(), g))
	n.gone(g)
	again := gateway("out", "main")
	again.Spec.Type, again.Spec.Addresses = ovnv1alpha1.NATGatewayDedicated, g.Spec.Addresses
	n.create(again)
	eventually(n.world, "the address is that of the new one", func() error {
		for _, r := range n.records() {
			if r.Owner == string(again.UID) {
				return nil
			}
			if r.Owner != had.Owner {
				t.Fatalf("on record is %+v", r)
			}
		}
		return fmt.Errorf("%+v", n.records())
	})
	n.out(id, h1, true)
	n.ready(reasonAvailable, again)
	m.down()
	n.has(id, 0, 64)
	must(t, n.own.Delete(t.Context(), again))
	a := publicAddress("tenant", "out-0", "", "", "")
	must(t, n.own.Delete(t.Context(), a))
	n.gone(again, a)
}

// With all ports in use, a VM gets none, the status says so, and it gets some as soon as there are.
func TestNoPortsLeft(t *testing.T) {
	n := dedicated(t)
	n.stop()
	n.nat.StartPorts, n.nat.MaxPorts = 32768, 32768
	n.lead()
	g := n.gateway("out", ovnv1alpha1.IPv4)
	h1 := n.cells["a"].hosts["h1"]
	big := n.up("tenant", "big", kindSubnet, "web", "a", "h1")
	n.out(big.endpoint(), h1, true)
	// A part is better than nothing.
	var last *vm
	var all []*vm
	for i, size := range []int32{16384, 8192, 4096, 2048, 1024, 0} {
		last = n.up("tenant", fmt.Sprintf("vm%d", i), kindSubnet, "web", "a", "h1")
		all = append(all, last)
		if size > 0 {
			n.out(last.endpoint(), h1, true)
			n.has(last.endpoint(), size, 0)
		}
	}
	n.ready(reasonFull, g)
	// Who has nothing comes before who has some and needs more.
	h1.ports.Hungry(all[2].endpoint(), true)
	time.Sleep(time.Second)
	all[4].down()
	n.out(last.endpoint(), h1, true)
	n.has(last.endpoint(), 1024, 0)
	h1.ports.Hungry(all[2].endpoint(), false)
	another := n.up("tenant", "another", kindSubnet, "web", "a", "h1")
	n.ready(reasonFull, g)
	big.down()
	n.out(another.endpoint(), h1, true)
	n.ready(reasonAvailable, g)
}

// Each machine has a number of its own in the switch public, also one that is both. A number goes to somebody else only once nobody has the old one.
func TestNumbers(t *testing.T) {
	n := dedicated(t)
	h1, h2 := n.cells["a"].hosts["h1"].name, n.cells["a"].hosts["h2"].name
	of := func(name string) dataplanev1alpha1.TunnelHostSpec {
		th := &dataplanev1alpha1.TunnelHost{}
		_ = n.own.Get(t.Context(), client.ObjectKey{Name: name}, th)
		return th.Spec
	}
	numbers := func(name string, host, forwarder bool) (s dataplanev1alpha1.TunnelHostSpec) {
		t.Helper()
		eventually(n.world, name+" has its numbers", func() error {
			if s = of(name); (s.Number != 0) != host || (s.ForwarderNumber != 0) != forwarder || (s.Forwarder != "") != forwarder {
				return fmt.Errorf("%+v", s)
			}
			return porttest.Check(t.Context(), n.own)
		})
		return s
	}
	named := func(name string) *ovnv1alpha1.Forwarder {
		return &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	numbers(h1, true, false)
	was := numbers(h2, true, false)
	e1 := numbers("e1", false, true)
	both := named("both")
	both.Spec.Host = h2
	n.create(both)
	is := numbers(h2, true, true)
	if is.Number != was.Number || is.Forwarder != "both" || is.Address != was.Address {
		t.Errorf("it was %+v and is %+v", was, is)
	}
	if is.ForwarderMTU != DefaultMTU || e1.ForwarderMTU != DefaultMTU || was.ForwarderMTU != 0 {
		t.Errorf("a forwarder has no other way to learn the MTU: %+v, %+v and %+v", is, e1, was)
	}
	if of("both").Address != "" {
		t.Error("it has two TunnelHosts")
	}

	// One that is made anew at once is the same one.
	must(t, n.own.Delete(t.Context(), named("e1")))
	again := named("e1")
	again.Spec.Address = "192.0.2.1"
	n.create(again)
	time.Sleep(time.Second)
	if now := numbers("e1", false, true); now.ForwarderNumber != e1.ForwarderNumber {
		t.Errorf("it had %+v, and has %+v", e1, now)
	}
	// The host stays one, and only the other number goes back.
	began := time.Now()
	must(t, n.own.Delete(t.Context(), both))
	must(t, n.own.Delete(t.Context(), named("e2")))
	numbers(h2, true, false)
	n.gone(&dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: "e2"}})
	if d := time.Since(began); d < forwarderLeaves {
		t.Errorf("the hosts forget a forwarder after %v, and it passes packets on for 10 s", d)
	}
	n.gone(&recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: record.ClaimName(record.ScopePorts, fmt.Sprint(is.ForwarderNumber))}})
	// Of two at the same address, only one gets in.
	double := named("double")
	double.Spec.Address = "192.0.2.1"
	n.create(double)
	time.Sleep(time.Second)
	if of("double").Address != "" {
		t.Error("two machines have one address")
	}
	// A controller with another MTU tells all forwarders.
	n.stop()
	n.mtu = 1400
	n.lead()
	eventually(n.world, "the forwarder has the new MTU", func() error {
		if s := of("e1"); s.ForwarderMTU != 1400 {
			return fmt.Errorf("%+v", s)
		}
		return nil
	})
}

// A new host may get the address and the number of one that was deleted. A forwarder that never hears again sends there what is for the old one. That
// ends at the new host, which knows no such connection, and once it has ports of its own, all goes to whom it is for.
func TestNumberOfADeletedHost(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	a := n.cells["a"]
	eventually(n.world, "all others have their numbers", func() error { return n.numbered(6) })
	h3 := a.host("h3", "192.0.0.3")
	m := n.up("tenant", "one", kindSubnet, "web", "a", "h3")
	n.out(m.endpoint(), h3, true)
	tunnel := func(name string) dataplanev1alpha1.TunnelHostSpec {
		th := &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}}
		eventually(n.world, name+" has a number", func() error {
			if err := n.own.Get(t.Context(), client.ObjectKeyFromObject(th), th); err != nil || th.Spec.Number == 0 || len(th.Spec.DroppedFor) > 0 {
				return fmt.Errorf("%+v %w", th.Spec, err)
			}
			return nil
		})
		return th.Spec
	}
	old := tunnel(h3.name)
	eventually(n.world, "e2 knows it", func() error {
		if !n.net.Sends("e2", old.Address, old.Number) {
			return errors.New("it does not")
		}
		return nil
	})
	n.forwarders["e2"].cut.Store(true) // for good
	n.net.Late(time.Hour)              // somebody outside sends on and on
	time.Sleep(200 * time.Millisecond)
	h3.ports.Off()
	h3.silent.Store(true)
	m.fence(2)
	delete(m.runs, 2)
	m.start(3, "h2", runtimev1alpha1.GrantModeActive)
	eventually(n.world, "it runs elsewhere", func() error { return m.on(3) })
	a.leaves("h3")
	n.gone(&dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: h3.name}}, &recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: record.ClaimName(record.ScopePorts, fmt.Sprint(old.Number))}})
	n.lead() // a leader goes through all numbers before one comes again, and the next one begins after the newest that somebody has
	before := n.net.Unknown()
	h4 := a.host("h4", h3.address)
	if now := tunnel(h4.name); now.Address != old.Address || now.Number != old.Number {
		t.Fatalf("the new one has %+v, and the old one had %+v: this test is about nothing", now, old)
	}
	eventually(n.world, "what is for the old one ends at the new one", func() error {
		if n.net.Unknown() == before {
			return errors.New("nothing came")
		}
		return nil
	})
	n.net.Late(late) // else it could go on for longer than the ports wait
	n.out(n.up("tenant", "two", kindSubnet, "web", "a", "h4").endpoint(), h4, true)
	time.Sleep(portsWait)
	n.out(n.up("tenant", "three", kindSubnet, "web", "a", "h4").endpoint(), h4, true)
}

// numbered says whether so many machines have a number.
func (n *natWorld) numbered(want int) error {
	l := &dataplanev1alpha1.TunnelHostList{}
	must(n.world, n.own.List(n.Context(), l))
	c := 0
	for _, th := range l.Items {
		if th.Spec.Number+th.Spec.ForwarderNumber != 0 {
			c++
		}
	}
	if c != want {
		return fmt.Errorf("%d have one", c)
	}
	return nil
}

// Without a forwarder nobody gets out, and the user is told that it is not for them to repair.
func TestNoForwarder(t *testing.T) {
	n := dedicated(t)
	g := n.gateway("out", ovnv1alpha1.IPv4)
	n.ready(reasonAvailable, g)
	for name, f := range n.forwarders {
		must(t, n.own.Delete(t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}))
		eventually(n.world, name+" passes nothing on", func() error {
			if !f.Stopped() {
				return fmt.Errorf("%s still does", name)
			}
			return nil
		})
	}
	n.ready(reasonNoForwarder, g)
}

// back waits until a restored state gives ports out again, and returns how long that took from now on.
func (n *natWorld) back() time.Duration {
	n.Helper()
	began := time.Now()
	eventually(n.world, "ports are given out", func() error {
		l := &dataplanev1alpha1.HostPortsList{}
		must(n.world, n.own.List(n.Context(), l))
		if len(l.Items) < 4 {
			return fmt.Errorf("%d hosts", len(l.Items))
		}
		for _, s := range l.Items {
			if s.Spec.Restored {
				return fmt.Errorf("%s opens nothing", s.Name)
			}
		}
		return nil
	})
	return time.Since(began)
}

// After a restore, who has ports goes on with them. Nobody gets any before each forwarder has the new table. That takes no longer than
// they need for it.
func TestPortsAfterRestore(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	stays := n.up("tenant", "stays", kindSubnet, "web", "a", "h1").endpoint()
	n.out(stays, h1, true)
	held := h1.ports.Held()
	b := n.backup()
	// What happened after the backup: a new VM got ports, and nobody will know of that.
	after := n.up("tenant", "late", kindSubnet, "web", "a", "h2").endpoint()
	n.out(after, h2, true)
	end := h1.ports.Keeps(stays)
	n.restore(b)
	n.lead()
	n.served()
	if d := n.back(); d > tablesWait/2 {
		t.Errorf("although all forwarders are there, it took %v", d)
	}
	end(t)
	if now := h1.ports.Held(); !slices.Equal(now, held) {
		t.Errorf("it had %+v, and has %+v", held, now)
	}
	// The interface of the other one was made after the backup too. Its VM is without a network.
	eventually(n.world, "nothing is open that nobody knows of", func() error {
		if now := h2.ports.Held(); len(now) != 0 {
			return fmt.Errorf("%+v", now)
		}
		return porttest.Check(t.Context(), n.own)
	})
	n.net.Late(late) // an answer for the other one that comes later than this is the accepted case
	n.out(n.up("tenant", "next", kindSubnet, "web", "b", "h1").endpoint(), n.cells["b"].hosts["h1"], true)
}

// A forwarder that does not come back holds up everybody for a limited time, and says by a metric who it is. It costs the next leader the same time. Its host goes on, and
// with the new table nobody lets that out.
func TestForwarderWithTheOldTable(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	eventually(n.world, "all forwarders have said that they have a table", func() error { // else nobody would know of it
		all := &ovnv1alpha1.ForwarderList{}
		must(t, n.own.List(t.Context(), all))
		for _, f := range all.Items {
			if f.Status.Applied == nil {
				return fmt.Errorf("%s has none", f.Name)
			}
		}
		return nil
	})
	b := n.backup()
	n.forwarders["e2"].cut.Store(true)
	n.restore(b)
	n.lead()
	n.served()
	h := n.cells["a"].hosts["h1"]
	began := time.Now()
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	if v := testutil.ToFloat64(oldTable.WithLabelValues("e2")); v != 1 {
		t.Errorf("the metric says %v", v)
	}
	restored := func() bool {
		s := &dataplanev1alpha1.HostPorts{}
		must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h.name}, s))
		return s.Spec.Restored
	}
	time.Sleep(tablesWait/2 - time.Since(began))
	if !restored() {
		t.Error("a host may open what the backup gives it and it does not have, although a forwarder has the old table")
	}
	if all := n.pieces(id); len(all) > 0 {
		t.Fatalf("somebody has %+v although a forwarder has the old table", all)
	}
	n.out(id, h, true)
	if d := time.Since(began); d < tablesWait-3*time.Second || d > tablesWait+10*time.Second {
		t.Errorf("ports are given out after %v", d)
	}
	if restored() {
		t.Error("the host does not know that the wait is over")
	}
	// The next leader waits for it too, but not once it is deleted.
	n.lead()
	next := n.up("tenant", "two", kindSubnet, "web", "a", "h1").endpoint()
	time.Sleep(2 * time.Second)
	if all := n.pieces(next); len(all) > 0 {
		t.Fatalf("somebody has %+v although a forwarder has the old table", all)
	}
	must(t, n.own.Delete(t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "e2"}}))
	began = time.Now()
	n.out(next, h, true)
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("that took %v", d)
	}
	// And one that comes back learns that it is none any more.
	n.forwarders["e2"].cut.Store(false)
	eventually(n.world, "it passes nothing on", func() error {
		if !n.forwarders["e2"].Stopped() {
			return errors.New("it does")
		}
		return nil
	})
}

// With a new etcd there is no record at all: nobody waits for anything but the forwarders.
func TestPortsOfALostEtcd(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, n.cells["a"].hosts["h1"], true)
	n.net.Late(late)
	n.stop()
	e := n.etcd()
	n.down.Lock()
	_, err := e.Delete(t.Context(), "/registry/", clientv3.WithPrefix())
	n.down.Unlock()
	must(t, err)
	n.lead()
	n.served()
	for name, f := range n.forwarders {
		eventually(n.world, name+" passes nothing on", func() error {
			if !f.Stopped() {
				return errors.New("it does")
			}
			return nil
		})
	}
}

// A controller that is killed after each few writes leaves nothing half done, and gives no ports twice.
func TestPortsInManyLives(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	var all []*vm
	for i := range 4 {
		m := n.up("tenant", fmt.Sprintf("vm%d", i), kindSubnet, "web", "a", []string{"h1", "h2"}[i%2])
		n.out(m.endpoint(), []*agent{h1, h2}[i%2], true)
		all = append(all, m)
	}
	n.stop()
	h1.ports.Hungry(all[0].endpoint(), true)
	h2.ports.Hungry(all[1].endpoint(), true)
	h1.ports.Off()
	h1.ports.On()
	for i := int64(0); i < 30 && n.life(1+i%3); i++ {
		must(t, porttest.Check(t.Context(), n.own))
	}
	h1.ports.Hungry(all[0].endpoint(), false)
	h2.ports.Hungry(all[1].endpoint(), false)
	n.lead()
	for i, m := range all {
		n.out(m.endpoint(), []*agent{h1, h2}[i%2], true)
	}
	for _, m := range all {
		m.down()
	}
	eventually(n.world, "all ports are free again", func() error {
		for _, r := range n.records() {
			if len(r.Pieces) > 0 {
				return fmt.Errorf("%+v", r)
			}
		}
		return nil
	})
}

// One that leads no more and does not know it yet gives nobody what another one took back, neither on record nor to the host, and takes nothing from a
// host that another one gave.
func TestTwoLeaders(t *testing.T) {
	n := dedicated(t)
	n.stop()
	own, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
	must(t, err)
	must(t, client.IgnoreNotFound(own.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: at(DefaultNamespace, LeaderElectionID)})))
	n.elect = true
	n.lead()
	n.gateway("out", ovnv1alpha1.IPv4)
	h1 := n.cells["a"].hosts["h1"]
	old := &network{c: own, live: own, central: n.central, log: slog.New(slog.DiscardHandler), book: newBook(own, own), tables: &tables{over: true}, ports: n.nat,
		lease: client.ObjectKey{Namespace: DefaultNamespace, Name: LeaderElectionID}, identity: "old"}
	must(t, old.book.load(t.Context()))
	m := n.up("tenant", "one", kindSubnet, "web", "a", "h1")
	id := m.endpoint()
	n.out(id, h1, true)
	// Its HostPorts are the new ones already, and its record is not.
	if err := old.reconcileHostPorts(t.Context(), h1.name); err == nil || err.Error() != "another controller leads" {
		t.Errorf("it takes from the host what another one gave: %v", err)
	}
	n.out(id, h1, true)
	must(t, old.book.load(t.Context()))
	m.down()
	n.has(id, 0, 0)
	eventually(n.world, "the host has nothing", func() error {
		s := &dataplanev1alpha1.HostPorts{}
		must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, s))
		if len(s.Spec.Pieces) > 0 {
			return fmt.Errorf("%+v", s.Spec)
		}
		return nil
	})
	if all, _ := old.book.at(h1.name, nil); len(all) != 1 {
		t.Fatal("it knows already")
	}
	if err := old.reconcileHostPorts(t.Context(), h1.name); err == nil || err.Error() != "another controller leads" {
		t.Errorf("it gives the host what it had: %v", err)
	}
	s := &dataplanev1alpha1.HostPorts{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, s))
	if len(s.Spec.Pieces) > 0 {
		t.Errorf("the host has %+v", s.Spec.Pieces)
	}
	// What it says of an address may be of somebody else by now.
	old.served.Store(true)
	if _, err := old.reconcilePorts(t.Context(), client.ObjectKey{Namespace: "tenant", Name: "out"}); err == nil || err.Error() != "another controller leads" {
		t.Errorf("it sees to the addresses of a NATGateway: %v", err)
	}
	// On record, each write is on the version that it knows.
	must(t, old.book.load(t.Context()))
	mine := old.book.about(objectKey(kindGateway, client.ObjectKey{Namespace: "tenant", Name: "out"}))[0].DeepCopy()
	two := n.up("tenant", "two", kindSubnet, "web", "a", "h1").endpoint()
	n.out(two, h1, true)
	add(&mine.Spec, nat.Block{Address: netip.MustParseAddr(mine.Spec.Address), First: firstPiecePort, Last: firstPiecePort + 63}, h1.name, "x")
	if err := old.book.put(t.Context(), mine); !errors.Is(err, errNotYet) {
		t.Errorf("two have the same ports: %v", err)
	}
}

// The rest of a piece that was cut is made of pieces of the right form, each with a number of its own.
func TestCut(t *testing.T) {
	s := recordv1alpha1.AddressPortsSpec{Given: 7, Pieces: []recordv1alpha1.AddressPiece{
		{First: 2048, Ports: 2048, Giving: 3, Host: "a.h1", Endpoint: "x", Waits: true}, {First: 4096, Ports: 64, Giving: 7, Host: "a.h1", Endpoint: "y"}}}
	add(&s, nat.Block{Address: netip.MustParseAddr("198.51.100.1"), First: 2048 + 256, Last: 2048 + 256 + 127}, "a.h1", "x")
	sum, givings := int32(0), sets.New[int64]()
	for _, x := range s.Pieces {
		if x.First%x.Ports != 0 || x.Ports&(x.Ports-1) != 0 || givings.Has(x.Giving) || x.Giving > s.Given {
			t.Errorf("%+v", x)
		}
		givings.Insert(x.Giving)
		if x.Endpoint == "x" {
			sum += x.Ports
			if x.Waits != (x.First != 2048+256) {
				t.Errorf("%+v", x)
			}
		}
	}
	if sum != 2048 || !givings.Has(7) || givings.Has(3) {
		t.Errorf("%+v", s.Pieces)
	}
}

// What another leader wrote just before its end is found with the next write, and then the hosts hear of it.
func TestWroteBeforeItsEnd(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4)
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	one := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(one, h1, true)
	l := &recordv1alpha1.AddressPortsList{}
	must(t, n.own.List(t.Context(), l))
	add(&l.Items[0].Spec, nat.Block{Address: netip.MustParseAddr(l.Items[0].Spec.Address), First: 2048, Last: 2048 + 63}, h1.name, one)
	must(t, n.own.Update(t.Context(), &l.Items[0]))
	n.out(n.up("tenant", "two", kindSubnet, "web", "a", "h2").endpoint(), h2, true)
	eventually(n.world, "the host has both pieces", func() error {
		s := &dataplanev1alpha1.HostPorts{}
		if err := n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, s); err != nil || len(s.Spec.Pieces) != 2 {
			return fmt.Errorf("%+v %w", s.Spec.Pieces, err)
		}
		return nil
	})
}

// behind is a cache that did not hear of the newest Forwarder. Nil: it knows none.
type behind struct {
	client.Client
	has *ovnv1alpha1.Forwarder
}

func (b behind) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	f, is := o.(*ovnv1alpha1.Forwarder)
	if !is {
		return b.Client.Get(ctx, key, o, opts...)
	}
	if b.has == nil {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "forwarders"}, key.Name)
	}
	b.has.DeepCopyInto(f)
	return nil
}

func (b behind) List(ctx context.Context, l client.ObjectList, _ ...client.ListOption) error {
	if err := b.Client.List(ctx, l); err != nil {
		return err
	}
	if all, is := l.(*dataplanev1alpha1.TunnelHostList); is {
		all.Items = slices.DeleteFunc(all.Items, func(th dataplanev1alpha1.TunnelHost) bool { return th.Spec.Forwarder != "e1" })
	}
	return nil
}

// One that leads no more goes by a Forwarder that was deleted, and another leader has the new one of that name on the network.
func TestOldForwarder(t *testing.T) {
	n := dedicated(t)
	h2 := n.cells["a"].hosts["h2"].name
	spec := func(name string) dataplanev1alpha1.TunnelHostSpec {
		th := &dataplanev1alpha1.TunnelHost{}
		must(t, client.IgnoreNotFound(n.own.Get(t.Context(), client.ObjectKey{Name: name}, th)))
		return th.Spec
	}
	eventually(n.world, "all are on the network", func() error {
		if spec("e1").Forwarder == "" || spec(h2).Number == 0 {
			return fmt.Errorf("%+v and %+v", spec("e1"), spec(h2))
		}
		return nil
	})
	n.stop() // so that nobody repairs it
	e1, host := spec("e1"), spec(h2)
	at := &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "e1", UID: "before"}, Spec: ovnv1alpha1.ForwarderSpec{Host: h2}}
	own, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
	must(t, err)
	now := &ovnv1alpha1.Forwarder{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: "e1"}, now))
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: DefaultNamespace, Name: "of-" + LeaderElectionID}, Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("new")}}
	must(t, own.Create(t.Context(), lease))
	t.Cleanup(func() { _ = own.Delete(context.Background(), lease); oldTable.DeleteLabelValues("e1") })
	for what, has := range map[string]*ovnv1alpha1.Forwarder{"it was deleted": nil, "it was at a host": at, "the MTU was another one": now} {
		c := behind{Client: own, has: has}
		backend, err := fabric.New(fabric.Config{Client: own, Live: own, CellName: func(string) (string, bool) { return "", false }})
		must(t, err)
		old := &network{c: c, live: own, backend: backend, tables: &tables{over: true, old: sets.New[string]()}, mtu: 1300, log: slog.New(slog.DiscardHandler),
			lease: client.ObjectKeyFromObject(lease), identity: "old"}
		old.claims = claims.New(claims.Config{Client: own, Live: own, Used: old.claimUsed})
		old.leaving.Store("e1", time.Now().Add(-time.Hour))
		if _, err := old.reconcileForwarder(t.Context(), "e1"); err == nil || err.Error() != "another controller leads" {
			t.Errorf("%s: %v", what, err)
		}
		if a, b := spec("e1"), spec(h2); !equality.Semantic.DeepEqual(a, e1) || !equality.Semantic.DeepEqual(b, host) {
			t.Errorf("%s: %+v and %+v, and it was %+v and %+v", what, a, b, e1, host)
		}
	}
}
