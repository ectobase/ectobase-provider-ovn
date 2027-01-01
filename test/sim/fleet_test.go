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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	storagev1alpha1 "github.com/ectobase/ectobase/api/storage/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// fleet is some VMs in a network of their own, isolated until open is called, for the tests that do not run core's scenarios.
type fleet struct {
	w        *world
	ns       *corev1.Namespace
	network  computev1alpha1.NetworkAttachmentSource
	machines map[string]*computev1alpha1.Machine
}

func (w *world) fleet(prefix string) *fleet {
	w.t.Helper()
	f := &fleet{w: w, ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}, machines: map[string]*computev1alpha1.Machine{}}
	w.ok(w.central.Create(w.t.Context(), f.ns))
	var err error
	f.network, err = w.networkIn(w.t.Context(), f.ns.Name)
	w.ok(err)
	return f
}

// open gives the network its way out.
func (f *fleet) open() {
	f.w.t.Helper()
	f.w.ok(f.w.open(f.w.t.Context(), f.ns.Name))
}

// start starts VMs that get an interface of their own from the Subnet.
func (f *fleet) start(names ...string) {
	f.w.t.Helper()
	for _, name := range names {
		f.startWith(name, f.network)
	}
}

// startWith starts a VM with this network.
func (f *fleet) startWith(name string, network computev1alpha1.NetworkAttachmentSource) {
	f.w.t.Helper()
	f.w.ok(f.w.central.Create(f.w.t.Context(), &storagev1alpha1.Volume{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns.Name, Name: name},
		Spec: storagev1alpha1.VolumeSpec{VolumeClassRef: storagev1alpha1.LocalObjectReference{Name: sim.VolumeClass}, Size: resource.MustParse("1Gi")}}))
	f.machines[name] = &computev1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns.Name, Name: name}, Spec: computev1alpha1.MachineSpec{
		MachineClassRef: computev1alpha1.LocalObjectReference{Name: sim.MachineClass},
		Interfaces:      []computev1alpha1.MachineInterface{{Name: "eth0", Attachment: network}},
		Volumes:         []computev1alpha1.MachineVolume{{Name: "boot", VolumeRef: computev1alpha1.LocalObjectReference{Name: name}}},
	}}
	f.w.ok(f.w.central.Create(f.w.t.Context(), f.machines[name]))
}

func (f *fleet) power(name string, power computev1alpha1.Power) {
	f.w.t.Helper()
	f.w.ok(f.w.central.Patch(f.w.t.Context(), f.machines[name], client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"spec":{"power":%q}}`, power))))
}

// again switches these VMs off, and on again.
func (f *fleet) again(names ...string) {
	f.w.t.Helper()
	for _, name := range names {
		f.power(name, computev1alpha1.PowerOff)
		f.w.until(name+" is off", func(ctx context.Context) error {
			m := f.machines[name]
			if err := f.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.State == computev1alpha1.MachineStateRunning {
				return fmt.Errorf("%s: %w", m.Status.State, err)
			}
			return nil
		})
		f.power(name, computev1alpha1.PowerOn)
	}
}

// moveOffline gives these VMs a new run each, as `ectoctl move` does. If they are only switched off and on, it stays the same run, with
// what it was started with.
func (f *fleet) moveOffline(names ...string) {
	f.w.t.Helper()
	for _, name := range names {
		m := f.machines[name]
		f.w.ok(f.w.central.Get(f.w.t.Context(), client.ObjectKeyFromObject(m), m))
		was := m.Status
		f.w.ok(f.w.central.Patch(f.w.t.Context(), m, client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"metadata":{"annotations":{%q:"%d",%q:%q}}}`,
			computev1alpha1.AnnotationMigrate, m.Status.Epoch, computev1alpha1.AnnotationMigrateMode, computev1alpha1.MigrationModeOffline))))
		f.w.until(name+" has moved", func(ctx context.Context) error {
			if err := f.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.Epoch <= was.Epoch || m.Status.State != computev1alpha1.MachineStateRunning {
				return fmt.Errorf("it is %s on %s at epoch %d, after %d: %w", m.Status.State, m.Status.Host, m.Status.Epoch, was.Epoch, err)
			}
			return nil
		})
		if m.Status.Host == was.Host { // where to is core's choice
			f.w.t.Logf("%s stopped, and started again on %s", name, was.Host)
		}
	}
}

// connected waits until each of these VMs runs, all others in the network know where it is, and it is a healthy
// target of the load balancer.
func (f *fleet) connected(names ...string) {
	f.w.t.Helper()
	f.w.until(fmt.Sprintf("%v have their network", names), func(ctx context.Context) error {
		var errs []error
		for _, name := range names {
			m := f.machines[name]
			if err := f.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
				return err
			}
			if m.Status.State != computev1alpha1.MachineStateRunning {
				errs = append(errs, fmt.Errorf("%s is %s", name, m.Status.State))
			} else {
				errs = append(errs, f.w.wire.connected(ctx, m))
			}
		}
		return errors.Join(errs...)
	})
}

func (f *fleet) gone(o client.Object) {
	f.w.t.Helper()
	f.w.ok(client.IgnoreNotFound(f.w.central.Delete(f.w.t.Context(), o)))
	f.w.until(o.GetName()+" is gone", func(ctx context.Context) error {
		if err := f.w.central.Get(ctx, client.ObjectKeyFromObject(o), o); client.IgnoreNotFound(err) != nil || err == nil {
			return fmt.Errorf("it is there: %w", err)
		}
		return nil
	})
}

// moves takes a VM to another host, live if core can.
func (f *fleet) moves(name string) {
	f.w.t.Helper()
	m := f.machines[name]
	f.w.ok(f.w.central.Get(f.w.t.Context(), client.ObjectKeyFromObject(m), m))
	was := m.Status.Host
	drain := func(on bool) {
		f.w.until(fmt.Sprintf("the drain of %s is %v", was, on), func(ctx context.Context) error {
			for _, c := range f.w.env.Cells() {
				for _, h := range c.Hosts() {
					if h.Name() != was {
						continue
					}
					api, err := client.New(c.Config(), client.Options{Scheme: f.w.central.Scheme()})
					if err != nil {
						return err
					}
					return api.Patch(ctx, &runtimev1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: was}}, client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"spec":{"drain":%t}}`, on)))
				}
			}
			return errors.New("there is no such host")
		})
	}
	drain(true)
	f.w.until(name+" has another host", func(ctx context.Context) error {
		if err := f.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.Host == was || m.Status.State != computev1alpha1.MachineStateRunning {
			return fmt.Errorf("it is %s on %s: %w", m.Status.State, m.Status.Host, err)
		}
		return nil
	})
	drain(false)
}

// end removes everything, and checks that nothing is left.
func (f *fleet) end() {
	f.w.t.Helper()
	for _, m := range f.machines {
		f.gone(m)
	}
	f.gone(f.ns)
	f.w.until("nothing is left of the VMs and their networks", f.w.wire.nothing)
}

// backup is a copy of the provider's etcd.
func (w *world) backup() string {
	w.t.Helper()
	backup := filepath.Join(w.dir, "backup")
	w.etcd.kill()
	w.ok(os.CopyFS(backup, os.DirFS(filepath.Join(w.dir, "etcd"))))
	w.ok(w.etcd.start())
	return backup
}

// restore is the disaster, and the restore as the documentation says it.
func (w *world) restore(backup string) {
	w.t.Helper()
	data := filepath.Join(w.dir, "etcd")
	for _, p := range append(w.controllers, w.api, w.etcd) {
		p.kill()
	}
	w.ok(os.RemoveAll(data))
	w.ok(os.Rename(backup, data))
	w.ok(w.etcd.start())
	if out, err := exec.CommandContext(w.t.Context(), filepath.Join(w.dir, "ectobase-ovn-controller"), "restored", "--etcd-servers="+w.etcdURL()).CombinedOutput(); err != nil {
		w.t.Fatalf("%v\n%s", err, out)
	}
	w.ok(w.api.start())
	w.apiReady()
	for _, p := range w.controllers {
		w.ok(p.start())
	}
	w.until("each host may get a VM", w.wire.ready)
}

// addresses are those of the only interface of m.
func (w *world) addresses(m *computev1alpha1.Machine) []string {
	w.t.Helper()
	return w.interfaceOf(m).Status.Addresses
}

func (w *world) interfaceOf(m *computev1alpha1.Machine) *ovnv1alpha1.NetworkInterface {
	w.t.Helper()
	nic := &ovnv1alpha1.NetworkInterface{}
	w.until("the interface of "+m.Name, func(ctx context.Context) error {
		return w.central.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: nicOf(m)}, nic)
	})
	return nic
}

// nicOf is the name of the only interface of m: what it names, or what the provider makes for it.
func nicOf(m *computev1alpha1.Machine) string {
	if r := m.Spec.Interfaces[0].Attachment.Ref; r.Kind == ovnv1alpha1.KindNetworkInterface {
		return r.Name
	}
	return string(m.UID) + ".eth0"
}
