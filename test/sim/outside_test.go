// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/pkg/sim"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
)

// These tests are of public load balancers. The agents do not take the address of one yet: they say at once that they closed what they shall close.
// So shares does it for them here.

// shares is the part of a host in public load balancers: whose addresses it takes, and for which targets. Take it out once the agent opens the
// pieces of its HostPorts that name a balancer (step 4 of ovn#26), and look at what the agent has open instead. Then it also needs its port at the
// switch for forwarders without a NATGateway (publicPort in pkg/node), which look makes up for now.
type shares struct {
	h     *host
	mu    sync.Mutex
	held  []dataplanev1alpha1.HostPiece
	lists map[types.UID]dataplanev1alpha1.BalancerStateSpec
}

// step does what the provider says, if the host hears of it. A host without power has nothing.
func (x *shares) step(ctx context.Context, c client.Client) {
	if x.h.boot() == "" {
		x.mu.Lock()
		x.held, x.lists = nil, nil
		x.mu.Unlock()
		return
	}
	s, l := &dataplanev1alpha1.HostPorts{}, &dataplanev1alpha1.BalancerStateList{}
	if x.h.apart.Load() || c.Get(ctx, client.ObjectKey{Name: x.h.name}, s) != nil || c.List(ctx, l, client.MatchingFields{"spec.public": "true"}) != nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	had := x.held
	x.held, x.lists = nil, map[types.UID]dataplanev1alpha1.BalancerStateSpec{}
	for _, b := range l.Items {
		x.lists[types.UID(b.Name)] = b.Spec
	}
	for _, p := range s.Spec.Pieces {
		// Until the provider knows after a restore what is open, nothing new is.
		if p.Balancer != "" && p.State == dataplanev1alpha1.PieceOpen &&
			(!s.Spec.Restored || slices.ContainsFunc(had, func(o dataplanev1alpha1.HostPiece) bool { return o.Giving == p.Giving && o.Address == p.Address })) {
			x.held = append(x.held, p)
		}
	}
}

func (x *shares) now() ([]dataplanev1alpha1.HostPiece, map[types.UID]dataplanev1alpha1.BalancerStateSpec) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.held, x.lists
}

// shops has VMs that let clients from anywhere in, and can be targets of public load balancers.
type shops struct {
	*owns
}

func (e *edge) shops(prefix string, names ...string) *shops {
	e.w.t.Helper()
	s := &shops{&owns{fleet: e.w.fleet(prefix), e: e, ids: map[string]types.UID{}}}
	g := &ovnv1alpha1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns.Name, Name: "clients"}, Spec: ovnv1alpha1.SecurityGroupSpec{VPCRef: ovnv1alpha1.LocalReference{Name: "vpc"}}}
	for _, r := range []string{"0.0.0.0/0", "::/0"} {
		g.Spec.Ingress = append(g.Spec.Ingress, ovnv1alpha1.IngressRule{From: ovnv1alpha1.Peer{Prefix: r}})
	}
	e.w.ok(e.w.central.Create(e.w.t.Context(), g))
	for _, name := range names {
		e.w.interfaceWith(s.ns, name, "")
		s.changes(name, func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = []string{"clients"} })
		s.startWith(name, ofInterface(name))
	}
	s.connected(names...)
	var ids []types.UID
	for _, name := range names {
		s.ids[name] = e.w.interfaceOf(s.machines[name]).Status.ID
		ids = append(ids, s.ids[name])
	}
	e.net.Together(s.ns.Name, ids...)
	return s
}

func (s *shops) changes(vm string, f func(*ovnv1alpha1.NetworkInterface)) {
	s.w.t.Helper()
	s.w.until("a change of the interface "+vm, func(ctx context.Context) error {
		i := &ovnv1alpha1.NetworkInterface{}
		if err := s.w.central.Get(ctx, client.ObjectKey{Namespace: s.ns.Name, Name: vm}, i); err != nil {
			return err
		}
		f(i)
		return s.w.central.Update(ctx, i)
	})
}

// joins makes VMs targets of the load balancers of app, or of none.
func (s *shops) joins(app string, vms ...string) {
	s.w.t.Helper()
	for _, vm := range vms {
		s.changes(vm, func(i *ovnv1alpha1.NetworkInterface) { i.Labels = map[string]string{"app": app} })
	}
}

// opens makes a load balancer for the targets of app, with an address of any kind or with these.
func (s *shops) opens(name, app string, drain int32, addresses ...string) *ovnv1alpha1.LoadBalancer {
	s.w.t.Helper()
	b := &ovnv1alpha1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns.Name, Name: name}, Spec: ovnv1alpha1.LoadBalancerSpec{
		VPCRef: ovnv1alpha1.LocalReference{Name: "vpc"}, PoolRef: ovnv1alpha1.LocalReference{Name: "internet"}, DrainSeconds: ptr.To(drain), Addresses: addresses,
		Ports: []ovnv1alpha1.LoadBalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}}, Targets: metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}}}
	s.w.until("there is the load balancer "+name, func(ctx context.Context) error { return client.IgnoreAlreadyExists(s.w.central.Create(ctx, b)) })
	return b
}

// serves waits until new connections go to these VMs and to no others, by each address and each forwarder that hears, and get there. It returns how
// long that took.
func (s *shops) serves(b *ovnv1alpha1.LoadBalancer, vms ...string) time.Duration {
	s.w.t.Helper()
	began, want := time.Now(), sets.New[types.UID]()
	for _, vm := range vms {
		want.Insert(s.ids[vm])
	}
	s.w.until(fmt.Sprintf("%s serves by %v", b.Name, vms), func(ctx context.Context) error {
		if err := s.w.central.Get(ctx, client.ObjectKeyFromObject(b), b); err != nil {
			return err
		}
		says := meta.FindStatusCondition(b.Status.Conditions, ovnv1alpha1.ConditionReady)
		if len(b.Status.Addresses) == 0 {
			return fmt.Errorf("it has no address, and says %+v", says)
		}
		for _, a := range b.Status.Addresses {
			for name, f := range s.e.forwarders {
				if to, lost := s.e.net.Serves(name, a); !f.cut.Load() && (!want.Equal(sets.New(to...)) || len(lost) > 0) {
					all, err := s.e.records(ctx)
					return fmt.Errorf("%s by %s goes to %v and not to %v, %v of them do not get it, it says %+v, and on record is %+v: %w", a, name, to, want.UnsortedList(), lost, says, all, err)
				}
			}
		}
		if (says.Status == metav1.ConditionTrue) != (len(vms) > 0) {
			return fmt.Errorf("it says %+v", says)
		}
		return porttest.Check(ctx, s.w.ours)
	})
	return time.Since(began)
}

// goes says whether packets of open connections get to a VM, by the forwarders that hear.
func (s *shops) goes(b *ovnv1alpha1.LoadBalancer, vm string) bool {
	for _, a := range b.Status.Addresses {
		for name, f := range s.e.forwarders {
			if !f.cut.Load() && !s.e.net.Goes(name, a, s.ids[vm]) {
				return false
			}
		}
	}
	return true
}

// ails has a VM pass no checks, or all again.
func (s *shops) ails(vm string, is bool) {
	s.w.wire.mu.Lock()
	defer s.w.wire.mu.Unlock()
	s.w.wire.ill[string(s.ids[vm])] = is
}

// closes deletes a load balancer, and with it its address.
func (s *shops) closes(b *ovnv1alpha1.LoadBalancer, address string) {
	s.w.t.Helper()
	s.gone(b)
	if address != "" {
		s.w.ok(client.IgnoreNotFound(s.w.central.Delete(s.w.t.Context(), &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: s.ns.Name, Name: address}})))
	}
}

func endShops(all ...*shops) {
	var o []*owns
	for _, s := range all {
		o = append(o, s.owns)
	}
	end(o...)
}

// TestOutside takes public load balancers through all that happens to their targets, their hosts, the forwarders and the provider, while programs of the
// provider die. At each moment a packet from outside reaches a VM of the VPC that has the address, or nobody. One forwarder never hears of anything.
func TestOutside(t *testing.T) {
	w := startWith(t, "../../internal/porttest/apiserver", sim.Options{HostsPerCell: 3}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	pool, e := w.pool(), w.withEdge("e1", "e2", "deaf")
	a, c := e.shops("shop-", "web", "db", "spare"), e.shops("other-", "far")
	c.joins("shop", "far")
	one := w.reserve(a.ns, "one", "")
	a.joins("shop", "web", "db")
	const drain = 600
	b := a.opens("shop", "shop", drain, "one")
	a.serves(b, "web", "db")
	e.forwarders["deaf"].cut.Store(true) // it keeps this table

	// Normal operation: targets join, get ill, leave and move.
	calm := w.unrest()
	for began := time.Now(); ; {
		a.joins("shop", "spare")
		a.serves(b, "web", "db", "spare")
		a.ails("db", true)
		a.serves(b, "web", "spare")
		a.ails("db", false)
		a.joins("other", "spare")
		a.serves(b, "web", "db")
		if !a.goes(b, "spare") {
			t.Error("the connections to a target that left end at once")
		}
		a.moves("web") // the drain of a host, so live
		a.serves(b, "web", "db")
		a.moveOffline("db")
		a.serves(b, "web", "db")
		a.again("spare") // it is leaving, and its VM stops: its connections are over
		a.connected("spare")
		if time.Since(began) > time.Minute {
			break
		}
	}
	if died := calm(); died < 5 {
		t.Errorf("something died %d times, so this shows little", died)
	}

	// A forwarder is lost for a while, and then knows who the targets are.
	e.forwarders["e2"].cut.Store(true)
	a.joins("shop", "spare")
	a.joins("other", "db")
	a.serves(b, "web", "spare")
	e.forwarders["e2"].cut.Store(false)
	a.serves(b, "web", "spare")
	a.joins("shop", "db")
	a.serves(b, "web", "db", "spare")

	// A host is lost. Nobody of this load balancer waits for it, and it still has the address for a while.
	lost := a.hostOf("web")
	w.ok(lost.sim.Pause(t.Context()))
	lost.apart.Store(true)
	a.elsewhere("web", lost)
	a.elsewhere("db", lost)
	a.elsewhere("spare", lost)
	t.Logf("once they run on other hosts, all of them serve after %v", a.serves(b, "web", "db", "spare").Round(10*time.Millisecond))
	there, _, err := e.whole(t.Context(), one)
	w.ok(err)
	if there < 2 {
		t.Errorf("only %d hosts have %s on record, and the lost one is not among them", there, one)
	}

	// The load balancer is deleted. The address waits for the lost host, and then goes to another VPC.
	a.closes(b, "one")
	time.Sleep(portsWait + 2*time.Second)
	if there, _, err := e.whole(t.Context(), one); err != nil || there == 0 {
		t.Errorf("the lost host has it open, and on record are %d: %v", there, err)
	}
	began := time.Now()
	w.ok(lost.sim.Resume(t.Context()))
	lost.apart.Store(false)
	w.until("each host may get a VM", w.wire.ready)
	w.until("the address is free", func(ctx context.Context) error {
		if there, _, err := e.whole(ctx, one); there > 0 || err != nil {
			return fmt.Errorf("%d are on record: %w", there, err)
		}
		return nil
	})
	if d := time.Since(began); d < portsWait {
		t.Errorf("it is free %v after the host was back", d)
	}
	w.reserve(c.ns, "moved", one)
	far := c.opens("far", "shop", drain, "moved")
	c.serves(far, "far")

	// The provider is away, and all goes on.
	b = a.opens("again", "shop", drain)
	a.serves(b, "web", "db", "spare")
	a.joins("other", "spare")
	a.serves(b, "web", "db")
	w.controllers[0].kill()
	w.api.kill()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if !a.goes(b, "web") || !a.goes(b, "db") || !a.goes(b, "spare") || !c.goes(far, "far") {
			t.Fatal("without the provider a target gets nothing")
		}
	}
	w.ok(w.api.start())
	w.apiReady()
	w.ok(w.controllers[0].start())
	w.until("central forwards again", func(ctx context.Context) error { return w.central.List(ctx, &ovnv1alpha1.ForwarderList{}) })
	w.until("each host may get a VM", w.wire.ready)
	a.serves(b, "web", "db")

	// A restore: the addresses, the list and who is leaving are as in the backup. What came after it is lost.
	a.gone(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "deaf"}})
	delete(e.forwarders, "deaf")
	had := slices.Clone(b.Status.Addresses)
	backup := w.backup()
	w.apiReady()
	after := a.opens("late", "shop", drain)
	a.serves(after, "web", "db")
	a.joins("other", "db")
	a.serves(b, "web")
	e.forwarders["e2"].cut.Store(true)
	w.restore(backup)
	e.net.Late(late)
	a.serves(b, "web", "db")
	if !slices.Equal(b.Status.Addresses, had) {
		t.Errorf("it had %v, and has %v", had, b.Status.Addresses)
	}
	if !a.goes(b, "spare") {
		t.Error("the one that was leaving is not in the list after the restore")
	}
	c.serves(far, "far")
	w.until("nothing is left of the load balancer that the backup does not know", func(ctx context.Context) error {
		for _, x := range after.Status.Addresses {
			if there, _, err := e.whole(ctx, x); there > 0 || err != nil {
				return fmt.Errorf("%d have %s: %w", there, x, err)
			}
		}
		return nil
	})
	e.forwarders["e2"].cut.Store(false)
	a.serves(b, "web", "db")

	a.closes(b, "")
	c.closes(far, "moved")
	endShops(a, c)
	e.free()
	for name := range e.forwarders {
		a.gone(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	a.gone(pool)
}

// TestOutsideHostDeleted: an operator forces the deletion of a host that is off. The load balancer goes on with the others, and its address goes to
// another VPC only after the wait.
func TestOutsideHostDeleted(t *testing.T) {
	w := startWith(t, "../../internal/porttest/apiserver", sim.Options{BlockByAddress: true}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	w.pool()
	e := w.withEdge("e1", "e2")
	a, c := e.shops("shop-", "web", "db"), e.shops("other-", "far")
	one := w.reserve(a.ns, "one", "")
	a.joins("shop", "web", "db")
	c.joins("shop", "far")
	b := a.opens("shop", "shop", 600, "one")
	a.serves(b, "web", "db")
	dead := a.hostOf("web")
	w.deletes(dead)
	a.elsewhere("web", dead)
	a.elsewhere("db", dead)
	a.serves(b, "web", "db")
	w.until("the provider knows that the host is gone", func(ctx context.Context) error {
		if all, err := e.records(ctx); err != nil || slices.ContainsFunc(all, func(r recordv1alpha1.AddressPortsSpec) bool {
			return slices.ContainsFunc(r.Pieces, func(x recordv1alpha1.AddressPiece) bool { return x.Host == dead.name })
		}) {
			return fmt.Errorf("on record is %+v: %w", all, err)
		}
		return nil
	})
	began := time.Now()
	a.closes(b, "one")
	w.until("another VPC may have it", func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKey{Namespace: a.ns.Name, Name: "one"}, &ovnv1alpha1.IPAddress{}); err == nil {
			return errors.New("it is there")
		}
		if there, _, err := e.whole(ctx, one); there > 0 || err != nil {
			return fmt.Errorf("%d are on record: %w", there, err)
		}
		return nil
	})
	w.reserve(c.ns, "moved", one)
	far := c.opens("far", "shop", 600, "moved")
	c.serves(far, "far")
	if d := time.Since(began); d < portsWait {
		t.Errorf("another VPC has it after %v", d)
	}
}
