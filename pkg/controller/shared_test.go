// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The tests of shared NAT from a pool. The world is that of dedicated NAT, and at the end no packet was for the wrong VM here either.

// lines is a log that a test reads.
type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(b)
}

// with are the lines with all of these.
func (l *lines) with(parts ...string) (all []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range strings.Split(l.b.String(), "\n") {
		if !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(s, p) }) {
			all = append(all, s)
		}
	}
	return all
}

// sharedFrom is a world with shared NAT from the pool nat, which has these ranges. The VPCs tenant/main and other/main have it.
func sharedFrom(t *testing.T, ranges ...string) *natWorld {
	n := dedicated(t)
	n.stop()
	n.shared = "nat"
	n.create(pool("nat", ranges...))
	n.lead()
	v, s := vpc("other", "main"), subnet("other", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64") // the same addresses as those of tenant
	n.create(v, s)
	n.ready(reasonAvailable, v, s)
	n.create(gatewayIn("tenant"), gatewayIn("other"))
	return n
}

func gatewayIn(ns string) *ovnv1alpha1.NATGateway {
	g := gateway("out", "main")
	g.Namespace = ns
	return g
}

// told waits until the hosts are told this of the way out of tenant/main.
func (n *natWorld) told(want dataplanev1alpha1.NATType) {
	n.Helper()
	v := vpc("tenant", "main")
	must(n.world, n.own.Get(n.Context(), client.ObjectKeyFromObject(v), v))
	n.getsOut(v, want)
}

// taken are the addresses that the pool has claimed.
func (n *natWorld) taken() (all []string) {
	l := &recordv1alpha1.ClaimList{}
	must(n.world, n.own.List(n.Context(), l))
	for _, c := range l.Items {
		if c.Spec.Object == poolKey("nat") && c.Spec.FreedAt == nil {
			all = append(all, c.Spec.Value)
		}
	}
	slices.Sort(all)
	return all
}

// takes waits until the pool has so many addresses claimed, and the same ones on record.
func (n *natWorld) takes(want int) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("shared NAT has %d addresses", want), func() error {
		var on []string
		for _, r := range n.records() {
			if r.Object == poolKey("nat") {
				on = append(on, r.Address)
			}
		}
		slices.Sort(on)
		if all := n.taken(); len(all) != want || !slices.Equal(all, on) {
			return fmt.Errorf("it has claimed %v, and on record are %v", all, on)
		}
		return nil
	})
}

// rests waits until all that a VM has at a host rests, or none of it does.
func (n *natWorld) rests(vm types.UID, h *agent, is bool) {
	n.Helper()
	eventually(n.world, fmt.Sprintf("the ports of %s rest: %v", vm, is), func() error {
		all := slices.DeleteFunc(h.ports.Held(), func(x dataplanev1alpha1.HostPiece) bool { return x.Endpoint != vm })
		if len(all) == 0 || slices.ContainsFunc(all, func(x dataplanev1alpha1.HostPiece) bool { return (x.State == dataplanev1alpha1.PieceResting) != is }) {
			return fmt.Errorf("it has %+v", all)
		}
		return nil
	})
}

// VMs of two VPCs leave by the same address, each by ports of its own. What was given to whom is in the log. When nobody has any of it, the address goes back.
func TestShared(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/30", "2001:db8:2::/126")
	n.stop()
	n.lines = &lines{}
	n.lead()
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	n.told(dataplanev1alpha1.NATDedicated)
	one, two := n.up("tenant", "one", kindSubnet, "web", "a", "h1"), n.up("other", "two", kindSubnet, "web", "a", "h2")
	a, b := one.endpoint(), two.endpoint()
	for _, v4 := range []bool{true, false} {
		n.out(a, h1, v4)
		n.out(b, h2, v4)
	}
	n.ready(reasonAvailable, gatewayIn("tenant"), gatewayIn("other"))
	n.takes(2)
	for _, r := range n.records() {
		if len(r.Pieces) != 2 || r.Pieces[0].Endpoint == r.Pieces[1].Endpoint {
			t.Errorf("%+v is not that of both", r)
		}
	}
	eventually(n.world, "the metric has the ports", func() error {
		for state, want := range map[string]float64{"in_use": 128, "waiting": 0, "free": 64512 - 128} {
			if v := testutil.ToFloat64(sharedPorts.WithLabelValues("nat", "IPv4", state)); v != want {
				return fmt.Errorf("%s is %v", state, v)
			}
		}
		return nil
	})
	h1.ports.Hungry(a, true)
	n.has(a, 2*4096, 0)
	h1.ports.Hungry(a, false)
	n.has(b, 128, 0)
	began := time.Now()
	one.down()
	two.down()
	n.takes(0)
	if d := time.Since(began); d < portsWait {
		t.Errorf("the addresses went back after %v", d)
	}
	for id, where := range map[types.UID][]string{a: {"vpc=tenant/main", "host=" + h1.name}, b: {"vpc=other/main", "host=" + h2.name}} {
		for _, did := range []string{`msg="ports given"`, `msg="ports closed"`} {
			all := n.lines.with(append(where, did, "id="+string(id), "address=203.0.113.", "interface="+strings.TrimSuffix(strings.TrimPrefix(where[0], "vpc="), "main"))...)
			if id == b && len(all) != 1 || len(all) == 0 {
				t.Errorf("%d lines say %s of %s", len(all), did, id)
			}
		}
	}
	if all := n.lines.with(`msg="ports given"`, "id="+string(b), "address=203.0.113.", "ports=1"); len(all) != 1 {
		t.Errorf("no line has the ports: %v", n.lines.with("ports given"))
	}
}

// One more address is taken when none in use has room, and an empty one goes back. Without any left, a VM is told so, and it gets ports once the pool has a range more.
func TestSharedGrows(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/31")
	n.stop()
	n.nat = nat.Config{StartPorts: 64, MaxPorts: 65536, Wait: portsWait} // so one VM needs more than an address has
	n.lead()
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	one, two := n.up("tenant", "one", kindSubnet, "web", "a", "h1"), n.up("other", "two", kindSubnet, "web", "a", "h2")
	a, b := one.endpoint(), two.endpoint()
	n.out(a, h1, true)
	n.out(b, h2, true)
	n.takes(1)
	h1.ports.Hungry(a, true)
	n.has(a, 65536, 0)
	n.takes(2)
	h2.ports.Hungry(b, true)
	eventually(n.world, "all ports are somebody's", func() error {
		if open, _ := ports(append(n.pieces(a), n.pieces(b)...)); open != 2*64512 {
			return fmt.Errorf("%d are", open)
		}
		return nil
	})
	n.ready(reasonFull, gatewayIn("other"))
	n.ready(reasonAvailable, gatewayIn("tenant"))
	last := n.up("tenant", "last", kindSubnet, "web", "b", "h1").endpoint()
	n.ready(reasonFull, gatewayIn("tenant"))
	p := &ovnv1alpha1.AddressPool{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: "nat"}, p))
	p.Spec.Ranges = append(p.Spec.Ranges, "203.0.113.8/31")
	must(t, n.own.Update(t.Context(), p))
	n.out(last, n.cells["b"].hosts["h1"], true)
	n.has(b, 65536, 0)
	n.ready(reasonAvailable, gatewayIn("tenant"), gatewayIn("other"))
	n.takes(3)
	h2.ports.Hungry(b, false)
	two.down()
	h1.ports.Hungry(a, false)
	h1.ports.Idle(a, true)
	n.has(b, 0, 0)
	n.has(a, 64, 0)
	eventually(n.world, "those that nobody has ports of went back", func() error {
		if all := n.taken(); len(all) > 2 {
			return fmt.Errorf("it has %v", all)
		}
		return nil
	})
	n.out(a, h1, true)
	n.out(last, n.cells["b"].hosts["h1"], true)
}

// Turned on, a VM that is there gets ports. Turned off or with another pool, those rest until the last connection is over, and then the address goes back.
func TestSharedOnAndOff(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/30")
	with := func(pool string) {
		n.stop()
		n.shared = pool
		n.lead()
	}
	with("")
	n.told(dataplanev1alpha1.NATShared)
	h1 := n.cells["a"].hosts["h1"]
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.ready(reasonAvailable, gatewayIn("tenant"))
	if all := n.pieces(id); len(all) > 0 || len(n.taken()) > 0 {
		t.Fatalf("without a pool, it has %+v", all)
	}
	with("nat")
	n.told(dataplanev1alpha1.NATDedicated)
	n.out(id, h1, true)
	n.takes(1)

	with("")
	n.told(dataplanev1alpha1.NATShared)
	n.rests(id, h1, true)
	time.Sleep(2 * time.Second)
	n.rests(id, h1, true)
	with("nat") // a mistake: nothing happened
	n.rests(id, h1, false)
	n.has(id, 64, 0)

	n.create(pool("more", "203.0.113.16/30"))
	with("more")
	eventually(n.world, "it has ports of the other pool, and the first ones rest", func() error {
		states := map[string]dataplanev1alpha1.PieceState{}
		for _, x := range h1.ports.Held() {
			states[map[bool]string{true: "nat", false: "more"}[inRanges([]netip.Prefix{netip.MustParsePrefix("203.0.113.0/30")}, x.Address)]] = x.State
		}
		if states["nat"] != dataplanev1alpha1.PieceResting || states["more"] != dataplanev1alpha1.PieceOpen {
			return fmt.Errorf("%+v", h1.ports.Held())
		}
		return nil
	})
	h1.ports.Empty(id)
	n.takes(0) // of the pool nat
	n.out(id, h1, true)
	with("")
	eventually(n.world, "nobody has ports", func() error {
		if all := n.records(); len(all) > 0 {
			return fmt.Errorf("%+v", all)
		}
		return nil
	})
}

// Whose VPC has no way out any more has no ports any more. And a VM with an address of its own needs none.
func TestSharedWithoutAWayOut(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/30")
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	a, b := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint(), n.up("other", "two", kindSubnet, "web", "a", "h2").endpoint()
	n.out(a, h1, true)
	n.out(b, h2, true)
	n.reserve("web-v4")
	n.interfaceWith("own", "web", "web-v4")
	_, c := n.runs("own", "h1")
	n.reached(n.address("web-v4"), c)
	if all := n.pieces(c); len(all) != 1 || all[0].Ports != 65536 {
		t.Errorf("it has an own address, and %+v", all)
	}
	must(t, n.own.Delete(t.Context(), gatewayIn("other")))
	n.has(b, 0, 64)
	n.has(b, 0, 0)
	n.has(a, 64, 0)
	// Dedicated NAT is no way by the pool either.
	g := publicAddress("tenant", "mine", "wan", "", ovnv1alpha1.IPv4)
	n.create(g)
	must(t, n.own.Delete(t.Context(), gatewayIn("tenant")))
	mine := gatewayIn("tenant")
	mine.Name, mine.Spec.Type, mine.Spec.Addresses = "mine", ovnv1alpha1.NATGatewayDedicated, []string{"mine"}
	n.create(mine)
	n.takes(0)
	n.out(a, h1, true)
}

// Without the pool or a forwarder, nobody gets out, and the user is told that it is not for them to repair. The hosts do not fall back to their own addresses.
func TestSharedWithoutPool(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/30")
	n.stop()
	n.shared = "typo"
	n.lead()
	n.ready(reasonNotReady, gatewayIn("tenant"))
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.told(dataplanev1alpha1.NATDedicated)
	n.create(pool("typo", "203.0.113.16/30"))
	n.out(id, n.cells["a"].hosts["h1"], true)
	n.ready(reasonAvailable, gatewayIn("tenant"))
	for name := range n.forwarders {
		must(t, n.own.Delete(t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	}
	n.ready(reasonNoForwarder, gatewayIn("tenant"))
	n.told(dataplanev1alpha1.NATDedicated)
}

// A range or a pool that is taken away gives no new ports. Who has some keeps them, and the pool is there until the last of them is gone.
func TestSharedPoolGoes(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/31")
	h1 := n.cells["a"].hosts["h1"]
	one := n.up("tenant", "one", kindSubnet, "web", "a", "h1")
	id := one.endpoint()
	n.out(id, h1, true)
	old := n.taken()[0]
	p := &ovnv1alpha1.AddressPool{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: "nat"}, p))
	p.Spec.Ranges = []string{"203.0.113.8/31"}
	must(t, n.own.Update(t.Context(), p))
	eventually(n.world, "it has ports of the new range, and the old ones rest", func() error {
		rests, open := false, false
		for _, x := range h1.ports.Held() {
			rests = rests || x.Address == old && x.State == dataplanev1alpha1.PieceResting
			open = open || x.Address != old && x.State == dataplanev1alpha1.PieceOpen
		}
		if !rests || !open {
			return fmt.Errorf("%+v", h1.ports.Held())
		}
		return nil
	})
	h1.ports.Empty(id)
	n.takes(1)
	must(t, n.own.Delete(t.Context(), p))
	time.Sleep(time.Second)
	two := n.up("tenant", "two", kindSubnet, "web", "a", "h2") // the address in use has room
	n.out(two.endpoint(), n.cells["a"].hosts["h2"], true)
	n.out(id, h1, true)
	must(t, n.own.Get(t.Context(), client.ObjectKeyFromObject(p), p))
	if m := n.message(p); !strings.Contains(m, "shared NAT has 1") {
		t.Errorf("it says %q", m)
	}
	one.down()
	two.down()
	n.gone(p)
}

// Two leaders cannot take two addresses for one need: the old one is stopped, and what it did just before that is used or given back.
func TestSharedTwoLeaders(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/29")
	v, s := vpc("third", "main"), subnet("third", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64")
	n.create(v, s)
	n.ready(reasonAvailable, v, s)
	h1 := n.cells["a"].hosts["h1"]
	early := n.up("third", "early", kindSubnet, "web", "a", "h1").endpoint()
	n.stop()
	own, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
	must(t, err)
	must(t, client.IgnoreNotFound(own.Delete(t.Context(), &coordinationv1.Lease{ObjectMeta: at(DefaultNamespace, LeaderElectionID)})))
	p := &ovnv1alpha1.AddressPool{}
	must(t, own.Get(t.Context(), client.ObjectKey{Name: "nat"}, p))
	rs := claims.Pool(rangesOf(p, ovnv1alpha1.IPv4))
	take := func() string {
		t.Helper()
		c := claims.New(claims.Config{Client: own, Live: own, Used: func(ctx context.Context, c *recordv1alpha1.Claim) (bool, error) { return true, nil }})
		a, err := c.Another(t.Context(), record.ScopePublic, string(p.UID), poolKey("nat"), rs)
		must(t, err)
		return a
	}
	first := take() // it was killed right after this
	n.elect = true
	n.create(gatewayIn("third"))
	n.lead()
	n.out(early, h1, true)
	if all := n.taken(); len(all) != 1 || all[0] != first {
		t.Errorf("%s was taken already, and in use are %v", first, all)
	}
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, h1, true)
	n.takes(1)
	stray := take()
	n.takes(1)
	if all := n.taken(); all[0] == stray {
		t.Errorf("of %s and %v, the one in use went back", stray, all)
	}
	// Also one that is on record already. The leader hears nothing of that, but when it gives the address back.
	stray = take()
	must(t, own.Create(t.Context(), newRecord(stray, p.UID, poolKey("nat"))))
	n.takes(1)

	old := &network{c: own, live: own, central: n.central, shared: "nat", log: slog.New(slog.DiscardHandler), book: newBook(own, own), tables: &tables{over: true}, ports: n.nat,
		lease: client.ObjectKey{Namespace: DefaultNamespace, Name: LeaderElectionID}, identity: "old"}
	old.claims = claims.New(claims.Config{Client: unindexed{own}, Live: own, Used: old.claimUsed})
	old.served.Store(true)
	pass := old.pass(poolKey("nat"))
	pass.shared = &sharing{name: "nat", pool: p}
	if a, err := pass.another(t.Context(), true); err == nil || err.Error() != "another controller leads" {
		t.Errorf("it takes %q: %v", a, err)
	}
	pass.shared.spare = nil
	c := take()
	// Between the claim and the record nobody else frees it.
	claim := &recordv1alpha1.Claim{}
	must(t, own.Get(t.Context(), client.ObjectKey{Name: record.ClaimName(record.ScopePublic, c)}, claim))
	if used, err := old.claimUsed(t.Context(), claim); err != nil || !used {
		t.Errorf("the claim of %s is nobody's: %v", c, err)
	}
	if err := pass.giveBack(t.Context()); err == nil || err.Error() != "another controller leads" {
		t.Errorf("it gives back %s: %v", c, err)
	}
	n.takes(1)
}

// unindexed lists all, as only a cache has the indexes. Who asks for some of them looks through these.
type unindexed struct{ client.Client }

func (u unindexed) List(ctx context.Context, l client.ObjectList, _ ...client.ListOption) error {
	return u.Client.List(ctx, l)
}

// An address that the pool has on record but not by its claims is none that VMs get ports of. Somebody else may have it next.
func TestSharedWithoutClaim(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/29")
	h1 := n.cells["a"].hosts["h1"]
	id := n.up("tenant", "one", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, h1, true)
	n.stop()
	a := n.taken()[0]
	c := &recordv1alpha1.Claim{}
	must(t, n.own.Get(t.Context(), client.ObjectKey{Name: record.ClaimName(record.ScopePublic, a)}, c))
	must(t, n.own.Delete(t.Context(), c))
	c.ObjectMeta = metav1.ObjectMeta{Name: c.Name}
	c.Spec.Owner, c.Spec.Object = "somebody", "IPAddress/other/theirs"
	must(t, n.own.Create(t.Context(), c))
	n.lead()
	eventually(n.world, "it has ports of another address", func() error {
		if all := n.taken(); len(all) != 1 || all[0] == a {
			return fmt.Errorf("%v", all)
		}
		if slices.ContainsFunc(n.records(), func(r recordv1alpha1.AddressPortsSpec) bool { return !slices.Contains(n.taken(), r.Address) }) {
			return errors.New("the address is still on record")
		}
		return nil
	})
	n.out(id, h1, true)
}

// After a restore, who has ports goes on with them, and no address is taken or given back before each forwarder has the new table.
func TestSharedAfterRestore(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/30")
	h1, h2 := n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]
	id := n.up("tenant", "stays", kindSubnet, "web", "a", "h1").endpoint()
	n.out(id, h1, true)
	held, before := h1.ports.Held(), n.taken()
	b := n.backup()
	n.out(n.up("other", "late", kindSubnet, "web", "a", "h2").endpoint(), h2, true)
	end := h1.ports.Keeps(id)
	n.restore(b)
	n.lead()
	n.served()
	n.back()
	end(t)
	if now := h1.ports.Held(); !slices.Equal(now, held) || !slices.Equal(n.taken(), before) {
		t.Errorf("it had %+v, and has %+v", held, now)
	}
	n.net.Late(late)
	n.out(n.up("other", "next", kindSubnet, "web", "b", "h1").endpoint(), n.cells["b"].hosts["h1"], true)
	n.takes(1)
}

// Killed after each few writes, the controller takes no address that nobody gives back, and gives no ports twice.
func TestSharedInManyLives(t *testing.T) {
	n := sharedFrom(t, "203.0.113.0/29")
	n.stop()
	n.nat = nat.Config{StartPorts: 64, MaxPorts: 65536, Wait: portsWait}
	n.lead()
	hosts := []*agent{n.cells["a"].hosts["h1"], n.cells["a"].hosts["h2"]}
	var all []*vm
	for i := range 4 {
		m := n.up([]string{"tenant", "other"}[i%2], fmt.Sprintf("vm%d", i), kindSubnet, "web", "a", []string{"h1", "h2"}[i%2])
		n.out(m.endpoint(), hosts[i%2], true)
		all = append(all, m)
	}
	n.stop()
	hosts[0].ports.Hungry(all[0].endpoint(), true)
	hosts[1].ports.Hungry(all[1].endpoint(), true)
	for i := int64(0); i < 40 && n.life(1+i%3); i++ {
		must(t, porttest.Check(t.Context(), n.own))
	}
	hosts[0].ports.Hungry(all[0].endpoint(), false)
	hosts[1].ports.Hungry(all[1].endpoint(), false)
	var stops sync.WaitGroup
	for _, m := range all[:3] {
		stops.Go(m.down)
	}
	for i := int64(0); i < 20 && n.life(1+i%3); i++ {
		must(t, porttest.Check(t.Context(), n.own))
	}
	n.lead()
	stops.Wait()
	n.out(all[3].endpoint(), hosts[1], true)
	n.takes(1)
	all[3].down()
	n.takes(0)
}
