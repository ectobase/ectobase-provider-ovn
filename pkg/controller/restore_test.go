// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// backup is all that is in the provider's etcd.
type backup map[string]string

func (w *world) etcd() *clientv3.Client {
	c, err := clientv3.New(clientv3.Config{Endpoints: []string{storetest.Etcd}})
	must(w, err)
	w.Cleanup(func() { _ = c.Close() })
	return c
}

func (w *world) backup() backup {
	r, err := w.etcd().Get(w.Context(), "/registry/", clientv3.WithPrefix())
	must(w, err)
	b := backup{}
	for _, kv := range r.Kvs {
		b[string(kv.Key)] = string(kv.Value)
	}
	return b
}

// restore ends the controller, puts a backup into the etcd, and does what an operator does.
func (w *world) restore(b backup) {
	w.Helper()
	w.stop()
	w.down.Lock()
	defer w.down.Unlock()
	e := w.etcd()
	_, err := e.Delete(w.Context(), "/registry/", clientv3.WithPrefix())
	must(w, err)
	for k, v := range b {
		_, err := e.Put(w.Context(), k, v)
		must(w, err)
	}
	must(w, Restored(w.Context(), e))
}

func (w *world) history() *recordv1alpha1.History {
	h := &recordv1alpha1.History{}
	must(w, w.own.Get(w.Context(), client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	return h
}

func (w *world) served() {
	w.Helper()
	eventually(w, "the state is served", func() error {
		h := &recordv1alpha1.History{}
		if err := w.own.Get(w.Context(), client.ObjectKey{Name: recordv1alpha1.HistoryName}, h); err != nil || !h.Spec.Served {
			return fmt.Errorf("%+v %w", h.Spec, err)
		}
		return nil
	})
}

// stays fails the test if the run leaves the network before the function it returns is called.
func (v *vm) stays(epoch int64) (end func()) {
	na := v.runs[epoch]
	h := v.cell.hosts[na.Status.HostBinding.HostRef.Name]
	id := na.BackendAttachmentID()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			if !h.has(id) {
				v.w.Errorf("%s lost its network at %s", v.m.Name, h.name)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return func() { cancel(); <-done }
}

// addresses are what a VM has, by central.
func (v *vm) addresses() (as []string) {
	v.w.Helper()
	must(v.w, v.w.central.Get(v.w.Context(), client.ObjectKeyFromObject(v.base), v.base))
	c, err := ovncontext.Decode(v.base.Status.Context)
	must(v.w, err)
	for _, a := range c.Addresses {
		as = append(as, a.Address)
	}
	return as
}

// isOff waits until a run is not on the network at its host.
func (v *vm) isOff(epoch int64) {
	v.w.Helper()
	na := v.runs[epoch]
	eventually(v.w, v.m.Name+" is off the network", func() error {
		if h := v.cell.hosts[na.Status.HostBinding.HostRef.Name]; h.has(na.BackendAttachmentID()) {
			return fmt.Errorf("it is on the network at %s", h.name)
		}
		return nil
	})
}

// hasNone waits until central says why the VM has no network.
func (v *vm) hasNone(what string) {
	v.w.Helper()
	eventually(v.w, "the user of "+v.m.Name+" is told", func() error {
		if err := v.w.central.Get(v.w.Context(), client.ObjectKeyFromObject(v.base), v.base); err != nil {
			return err
		}
		if c := meta.FindStatusCondition(v.base.Status.Conditions, runtimev1alpha1.ConditionReady); c == nil || c.Reason != runtimev1alpha1.ReasonAttachmentNotPrepared || !strings.Contains(c.Message, what) || len(v.base.Status.Context) > 0 {
			return fmt.Errorf("%+v", v.base.Status)
		}
		return nil
	})
}

// again is the next run of a VM, once it has a network again.
func (v *vm) again(old, epoch int64, host string) {
	v.w.Helper()
	eventually(v.w, v.m.Name+" has a network again", func() error {
		wipe(v.w, v.cell, &runtimev1alpha1.NetworkAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: v.base.Namespace, Name: v.base.Name}}) // the copy, of which core would update the status
		return v.delegated()
	})
	v.stop(old)
	v.start(epoch, host, active)
	eventually(v.w, v.m.Name+" is on the network", func() error { return v.on(epoch) })
}

// nothingBut deletes these and all interfaces and addresses, and waits until nothing is left.
func (w *world) nothingBut(os ...client.Object) {
	w.Helper()
	for _, o := range os {
		must(w, client.IgnoreNotFound(w.own.Delete(w.Context(), o)))
	}
	must(w, w.own.DeleteAllOf(w.Context(), &ovnv1alpha1.NetworkInterface{}, client.InNamespace("tenant")))
	must(w, w.own.DeleteAllOf(w.Context(), &ovnv1alpha1.IPAddress{}, client.InNamespace("tenant")))
	w.nothing()
}

// What the backup has stays as it is: the VMs keep their network all the time, and all goes on.
func TestRestore(t *testing.T) {
	w, v, s := tenant(t)
	w.create(&ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "own"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: "10.0.0.77"}},
		nic("tenant", "nic", "web", "own"))
	m, x := w.up("tenant", "vm", kindInterface, "nic", "a", "h1"), w.up("tenant", "other", kindSubnet, "web", "b", "h1")
	id := w.history().Spec.ID
	end, endOther := m.stays(2), x.stays(2)
	w.restore(w.backup())
	w.lead()
	w.served()
	late := w.up("tenant", "late", kindSubnet, "web", "a", "h2")
	time.Sleep(2 * time.Second)
	endOther()
	if w.history().Spec.ID == id {
		t.Fatal("it is the same history")
	}
	for _, a := range late.addresses() {
		if slices.Contains(append(m.addresses(), x.addresses()...), a) {
			t.Fatalf("two VMs have the address %s", a)
		}
	}
	m.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	end()
	m.promote(3)
	eventually(t, "it is on the network at the other host", func() error { return m.on(3) })
	for _, o := range []*vm{m, x, late} {
		o.down()
	}
	w.nothingBut(s, v)
}

// The backup is from before something that a VM uses. Nothing of it comes back by itself: the VM has
// no network, and central says what is missing. Once the user made it again, the next run gets it.
// Whoever has all of its network in the backup notices nothing.
func TestRestoreFromBefore(t *testing.T) {
	w := newWorld(t)
	objects := []func() client.Object{
		func() client.Object { return vpc("tenant", "main") },
		func() client.Object { return subnet("tenant", "web", "main", "10.0.0.0/24", "") },
		func() client.Object {
			return &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "own"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: "10.0.0.77"}}
		},
		func() client.Object { return nic("tenant", "nic", "web", "own") },
	}
	w.lead()
	w.create(vpc("other", "main"), subnet("other", "web", "main", "10.0.0.0/24", ""))
	bystander := w.up("other", "bystander", kindSubnet, "web", "b", "h1")
	var backups []backup
	for _, o := range objects {
		backups = append(backups, w.backup())
		x := o()
		w.create(x)
		w.ready(reasonAvailable, x)
	}
	m, short := w.up("tenant", "vm", kindInterface, "nic", "a", "h1"), w.up("tenant", "short", kindSubnet, "web", "a", "h2")
	epoch := int64(2)
	for i := len(objects) - 1; i >= 0; i-- { // each time a bit older
		t.Logf("without what came after %d objects", i)
		end := bystander.stays(2)
		w.restore(backups[i])
		w.lead()
		w.served()
		m.hasNone("NetworkInterface nic")
		m.isOff(epoch)
		if i <= 1 {
			short.hasNone("Subnet web")
		}
		short.isOff(epoch)
		for _, o := range objects[i:] {
			w.create(o())
		}
		m.again(epoch, epoch+1, "h2")
		short.again(epoch, epoch+1, "h1")
		epoch++
		end()
		if as := m.addresses(); !slices.Equal(as, []string{"10.0.0.77"}) {
			t.Fatalf("it has %v", as)
		}
	}
	for _, o := range []*vm{m, short, bystander} {
		o.down()
	}
	w.nothingBut(subnet("tenant", "web", "", "", ""), vpc("tenant", "main"), subnet("other", "web", "", "", ""), vpc("other", "main"))
}

// A VM whose network is lost can end without it.
func TestRestoreAndTheEnd(t *testing.T) {
	w, _, _ := tenant(t)
	b := w.backup()
	w.create(nic("tenant", "nic", "web"))
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	w.restore(b)
	w.lead()
	w.served()
	m.hasNone("NetworkInterface nic")
	m.stop(2) // the user switches it off
	m.down()
	w.nothingBut(subnet("tenant", "web", "", "", ""), vpc("tenant", "main"))
}

// The user makes something else of the same name before the controller is there. The VM was not
// started with it, so its next run gets it, and the user is told so.
func TestRestoreAndAnotherOfTheName(t *testing.T) {
	w, _, _ := tenant(t)
	b := w.backup()
	i := nic("tenant", "nic", "web")
	w.create(i)
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	w.restore(b)
	i = nic("tenant", "nic", "web")
	w.create(i)
	w.lead()
	w.served()
	m.isOff(2)
	eventually(t, "the user is told", func() error {
		must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(i), i))
		if !meta.IsStatusConditionTrue(i.Status.Conditions, ovnv1alpha1.ConditionOffNetwork) {
			return fmt.Errorf("%+v", i.Status)
		}
		return nil
	})
	m.again(2, 3, "h1")
	eventually(t, "the user is told no more", func() error {
		must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(i), i))
		if meta.FindStatusCondition(i.Status.Conditions, ovnv1alpha1.ConditionOffNetwork) != nil {
			return fmt.Errorf("%+v", i.Status)
		}
		return nil
	})
	m.down()
}

// The controller is killed after one to four writes, again and again, from the first of the restore on. Some things
// need more than one: what it says of an interface changes once it has read the cells.
func TestRestoreInSteps(t *testing.T) {
	w, v, s := tenant(t)
	kept := w.up("tenant", "kept", kindSubnet, "web", "b", "h1")
	b := w.backup()
	w.create(nic("tenant", "nic", "web"))
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	w.restore(b)
	lives := 0
	for w.life(1 + int64(lives%4)) {
		if lives++; lives == 300 {
			t.Fatal("it does not come to an end")
		}
	}
	t.Logf("%d lives", lives)
	w.lead()
	w.served()
	eventually(t, "the VM that the backup has is on the network", func() error { return kept.on(2) })
	m.hasNone("NetworkInterface nic")
	w.create(nic("tenant", "nic", "web"))
	m.again(2, 3, "h1")
	m.down()
	kept.down()
	w.nothingBut(s, v)
}

// What a user deleted under a running VM before the backup stays deleted after it: it goes with the
// VM. What nobody used and was deleted after the backup is there again, as in any backup.
func TestDeletedBeforeRestore(t *testing.T) {
	w, v, s := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	must(t, w.own.Delete(t.Context(), s))
	w.ready(reasonDeleting, s)
	b := w.backup()
	end := m.stays(2)
	w.restore(b)
	w.lead()
	w.served()
	w.ready(reasonDeleting, s)
	time.Sleep(time.Second)
	end()
	m.down()
	w.gone(s)
	w.nothingBut(v)

	// The backup has all of it, and the VM is gone since.
	w.restore(b)
	w.lead()
	w.served()
	w.gone(s)
	w.nothingBut(v)
}

// Since the backup a VM moved, one was cut off, and another one got the interface and the address of
// one that ended.
func TestOldBackup(t *testing.T) {
	w, v, s := tenant(t)
	w.create(nic("tenant", "nic", "web"))
	moved, first := w.up("tenant", "moved", kindSubnet, "web", "a", "h1"), w.up("tenant", "first", kindInterface, "nic", "b", "h1")
	cut := w.up("tenant", "cut", kindSubnet, "web", "b", "h1")
	b := w.backup()
	moved.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return moved.committed(3) })
	moved.promote(3)
	eventually(t, "it is on the network at h2", func() error { return moved.on(3) })
	moved.stop(2)
	first.down()
	second := w.up("tenant", "second", kindInterface, "nic", "b", "h2")
	old := cut.runs[2]
	cut.fence(2)
	cut.start(3, "h2", active)
	eventually(t, "it is on the network at h2", func() error { return cut.on(3) })
	ends := []func(){moved.stays(3), second.stays(2), cut.stays(3)}
	w.restore(b)
	w.lead()
	w.served()
	eventually(t, "the interface has its user", func() error {
		i := nic("tenant", "nic", "")
		must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(i), i))
		if u := i.Status.UsedBy; u == nil || u.UID != second.m.UID {
			return fmt.Errorf("%+v", i.Status)
		}
		return nil
	})
	time.Sleep(3 * time.Second)
	for _, end := range ends {
		end()
	}
	if cut.cell.hosts["h1"].has(old.BackendAttachmentID()) {
		t.Fatal("what was cut off is on the network")
	}
	for _, o := range []*vm{moved, second, cut} {
		o.down()
	}
	w.nothingBut(s, v)
}

// The backup does not know an address that a VM has by now: somebody else gets it, and that VM is
// off the network. It gets another one with its next run.
func TestRestoreGivesAnAddressAway(t *testing.T) {
	w, _, _ := tenant(t)
	b := w.backup()
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	had := m.addresses()
	w.cells["a"].hosts["h1"].silent.Store(true) // and its host is not heard of
	w.restore(b)
	w.lead()
	w.served()
	w.create(&ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "own"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: had[0]}},
		nic("tenant", "nic", "web", "own"))
	next := w.up("tenant", "next", kindInterface, "nic", "b", "h1")
	if as := next.addresses(); as[0] != had[0] {
		t.Fatalf("it has %v, and not %s", as, had[0])
	}
	if th := (&dataplanev1alpha1.TunnelHost{}); w.own.Get(t.Context(), client.ObjectKey{Name: "a.h1"}, th) == nil && len(th.Spec.DroppedFor) == 0 {
		t.Fatal("the host that still has the address takes part")
	}
	w.cells["a"].hosts["h1"].silent.Store(false)
	m.isOff(2)
	m.again(2, 3, "h1")
	if as := m.addresses(); as[0] == had[0] {
		t.Fatalf("two VMs have %s", had[0])
	}
}

// Nobody waits for a cell that does not answer. A VM there has no network until the cell is back, and
// one that runs elsewhere by then is safe from it.
func TestLateCell(t *testing.T) {
	w, _, _ := tenant(t)
	here, there := w.up("tenant", "here", kindSubnet, "web", "a", "h1"), w.up("tenant", "there", kindSubnet, "web", "b", "h1")
	both := w.up("tenant", "both", kindSubnet, "web", "b", "h2")
	b := w.cells["b"]
	end := here.stays(2)
	w.restore(w.backup())
	b.away.Store(true)
	for _, h := range b.hosts {
		h.silent.Store(true)
	}
	w.lead()
	w.served()

	// Central gives one of its VMs to the other cell.
	first := both.runs[2]
	both.lost()
	both.give("a", 3000, nil)
	eventually(t, "it is delegated again", both.delegated)
	both.start(3001, "h2", active)
	eventually(t, "it is on the network in the other cell", func() error { return both.on(3001) })
	endBoth := both.stays(3001)

	b.away.Store(false)
	for _, h := range b.hosts {
		h.silent.Store(false)
	}
	eventually(t, "the hosts of b take part again", func() error {
		for _, h := range b.hosts {
			th := &dataplanev1alpha1.TunnelHost{}
			if err := w.own.Get(t.Context(), client.ObjectKey{Name: h.name}, th); err != nil || len(th.Spec.DroppedFor) > 0 {
				return fmt.Errorf("%s: %v %v", h.name, th.Spec.DroppedFor, err)
			}
		}
		return nil
	})
	eventually(t, "the VM of the late cell is back on the network", func() error { return there.on(2) })
	for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		if b.hosts["h2"].has(first.BackendAttachmentID()) {
			t.Fatal("a VM that runs elsewhere is on the network of the late cell")
		}
	}
	end()
	endBoth()
}

// What says where somebody ran goes from the etcd, and all else stays. A second try changes only the
// ID, and another etcd is refused.
func TestRestored(t *testing.T) {
	w := newWorld(t)
	e := w.etcd()
	if err := Restored(t.Context(), e); err == nil {
		t.Fatal("an etcd without a History was taken")
	}
	w.lead()
	w.create(vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", ""))
	w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	w.stop()
	b, id := w.backup(), w.history().Spec.ID
	for range 2 {
		must(t, Restored(t.Context(), e))
		if h := w.history().Spec; h.ID == "" || h.ID == id || h.Served {
			t.Fatalf("%+v", h)
		}
		id = w.history().Spec.ID
	}
	went, after := map[string]bool{}, w.backup()
	for k := range b {
		if _, there := after[k]; !there {
			went[strings.Join(strings.Split(k, "/")[2:4], "/")] = true
		}
	}
	if got, want := slices.Sorted(maps.Keys(went)), []string{"dataplane.ovn.ectobase.dev/endpoints", "dataplane.ovn.ectobase.dev/hostports", "dataplane.ovn.ectobase.dev/hoststates", "dataplane.ovn.ectobase.dev/tunnelhosts", "record.ovn.ectobase.dev/interfacerecords"}; !slices.Equal(got, want) {
		t.Fatalf("%v went, and not %v", got, want)
	}
}
