// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

// These tests are of public addresses of single interfaces. An interface has an address of IPv4, if any, so what it sends with IPv6 goes the usual way of
// its VPC all the time.

// owns has the VMs of a fleet with interfaces that can have public addresses.
type owns struct {
	*fleet
	e   *edge
	way ovnv1alpha1.NATGatewayType // of its VPC, or none
	ids map[string]types.UID
}

const isolated ovnv1alpha1.NATGatewayType = ""

func (e *edge) owns(prefix string, way ovnv1alpha1.NATGatewayType, names ...string) *owns {
	e.w.t.Helper()
	o := &owns{fleet: e.w.fleet(prefix), e: e, way: way, ids: map[string]types.UID{}}
	switch way {
	case ovnv1alpha1.NATGatewayShared:
		o.open()
	case ovnv1alpha1.NATGatewayDedicated:
		_, err := e.open(e.w.t.Context(), o.ns.Name, 1)
		e.w.ok(err)
	}
	o.boot(names...)
	return o
}

// leave waits until these VMs get out the usual way of their VPC, or not at all if it has none: with IPv6, and with IPv4 too unless they have an
// address of their own, which is their way out then.
func (o *owns) leave(own bool, names ...string) {
	o.w.t.Helper()
	for _, name := range names {
		m := o.machines[name]
		o.w.until(fmt.Sprintf("%s gets out, by an address of its own: %v", name, own), func(ctx context.Context) error {
			if err := o.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
				return err
			}
			nic := &ovnv1alpha1.NetworkInterface{}
			if err := o.w.central.Get(ctx, client.ObjectKeyFromObject(m), nic); err != nil {
				return err
			}
			hosts := o.w.wire.all()
			at := slices.IndexFunc(hosts, func(h *host) bool { return h.sim.Name() == m.Status.Host })
			if at < 0 {
				return errors.New("it runs nowhere")
			}
			o.e.look()
			o.w.wire.mu.Lock()
			defer o.w.wire.mu.Unlock()
			for _, a := range nic.Status.Addresses {
				in := netip.MustParseAddr(a)
				by := map[bool]int{} // by the forwarders, and by the host
				for uid, vpc := range hosts[at].sees.VPCs {
					if _, there := vpc.Endpoints[string(nic.Status.ID)]; !there {
						continue
					}
					for _, x := range hosts[at].ways.rulesLocked(uid, in) {
						by[x.Public]++
					}
				}
				public := own && in.Is4() || o.way == ovnv1alpha1.NATGatewayDedicated
				if public && !o.e.net.Passes(o.e.hosts[hosts[at]], nic.Status.ID, in.Is4()) {
					return fmt.Errorf("from %s it does not get out by a forwarder", a)
				}
				if !public && (by[true] > 0 || by[false] > 0 != (o.way == ovnv1alpha1.NATGatewayShared)) {
					return fmt.Errorf("from %s it has %d blocks of public addresses and %d of the host, and its VPC has the way out %q", a, by[true], by[false], o.way)
				}
			}
			return porttest.Check(ctx, o.w.ours)
		})
	}
}

// boot starts VMs that have a NetworkInterface of their name.
func (o *owns) boot(names ...string) {
	o.w.t.Helper()
	for _, name := range names {
		o.w.interfaceWith(o.ns, name, "")
		o.startWith(name, ofInterface(name))
	}
	o.connected(names...)
	o.leave(false, names...)
	var ids []types.UID
	for _, name := range names {
		o.ids[name] = o.w.interfaceOf(o.machines[name]).Status.ID
		ids = append(ids, o.ids[name])
	}
	o.e.net.Together(o.ns.Name, ids...)
}

// names has an interface name these public addresses, or none.
func (o *owns) names(vm string, public ...string) {
	o.w.t.Helper()
	o.w.until(vm+" names its public addresses", func(ctx context.Context) error {
		i := &ovnv1alpha1.NetworkInterface{}
		if err := o.w.central.Get(ctx, client.ObjectKey{Namespace: o.ns.Name, Name: vm}, i); err != nil {
			return err
		}
		i.Spec.PublicAddresses = public
		return o.w.central.Update(ctx, i)
	})
}

// reached waits until each forwarder that hears of it sends an address to a VM, or to nobody, and returns how long that took.
func (o *owns) reached(address, vm string) time.Duration {
	o.w.t.Helper()
	began := time.Now()
	o.w.until(fmt.Sprintf("%s leads to %q", address, vm), func(ctx context.Context) error {
		for name, f := range o.e.forwarders {
			if is := o.e.net.Reaches(name, address); !f.cut.Load() && is != o.ids[vm] {
				i := &ovnv1alpha1.NetworkInterface{}
				_ = o.w.central.Get(ctx, client.ObjectKey{Namespace: o.ns.Name, Name: vm}, i)
				all, err := o.e.records(ctx)
				return fmt.Errorf("by %s it leads to %q, the interface says %+v, and on record is %+v: %w", name, is, meta.FindStatusCondition(i.Status.Conditions, ovnv1alpha1.ConditionPublicAddresses), all, err)
			}
		}
		return porttest.Check(ctx, o.w.ours)
	})
	return time.Since(began)
}

// says waits until an interface says that its addresses are open, or why not.
func (o *owns) says(vm, reason string) {
	o.w.t.Helper()
	o.w.until(vm+" says "+reason, func(ctx context.Context) error {
		i := &ovnv1alpha1.NetworkInterface{}
		if err := o.w.central.Get(ctx, client.ObjectKey{Namespace: o.ns.Name, Name: vm}, i); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(i.Status.Conditions, ovnv1alpha1.ConditionPublicAddresses); c == nil || c.Reason != reason {
			return fmt.Errorf("it says %+v", c)
		}
		return nil
	})
}

// whole counts the pieces on record of an address that an interface has or had for its own, and those of them that wait.
func (e *edge) whole(ctx context.Context, address string) (there, waits int, err error) {
	all, err := e.records(ctx)
	for _, r := range all {
		for _, x := range r.Pieces {
			if r.Address == address && x.Ports == dataplane.AllPorts {
				if there++; x.Waits {
					waits++
				}
			}
		}
	}
	return there, waits, err
}

// elsewhere waits until core runs a VM on another host than the one that it was on.
func (o *owns) elsewhere(vm string, than *host) {
	o.w.t.Helper()
	o.w.until("another host has "+vm, func(ctx context.Context) error {
		m := o.machines[vm]
		if err := o.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.Host == than.sim.Name() || m.Status.State != computev1alpha1.MachineStateRunning {
			return fmt.Errorf("it is %s on %s: %w", m.Status.State, m.Status.Host, err)
		}
		return nil
	})
}

// end removes all fleets, and checks that nothing is left.
func end(all ...*owns) {
	for _, o := range all[1:] {
		for _, m := range o.machines {
			o.gone(m)
		}
		o.gone(o.ns)
	}
	all[0].end()
}

// TestOwn takes public addresses of single interfaces through all that happens to a VM and its host, while something of the provider dies every few
// seconds. At each moment an answer from outside reaches its VM or nobody, and never one of another VPC. One forwarder never hears of anything.
func TestOwn(t *testing.T) {
	w := start(t, sim.Options{HostsPerCell: 3}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	pool, e := w.pool(), w.withEdge("e1", "e2", "deaf")
	e.forwarders["deaf"].cut.Store(true)
	a, b := e.owns("own-", isolated, "web", "db", "spare"), e.owns("other-", ovnv1alpha1.NATGatewayShared, "far")
	one, two := w.reserve(a.ns, "one", ""), w.reserve(a.ns, "two", "")

	// Normal operation.
	calm := w.unrest()
	for began := time.Now(); ; {
		a.names("web", "one") // added while it runs
		a.reached(one, "web")
		a.leave(true, "web")
		a.moves("web") // the drain of a host, so live
		a.reached(one, "web")
		a.moveOffline("web")
		a.reached(one, "web")
		a.again("web") // off, and on again
		a.connected("web")
		a.reached(one, "web")
		a.names("web") // and to another VM of the VPC
		a.names("db", "one")
		a.reached(one, "db")
		a.names("db")
		a.reached(one, "")
		a.leave(false, "web", "db")
		if time.Since(began) > time.Minute {
			break
		}
	}
	if died := calm(); died < 5 {
		t.Errorf("something died %d times, so this shows little", died)
	}

	// A host is lost. The address follows its VM at once, and another VM of the VPC gets one that this host had, while it still has both open.
	a.names("web", "one")
	a.names("db", "two")
	a.reached(one, "web")
	a.reached(two, "db")
	lost := a.hostOf("web")
	w.ok(lost.sim.Pause(t.Context()))
	lost.apart.Store(true)
	a.elsewhere("web", lost)
	t.Logf("after it runs on another host, all forwarders that hear send to it after %v", a.reached(one, "web").Round(10*time.Millisecond))
	a.names("web")
	a.names("spare", "one")
	a.elsewhere("spare", lost)
	a.elsewhere("db", lost)
	a.reached(one, "spare")
	a.says("spare", "Available")
	// Somebody of another VPC waits for it, as long as it is there.
	a.names("spare")
	w.ok(client.IgnoreNotFound(w.central.Delete(t.Context(), &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: a.ns.Name, Name: "one"}})))
	a.reached(one, "")
	time.Sleep(portsWait + 2*time.Second)
	if there, _, err := e.whole(t.Context(), one); err != nil || there == 0 {
		t.Errorf("the lost host has it open, and on record are %d: %v", there, err)
	}
	began := time.Now()
	w.ok(lost.sim.Resume(t.Context()))
	lost.apart.Store(false)
	w.until("each host may get a VM", w.wire.ready)
	w.until("the address is free", func(ctx context.Context) error {
		there, _, err := e.whole(ctx, one)
		if there > 0 || err != nil {
			return fmt.Errorf("%d are on record: %w", there, err)
		}
		return nil
	})
	if d := time.Since(began); d < portsWait {
		t.Errorf("it is free %v after the host was back", d)
	}
	w.reserve(b.ns, "moved", one)
	b.names("far", "moved")
	b.reached(one, "far")
	b.leave(true, "far")

	// The provider is away, and all goes on.
	a.reached(two, "db")
	w.controllers[0].kill()
	w.api.kill()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if is := e.net.Reaches("e1", two); is != a.ids["db"] {
			t.Fatalf("without the provider %s leads to %q", two, is)
		}
	}
	w.ok(w.api.start())
	w.apiReady()
	w.ok(w.controllers[0].start())
	w.until("central forwards again", func(ctx context.Context) error { return w.central.List(ctx, &ovnv1alpha1.ForwarderList{}) })
	w.until("each host may get a VM", w.wire.ready)

	// A restore: what came after the backup is lost, and who has an address keeps it. Nobody gets one before the forwarders have the new table.
	a.gone(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "deaf"}})
	delete(e.forwarders, "deaf")
	w.until("the forwarders say that they have a table", func(ctx context.Context) error {
		for name := range e.forwarders {
			f := &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}
			if err := w.central.Get(ctx, client.ObjectKeyFromObject(f), f); err != nil || f.Status.Applied == nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	})
	three := w.reserve(a.ns, "three", "")
	backup := w.backup()
	w.apiReady()
	a.names("web", "three")
	a.reached(three, "web")
	e.forwarders["e2"].cut.Store(true)
	times := e.watchRestore()
	asked, given := make(chan time.Time, 1), make(chan time.Time, 1)
	var at time.Time
	go func() { // as soon as the restored API server answers: restore comes back only once all hosts are there again
		h := &recordv1alpha1.History{}
		if err := w.ours.Get(t.Context(), client.ObjectKey{Name: recordv1alpha1.HistoryName}, h); err != nil {
			t.Error(err)
		}
		before := h.Spec.ID
		every(t.Context(), 20*time.Millisecond, func() {
			if !at.IsZero() {
				if there, _, err := e.whole(t.Context(), three); len(given) == 0 && err == nil && there > 0 {
					given <- time.Now()
				}
				return
			}
			i := &ovnv1alpha1.NetworkInterface{}
			if w.ours.Get(t.Context(), client.ObjectKey{Name: recordv1alpha1.HistoryName}, h) != nil || h.Spec.ID == before ||
				w.ours.Get(t.Context(), client.ObjectKey{Namespace: a.ns.Name, Name: "spare"}, i) != nil {
				return
			}
			if i.Spec.PublicAddresses = []string{"three"}; w.ours.Update(t.Context(), i) == nil {
				at = time.Now()
				asked <- at
			}
		})
	}()
	time.Sleep(time.Second)
	w.restore(backup)
	<-times.done
	e.net.Late(late)
	a.reached(two, "db")
	b.reached(one, "far")
	a.reached(three, "spare")
	ask, had := (<-asked).Sub(times.first["life"]), (<-given).Sub(times.first["life"])
	t.Logf("after the restore, one asked for an address after %v and had it after %v, with a forwarder away", ask.Round(100*time.Millisecond), had.Round(100*time.Millisecond))
	if ask > 25*time.Second || had < 25*time.Second {
		t.Errorf("one asked %v after the restore and had an address after %v, although a forwarder has the old table", ask, had)
	}
	e.forwarders["e2"].cut.Store(false)
	a.reached(two, "db")

	end(a, b)
	e.free()
	for name := range e.forwarders {
		a.gone(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	a.gone(pool)
}

// deletes switches a host off, and forces its deletion as an operator does.
func (w *world) deletes(dead *host) {
	w.t.Helper()
	w.ok(dead.sim.PowerOff(w.t.Context()))
	w.until("the Host is deleted", func(ctx context.Context) error {
		for _, c := range w.env.Cells() {
			for _, h := range c.Hosts() {
				if h.Name() != dead.sim.Name() {
					continue
				}
				api, err := client.New(c.Config(), client.Options{Scheme: w.central.Scheme()})
				if err != nil {
					return err
				}
				o := &runtimev1alpha1.Host{}
				if err := api.Get(ctx, client.ObjectKey{Name: h.Name()}, o); err != nil {
					return client.IgnoreNotFound(err)
				}
				if err := api.Patch(ctx, o, client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q}}}`, runtimev1alpha1.AnnotationForceDelete, o.UID))); err != nil {
					return err
				}
				return client.IgnoreNotFound(api.Delete(ctx, o))
			}
		}
		return nil
	})
}

// TestOwnHostDeleted: an operator forces the deletion of a host that is off. The address follows its VM, and another VPC gets it only after the wait.
func TestOwnHostDeleted(t *testing.T) {
	w := start(t, sim.Options{BlockByAddress: true}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	w.pool()
	e := w.withEdge("e1", "e2")
	a, b := e.owns("own-", ovnv1alpha1.NATGatewayShared, "web"), e.owns("other-", isolated, "far")
	one := w.reserve(a.ns, "one", "")
	a.names("web", "one")
	a.reached(one, "web")
	dead := a.hostOf("web")
	w.deletes(dead)
	a.elsewhere("web", dead)
	a.reached(one, "web")
	w.until("the provider knows that the host is gone", func(ctx context.Context) error {
		if there, waits, err := e.whole(ctx, one); err != nil || there-waits != 1 {
			return fmt.Errorf("%d are on record, and %d of them wait: %w", there, waits, err)
		}
		return nil
	})
	began := time.Now()
	a.names("web")
	w.ok(w.central.Delete(t.Context(), &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: a.ns.Name, Name: "one"}}))
	w.until("another VPC may have it", func(ctx context.Context) error {
		x := &ovnv1alpha1.IPAddress{}
		if err := w.central.Get(ctx, client.ObjectKey{Namespace: a.ns.Name, Name: "one"}, x); err == nil {
			return fmt.Errorf("it is there: %+v", x.Status)
		}
		return nil
	})
	w.reserve(b.ns, "moved", one)
	b.names("far", "moved")
	b.reached(one, "far")
	if d := time.Since(began); d < portsWait {
		t.Errorf("another VPC has it after %v", d)
	}
}

// TestOwnLeaders: a controller stands still in the middle of its work on own addresses, until another one leads, and then goes on.
func TestOwnLeaders(t *testing.T) {
	w := start(t, sim.Options{HostsPerCell: 2}, 1, "--nat-wait="+portsWait.String())
	w.pool()
	e := w.withEdge("e1", "e2")
	w.controllers = append(w.controllers, w.controller(1, "--nat-wait="+portsWait.String()))
	a, b := e.owns("own-", ovnv1alpha1.NATGatewayDedicated, "web", "db"), e.owns("other-", isolated, "far")
	one, two := w.reserve(a.ns, "one", ""), w.reserve(b.ns, "two", "")
	lease := func() string {
		t.Helper()
		l := &coordinationv1.Lease{}
		w.ok(w.ours.Get(t.Context(), client.ObjectKey{Namespace: controller.DefaultNamespace, Name: controller.LeaderElectionID}, l))
		return ptr.Deref(l.Spec.HolderIdentity, "")
	}
	has, next := "web", "db"
	a.names(has, "one")
	a.reached(one, has)
	for i := range 6 {
		old, was := w.controllers[i%2], lease()
		a.names(has)
		a.names(next, "one")
		b.names("far", []string{"two"}[:1-i%2]...)
		if i%3 == 0 {
			a.moves(next)
		}
		time.Sleep(rand.N(1500 * time.Millisecond))
		w.ok(old.signal(syscall.SIGSTOP))
		w.until("another one leads", func(context.Context) error {
			if now := lease(); now == was || now == "" {
				return fmt.Errorf("%q leads", now)
			}
			return nil
		})
		time.Sleep(rand.N(5 * time.Second))
		w.ok(old.signal(syscall.SIGCONT))
		a.reached(one, next)
		b.reached(two, map[bool]string{true: "far"}[i%2 == 0])
		a.leave(true, next)
		a.leave(false, has)
		has, next = next, has
		w.until("the old one learns it, and ends", func(context.Context) error { return old.over() })
		old.kill()
		w.ok(old.start())
	}
	end(a, b)
	e.free()
}
