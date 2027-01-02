// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
)

// The tests of public addresses of single interfaces, in the world of dedicated NAT.

// reserve makes public addresses of IPv4.
func (n *natWorld) reserve(names ...string) {
	n.Helper()
	for _, name := range names {
		n.create(publicAddress("tenant", name, "wan", "", ovnv1alpha1.IPv4))
	}
}

// interfaceWith makes an interface in the Subnet web, or in another one, with public addresses.
func (n *natWorld) interfaceWith(name, subnet string, public ...string) *ovnv1alpha1.NetworkInterface {
	n.Helper()
	i := nic("tenant", name, subnet)
	i.Spec.PublicAddresses = public
	n.create(i)
	return i
}

// names has an interface name other public addresses.
func (n *natWorld) names(i *ovnv1alpha1.NetworkInterface, public ...string) {
	n.Helper()
	eventually(n.world, "it is changed", func() error {
		if err := n.own.Get(n.Context(), client.ObjectKeyFromObject(i), i); err != nil {
			return err
		}
		i.Spec.PublicAddresses = public
		return n.own.Update(n.Context(), i)
	})
}

// runs starts a VM with an interface, and returns the name of its Endpoint too.
func (n *natWorld) runs(name, host string) (*vm, types.UID) {
	n.Helper()
	m := n.up("tenant", name, kindInterface, name, "a", host)
	return m, m.endpoint()
}

// reached waits until an address leads to a VM by each forwarder that hears, or to nobody.
func (n *natWorld) reached(address string, vm types.UID) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("%s leads to %q", address, vm), func() error {
		for name, f := range n.forwarders {
			if is := n.net.Reaches(name, address); !f.cut.Load() && is != vm {
				return fmt.Errorf("by %s it leads to %q, and on record is %+v", name, is, n.records())
			}
		}
		return nil
	})
}

// says waits until the condition PublicAddresses has a reason, and words in its message.
func (n *natWorld) says(i *ovnv1alpha1.NetworkInterface, reason string, words ...string) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("%s says %s", i.Name, reason), func() error {
		if err := n.own.Get(n.Context(), client.ObjectKeyFromObject(i), i); err != nil {
			return err
		}
		c := meta.FindStatusCondition(i.Status.Conditions, ovnv1alpha1.ConditionPublicAddresses)
		if reason == "" && c == nil {
			return nil
		}
		if c == nil || c.Reason != reason || (c.Status == metav1.ConditionTrue) != (reason == reasonAvailable) {
			return fmt.Errorf("it says %+v", c)
		}
		for _, w := range words {
			if !strings.Contains(c.Message, w) {
				return fmt.Errorf("it says %q, without %q", c.Message, w)
			}
		}
		return nil
	})
}

// state is what the HostPorts of a host says of an address, or empty.
func (n *natWorld) state(h *agent, address string) dataplanev1alpha1.PieceState {
	n.Helper()
	s := &dataplanev1alpha1.HostPorts{}
	must(n.world, client.IgnoreNotFound(n.own.Get(n.Context(), client.ObjectKey{Name: h.name}, s)))
	for _, x := range s.Spec.Pieces {
		if x.Address == address {
			return x.State
		}
	}
	return ""
}

func (n *natWorld) is(h *agent, address string, want dataplanev1alpha1.PieceState) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("%s is %q at %s", address, want, h.name), func() error {
		if s := n.state(h, address); s != want {
			return fmt.Errorf("it is %q, and on record is %+v", s, n.records())
		}
		return nil
	})
}

// holders are who has a piece of an address, as <host>/<endpoint>, and with a ! if it waits.
func (n *natWorld) holders(address string) (all []string) {
	n.Helper()
	for _, r := range n.records() {
		for _, x := range r.Pieces {
			if r.Address == address {
				all = append(all, x.Host+"/"+string(x.Endpoint)+map[bool]string{true: "!"}[x.Waits])
			}
		}
	}
	return all
}

func (n *natWorld) held(address string, want ...string) {
	n.Helper()
	slices.Sort(want)
	eventually(n.world, fmt.Sprintf("%v have %s", want, address), func() error {
		if now := n.holders(address); !slices.Equal(slices.Sorted(slices.Values(now)), want) {
			return fmt.Errorf("%v have it", now)
		}
		return nil
	})
}

// An address is added while the VM runs, and taken away. Meanwhile the ports of the NATGateway rest, go back once empty, and no others are given.
func TestOwnAddress(t *testing.T) {
	n := dedicated(t)
	n.gateway("out", ovnv1alpha1.IPv4, ovnv1alpha1.IPv6)
	n.reserve("web-v4")
	h1 := n.cells["a"].hosts["h1"]
	i := n.interfaceWith("web", "web")
	_, id := n.runs("web", "h1")
	n.out(id, h1, true)
	n.out(id, h1, false)
	n.says(i, "")
	shared := h1.ports.Held()
	a := n.address("web-v4")

	n.names(i, "web-v4")
	n.reached(a, id)
	n.is(h1, a, dataplanev1alpha1.PieceOpen)
	n.says(i, reasonAvailable)
	for _, x := range shared {
		want := dataplanev1alpha1.PieceResting
		if !is4(x.Address) { // it has no own address of that family
			want = dataplanev1alpha1.PieceOpen
		}
		n.is(h1, x.Address, want)
	}
	if v := testutil.ToFloat64(publicGauge.WithLabelValues("open")); v != 1 {
		t.Errorf("%v are open by the metric", v)
	}
	r := n.records()[slices.IndexFunc(n.records(), func(r recordv1alpha1.AddressPortsSpec) bool { return r.Address == a })]
	v := vpc("tenant", "main")
	must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	if r.Owner != string(v.Status.ID) || r.Object != "VPC/tenant/main" || len(r.Pieces) != 1 || r.Pieces[0].First != 0 || r.Pieces[0].Ports != dataplane.AllPorts {
		t.Errorf("on record is %+v", r)
	}
	// The host gives the others back once they are empty, and gets none for them.
	h1.ports.Empty(id)
	n.has(id, dataplane.AllPorts+64, 64)
	n.has(id, dataplane.AllPorts+64, 0)
	n.out(id, h1, true)

	// It ends at once, and the VM gets ports again.
	n.names(i)
	n.reached(a, "")
	n.has(id, 128, dataplane.AllPorts)
	n.out(id, h1, true)
	n.says(i, "")
	eventually(n.world, "nobody uses it", func() error {
		x := publicAddress("tenant", "web-v4", "", "", "")
		must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(x), x))
		if x.Status.UsedBy != nil {
			return fmt.Errorf("%+v", x.Status.UsedBy)
		}
		return nil
	})
	n.held(a)
	if v := testutil.ToFloat64(publicGauge.WithLabelValues("open")); v != 0 {
		t.Errorf("%v are open by the metric", v)
	}
}

// The target of a live move has the address before the switch, and nothing is sent there. At the switch it is open there, and closed at the source. If the
// move fails, nothing happened at the source.
func TestOwnAddressMoves(t *testing.T) {
	n := dedicated(t)
	n.reserve("web-v4")
	a, h1, h2 := n.address("web-v4"), n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	i := n.interfaceWith("web", "web", "web-v4")
	m, id := n.runs("web", "h1")
	n.reached(a, id)
	had := n.pieces(id)[0]

	m.start(3, "h2", target)
	n.is(h2, a, dataplanev1alpha1.PieceResting)
	m.stop(3)
	n.held(a, h1.name+"/"+string(id), h2.name+"/"+string(id)+"!")
	if now := n.pieces(id)[0]; now != had || n.state(h1, a) != dataplanev1alpha1.PieceOpen {
		t.Errorf("the source had %+v, and has %+v, which is %s", had, now, n.state(h1, a))
	}

	end := h1.ports.Keeps(id)
	m.start(4, "h2", target)
	n.is(h2, a, dataplanev1alpha1.PieceResting)
	eventually(t, "the target is on record", func() error { return m.committed(4) })
	time.Sleep(300 * time.Millisecond)
	n.reached(a, id)
	n.is(h1, a, dataplanev1alpha1.PieceOpen)
	end(t)
	n.says(i, reasonAvailable)
	// The target may hear Open only once the switch is stored: before, its agent would not let the VM in yet.
	switched := atomic.Bool{}
	atH1 := func() bool {
		e := &dataplanev1alpha1.Endpoint{}
		return n.own.Get(t.Context(), client.ObjectKey{Name: string(id)}, e) == nil && e.Spec.Place != nil && e.Spec.Place.Host == h1.name
	}
	late := func(_ int64, r *http.Request) error {
		if strings.Contains(r.URL.Path, "/endpoints/") && atH1() {
			time.Sleep(300 * time.Millisecond)
			if open := n.state(h2, a) == dataplanev1alpha1.PieceOpen; open && atH1() {
				t.Error("the target was told Open before the switch was stored")
			}
			switched.Store(true)
		}
		return nil
	}
	n.write.Store(&late)
	m.promote(4)
	n.is(h2, a, dataplanev1alpha1.PieceOpen)
	eventually(t, "the switch is written", func() error {
		if !switched.Load() {
			return errors.New("it is not")
		}
		return nil
	})
	n.write.Store(nil)
	eventually(t, "it is on the network at h2", func() error { return m.on(4) })
	n.reached(a, id)
	n.out(id, h2, true)
	n.held(a, h1.name+"/"+string(id)+"!", h2.name+"/"+string(id))
	n.says(i, reasonAvailable)
	m.stop(2)

	// The VM is off, and the address stays with its interface.
	m.stop(4)
	n.reached(a, "")
	n.says(i, reasonNotOpen, "no VM is on the network")
	n.held(a) // and after the wait nothing is on record
	m.start(5, "h1", active)
	n.reached(a, id)
}

// A new leader knows nothing of a live move, but tells no host that the address is open at the target.
func TestOwnAddressMovesWithANewLeader(t *testing.T) {
	n := dedicated(t)
	n.reserve("web-v4")
	a, h2 := n.address("web-v4"), n.cells["a"].hosts["h2"]
	n.interfaceWith("web", "web", "web-v4")
	m, id := n.runs("web", "h1")
	n.reached(a, id)
	m.start(3, "h2", target)
	n.is(h2, a, dataplanev1alpha1.PieceResting)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	n.stop()
	b := newBook(n.own, n.own)
	must(t, b.load(t.Context()))
	s := &dataplanev1alpha1.HostPorts{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h2.name}, s))
	if all, known := b.at(h2.name, s.Spec.Pieces); !known || len(all) != 1 || all[0].State != dataplanev1alpha1.PieceResting {
		t.Errorf("before it looked, it says %+v", all)
	}
	if _, known := b.at(h2.name, nil); known {
		t.Error("it knows the state of a piece without a look")
	}
	n.lead()
	time.Sleep(time.Second)
	n.reached(a, id)
	n.is(h2, a, dataplanev1alpha1.PieceResting)
	m.promote(3)
	n.is(h2, a, dataplanev1alpha1.PieceOpen)
	n.reached(a, id)
}

// The address follows its VM away from a host that is cut off, which still has it. So it does to another VM of the VPC, but not before the host is cut off.
func TestOwnAddressOfALostHost(t *testing.T) {
	n := dedicated(t)
	n.reserve("web-v4", "db-v4")
	a, b, h1, h2 := n.address("web-v4"), n.address("db-v4"), n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	web, db, spare := n.interfaceWith("web", "web", "web-v4"), n.interfaceWith("db", "web", "db-v4"), n.interfaceWith("spare", "web")
	m, id := n.runs("web", "h1")
	_, dbID := n.runs("db", "h1")
	_, spareID := n.runs("spare", "h2")
	n.net.Together("main", id, dbID, spareID)
	n.reached(a, id)
	n.reached(b, dbID)

	// The owner gives the address of db to spare, and the host says nothing. Nobody knows whether it is closed.
	h1.silent.Store(true)
	time.Sleep(200 * time.Millisecond) // its last look is over
	n.names(db)
	n.names(spare, "db-v4")
	n.says(spare, reasonWaiting, "another VM had it", h1.name)
	time.Sleep(portsWait + time.Second)
	n.held(b, h1.name+"/"+string(dbID))
	if v := testutil.ToFloat64(publicGauge.WithLabelValues("waiting")); v != 1 {
		t.Errorf("%v wait by the metric", v)
	}

	// Now it is cut off, for web.
	m.fence(2)
	n.held(b, h1.name+"/"+string(dbID), h2.name+"/"+string(spareID))
	n.reached(b, spareID)
	n.says(spare, reasonAvailable)
	delete(m.runs, 2)
	m.start(3, "h2", active)
	n.held(a, h1.name+"/"+string(id), h2.name+"/"+string(id))
	n.reached(a, id)
	n.says(web, reasonAvailable)

	// It is back, and closes what it had.
	h1.silent.Store(false)
	n.held(b, h1.name+"/"+string(dbID)+"!", h2.name+"/"+string(spareID))
	n.held(a, h2.name+"/"+string(id))
	n.reached(a, id)
	n.reached(b, spareID)
}

// Nobody gets an address on the host that is cut off with it. And who belongs to another VPC gets it from no host: the record is of the VPC.
func TestWhoGetsAnOwnAddress(t *testing.T) {
	n := dedicated(t)
	n.reserve("web-v4")
	a, h1, h2 := n.address("web-v4"), n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	n.interfaceWith("web", "web", "web-v4")
	_, id := n.runs("web", "h1")
	n.reached(a, id)
	n.stop()
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, &dataplanev1alpha1.TunnelHost{}))
	vpcOf := types.UID(n.records()[0].Owner)
	gives := func(u *own) []string {
		t.Helper()
		nw := &network{c: n.own, live: n.own, central: n.central, book: newBook(n.own, n.own), tables: &tables{over: true}, ports: n.nat}
		must(t, nw.book.load(t.Context()))
		p := &pass{n: nw, whole: a, user: u, gone: map[string]bool{}, now: time.Now()}
		_, err := p.readHosts(t.Context())
		must(t, err)
		must(t, p.giveOwn(t.Context()))
		return n.holders(a)
	}
	user := func(endpoint, vpc types.UID, host string) *own {
		return &own{endpoint: endpoint, owner: vpc, object: "VPC/tenant/main", place: host, hosts: sets.New(host)}
	}
	had := h1.name + "/" + string(id)
	if all := gives(user("next", vpcOf, h2.name)); !slices.Equal(all, []string{had}) {
		t.Errorf("another VM has it, and the host neither closed it nor is cut off: %v", all)
	}
	th := &dataplanev1alpha1.TunnelHost{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, th))
	th.Spec.DroppedFor = []string{"some run"}
	must(t, n.own.Update(t.Context(), th))
	if all := gives(user("next", vpcOf, h1.name)); !slices.Equal(all, []string{had}) {
		t.Errorf("another VM has it on the host that is cut off with it: %v", all)
	}
	if all := gives(user("next", "another VPC", h2.name)); !slices.Equal(all, []string{had}) {
		t.Errorf("a VM of another VPC has it: %v", all)
	}
	if all := gives(user("next", vpcOf, h2.name)); !slices.Equal(all, []string{had, h2.name + "/next"}) {
		t.Errorf("another VM of the VPC does not have it: %v", all)
	}
	// And one that is known as a third one, while the first host is back and did not close it yet.
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, th))
	th.Spec.DroppedFor = nil
	must(t, n.own.Update(t.Context(), th))
	h3 := n.cells["b"].hosts["h1"].name
	if all := gives(user("third", vpcOf, h3)); len(all) != 2 {
		t.Errorf("a third VM has it, although the host of the first one is there: %v", all)
	}
	if all := gives(user("next", vpcOf, h3)); len(all) != 3 {
		t.Errorf("its own VM does not get it on another host: %v", all)
	}

	// Who had it last is also who closed it already.
	change := func(how func(*recordv1alpha1.AddressPortsSpec)) {
		t.Helper()
		r := &recordv1alpha1.AddressPorts{}
		must(t, n.own.Get(t.Context(), client.ObjectKey{Name: a}, r))
		how(&r.Spec)
		must(t, n.own.Update(t.Context(), r))
	}
	closed := func(r *recordv1alpha1.AddressPortsSpec) {
		for k := range r.Pieces {
			r.Pieces[k].Waits = r.Pieces[k].Waits || r.Pieces[k].Endpoint != id
		}
	}
	change(closed)
	change(func(r *recordv1alpha1.AddressPortsSpec) {
		r.Pieces = slices.DeleteFunc(r.Pieces, func(x recordv1alpha1.AddressPiece) bool { return x.Host == h3 })
	})
	if all := gives(user("next", vpcOf, h3)); len(all) != 3 {
		t.Errorf("it had it last, and does not get it on another host: %v", all)
	}

	// What the cache has is not enough to give or to take away.
	change(closed)
	change(func(r *recordv1alpha1.AddressPortsSpec) {
		r.Pieces = slices.DeleteFunc(r.Pieces, func(x recordv1alpha1.AddressPiece) bool { return x.Endpoint != id })
	})
	nw := &network{c: stale{n.own}, live: n.own, central: n.central, book: newBook(n.own, n.own), tables: &tables{over: true}, ports: n.nat}
	must(t, nw.book.load(t.Context()))
	p := &pass{n: nw, whole: a, user: user("next", vpcOf, h2.name), gone: map[string]bool{}, now: time.Now()}
	_, err := p.readHosts(t.Context())
	must(t, err)
	must(t, p.giveOwn(t.Context()))
	if all := n.holders(a); !slices.Equal(all, []string{had}) {
		t.Errorf("another VM has it, and only the cache says that the host is cut off: %v", all)
	}
	if p.user, err = nw.ownerOf(t.Context(), nw.c, a); err != nil || p.user == nil || len(p.user.hosts) > 0 {
		t.Fatalf("the cache does not say that the VM is off: %+v %v", p.user, err)
	}
	must(t, p.takeBack(t.Context()))
	if e := nw.book.one(a)[0]; len(e.closing) > 0 {
		t.Errorf("its host has to close it, and only the cache says that the VM is not there: %v", e.closing)
	}
}

// stale is a cache that is not right: all hosts are cut off, and all VMs are off.
type stale struct{ client.Client }

func (s stale) Get(ctx context.Context, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
	err := s.Client.Get(ctx, key, o, opts...)
	switch o := o.(type) {
	case *dataplanev1alpha1.TunnelHost:
		o.Spec.DroppedFor = []string{"some run"}
	case *dataplanev1alpha1.Endpoint:
		o.Spec.Place = nil
	case *recordv1alpha1.InterfaceRecord:
		o.Spec.Runs = nil
	}
	return err
}

// Inside the VPC it goes on at once. To another VPC and to a NATGateway it goes only after each host that had it closed it, also for
// a VM of before, and the wait.
func TestOwnAddressGoesOn(t *testing.T) {
	n := dedicated(t)
	v, s := vpc("tenant", "far"), subnet("tenant", "far", "far", "10.0.0.0/24", "")
	n.create(v, s)
	n.ready(reasonAvailable, v, s)
	n.reserve("web-v4")
	a, h1, h2 := n.address("web-v4"), n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	one := n.interfaceWith("one", "web", "web-v4")
	n.says(one, reasonNotOpen) // it has the address: of two that name one, it is for the one that the controller looks at first
	two, far := n.interfaceWith("two", "web", "web-v4"), n.interfaceWith("far", "far")
	m, oneID := n.runs("one", "h1")
	n.reached(a, oneID)
	_, twoID := n.runs("two", "h2")
	_, farID := n.runs("far", "h2")
	n.net.Together("main", oneID, twoID)
	n.says(two, reasonInUse, "the NetworkInterface one has it")
	n.held(a, h1.name+"/"+string(oneID))

	began := time.Now()
	n.names(one)
	n.reached(a, twoID)
	if d := time.Since(began); d > portsWait/2 {
		t.Errorf("a VM of the same VPC has it after %v", d)
	}
	n.says(two, reasonAvailable)
	// And back, and a host that had it goes silent, is cut off, and the next one has it.
	n.names(one, "web-v4")
	n.names(two)
	n.reached(a, oneID)
	h1.silent.Store(true)
	time.Sleep(200 * time.Millisecond)
	m.fence(2)
	n.names(one)
	n.names(two, "web-v4")
	n.reached(a, twoID)

	// Somebody of another VPC waits for the last VM and the one before.
	n.names(two)
	n.names(far, "web-v4")
	n.says(far, reasonWaiting, "another VPC", h1.name)
	time.Sleep(portsWait + 2*time.Second)
	n.held(a, h1.name+"/"+string(oneID))
	began = time.Now()
	h1.silent.Store(false)
	n.says(far, reasonWaiting, "It is free at 2")
	n.reached(a, farID)
	if d := time.Since(began); d < portsWait {
		t.Errorf("another VPC has it after %v", d)
	}
	n.held(a, h2.name+"/"+string(farID))

	// A NATGateway waits too, and only with this address.
	n.reserve("other")
	n.names(far)
	g := gateway("out", "main")
	g.Spec.Type, g.Spec.Addresses = ovnv1alpha1.NATGatewayDedicated, []string{"web-v4", "other"}
	began = time.Now()
	n.create(g)
	n.out(twoID, h2, true)
	if n.holders(a)[0] != h2.name+"/"+string(farID)+"!" {
		t.Errorf("it got out only once %v have it", n.holders(a))
	}
	n.ready(reasonAvailable, g)
	if d := time.Since(began); d < portsWait/2 {
		t.Errorf("the NATGateway has it after %v", d)
	}
}

// Whatever of it is deleted, the address goes back to the pool once its host closed it, and the wait is over.
func TestOwnAddressEnds(t *testing.T) {
	n := dedicated(t)
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	// next has another customer wish for just that address, and waits until they have it.
	next := func(a string) {
		t.Helper()
		x := publicAddress("other", "next", "wan", a, ovnv1alpha1.IPv4)
		n.create(x)
		n.ready(reasonAvailable, x)
		must(t, n.own.Delete(t.Context(), x))
		n.gone(x)
	}
	start := func() (*ovnv1alpha1.NetworkInterface, *ovnv1alpha1.IPAddress, *vm, types.UID, string) {
		t.Helper()
		n.reserve("web-v4")
		i := n.interfaceWith("web", "web", "web-v4")
		m, id := n.runs("web", "h1")
		a := n.address("web-v4")
		n.reached(a, id)
		return i, publicAddress("tenant", "web-v4", "", "", ""), m, id, a
	}

	// The IPAddress: it stays while the interface names it.
	i, x, m, id, a := start()
	must(t, n.own.Delete(t.Context(), x))
	n.ready(reasonDeleting, x)
	time.Sleep(500 * time.Millisecond)
	n.reached(a, id)
	n.names(i)
	began := time.Now()
	n.gone(x)
	n.reached(a, "")
	next(a)
	if d := time.Since(began); d < portsWait {
		t.Errorf("somebody else has it after %v", d)
	}

	// The interface: it stays while the VM uses it, and keeps the address.
	n.reserve("web-v4")
	a = n.address("web-v4")
	n.names(i, "web-v4")
	n.reached(a, id)
	must(t, n.own.Delete(t.Context(), i))
	n.ready(reasonDeleting, i)
	time.Sleep(500 * time.Millisecond)
	n.reached(a, id)
	m.down()
	n.gone(i)
	must(t, n.own.Delete(t.Context(), x))
	n.gone(x)
	next(a)

	// The host: it is off, and the address follows its VM, without a word of it. For others it waits.
	_, x, m, id, a = start()
	h1.ports.Off()
	n.cells["a"].leaves("h1")
	m.fence(2)
	m.stop(2)
	m.start(3, "h2", active)
	n.reached(a, id)
	n.held(a, h1.name+"/"+string(id)+"!", h2.name+"/"+string(id))
	n.held(a, h2.name+"/"+string(id))

	// All at once, with the VPC.
	m.down()
	must(t, n.own.Delete(t.Context(), x))
	n.nothingBut(vpc("tenant", "main"), subnet("tenant", "web", "", "", ""), pool("wan"), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "e1"}}, &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "e2"}})
}

// What a customer writes wrong holds up that address alone: the VM gets its network, and the condition says why.
func TestOwnAddressIsWrong(t *testing.T) {
	n := dedicated(t)
	n.reserve("other", "late-b")
	inside := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "inside"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Family: ovnv1alpha1.IPv4}}
	n.create(inside, publicAddress("tenant", "nowhere", "no-such-pool", "", ovnv1alpha1.IPv4), publicAddress("tenant", "six", "wan", "", ovnv1alpha1.IPv6))
	n.says(n.interfaceWith("user", "web", "other"), reasonNotOpen)
	h1 := n.cells["a"].hosts["h1"]
	for _, c := range []struct {
		name, reason, word string
		public             []string
	}{
		{"no", reasonMissing, "nothing: there is no such IPAddress", []string{"nothing"}},
		{"pool", reasonNotReady, "nowhere: ", []string{"nowhere"}},
		{"private", reasonNotPublic, "inside: ", []string{"inside"}},
		{"taken", reasonInUse, "other: the NetworkInterface user has it", []string{"other"}},
		{"half", reasonMissing, "nothing: ", []string{"nothing", "six"}}, // and the other one works
	} {
		i := n.interfaceWith(c.name, "web", c.public...)
		_, id := n.runs(c.name, "h1")
		n.says(i, c.reason, c.word)
		n.ready(reasonAvailable, i)
		if c.name == "half" {
			n.out(id, h1, false)
		}
	}
	// Two of one family: the first one was not there when the server looked.
	i := n.interfaceWith("late", "web", "late-a", "late-b")
	_, id := n.runs("late", "h2")
	a, b := publicAddress("tenant", "late-a", "wan", "", ovnv1alpha1.IPv4), n.address("late-b")
	n.reached(b, id)
	n.says(i, reasonMissing, "late-a")
	n.create(a)
	n.reached(n.address("late-a"), id)
	n.says(i, reasonSameFamily, "late-b: it is IPv4 as late-a")
	n.reached(b, "")
	eventually(n.world, "the second one is free", func() error {
		x := publicAddress("tenant", "late-b", "", "", "")
		must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(x), x))
		if x.Status.UsedBy != nil {
			return fmt.Errorf("%+v", x.Status)
		}
		return nil
	})
	for name := range n.forwarders {
		must(t, n.own.Delete(t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	n.names(i, "late-a")
	n.says(i, reasonNoForwarder)
}

// A host that does not take it is named, and since when.
func TestOwnAddressIsNotOpen(t *testing.T) {
	n := dedicated(t)
	n.reserve("web-v4")
	i := n.interfaceWith("web", "web")
	_, id := n.runs("web", "h1")
	h1 := n.cells["a"].hosts["h1"]
	// It said how far it is, of this life of the store too, and says no more.
	eventually(t, "the host says something", func() error {
		hs := &dataplanev1alpha1.HostState{}
		if err := n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, hs); err != nil || hs.Status.Applied == nil {
			return fmt.Errorf("it says %+v: %w", hs.Status, err)
		}
		return nil
	})
	h1.silent.Store(true)
	time.Sleep(200 * time.Millisecond)
	n.names(i, "web-v4")
	n.says(i, reasonNotOpen, "the host a.h1 has not taken it yet, since 2")
	says := func(what string, history bool) {
		t.Helper()
		eventually(t, "the host says "+what, func() error {
			hs, ports := &dataplanev1alpha1.HostState{}, &dataplanev1alpha1.HostPorts{}
			must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, hs))
			must(t, n.own.Get(t.Context(), client.ObjectKey{Name: h1.name}, ports))
			hs.Status.RenewTime = metav1.NowMicro()
			if history {
				hs.Status.Applied.History, hs.Status.Ports = "before", ports.Generation
			}
			return n.own.Status().Update(t.Context(), hs)
		})
		time.Sleep(500 * time.Millisecond)
		n.says(i, reasonNotOpen, "the host a.h1 has not taken it yet, since 2")
	}
	says("only that it is alive", false)
	if v := testutil.ToFloat64(publicGauge.WithLabelValues("not_open")); v != 1 {
		t.Errorf("%v are not open by the metric", v)
	}
	// A host that did not hear of a restore yet says a number of before it, which says nothing of what is there now.
	says("something of before", true)
	h1.silent.Store(false)
	n.says(i, reasonAvailable)
	n.reached(n.address("web-v4"), id)

	// The provider knows nothing of its host, as after a restore to before it came, and central does not say that there is one.
	a := n.cells["a"]
	host := *find(a.cc.Status.Hosts, func(h computev1alpha1.CellHost) bool { return h.Name == "h1" })
	a.leaves("h1") // it stays for now, as a VM is there
	must(t, n.own.Delete(t.Context(), &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: h1.name}}))
	n.says(i, reasonNotOpen, "the VM is on the host a.h1, which the provider does not know")
	if v := testutil.ToFloat64(publicGauge.WithLabelValues("not_open")); v != 1 {
		t.Errorf("%v are not open by the metric", v)
	}
	n.held(n.address("web-v4"))
	// It is there again. Nothing of the VM changed, so somebody has to come back to its address.
	eventually(t, "the cell has the host again", func() error {
		must(t, n.central.Get(t.Context(), client.ObjectKeyFromObject(a.cc), a.cc))
		a.cc.Status.Hosts = append(a.cc.Status.Hosts, host)
		return n.central.Status().Update(t.Context(), a.cc)
	})
	h1.silent.Store(false)
	n.says(i, reasonAvailable)
	n.reached(n.address("web-v4"), id)
}

// After a restore who has one goes on with it. Nobody gets one before the forwarders have the new table, also not the same VM on another host.
func TestOwnAddressAfterRestore(t *testing.T) {
	n := dedicated(t)
	n.reserve("web-v4", "new-v4")
	a, b, h1 := n.address("web-v4"), n.address("new-v4"), n.cells["a"].hosts["h1"]
	n.interfaceWith("web", "web", "web-v4")
	i := n.interfaceWith("new", "web")
	_, id := n.runs("web", "h1")
	_, newID := n.runs("new", "h2")
	n.net.Together("main", id, newID)
	n.reached(a, id)
	eventually(n.world, "all forwarders have said that they have a table", func() error {
		all := &ovnv1alpha1.ForwarderList{}
		must(t, n.own.List(t.Context(), all))
		for _, f := range all.Items {
			if f.Status.Applied == nil {
				return fmt.Errorf("%s has none", f.Name)
			}
		}
		return nil
	})
	saved := n.backup()
	n.names(i, "new-v4") // the backup does not know
	n.reached(b, newID)
	end := h1.ports.Keeps(id)
	n.forwarders["e2"].cut.Store(true)
	n.restore(saved)
	for writes := range int64(4) {
		n.life(1 + writes) // it is killed in the middle of it
	}
	n.lead()
	n.served()
	began := time.Now() // each one waits by itself
	n.reached(b, "")
	n.names(i, "new-v4")
	n.says(i, reasonWaiting, "the provider was restored just now")
	n.reached(a, id)
	time.Sleep(tablesWait/2 - time.Since(began))
	if all := n.holders(b); len(all) > 0 {
		t.Errorf("%v have an address although a forwarder has the old table", all)
	}
	n.reached(b, newID)
	if d := time.Since(began); d < tablesWait-5*time.Second || d > tablesWait+10*time.Second {
		t.Errorf("addresses are given out after %v", d)
	}
	end(t)
	n.says(i, reasonAvailable)
}

// One that leads no more and does not know it yet gives nobody an address, takes none away, and makes nobody its user.
func TestOwnAddressOfTwoLeaders(t *testing.T) {
	n := dedicated(t)
	n.stop()
	own, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
	must(t, err)
	must(t, client.IgnoreNotFound(own.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: at(DefaultNamespace, LeaderElectionID)})))
	n.elect = true
	n.lead()
	n.reserve("web-v4", "free")
	a := n.address("web-v4")
	n.address("free")
	i := n.interfaceWith("web", "web", "web-v4")
	_, id := n.runs("web", "h1")
	n.reached(a, id)
	old := &network{c: byUserOnly{own}, live: own, central: n.central, log: slog.New(slog.DiscardHandler), book: newBook(own, own), tables: &tables{over: true}, ports: n.nat,
		lease: client.ObjectKey{Namespace: DefaultNamespace, Name: LeaderElectionID}, identity: "old"}
	must(t, old.book.load(t.Context()))
	old.served.Store(true)
	const lead = "another controller leads"
	if _, err := old.reconcileOwn(t.Context(), a); err == nil || err.Error() != lead {
		t.Errorf("it sees to an address: %v", err)
	}
	other := n.interfaceWith("other", "web")
	n.ready(reasonAvailable, other)
	for _, c := range []struct {
		i      *ovnv1alpha1.NetworkInterface
		public []string
	}{{other, []string{"free"}}, {i, nil}} { // as it knows the interface, which is from before
		must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(c.i), c.i))
		was := c.i.DeepCopy()
		was.Spec.PublicAddresses = c.public
		if err := old.publicAddresses(t.Context(), was); err == nil || !strings.Contains(err.Error(), lead) {
			t.Errorf("it changes who uses an address, with %v: %v", c.public, err)
		}
		if c.public != nil {
			x := publicAddress("tenant", c.public[0], "", "", "")
			must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(x), x))
			if x.Status.UsedBy != nil {
				t.Errorf("it gave %s to %s", x.Name, x.Status.UsedBy.Name)
			}
		}
	}
	n.reached(a, id)
}

// The controller is killed after each few writes, and the next one goes on from the record alone.
func TestOwnAddressInManyLives(t *testing.T) {
	n := dedicated(t)
	v, far := vpc("tenant", "far"), subnet("tenant", "far", "far", "10.0.0.0/24", "")
	n.create(v, far)
	n.ready(reasonAvailable, v, far)
	n.reserve("web-v4")
	a := n.address("web-v4")
	one, two := n.interfaceWith("one", "web"), n.interfaceWith("two", "web")
	other := n.interfaceWith("other", "far")
	m, oneID := n.runs("one", "h1")
	_, twoID := n.runs("two", "h1")
	_, otherID := n.runs("other", "h1")
	n.net.Together("main", oneID, twoID)
	ended, done, lives := make(chan struct{}), make(chan struct{}), 0
	go func() {
		defer close(done)
		for {
			select {
			case <-ended:
				n.write.Store(nil)
				n.lead()
				return
			default:
				n.life(1 + rand.Int64N(4))
				lives++
			}
		}
	}()
	for range 3 {
		n.names(one, "web-v4")
		n.reached(a, oneID)
		n.names(one)
		n.names(two, "web-v4")
		n.reached(a, twoID)
		n.names(two)
	}
	n.names(one, "web-v4")
	n.reached(a, oneID)
	m.start(3, "h2", target)
	n.is(n.cells["a"].hosts["h2"], a, dataplanev1alpha1.PieceResting)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	m.promote(3)
	eventually(t, "it is on the network at h2", func() error { return m.on(3) })
	n.reached(a, oneID)
	m.stop(2)
	// It is off, and on again.
	m.stop(3)
	n.reached(a, "")
	m.start(4, "h2", active)
	n.reached(a, oneID)
	// Its host is lost, and back.
	h2 := n.cells["a"].hosts["h2"]
	h2.silent.Store(true)
	m.fence(4)
	m.start(5, "h1", active)
	n.reached(a, oneID)
	h2.silent.Store(false)
	n.held(a, n.cells["a"].hosts["h1"].name+"/"+string(oneID))
	m.stop(4)
	// Everything ends, and another VPC gets the same address.
	m.down()
	must(t, n.own.Delete(t.Context(), one))
	n.gone(one)
	x := publicAddress("tenant", "web-v4", "", "", "")
	must(t, n.own.Delete(t.Context(), x))
	n.gone(x)
	n.create(publicAddress("tenant", "moved", "wan", a, ovnv1alpha1.IPv4))
	n.names(other, "moved")
	n.reached(a, otherID)
	n.names(other)
	close(ended)
	<-done
	t.Logf("%d lives", lives)
	n.held(a)
}

// byUserOnly finds IPAddresses by their user, as the cache does.
type byUserOnly struct{ client.Client }

func (b byUserOnly) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	o := client.ListOptions{}
	o.ApplyOptions(opts)
	all, ok := l.(*ovnv1alpha1.IPAddressList)
	if !ok || o.FieldSelector == nil {
		return b.Client.List(ctx, l, opts...)
	}
	user, _ := o.FieldSelector.RequiresExactMatch(byUser)
	err := b.Client.List(ctx, l, client.InNamespace(o.Namespace))
	all.Items = slices.DeleteFunc(all.Items, func(a ovnv1alpha1.IPAddress) bool {
		return a.Status.UsedBy == nil || string(a.Status.UsedBy.UID) != user
	})
	return err
}
