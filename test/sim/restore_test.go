// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	storagev1alpha1 "github.com/ectobase/ectobase/api/storage/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// TestRestore puts a backup into the provider's etcd that is older than some VMs, while they run. The user
// does nothing for it: the VMs get their network back, also those that the backup does not know, and what is
// gone since stays gone.
func TestRestore(t *testing.T) {
	w := start(t, sim.Options{}, 2)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "restore-"}}
	w.ok(w.central.Create(t.Context(), ns))
	network, err := w.network(t.Context(), w.env, ns.Name)
	w.ok(err)
	machines := map[string]*computev1alpha1.Machine{}
	start := func(name string) {
		w.ok(w.central.Create(t.Context(), &storagev1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name},
			Spec: storagev1alpha1.VolumeSpec{VolumeClassRef: storagev1alpha1.LocalObjectReference{Name: sim.VolumeClass}, Size: resource.MustParse("1Gi")}}))
		machines[name] = &computev1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name}, Spec: computev1alpha1.MachineSpec{
			MachineClassRef: computev1alpha1.LocalObjectReference{Name: sim.MachineClass},
			Interfaces:      []computev1alpha1.MachineInterface{{Name: "eth0", Attachment: network}},
			Volumes:         []computev1alpha1.MachineVolume{{Name: "boot", VolumeRef: computev1alpha1.LocalObjectReference{Name: name}}},
		}}
		w.ok(w.central.Create(t.Context(), machines[name]))
	}
	power := func(name string, power computev1alpha1.Power) {
		w.ok(w.central.Patch(t.Context(), machines[name], client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"spec":{"power":%q}}`, power))))
	}
	// connected: each of these VMs runs, and all others in the network know where it is.
	connected := func(names ...string) {
		t.Helper()
		w.until(fmt.Sprintf("%v have their network", names), func(ctx context.Context) error {
			var errs []error
			for _, name := range names {
				m := machines[name]
				if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
					return err
				}
				if m.Status.State != computev1alpha1.MachineStateRunning {
					errs = append(errs, fmt.Errorf("%s is %s", name, m.Status.State))
				} else {
					errs = append(errs, w.wire.connected(ctx, m))
				}
			}
			return errors.Join(errs...)
		})
	}
	gone := func(o client.Object) {
		t.Helper()
		w.ok(client.IgnoreNotFound(w.central.Delete(t.Context(), o)))
		w.until(o.GetName()+" is gone", func(ctx context.Context) error {
			if err := w.central.Get(ctx, client.ObjectKeyFromObject(o), o); client.IgnoreNotFound(err) != nil || err == nil {
				return fmt.Errorf("it is there: %w", err)
			}
			return nil
		})
	}

	for _, name := range []string{"stays", "again", "leaves"} {
		start(name)
	}
	connected("stays", "again", "leaves")

	// The backup, and what it does not know.
	data, backup := filepath.Join(w.dir, "etcd"), filepath.Join(w.dir, "backup")
	w.etcd.kill()
	w.ok(os.CopyFS(backup, os.DirFS(data)))
	w.ok(w.etcd.start())
	power("again", computev1alpha1.PowerOff)
	w.until("the VM is off", func(ctx context.Context) error {
		m := machines["again"]
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.State == computev1alpha1.MachineStateRunning {
			return fmt.Errorf("%s: %w", m.Status.State, err)
		}
		return nil
	})
	power("again", computev1alpha1.PowerOn)
	gone(machines["leaves"])
	start("new")
	connected("stays", "again", "new")
	addresses := map[string][]string{}
	for _, name := range []string{"stays", "again", "new"} {
		addresses[name] = w.addresses(machines[name])
	}

	// The disaster, and the restore as the documentation will say it.
	for _, p := range append(w.controllers, w.api, w.etcd) {
		p.kill()
	}
	w.ok(os.RemoveAll(data))
	w.ok(os.Rename(backup, data))
	w.ok(w.etcd.start())
	if out, err := exec.CommandContext(t.Context(), filepath.Join(w.dir, "ectobase-ovn-controller"), "restored", "--etcd-servers="+w.etcdURL()).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	w.ok(w.api.start())
	w.apiReady()
	for _, p := range w.controllers {
		w.ok(p.start())
	}
	w.until("each host may get a VM", w.wire.ready)
	connected("stays", "again", "new")
	for name, had := range addresses {
		if now := w.addresses(machines[name]); fmt.Sprint(now) != fmt.Sprint(had) {
			t.Errorf("the VM %s had the addresses %v, and has %v", name, had, now)
		}
	}
	start("later")
	connected("stays", "again", "new", "later")

	for _, m := range machines {
		gone(m)
	}
	gone(ns)
	w.until("nothing is left of the VMs and their networks", w.wire.nothing)
}

// addresses are those of the only interface of m.
func (w *world) addresses(m *computev1alpha1.Machine) []string {
	w.t.Helper()
	nic := &ovnv1alpha1.NetworkInterface{}
	w.until("the interface of "+m.Name, func(ctx context.Context) error {
		return w.central.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: string(m.UID) + ".eth0"}, nic)
	})
	return nic.Status.Addresses
}
