// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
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

// ended is the same, once its end was asked for.
func (v vm) ended(epoch int64, host string, state recordv1alpha1.RunState) FoundRun {
	r := v.at(epoch, host, state)
	r.Over = true
	return r
}

// reopen is a Reopen that has to be made again, or not.
func (w *world) reopen(again bool, found ...Found) []Held {
	w.t.Helper()
	held, err := w.b.Reopen(w.t.Context(), found)
	h, err2 := w.b.history(w.t.Context())
	must(w.t, err2)
	if again != errors.Is(err, errNotYet) || !again && err != nil || h.Spec.Served == again {
		w.t.Fatalf("Reopen: %v, served: %v", err, h.Spec.Served)
	}
	return held
}

// open repeats Reopen while the hosts work, as it is with the controllers.
func (w *world) open(found ...Found) []Held {
	w.t.Helper()
	for range 5 {
		held, err := w.b.Reopen(w.t.Context(), found)
		if err == nil {
			return held
		}
		if !errors.Is(err, errNotYet) {
			w.t.Fatal(err)
		}
		w.settle()
		w.clock.Step(10 * time.Second)
		w.settle()
	}
	w.t.Fatal("Reopen does not end")
	return nil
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
	found := v.found(v.ended(2, "h1", recordv1alpha1.RunPlaced), v.at(3, "h2", recordv1alpha1.RunPlaced))
	found.Delegation = d
	w.reopen(true, found)
	w.reconcile("h1")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	w.reopen(false, found)
	w.reopen(false, found)
	if w.place("n") != v.id(3) {
		t.Fatalf("the place is %q", w.place("n"))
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

// Mutation servesBoth: the interface passed on after the backup. If the cell does not say that it
// had asked for the end of the run before, both VMs lose the interface, and nobody else waits.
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
	dv, dx := v.delegation(), x.delegation()
	of := func(f Found, d *subject.DelegationState) Found { f.Delegation = d; return f }
	t.Run("a cell is wrong", func(t *testing.T) {
		w.restore(old)
		both := []Found{of(v.found(v.at(2, "h1", recordv1alpha1.RunPlaced)), dv), of(x.found(x.at(2, "h2", recordv1alpha1.RunPlaced)), dx)}
		w.reopen(true, both...)
		held := w.open(both...)
		if len(held) != 2 || held[0].Attachment != v.id(2) || held[1].Attachment != x.id(2) || w.place("n") != "" {
			t.Fatalf("%v, and the place is %q", held, w.place("n"))
		}
		t.Log(held)
		w.assess()
		for _, o := range []vm{v, x} {
			refused(t, o.commit(2, map[string]string{"v": "h1", "x": "h2"}[o.name], active), eristatus.ReasonFenced, "the VM that lost it")
		}
		must(t, x.commit(3, "h2", active)) // the user starts one of them again
		if w.place("n") != x.id(3) {
			t.Fatalf("the place is %q", w.place("n"))
		}
	})
	w.restore(old)
	found := []Found{of(v.found(v.ended(2, "h1", recordv1alpha1.RunPlaced)), dv), of(x.found(x.at(2, "h2", recordv1alpha1.RunPlaced)), dx)}
	w.reopen(true, found...)
	w.reconcile("h1")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	w.reopen(false, found...)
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
	w.reopen(true)
	w.reconcile("h1")
	w.hosts["h1"].close()
	w.hosts["h1"].say()
	w.reopen(false)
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
	found := v.found(v.ended(2, "h1", recordv1alpha1.RunPlaced))
	found.Delegation = d
	w.reopen(true, found)
	w.reconcile("h1")
	w.hosts["h1"].close()
	w.hosts["h1"].say()
	good := w.b.cfg.Client
	w.b.cfg.Client = refuse{good}
	_, err := w.b.Reopen(t.Context(), []Found{found})
	w.b.cfg.Client = good
	if h, _ := w.b.history(t.Context()); h.Spec.Served && w.place("n") != "" {
		t.Fatalf("it is served, and the place is %s: %v", w.place("n"), err)
	}
	w.reopen(false, found)
	if w.place("n") != "" {
		t.Fatalf("the place is %s", w.place("n"))
	}
}

// A live move that was aborted, and is being cleaned up. The source goes on: only the target is
// over, and it cannot be the target again. That its port is closed or cut off is seen to all the
// same, as nobody knows for sure that it was never open.
func TestARestoreAfterAnAbortedMove(t *testing.T) {
	for name, inBackup := range map[string]bool{"in the backup": true, "after the backup": false} {
		for name2, said := range map[string]bool{"ending": true, "gone": false} {
			if !said && !inBackup {
				continue // nobody knows of it
			}
			t.Run(name+", "+name2, func(t *testing.T) {
				w := newWorld(t, "h1", "h2")
				v := w.vm("v", "n")
				must(t, v.commit(2, "h1", active))
				if inBackup {
					must(t, v.commit(3, "h2", target))
				}
				w.settle()
				d := v.delegation()
				w.restore(w.backup())
				w.hosts["h2"].silent = true
				runs := []FoundRun{v.at(2, "h1", recordv1alpha1.RunPlaced)}
				if said {
					runs = append(runs, v.ended(3, "h2", recordv1alpha1.RunTarget))
				}
				found := v.found(runs...)
				found.Delegation = d
				w.reopen(true, found)
				if held := w.open(found); len(held) > 0 {
					t.Fatalf("held: %v", held)
				}
				if w.place("n") != v.id(2) || w.hosts["h1"].port[v.id(2)] != "open" {
					t.Fatalf("the VM lost its place: %q", w.place("n"))
				}
				w.hosts["h2"].silent = false
				w.settle()
				w.assess()
				must(t, v.commit(2, "h1", active))
				for _, mode := range []corev1alpha1.GrantMode{target, active} {
					if err := v.commit(3, "h2", mode); err == nil {
						t.Fatalf("it is back as %v", mode)
					}
				}
				must(t, v.withdraw(3))
				refused(t, v.promote(3), eristatus.ReasonModeConflict, "a Promote of the target")
				must(t, v.commit(4, "h2", target))
				must(t, v.promote(4))
				w.settle()
				if w.place("n") != v.id(4) || len(w.record("v").runs) != 1 {
					t.Fatalf("the next move: %q, %v", w.place("n"), w.record("v").runs)
				}
			})
		}
	}
}

// Mutation goesByEpochs: the target was promoted, and is over. The cell of the source has not
// heard of it, and says that the source runs.
func TestARestoreAfterAPromotedTargetEnded(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	must(t, v.commit(3, "h2", target))
	w.settle()
	d := v.delegation()
	w.restore(w.backup())
	found := v.found(v.ended(3, "h2", recordv1alpha1.RunPlaced), v.at(2, "h1", recordv1alpha1.RunPlaced))
	found.Delegation = d
	w.reopen(true, found)
	held := w.open(found)
	if len(held) != 1 || held[0].Attachment != v.id(2) || w.place("n") != "" {
		t.Fatalf("held: %v, the place is %q", held, w.place("n"))
	}
	if p := w.hosts["h1"].port[v.id(2)]; p == "open" {
		t.Fatal("the port of the source is open")
	}
}

// The target is to be the active one. Whether that was answered, and in which order the cells
// say it, makes no difference.
func TestARestoreInTheMiddleOfAPromote(t *testing.T) {
	for _, swap := range []bool{false, true} {
		w := newWorld(t, "h1", "h2")
		v := w.vm("v", "n")
		must(t, v.commit(2, "h1", active))
		must(t, v.commit(3, "h2", target))
		w.settle()
		d := v.delegation()
		w.restore(w.backup())
		runs := []FoundRun{v.at(2, "h1", recordv1alpha1.RunPlaced), v.at(3, "h2", recordv1alpha1.RunPlaced)}
		if swap {
			slices.Reverse(runs)
		}
		found := v.found(runs...)
		found.Delegation = d
		w.open(found)
		w.assess()
		must(t, v.promote(3))
		if w.place("n") != v.id(3) {
			t.Fatalf("swapped: %v, the place is %q", swap, w.place("n"))
		}
	}
}

// What one interface has wrong holds only that one. The VM with the good one is served.
func TestARestoreHoldsOnlyWhatIsWrong(t *testing.T) {
	for name, c := range map[string]struct {
		change func(w *world, f *Found)
		held   int
		place  string
	}{
		"a record that cannot be decoded": {func(w *world, _ *Found) {
			o := w.record("v").obj
			o.Spec.Subject = &runtime.RawExtension{Raw: []byte(`{"version":99}`)}
			must(t, w.c.Update(w.t.Context(), o))
		}, 0, "v.2"},
		"a delegation that cannot be": {func(_ *world, f *Found) {
			f.Delegation = &subject.DelegationState{AssignmentUID: "a", UpToEpoch: 7}
		}, 1, "v.2"},
		"neither can be used": {func(w *world, f *Found) {
			o := w.record("v").obj
			o.Spec.Subject = &runtime.RawExtension{Raw: []byte(`{"version":99}`)}
			must(t, w.c.Update(w.t.Context(), o))
			f.Delegation = &subject.DelegationState{AssignmentUID: "a", UpToEpoch: 7}
		}, 1, "v.2"},
		"a run without a host": {func(_ *world, f *Found) {
			f.Runs[0].Attachment, f.Runs[0].Epoch, f.Runs[0].Host = "v.3", 3, "nowhere"
		}, 1, ""},
		"a name that cannot be stored": {func(_ *world, f *Found) { f.Interface = "a b" }, 1, ""},
		"no name":                      {func(_ *world, f *Found) { f.Interface = "" }, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "h1", "h2")
			w.machines["y"] = true
			v, y := w.vm("v", "n"), w.vm("y", "m")
			must(t, v.commit(2, "h1", active))
			must(t, y.commit(2, "h2", active))
			w.settle()
			fv, fy := v.found(v.at(2, "h1", recordv1alpha1.RunPlaced)), y.found(y.at(2, "h2", recordv1alpha1.RunPlaced))
			w.restore(w.backup())
			c.change(w, &fv)
			held := w.open(fv, fy)
			if t.Log(held); len(held) != c.held || w.place("m") != y.id(2) || w.place("n") != c.place {
				t.Fatalf("held: %v, the places: %q and %q", held, w.place("n"), w.place("m"))
			}
			w.assess()
			must(t, y.commit(2, "h2", active))
			if c.held == 0 {
				must(t, v.commit(2, "h1", active))
			}
			if c.place == "" {
				return
			}
			if name == "neither can be used" {
				refused(t, v.fence(2), eristatus.ReasonNotDelegated, "a Fence of the cell")
				end := endOf(v) // central can still end it
				_, err := w.b.Withdraw(t.Context(), end)
				later(t, err, "central's release")
				w.settle()
				_, err = w.b.Withdraw(t.Context(), end)
				must(t, err)
			} else {
				must(t, v.commit(2, "h1", active))
				later(t, v.withdraw(2), "a Withdraw before the host closed the port")
				w.settle()
				must(t, v.withdraw(2))
			}
			if w.place("n") != "" || w.hosts["h1"].port[v.id(2)] == "open" {
				t.Fatal("it is over, and still on the network")
			}
		})
	}
}

// Whatever is found, and whatever the backup has, makes a record that can be stored: nothing
// can stop Reopen for ever.
func TestRestoreAlwaysEnds(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 1))
	states := []recordv1alpha1.RunState{recordv1alpha1.RunTarget, recordv1alpha1.RunPlaced, recordv1alpha1.RunClosing}
	for range 20000 {
		was := &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: "v.eth0"}, Spec: recordv1alpha1.InterfaceRecordSpec{MachineID: "v", Interface: "eth0"}}
		one := map[recordv1alpha1.RunState]bool{}
		f := Found{MachineID: "v", Interface: "eth0", FencedUpTo: rnd.Int64N(3)}
		for epoch := int64(1); epoch < 6; epoch++ {
			id := vm{name: "v"}.id(epoch)
			if s := states[rnd.IntN(3)]; rnd.IntN(2) == 0 && (s == recordv1alpha1.RunClosing || !one[s]) {
				one[s] = true
				was.Spec.Runs = append(was.Spec.Runs, recordv1alpha1.Run{Attachment: id, Epoch: epoch, Host: "c.h", NetworkInterface: "n", State: s})
			}
			if rnd.IntN(2) == 0 {
				r := vm{name: "v", nic: "n"}.at(epoch, "h", states[rnd.IntN(2)])
				r.Over = rnd.IntN(2) == 0
				f.Runs = append(f.Runs, r)
			}
		}
		rnd.Shuffle(len(f.Runs), func(i, j int) { f.Runs[i], f.Runs[j] = f.Runs[j], f.Runs[i] })
		if rnd.IntN(2) == 0 {
			f.Delegation = &subject.DelegationState{AssignmentUID: "a", CellUID: "c", BaseEpoch: 1, BaseAttachmentID: "v", UpToEpoch: 2 + rnd.Int64N(5), Ended: rnd.IntN(2) == 0}
		}
		e, err := decode(was)
		must(t, err)
		e.st = &subject.SubjectState{Version: subject.SubjectStateVersion, FencedUpTo: rnd.Int64N(3), ReleasedTargets: []int64{1 + rnd.Int64N(5)}}
		gone := e.st.ReleasedTargets[0]
		if _, err := e.restore(f, nil); err != nil {
			t.Fatalf("%+v with %+v: %v", was.Spec, f, err)
		}
		if e.st.Active == gone || e.st.Target == gone {
			t.Fatalf("%+v with %+v: the target of epoch %d was released: %+v", was.Spec, f, gone, e.st)
		}
		before := slices.Clone(e.runs)
		e.settle()
		if !slices.Equal(before, e.runs) {
			t.Fatalf("the epochs %+v say something else than %v: %v", e.st, before, e.runs)
		}
		e.compact()
		now := was.DeepCopy()
		now.Spec.Runs = e.runs
		for _, r := range e.runs {
			if r.State == recordv1alpha1.RunClosing && !e.cutOff(r) {
				t.Fatalf("nobody is dropped for %v: %+v", r, e.st)
			}
			if r.State == recordv1alpha1.RunClosing && !over(e.st, r.Epoch) && !slices.Contains(e.st.ReleasedIDs, r.Attachment) {
				t.Fatalf("%v can come back: %+v", r, e.st)
			}
		}
		if errs := validUpdate(t, now, was); len(errs) > 0 {
			t.Fatalf("%+v with %+v: %v", was.Spec, f, errs)
		}
		runs, st := slices.Clone(e.runs), *e.st
		if _, err := e.restore(f, nil); err != nil {
			t.Fatal(err)
		}
		if e.compact(); !slices.Equal(runs, e.runs) || !reflect.DeepEqual(&st, e.st) {
			t.Fatalf("%+v with %+v: once more it is %v %+v, and was %v %+v", was.Spec, f, e.runs, e.st, runs, st)
		}
	}
}

// validUpdate is what the API server says of a write.
func validUpdate(t *testing.T, now, was *recordv1alpha1.InterfaceRecord) field.ErrorList {
	a, b := &record.InterfaceRecord{}, &record.InterfaceRecord{}
	must(t, recordv1alpha1.Convert_v1alpha1_InterfaceRecord_To_record_InterfaceRecord(now, a, nil))
	must(t, recordv1alpha1.Convert_v1alpha1_InterfaceRecord_To_record_InterfaceRecord(was, b, nil))
	return a.ValidateUpdate(t.Context(), b)
}
