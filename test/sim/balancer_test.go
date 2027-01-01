// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"

	"github.com/ectobase/ectobase/pkg/sim"
)

// TestBalancer: targets of a load balancer come, go, move and get ill, while programs of the provider die, and
// then a backup comes back. No target loses its place meanwhile.
func TestBalancer(t *testing.T) {
	w := start(t, sim.Options{}, 1, "--leader-elect=false")
	calm := w.unrest()
	f := w.fleet("balancer-")
	ids := map[string]string{}
	// place waits until all hosts say the same of a target.
	place := func(name string, healthy bool) (at int) {
		t.Helper()
		w.until(fmt.Sprintf("the hosts know that healthy is %v for %s", healthy, name), func(context.Context) (err error) {
			w.wire.mu.Lock()
			defer w.wire.mu.Unlock()
			if at, err = w.wire.placeLocked(ids[name], healthy); err == nil && at < 0 {
				err = errors.New("it is no target")
			}
			return err
		})
		return at
	}
	come := func(names ...string) {
		t.Helper()
		f.start(names...)
		f.connected(names...)
		for _, name := range names {
			ids[name] = string(f.nic(name).Status.ID)
		}
	}
	are := map[string]int{}
	same := func(when string) {
		t.Helper()
		for name, was := range are {
			if now := place(name, true); now != was {
				t.Errorf("%s: the place of %s was %d, and is %d", when, name, was, now)
			}
		}
	}
	come("a", "b", "c", "d")
	taken := map[int]bool{}
	for name := range ids {
		are[name] = place(name, true)
		taken[are[name]] = true
	}
	if len(taken) != 4 || taken[-1] {
		t.Fatalf("the places are %v", are)
	}

	// One goes that is not the last, and another one comes.
	first := ""
	for name, at := range are {
		if at == 0 {
			first = name
		}
	}
	nic := f.nic(first)
	f.gone(f.machines[first])
	// Its interface goes after it, and has the place until then.
	w.until("its interface is gone", func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(nic), nic); client.IgnoreNotFound(err) != nil || err == nil {
			return fmt.Errorf("it is there: %w", err)
		}
		return nil
	})
	delete(f.machines, first)
	delete(are, first)
	same("one is gone")
	come("e")
	if at := place("e", true); at != 0 {
		t.Errorf("the free place was 0, and the new one has %d", at)
	}
	are["e"] = 0
	same("another one came")

	// One gets ill, and one moves meanwhile.
	names := []string{}
	for name := range are {
		names = append(names, name)
	}
	ill := func(name string, is bool) {
		w.wire.mu.Lock()
		w.wire.ill[ids[name]] = is
		w.wire.mu.Unlock()
		if at := place(name, !is); at != are[name] {
			t.Errorf("ill is %v: %s was at %d, and is at %d", is, name, are[name], at)
		}
	}
	ill(names[0], true)
	f.moves(names[1])
	f.connected(names...)
	ill(names[0], false)
	same("one was ill, and one moved")

	// One is no target for a while.
	label := func(name, value string) {
		w.until("the label of "+name, func(ctx context.Context) error {
			return w.central.Patch(ctx, f.nic(name), client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"metadata":{"labels":{%q:%s}}}`, notATarget, value)))
		})
	}
	label(names[2], `"yes"`)
	w.until("it is no target", func(context.Context) error {
		w.wire.mu.Lock()
		defer w.wire.mu.Unlock()
		if at, err := w.wire.placeLocked(ids[names[2]], true); err != nil || at != -1 {
			return fmt.Errorf("it is at %d: %w", at, err)
		}
		return nil
	})
	label(names[2], "null")
	same("one was no target")
	t.Logf("something died %d times", calm())

	// After the backup one goes and one comes. The others are where they were, before and after the restore. The
	// one that the backup does not know is a target again once it has a new run.
	backup := w.backup()
	before := maps.Clone(are)
	f.gone(f.machines[names[3]])
	delete(f.machines, names[3])
	delete(are, names[3])
	come("new")
	same("after the backup")
	w.restore(backup)
	f.connected(names[:3]...)
	same("after the restore")
	f.moveOffline("new")
	f.connected("new")
	ids["new"] = string(f.nic("new").Status.ID)
	same("the new one is back")
	if at := place("new", true); at < 0 {
		t.Errorf("the VM that the backup does not know is at %d", at)
	}
	t.Logf("the places were %v, and are %v", before, are)
	f.end()
}

// nic is the interface of a VM of the fleet.
func (f *fleet) nic(name string) *ovnv1alpha1.NetworkInterface {
	f.w.t.Helper()
	nic := &ovnv1alpha1.NetworkInterface{}
	f.w.until("the interface of "+name, func(ctx context.Context) error {
		return f.w.central.Get(ctx, client.ObjectKey{Namespace: f.ns.Name, Name: string(f.machines[name].UID) + ".eth0"}, nic)
	})
	return nic
}
