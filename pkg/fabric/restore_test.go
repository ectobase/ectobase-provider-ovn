// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/subject"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// backup is all that is in the store.
type backup []client.Object

func (w *world) backup() (b backup) {
	for _, l := range []client.ObjectList{&dataplanev1alpha1.EndpointList{}, &dataplanev1alpha1.TunnelHostList{}, &dataplanev1alpha1.HostStateList{}, &recordv1alpha1.InterfaceRecordList{}} {
		must(w.t, w.c.List(w.t.Context(), l))
		must(w.t, eachItem(l, func(o client.Object) { b = append(b, o.DeepCopyObject().(client.Object)) }))
	}
	return b
}

// restore puts the backup in place of all that there is, in a store with another history.
func (w *world) restore(b backup) {
	w.c = store(w.t)
	ctx := w.t.Context()
	for _, o := range b {
		o = o.DeepCopyObject().(client.Object)
		o.SetResourceVersion("")
		o.SetUID("")
		must(w.t, w.c.Create(ctx, o))
	}
	must(w.t, w.c.Create(ctx, &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: "second"}}))
	w.lead()
}

// found is what a cell says of v: central gave it v, and these runs are there.
func (v vm) found(runs ...FoundRun) Found {
	return Found{MachineID: v.name, Interface: "eth0", FencedUpTo: 1, Runs: runs, Delegation: v.delegation()}
}

func (v vm) delegation() *subject.DelegationState {
	return v.w.record(v.name).st.Delegation
}

func (v vm) at(epoch int64, host string, state recordv1alpha1.RunState) FoundRun {
	return FoundRun{Attachment: v.id(epoch), Epoch: epoch, Host: "c." + host, Network: v.network(), State: state}
}

// Mutations servesAtOnce, answersUnasked and numbersGoOn: nothing is answered, and no host
// counts as up to date, before it is known what runs, and what is over is cut off again.
func TestARestoreAsksFirst(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	old := w.backup()
	d := v.delegation()
	// After the backup: h1 is lost, and v runs on h2.
	w.hosts["h1"].silent = true
	later(t, v.fence(2), "a Fence")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	must(t, v.fence(2))
	must(t, v.commit(3, "h2", active))
	w.settle()
	w.restore(old)
	if w.place("n") != v.id(2) {
		t.Fatal("this backup has nothing old")
	}
	later(t, v.fence(2), "a Fence, unasked")
	later(t, v.fence(1), "a Fence of what nobody has on record")
	later(t, v.withdraw(9), "a Withdraw, unasked")
	later(t, v.commit(3, "h2", active), "a Commit, unasked")
	if r := w.assess(); r != nil {
		t.Fatalf("hosts are ready: %v", r)
	}
	found := v.found(v.at(2, "h1", recordv1alpha1.RunClosing), v.at(3, "h2", recordv1alpha1.RunPlaced))
	found.Delegation = d
	served := func() bool {
		h, err := w.b.history(t.Context())
		must(t, err)
		return h.Spec.Served
	}
	if err := w.b.Reopen(t.Context(), []Found{found}); !errors.Is(err, errNotYet) || served() {
		t.Fatalf("it opens while the old port may be open: %v", err)
	}
	w.reconcile("h1")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	must(t, w.b.Reopen(t.Context(), []Found{found}))
	must(t, w.b.Reopen(t.Context(), []Found{found}))
	if !served() || w.place("n") != v.id(3) {
		t.Fatalf("served %v, the place is %q", served(), w.place("n"))
	}
	w.assess()
	must(t, v.fence(2))
	must(t, v.commit(3, "h2", active))
	// h1 is back, with a version of the store's first life, which has a higher number.
	h1 := w.hosts["h1"]
	h1.silent = false
	h1.applied = &dataplanev1alpha1.Version{History: "first", ResourceVersion: "999999999"}
	h1.close()
	h1.say()
	w.reconcile("h1")
	if len(w.tunnel("h1").Spec.DroppedFor) == 0 {
		t.Fatal("it was taken back in for a version of another history")
	}
	w.settle()
	if d := w.tunnel("h1").Spec.DroppedFor; len(d) > 0 {
		t.Fatalf("it is still dropped for %v", d)
	}
}

// Mutation saysItRuns: the interface passed on after the backup, and the cell had asked for the
// end of the run before.
func TestARestoreAfterTheInterfacePassedOn(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v, x := w.vm("v", "n"), w.vm("x", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	old := w.backup()
	w.hosts["h1"].silent = true
	later(t, v.fence(2), "a Fence")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	must(t, x.commit(2, "h2", active))
	w.settle()
	w.restore(old)
	both := []Found{v.found(v.at(2, "h1", recordv1alpha1.RunPlaced)), x.found(x.at(2, "h2", recordv1alpha1.RunPlaced))}
	twice := func() {
		err := w.b.Reopen(t.Context(), both)
		if h, _ := w.b.history(t.Context()); !errors.Is(err, errInUse) || h.Spec.Served {
			t.Fatalf("one interface for two VMs: %v", err)
		}
		t.Log(err)
	}
	twice()
	twice()
	found := []Found{v.found(v.at(2, "h1", recordv1alpha1.RunClosing)), x.found(x.at(2, "h2", recordv1alpha1.RunPlaced))}
	if err := w.b.Reopen(t.Context(), found); !errors.Is(err, errNotYet) {
		t.Fatalf("it opens: %v", err)
	}
	w.reconcile("h1")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	must(t, w.b.Reopen(t.Context(), found))
	if w.place("n") != x.id(2) {
		t.Fatalf("the place is %q", w.place("n"))
	}
}

// Nobody knows a Machine of the backup any more: all of it is over.
func TestARestoreOfWhatIsGone(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.restore(w.backup())
	if err := w.b.Reopen(t.Context(), nil); !errors.Is(err, errNotYet) {
		t.Fatalf("it opens: %v", err)
	}
	w.reconcile("h1")
	w.hosts["h1"].close()
	w.hosts["h1"].say()
	must(t, w.b.Reopen(t.Context(), nil))
	w.settle()
	if e := w.record("v"); len(e.runs) > 0 || !e.holdsNothing() || w.place("n") != "" {
		t.Fatalf("the record has %v and %+v", e.runs, e.st)
	}
	if !slices.Contains(w.hosts["h1"].closed, v.id(2)) && w.hosts["h1"].port[v.id(2)] != "closed" {
		t.Fatal("the port is open")
	}
}

func eachItem(l client.ObjectList, fn func(client.Object)) error {
	return meta.EachListItem(l, func(o runtime.Object) error { fn(o.(client.Object)); return nil })
}

// refuse fails each write of an Endpoint.
type refuse struct{ client.Client }

func (r refuse) Update(ctx context.Context, o client.Object, opts ...client.UpdateOption) error {
	if _, ok := o.(*dataplanev1alpha1.Endpoint); ok {
		return errLost
	}
	return r.Client.Update(ctx, o, opts...)
}

// It is not served while an Endpoint still names a run that is over, also if that was a write
// that failed: once the run left the record, nobody would know that its port must stay closed.
func TestARestoreServesNoOldPlace(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	d := v.delegation()
	w.restore(w.backup())
	found := v.found(v.at(2, "h1", recordv1alpha1.RunClosing))
	found.Delegation = d
	if err := w.b.Reopen(t.Context(), []Found{found}); !errors.Is(err, errNotYet) {
		t.Fatalf("it opens: %v", err)
	}
	w.reconcile("h1")
	w.hosts["h1"].close()
	w.hosts["h1"].say()
	good := w.b.cfg.Client
	w.b.cfg.Client = refuse{good}
	err := w.b.Reopen(t.Context(), []Found{found})
	w.b.cfg.Client = good
	if h, _ := w.b.history(t.Context()); h.Spec.Served && w.place("n") != "" {
		t.Fatalf("it is served, and the place is %s: %v", w.place("n"), err)
	}
	must(t, w.b.Reopen(t.Context(), []Found{found}))
	if w.place("n") != "" {
		t.Fatalf("the place is %s", w.place("n"))
	}
}
