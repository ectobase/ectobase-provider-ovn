// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/pkg/sim"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// sharedPool is the flag for shared NAT from the pool nat, which natPool makes.
const sharedPool = "--nat-shared-pool=nat"

func (w *world) natPool(ranges ...string) *ovnv1alpha1.AddressPool {
	w.t.Helper()
	p := &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "nat"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: ranges}}
	w.ok(w.central.Create(w.t.Context(), p))
	return p
}

// takes waits until shared NAT has so many addresses of IPv4, each claimed for the pool and on record.
func (e *edge) takes(what string, want int) {
	e.w.t.Helper()
	e.w.until(what, func(ctx context.Context) error {
		var claimed, on []string
		l := &recordv1alpha1.ClaimList{}
		if err := e.w.ours.List(ctx, l); err != nil {
			return err
		}
		for _, c := range l.Items {
			if c.Spec.Object == "AddressPool//nat" && c.Spec.FreedAt == nil {
				claimed = append(claimed, c.Spec.Value)
			}
		}
		all, err := e.records(ctx)
		for _, r := range all {
			if r.Object == "AddressPool//nat" {
				on = append(on, r.Address)
			}
		}
		slices.Sort(claimed)
		slices.Sort(on)
		v4 := slices.DeleteFunc(slices.Clone(on), func(a string) bool { return strings.Contains(a, ":") })
		if err != nil || len(v4) != want || !slices.Equal(claimed, on) {
			return fmt.Errorf("claimed are %v, and on record %v: %w", claimed, on, err)
		}
		return nil
	})
}

// says waits until a NATGateway says why its VMs do not get out, or that they do.
func (w *world) says(g *ovnv1alpha1.NATGateway, reason string) {
	w.t.Helper()
	w.until(fmt.Sprintf("the NATGateway of %s says %s", g.Namespace, reason), func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(g), g); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(g.Status.Conditions, "Ready"); c == nil || c.Reason != reason {
			return fmt.Errorf("%+v", g.Status.Conditions)
		}
		return nil
	})
}

// TestShared is shared NAT from a pool: the VMs of two VPCs fill three addresses, the pool has none left and gets one more, VMs and the controller come and go, one address
// gets empty, the state is restored from a backup, and all of it is turned off and on. At each moment an answer from outside reaches the VM that it is for, or nobody.
func TestShared(t *testing.T) {
	flags := []string{"--leader-elect=false", "--nat-wait=" + portsWait.String(), "--nat-max-ports=32768", sharedPool}
	w := start(t, sim.Options{HostsPerCell: 3}, 1, flags...)
	e, one, two := w.withEdge("e1", "e2"), w.fleet("one-"), w.fleet("two-")
	one.open()
	two.open()
	both := func(what func(f *fleet, names ...string), names ...string) {
		t.Helper()
		what(one, names...)
		what(two, names...)
	}
	first := []string{"a", "b", "c"}
	both((*fleet).start, first...)
	both((*fleet).connected, first...)
	w.says(gateway(one.ns.Name), "NotReady") // without the pool nobody gets out, also not by the address of the host
	if all, err := e.records(t.Context()); err != nil || len(all) > 0 {
		t.Fatalf("on record is %+v, %v", all, err)
	}
	pool := w.natPool("203.0.113.0/31", "203.0.113.4/32", "2001:db8:e::/120")
	both(e.out, first...)
	e.takes("all of them share one address", 1)

	// Six that want 32,768 each need more than three addresses have.
	for _, name := range first {
		w.wire.hungry(one, name)
		w.wire.hungry(two, name)
	}
	e.takes("three addresses are in use", 3)
	w.until("one of the two NATGateways says that it is full", func(ctx context.Context) error { // whichever had its ports last
		var all []string
		for _, f := range []*fleet{one, two} {
			g := gateway(f.ns.Name)
			if err := w.central.Get(ctx, client.ObjectKeyFromObject(g), g); err != nil {
				return err
			}
			if c := meta.FindStatusCondition(g.Status.Conditions, "Ready"); c != nil {
				all = append(all, c.Reason)
			}
		}
		if !slices.Contains(all, "Full") {
			return fmt.Errorf("%v", all)
		}
		return nil
	})
	one.start("late")
	one.connected("late")
	w.says(gateway(one.ns.Name), "Full")
	w.until("the pool gets one more", func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(pool), pool); err != nil {
			return err
		}
		pool.Spec.Ranges = append(pool.Spec.Ranges, "203.0.113.8/30")
		return w.central.Update(ctx, pool)
	})
	e.out(one, "late")
	both(e.out, first...)
	w.says(gateway(one.ns.Name), "Available")

	// Normal operation, while something of us dies every few seconds.
	calm := w.unrest()
	for began := time.Now(); time.Since(began) < 30*time.Second; {
		one.moves("a")
		two.again("b")
		two.moveOffline("c")
	}
	t.Logf("something died %d times", calm())
	both((*fleet).connected, first...)
	both(e.out, first...)

	for _, name := range first {
		for _, f := range []*fleet{one, two} {
			f.gone(f.machines[name])
			delete(f.machines, name)
		}
	}
	e.takes("only one VM with few ports is left, so all other addresses go back", 1)
	both((*fleet).start, "d")
	both((*fleet).connected, "d")
	both(e.out, "d")
	e.out(one, "late")

	// What is new after the backup is lost with its ports, and with the address if one was taken for it.
	backup := w.backup()
	w.apiReady()
	two.start("extra")
	two.connected("extra")
	e.out(two, "extra")
	times := e.watchRestore()
	w.restore(backup)
	<-times.done
	e.net.Late(late) // an answer for the new one that comes later than this is the accepted case
	two.start("after")
	e.out(two, "after")
	both(e.out, "d")
	two.gone(two.machines["extra"])
	delete(two.machines, "extra")

	// Off, and on again. The ports of the pool are closed or rest, and all of its addresses go back once nobody uses them.
	with := func(flag string) {
		t.Helper()
		w.controllers[0].kill()
		w.controllers[0].args = append(w.controllers[0].args, flag) // the last one counts
		w.ok(w.controllers[0].start())
	}
	with("--nat-shared-pool=")
	e.takes("with its own addresses, a host needs none of the pool", 0)
	both((*fleet).connected, "d")
	with(sharedPool)
	both(e.out, "d")
	e.out(one, "late")

	for _, m := range one.machines {
		one.gone(m)
	}
	one.gone(one.ns)
	two.end()
	e.takes("nobody has ports, so the pool has all its addresses", 0)
	one.gone(pool)
}
