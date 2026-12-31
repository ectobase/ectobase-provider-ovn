// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// TestRestore puts a backup into the provider's etcd that is older than some VMs, while they run. Those that
// it knows keep their network, wherever they are by now. The others have none until the user makes it again,
// and moves them. Meanwhile another VM gets the address of one of them, whose host does not hear of any
// of this: both never take part in the network at the same time.
func TestRestore(t *testing.T) {
	w := start(t, sim.Options{}, 2)
	for _, h := range w.wire.all() {
		h.kill()
		h.cfg.NAT = natConfig(16) // one of the VMs needs several
		w.ok(h.run())
	}
	f, late := w.fleet("restore-"), w.fleet("late-")
	f.open()
	knows := []string{"stays", "moves", "cut", "again"}
	f.start(append(knows, "leaves")...)
	f.connected(append(knows, "leaves")...)
	late.start("isolated")
	late.connected("isolated")
	// Public addresses, of a pool that only this namespace may use.
	pool := &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{
		Ranges: []string{"198.51.100.0/24"}, Namespaces: &metav1.LabelSelector{MatchLabels: map[string]string{"public": "yes"}}}}
	w.ok(w.central.Create(t.Context(), pool))
	w.ok(w.central.Patch(t.Context(), f.ns, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"public":"yes"}}}`))))
	kept := w.reserve(f.ns, "kept", "")
	backup := w.backup()
	late.open() // the backup does not have it
	reserved := w.reserve(f.ns, "reserved", "")
	late.getsOut("isolated")

	// What the backup does not know. First, of the VMs that it has.
	f.moves("moves")
	f.again("again")
	f.gone(f.machines["leaves"])
	delete(f.machines, "leaves")
	f.connected(knows...)
	lost := f.hostOf("cut")
	w.ok(lost.sim.Pause(t.Context()))
	lost.apart.Store(true)
	w.until("another host has the VM of the one that is lost", func(ctx context.Context) error {
		m := f.machines["cut"]
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.Host == lost.sim.Name() || m.Status.State != computev1alpha1.MachineStateRunning {
			return fmt.Errorf("it is %s on %s: %w", m.Status.State, m.Status.Host, err)
		}
		return nil
	})
	f.connected(knows...)
	addresses := map[string][]string{}
	for _, name := range knows {
		addresses[name] = w.addresses(f.machines[name])
	}
	// Then two that are new. One has an interface that the user made, with an address of their choice.
	const address = "10.0.0.77"
	w.interfaceWith(f.ns, "own", address)
	f.startWith("new", ofInterface("own"))
	f.start("short")
	f.connected("new", "short")

	// One needs many ports from now on. The backup knows nothing of that, and never does: that is a matter of the host.
	many := f.blocks("stays", 60)

	// The host of the new one does not hear of the restore.
	silent := f.hostOf("new")
	silent.apart.Store(true)
	time.Sleep(time.Second) // see silence
	talks := w.wire.talk()
	w.restore(backup)
	here := slices.DeleteFunc(slices.Clone(knows), func(name string) bool { return f.hostOf(name) == silent })
	f.connected(here...)
	t.Logf("two hosts did not talk to each other for %v", talks())
	w.until("the user sees what is missing", func(ctx context.Context) error {
		m := f.machines["new"]
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(m.Status.Conditions, computev1alpha1.ConditionNetworkReady); c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "there is no NetworkInterface own") {
			return fmt.Errorf("it says %+v", c)
		}
		return nil
	})

	// The address is free now, so another VM may have it, while the first one still has its port.
	w.interfaceWith(f.ns, "other", address)
	f.startWith("later", ofInterface("other"))
	f.connected("later")
	if as := w.addresses(f.machines["later"]); !slices.Contains(as, address) {
		t.Fatalf("it has %v", as)
	}
	if !w.wire.has(silent, address) {
		t.Fatal("the port of the VM that had the address is closed, so this test shows nothing")
	}

	// Both hosts come back, and close what the state does not name before they take part.
	silent.apart.Store(false)
	lost.apart.Store(false)
	w.ok(lost.sim.Resume(t.Context()))
	w.until("each host may get a VM", w.wire.ready)
	if w.wire.has(silent, address) && f.hostOf("later") != silent {
		t.Error("the VM that lost its network has a port that is open")
	}
	f.connected(append(knows, "later")...)
	f.getsOut("stays")
	if now := f.blocks("stays", 60); fmt.Sprint(now) != fmt.Sprint(many) {
		t.Errorf("stays had the ports %v, and has %v", many, now)
	}
	late.shut("isolated")
	late.connected("isolated")
	late.open()
	late.getsOut("isolated")
	for name, had := range addresses {
		if now := w.addresses(f.machines[name]); fmt.Sprint(now) != fmt.Sprint(had) {
			t.Errorf("the VM %s had the addresses %v, and has %v", name, had, now)
		}
	}

	// A public address of the backup is still theirs. The other one is lost, and nobody took it meanwhile.
	if now := w.reserve(f.ns, "kept", ""); now != kept {
		t.Errorf("the public address was %s, and is %s", kept, now)
	}
	if now := w.reserve(f.ns, "reserved", reserved); now != reserved {
		t.Errorf("they asked for %s again, and have %s", reserved, now)
	}

	// The user makes again what is lost. The address is taken, so it gets another one.
	w.interfaceWith(f.ns, "own", "")
	f.moveOffline("new", "short")
	f.connected(append(knows, "later", "new", "short")...)

	late.gone(late.machines["isolated"])
	late.gone(late.ns)
	f.end()
	f.gone(pool)
}

// reserve makes an IPAddress of the pool with a wish, or with none, if it is not there. It returns the address.
func (w *world) reserve(ns *corev1.Namespace, name, wish string) string {
	w.t.Helper()
	a := &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: name},
		Spec: ovnv1alpha1.IPAddressSpec{PoolRef: ovnv1alpha1.LocalReference{Name: "internet"}, Family: ovnv1alpha1.IPv4, Address: wish}}
	w.ok(client.IgnoreAlreadyExists(w.central.Create(w.t.Context(), a)))
	w.until("the public address "+name+" is ready", func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(a), a); err != nil || !meta.IsStatusConditionTrue(a.Status.Conditions, ovnv1alpha1.ConditionReady) {
			return fmt.Errorf("it says %+v: %w", a.Status, err)
		}
		return nil
	})
	return a.Status.Address
}

func ofInterface(nic string) computev1alpha1.NetworkAttachmentSource {
	return computev1alpha1.NetworkAttachmentSource{ClassName: class, Ref: &computev1alpha1.TypedObjectReference{APIGroup: ovnv1alpha1.GroupName, Kind: ovnv1alpha1.KindNetworkInterface, Name: nic}}
}

// interfaceWith makes a NetworkInterface with this address, or with any.
func (w *world) interfaceWith(ns *corev1.Namespace, name, address string) {
	w.t.Helper()
	at := metav1.ObjectMeta{Namespace: ns.Name, Name: name}
	nic := &ovnv1alpha1.NetworkInterface{ObjectMeta: at, Spec: ovnv1alpha1.NetworkInterfaceSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "subnet"}}}
	if address != "" {
		nic.Spec.Addresses = []string{name}
		w.ok(w.central.Create(w.t.Context(), &ovnv1alpha1.IPAddress{ObjectMeta: at, Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "subnet"}, Address: address}}))
	}
	w.ok(w.central.Create(w.t.Context(), nic))
}

// hostOf is the host that runs a VM of the fleet.
func (f *fleet) hostOf(name string) *host {
	f.w.t.Helper()
	m := f.machines[name]
	f.w.ok(f.w.central.Get(f.w.t.Context(), client.ObjectKeyFromObject(m), m))
	for _, h := range f.w.wire.all() {
		if h.sim.Name() == m.Status.Host {
			return h
		}
	}
	f.w.t.Fatalf("%s runs on %q", name, m.Status.Host)
	return nil
}

// blocks has a VM open so many connections to one destination, and waits until it has the ports for that. These are what it gives back.
func (f *fleet) blocks(name string, needs int) (all []string) {
	f.w.t.Helper()
	h, id := f.hostOf(name), string(f.w.interfaceOf(f.machines[name]).Status.ID)
	f.w.wire.mu.Lock()
	f.w.wire.needs[id] = needs
	f.w.wire.mu.Unlock()
	f.w.until(fmt.Sprintf("%s has the ports for %d connections", name, needs), func(context.Context) error {
		f.w.wire.mu.Lock()
		defer f.w.wire.mu.Unlock()
		all = nil
		ports := 0
		for uid, vpc := range h.sees.VPCs {
			for _, a := range vpc.Endpoints[id].Addresses {
				for _, m := range h.ways.rulesLocked(uid, netip.MustParseAddr(a)) {
					all, ports = append(all, m.String()), ports+m.Size()
				}
			}
		}
		slices.Sort(all)
		if _, open := h.ways.blocksOfLocked(id); ports < 4*needs || open < 2*needs { // with IPv4 and with IPv6 it is less than the half
			return fmt.Errorf("it has %v and %d connections on %s", all, open, h.name)
		}
		return nil
	})
	return all
}

// has says whether a port with this address is open on a host.
func (x *wire) has(h *host, address string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	for name := range h.open {
		if slices.ContainsFunc(h.addressesLocked(name), func(a string) bool { return strings.HasSuffix(a, " "+address) }) {
			return true
		}
	}
	return false
}

// talk watches the hosts that hear of us until it is asked, and says how long two of them did not talk to each other.
func (x *wire) talk() func() time.Duration {
	reach := func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		for _, a := range x.hosts {
			for _, b := range x.hosts {
				if a == b || a.apart.Load() || b.apart.Load() {
					continue
				}
				if to, there := a.sees.Hosts[b.name]; !there || len(to.DroppedFor) > 0 {
					return false
				}
			}
		}
		return true
	}
	ctx, cancel := context.WithCancel(x.w.t.Context())
	done, longest := make(chan struct{}), time.Duration(0)
	go func() {
		defer close(done)
		last := time.Now()
		every(ctx, 20*time.Millisecond, func() {
			if longest = max(longest, time.Since(last)); reach() {
				last = time.Now()
			}
		})
	}()
	return func() time.Duration { cancel(); <-done; return longest }
}
