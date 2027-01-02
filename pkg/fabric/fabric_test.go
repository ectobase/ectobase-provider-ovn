// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/eristatus"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// Each test that has the name of a mutation of models/tla is the one that this mutation of the
// code would fail.

// The normal case: the host closes the port, says so, and stays in the network. Mutation byTime:
// that time passed says nothing.
func TestFenceWaitsForTheHost(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	if p := w.hosts["h1"].port[v.id(2)]; p != "open" || w.place("n") != v.id(2) {
		t.Fatalf("the port is %s, and the place %q", p, w.place("n"))
	}
	later(t, v.fence(2), "a Fence before the host closed the port")
	if w.place("n") != "" {
		t.Fatal("the interface kept its place")
	}
	w.clock.Step(9 * time.Second)
	w.reconcile("h1")
	later(t, v.fence(2), "a Fence within the limits")
	w.settle()
	must(t, v.fence(2))
	if d := w.tunnel("h1").Spec.DroppedFor; len(d) > 0 {
		t.Fatalf("the host is dropped for %v", d)
	}
	if e := w.record("v"); len(e.runs) > 0 {
		t.Fatalf("the record kept %v", e.runs)
	}
	refused(t, v.commit(2, "h1", active), eristatus.ReasonFenced, "a late Commit")
	must(t, v.commit(3, "h2", active))
}

// The groups of an interface were changed while its VM was off. The VM starts with those of now, from its first
// moment on: the ones in its context are old, and may open more.
func TestStartsWithTheGroupsOfNow(t *testing.T) {
	w := newWorld(t, "h1")
	now, wrong := []string{"closed"}, error(nil)
	w.b.cfg.Groups = func(_ context.Context, c ovncontext.Context) ([]string, error) {
		if c.Interface.UID != "n" {
			t.Errorf("asked for %+v", c.Interface)
		}
		return now, wrong
	}
	v := w.vm("v", "n")
	groups := func() []string {
		ep, err := w.b.endpoint(t.Context(), "n")
		must(t, err)
		if ep == nil {
			return []string{"no Endpoint"}
		}
		return ep.Spec.Groups
	}
	wrong = errors.New("the store does not answer")
	if err := v.commit(2, "h1", active); err == nil || groups()[0] != "no Endpoint" {
		t.Fatalf("it starts without knowing them: %v, %v", err, groups())
	}
	wrong = nil
	must(t, v.commit(2, "h1", active))
	if got := groups(); !slices.Equal(got, now) {
		t.Fatalf("it starts with %v", got)
	}
}

// Mutation waitsForAll: a Fence of a run on a lost host is answered once the drop is on record,
// though h2 never applies it.
func TestFenceIsAnsweredOnceTheDropIsRecorded(t *testing.T) {
	for name, tc := range map[string]struct {
		silent bool
		limit  time.Duration
	}{"no contact": {true, 10 * time.Second}, "no word": {false, 30 * time.Second}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "h1", "h2")
			v := w.vm("v", "n")
			must(t, v.commit(2, "h1", active))
			w.settle()
			w.hosts["h2"].silent, w.hosts["h1"].silent = true, tc.silent
			later(t, v.fence(2), "a Fence")
			w.reconcile("h1")
			for passed := time.Second; passed < tc.limit; passed += time.Second {
				w.clock.Step(time.Second)
				w.hosts["h1"].say() // it lives, and does not close
				if after := w.reconcile("h1"); after <= 0 || after > tc.limit-passed {
					t.Fatalf("after %s: come again in %s", passed, after)
				}
				later(t, v.fence(2), "a Fence before the limit")
			}
			w.clock.Step(time.Second)
			w.reconcile("h1")
			if d := w.tunnel("h1").Spec.DroppedFor; !slices.Equal(d, []string{v.id(2)}) {
				t.Fatalf("dropped for %v", d)
			}
			must(t, v.fence(2))
			w.hosts["h2"].silent = false
			w.settle()
			must(t, v.commit(3, "h2", active))
		})
	}
}

// A Withdraw waits for its host, and drops nobody.
func TestWithdrawDropsNobody(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.hosts["h1"].silent = true
	later(t, v.withdraw(2), "a Withdraw")
	w.reconcile("h1")
	w.clock.Step(time.Hour)
	w.reconcile("h1")
	later(t, v.withdraw(2), "a Withdraw")
	later(t, v.commit(3, "h2", active), "the next run, while the port may be open")
	if d := w.tunnel("h1").Spec.DroppedFor; len(d) > 0 {
		t.Fatalf("dropped for %v", d)
	}
	// Core gives up on the host. The order is old, so nothing has to pass any more.
	later(t, v.fence(2), "a Fence")
	w.reconcile("h1")
	must(t, v.fence(2))
	must(t, v.withdraw(2))
	must(t, v.commit(3, "h2", active))
}

// Mutations backWithOpenPort and backBehind: a dropped host gets back in once it closed all that
// it was dropped for, and is up to date with the other drops.
func TestADroppedHostComesBack(t *testing.T) {
	w := newWorld(t, "h1", "h2", "h3")
	v, x := w.vm("v", "n"), w.vm("x", "m")
	must(t, v.commit(2, "h1", active))
	must(t, x.commit(2, "h3", active))
	w.settle()
	w.hosts["h1"].silent, w.hosts["h3"].silent = true, true
	cut := func(v vm, h string) {
		later(t, v.fence(2), "a Fence")
		w.clock.Step(10 * time.Second)
		w.reconcile(h)
		must(t, v.fence(2))
	}
	cut(v, "h1")
	h1 := w.hosts["h1"]
	h1.silent = false
	out := func(why string) {
		t.Helper()
		w.reconcile("h1")
		if len(w.tunnel("h1").Spec.DroppedFor) == 0 {
			t.Fatal("it is back, and " + why)
		}
		if r := w.assess()["h1"]; r.GetReady() {
			t.Fatal("it is ready, and " + why)
		}
	}
	h1.apply()
	h1.say()
	out("has its port open")
	cut(x, "h3")
	h1.close()
	h1.say()
	out("has not heard that h3 is dropped")
	h1.apply()
	out("did not say so")
	h1.say()
	w.reconcile("h1")
	if d := w.tunnel("h1").Spec.DroppedFor; len(d) > 0 {
		t.Fatalf("it is still dropped for %v", d)
	}
	if r := w.assess()["h1"]; !r.GetReady() {
		t.Fatalf("%s: %s", r.GetReadyReason(), r.GetMessage())
	}
	w.reconcile("h1")
	if hs := h1.state(); len(hs.Spec.Close) > 0 || len(w.record("v").runs) > 0 {
		t.Fatalf("it still has to close %v, and the record has %v", hs.Spec.Close, w.record("v").runs)
	}
}

// Mutation leansSilently: a Fence that relies on a drop for another run says so in the record,
// so the host is not taken back in without this port.
func TestAFenceOnADroppedHostIsOnRecord(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v, x := w.vm("v", "n"), w.vm("x", "m")
	must(t, v.commit(2, "h1", active))
	must(t, x.commit(2, "h1", active))
	w.settle()
	w.hosts["h1"].silent = true
	later(t, v.fence(2), "a Fence")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	must(t, v.fence(2))
	later(t, x.fence(2), "the Fence of the other, which is not on record")
	w.reconcile("h1")
	if d := w.tunnel("h1").Spec.DroppedFor; !slices.Equal(d, []string{v.id(2), x.id(2)}) {
		t.Fatalf("dropped for %v", d)
	}
	must(t, x.fence(2))
}

// Mutation backOnOldFacts: a host is taken back in on what was read, and a drop that came
// between wins.
func TestBackOnOldFacts(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.hosts["h1"].silent = true
	later(t, v.fence(2), "a Fence")
	w.clock.Step(10 * time.Second)
	w.reconcile("h1")
	w.hosts["h1"].silent = false
	old := w.tunnel("h1")
	th := w.tunnel("h1")
	th.Spec.DroppedFor = append(th.Spec.DroppedFor, "another")
	must(t, w.c.Update(t.Context(), th))
	w.hosts["h1"].close()
	w.hosts["h1"].apply()
	w.hosts["h1"].say()
	if err := w.b.takeBack(t.Context(), w.hosts["h1"].state(), old); err != nil {
		t.Fatal(err)
	}
	if len(w.tunnel("h1").Spec.DroppedFor) != 2 {
		t.Fatal("it was taken back in on old facts")
	}
}

// Mutation forgetsSource: the source of a move stays on record until its port is closed, and a
// Fence of it waits.
func TestTheSourceOfAMoveIsNotForgotten(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	must(t, v.commit(3, "h2", target))
	w.settle()
	if p := w.hosts["h2"].port[v.id(3)]; p != "tap" {
		t.Fatalf("the port of the target is %s", p)
	}
	must(t, v.promote(3))
	if w.place("n") != v.id(3) {
		t.Fatalf("the place is %q", w.place("n"))
	}
	later(t, v.withdraw(2), "a Withdraw of the source, whose port is open")
	later(t, v.fence(2), "a Fence of the source, whose port is open")
	w.settle()
	must(t, v.withdraw(2))
	must(t, v.fence(2))
	must(t, v.promote(3))
	if p := w.hosts["h2"].port[v.id(3)]; p != "open" {
		t.Fatalf("the port of the target is %s", p)
	}
}

// A target whose port was never open is over at once, with its host away too.
func TestATargetIsOverAtOnce(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	must(t, v.commit(3, "h2", target))
	w.hosts["h2"].silent = true
	must(t, v.withdraw(3))
	if w.place("n") != v.id(2) || len(w.record("v").runs) != 1 {
		t.Fatalf("place %q, runs %v", w.place("n"), w.record("v").runs)
	}
}

// Mutation handsOverEarly: another VM gets the network interface once no run of the one before
// can be on the network. It keeps number and addresses.
func TestANetworkInterfacePassesOn(t *testing.T) {
	t.Run("the host closed it", func(t *testing.T) {
		w := newWorld(t, "h1", "h2")
		v, x := w.vm("v", "n"), w.vm("x", "n")
		must(t, v.commit(2, "h1", active))
		w.settle()
		later(t, x.commit(2, "h2", active), "a Commit of who comes next, while the VM runs")
		later(t, v.withdraw(2), "a Withdraw")
		later(t, x.commit(2, "h2", active), "a Commit, while the port may be open")
		if len(w.record("x").runs) > 0 {
			t.Fatalf("a refused Commit is on record: %v", w.record("x").runs)
		}
		w.settle()
		must(t, x.commit(2, "h2", active))
		later(t, v.commit(3, "h1", active), "a Commit of the one before")
		if w.place("n") != x.id(2) {
			t.Fatalf("the place is %q", w.place("n"))
		}
	})
	t.Run("the host is dropped", func(t *testing.T) {
		w := newWorld(t, "h1", "h2")
		v, x := w.vm("v", "n"), w.vm("x", "n")
		must(t, v.commit(2, "h1", active))
		w.settle()
		w.hosts["h1"].silent = true
		later(t, v.fence(2), "a Fence")
		later(t, x.commit(2, "h2", active), "a Commit before the drop")
		w.clock.Step(10 * time.Second)
		w.reconcile("h1")
		must(t, x.commit(2, "h2", active))
		// The old host is back: what is closed there takes nothing from the new one.
		w.hosts["h1"].silent = false
		w.settle()
		if w.place("n") != x.id(2) || w.hosts["h1"].port[v.id(2)] != "closed" || len(w.record("v").runs) > 0 {
			t.Fatalf("place %q, old port %s, runs %v", w.place("n"), w.hosts["h1"].port[v.id(2)], w.record("v").runs)
		}
	})
}

// A write by who read before the interface passed on fails.
func TestALatePlaceFails(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v, x := w.vm("v", "n"), w.vm("x", "n")
	must(t, v.commit(2, "h1", active))
	old, err := w.b.endpoint(t.Context(), "n")
	must(t, err)
	later(t, v.fence(2), "a Fence")
	w.settle()
	must(t, x.commit(2, "h2", active))
	old.Spec.Place = &dataplanev1alpha1.Place{Host: "c.h1", Attachment: v.id(2)}
	if err := w.c.Update(t.Context(), old); err == nil {
		t.Fatal("it was written")
	}
}

// Mutations joinsAtOnce and joinsWithOpenPort: a host that was deleted and is back does not
// get in with a port that nobody remembers.
func TestAHostThatIsDeletedAndComesBack(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	if err := w.b.ForgetHost(t.Context(), "c.h1"); err == nil {
		t.Fatal("it was forgotten while a VM runs there")
	}
	w.hosts["h1"].silent = true
	later(t, v.fence(2), "a Fence")
	if err := w.b.ForgetHost(t.Context(), "c.h1"); err == nil {
		t.Fatal("it was forgotten while a port may be open there")
	}
	w.clock.Step(10 * time.Second)
	must(t, w.b.ForgetHost(t.Context(), "c.h1"))
	must(t, v.fence(2))
	if e := w.record("v"); len(e.runs) > 0 {
		t.Fatalf("the record has %v", e.runs)
	}
	port := w.hosts["h1"].port
	w.join("h1", "192.0.2.1")
	h1 := w.hosts["h1"]
	h1.port = port
	in := func() bool {
		w.reconcile("h1")
		th := &dataplanev1alpha1.TunnelHost{}
		return w.c.Get(t.Context(), client.ObjectKey{Name: "c.h1"}, th) == nil && len(th.Spec.DroppedFor) == 0
	}
	h1.say()
	if in() {
		t.Fatal("a new host takes part at once")
	}
	h1.close()
	h1.say()
	if in() {
		t.Fatal("it takes part without having applied the state")
	}
	h1.apply()
	h1.say()
	if !in() || h1.port[v.id(2)] == "open" {
		t.Fatalf("it takes part: %v, its old port is %s", in(), h1.port[v.id(2)])
	}
}

// Mutation countsAtOnce: a host that is behind gets no VM, also if the cell learned before that it
// is ready. It may still have the number of a VPC that is gone, and another VPC has it by now.
func TestAHostThatIsBehindGetsNoVM(t *testing.T) {
	w := newWorld(t, "h1")
	v := w.vm("v", "n")
	hs := w.hosts["h1"].state()
	hs.Spec.VPCs = append(hs.Spec.VPCs, "vpc")
	must(t, w.c.Update(t.Context(), hs))
	hs.Spec.CatchUp = &dataplanev1alpha1.Version{History: "first", ResourceVersion: hs.ResourceVersion}
	must(t, w.c.Update(t.Context(), hs))
	later(t, v.commit(2, "h1", active), "a Commit on a host that is behind")
	w.settle()
	must(t, v.commit(2, "h1", active))
}

// between calls fn after each object that was deleted.
type between struct {
	client.Client
	fn func()
}

func (b between) Delete(ctx context.Context, o client.Object, opts ...client.DeleteOption) error {
	err := b.Client.Delete(ctx, o, opts...)
	b.fn()
	return err
}

// The events of what ForgetHost deletes come at any time, and it may stop at any point. No
// TunnelHost stays: nobody else would ever get its address.
func TestAHostThatLeavesStaysAway(t *testing.T) {
	none := func(t *testing.T, w *world) {
		t.Helper()
		all := &dataplanev1alpha1.TunnelHostList{}
		if must(t, w.c.List(t.Context(), all)); len(all.Items) > 0 {
			t.Fatalf("there is still %s with %s", all.Items[0].Name, all.Items[0].Spec.Address)
		}
	}
	t.Run("an event between", func(t *testing.T) {
		w := newWorld(t, "h1")
		good := w.b.cfg.Client
		w.b.cfg.Client = between{good, func() {
			c := w.b.cfg.Client
			w.b.cfg.Client = good
			w.reconcile("h1")
			w.b.cfg.Client = c
		}}
		must(t, w.b.ForgetHost(t.Context(), "c.h1"))
		none(t, w)
	})
	t.Run("a crash between", func(t *testing.T) {
		w := newWorld(t, "h1", "h2")
		v := w.vm("v", "n")
		must(t, v.commit(2, "h1", active))
		w.settle()
		w.hosts["h1"].silent = true
		later(t, v.withdraw(2), "a Withdraw")
		must(t, w.c.Delete(t.Context(), w.hosts["h1"].state()))
		w.reconcile("h1")
		w.reconcile("h1") // the event that the TunnelHost went
		if e := w.record("v"); len(e.runs) > 0 {
			t.Fatalf("nobody can reach the host any more, and the record has %v", e.runs)
		}
		must(t, w.b.ForgetHost(t.Context(), "c.h2"))
		none(t, w)
	})
	t.Run("a watch that is behind", func(t *testing.T) {
		w := newWorld(t, "h1")
		must(t, w.c.Delete(t.Context(), w.tunnel("h1")))
		hs := w.hosts["h1"].state()
		must(t, w.c.Delete(t.Context(), hs))
		if _, err := w.b.newHost(t.Context(), hs); err != nil {
			t.Log(err)
		}
		w.reconcile("h1") // the event of what it made, or that the HostState is gone
		none(t, w)
	})
}

// Another leader goes on from the record, and gives each host the whole time again.
func TestAnotherLeaderGoesOn(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.hosts["h1"].silent = true
	later(t, v.fence(2), "a Fence")
	w.clock.Step(9 * time.Second)
	w.lead()
	w.reconcile("h1")
	w.clock.Step(9 * time.Second)
	w.reconcile("h1")
	later(t, v.fence(2), "a Fence before the limit of the new leader")
	w.clock.Step(time.Second)
	w.reconcile("h1")
	must(t, v.fence(2))
}

// What a call left half done is finished: the record says it, the Endpoint does not.
func TestHalfDoneIsFinished(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	ep, err := w.b.endpoint(t.Context(), "n")
	must(t, err)
	ep.Spec.Place = nil
	must(t, w.c.Update(t.Context(), ep))
	must(t, w.b.ReconcileInterface(t.Context(), "v.eth0"))
	if w.place("n") != v.id(2) {
		t.Fatalf("the place is %q", w.place("n"))
	}
	// An interface that was taken, and then the Commit was not written.
	x := w.vm("x", "m")
	network := x.network()
	must(t, w.b.take(t.Context(), "x.eth0", "m", &network))
	must(t, w.b.ReconcileInterface(t.Context(), "x.eth0"))
	if ep, err := w.b.endpoint(t.Context(), "m"); err != nil || ep != nil {
		t.Fatalf("it stays: %v, %v", ep, err)
	}
}

func TestCommitIsRefused(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	must(t, v.commit(2, "h1", active))
	refused(t, v.commit(2, "h2", active), eristatus.ReasonConflict, "the same attachment on another host")
	refused(t, v.commit(3, "h2", active), eristatus.ReasonInUse, "the next run beside this one")
	// A host that is dropped gets no VM.
	th := w.tunnel("h2")
	th.Spec.DroppedFor = []string{"y"}
	must(t, w.c.Update(t.Context(), th))
	later(t, v.commit(3, "h2", target), "a Commit on a dropped host")
}

// A host has an address of its own, and may change it while it takes part.
func TestTunnelAddresses(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	w.hosts["h1"].address = "192.0.2.77"
	w.hosts["h1"].say()
	w.reconcile("h1")
	if a := w.tunnel("h1").Spec.Address; a != "192.0.2.77" {
		t.Fatalf("the address is %s", a)
	}
	w.hosts["h2"].address = "192.0.2.77"
	w.hosts["h2"].say()
	if _, err := w.b.ReconcileHost(t.Context(), "c.h2"); err == nil {
		t.Fatal("two hosts have one address")
	}
}

func TestReadiness(t *testing.T) {
	w := newWorld(t, "h1")
	want := func(reason string) {
		t.Helper()
		if r := w.assess()["h1"]; r.GetReadyReason() != reason || r.GetReady() != (reason == "") {
			t.Fatalf("%v %s: %s, want %q", r.GetReady(), r.GetReadyReason(), r.GetMessage(), reason)
		}
	}
	want("")
	hs := w.hosts["h1"].state()
	hs.Spec.CatchUp = &dataplanev1alpha1.Version{History: "first", ResourceVersion: hs.ResourceVersion}
	must(t, w.c.Update(t.Context(), hs))
	want(ReasonBehind)
	w.hosts["h1"].apply()
	w.hosts["h1"].say()
	want("")
	w.hosts["h1"].stuck = true
	w.hosts["h1"].say()
	want(ReasonNotReady)
	w.clock.Step(10 * time.Second)
	want(ReasonNoContact)
	w.hosts["h9"] = w.hosts["h1"]
	if r := w.assess()["h9"]; r.GetReadyReason() != ReasonUnknownHost {
		t.Fatal(r)
	}
}

func TestApplied(t *testing.T) {
	w := newWorld(t, "h1", "h2", "h3", "h4")
	w.hosts["h3"].stuck = true
	// later is a version after all that these hosts applied.
	later := func(hosts ...string) (v dataplanev1alpha1.Version) {
		for v.History = "first"; v.ResourceVersion == "" || slices.ContainsFunc(hosts, func(h string) bool { return number(v.ResourceVersion) <= number(w.hosts[h].applied.ResourceVersion) }); {
			w.clock.Step(time.Second) // else it says the same as before, and that is no new version
			w.hosts["h1"].say()
			v.ResourceVersion = w.hosts["h1"].state().ResourceVersion
		}
		return v
	}
	later("h1")
	w.hosts["h2"].apply()
	w.hosts["h2"].say()
	v := later("h1", "h2", "h3")
	w.hosts["h4"].apply()
	w.hosts["h4"].say()
	w.hosts["h3"].say()
	// h1 is furthest behind, then h2, and h4 is not. h3 is not ready, so nobody waits for it.
	all, notAsked, err := w.b.Applied(t.Context(), v)
	if err != nil || all == nil || *all != *w.hosts["h1"].state().Status.Applied || !slices.Equal(notAsked, []string{"c.h3"}) {
		t.Fatalf("all have %v, not asked %v, %v", all, notAsked, err)
	}
	// What it applied in another life of the store says nothing, however high it is.
	hs := w.hosts["h1"].state()
	hs.Status.Applied = &dataplanev1alpha1.Version{History: "before", ResourceVersion: "999999999"}
	must(t, w.c.Status().Update(t.Context(), hs))
	if all, _, err := w.b.Applied(t.Context(), v); err != nil || all != nil {
		t.Errorf("all have %v, %v", all, err)
	}
	for _, h := range []string{"h1", "h2"} {
		w.hosts[h].apply()
		w.hosts[h].say()
	}
	if all, _, err := w.b.Applied(t.Context(), v); err != nil || all == nil || *all != v {
		t.Errorf("all have %v, and not %v: %v", all, v, err)
	}
}

// The record of a Machine that is gone goes, and a late call does not make a new one.
func TestCollect(t *testing.T) {
	w := newWorld(t, "h1")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	gone := func() bool {
		must(t, w.b.Collect(t.Context()))
		return client.IgnoreNotFound(w.c.Get(t.Context(), client.ObjectKey{Name: "v.eth0"}, &recordv1alpha1.InterfaceRecord{})) == nil && w.record("v").obj.ResourceVersion == ""
	}
	w.machines["v"] = false
	if gone() {
		t.Fatal("a record with a run is gone")
	}
	end := endOf(v)
	_, err := w.b.Withdraw(t.Context(), end)
	later(t, err, "central's release")
	w.settle()
	_, err = w.b.Withdraw(t.Context(), end)
	must(t, err)
	if !gone() {
		t.Fatalf("the record stays: %+v", w.record("v").st)
	}
	refused(t, v.commit(3, "h1", active), eristatus.ReasonDelegationEnded, "a late Commit")
}

// What left the record is still answered for what it was: a Promote is repeated after a lost
// answer, whatever came since.
func TestPromoteOfWhatLeftTheRecord(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	must(t, v.commit(3, "h2", target))
	must(t, v.withdraw(3))
	w.settle()
	refused(t, v.promote(3), "MODE_CONFLICT", "a Promote of the target that was released")
	must(t, v.commit(4, "h2", target))
	must(t, v.promote(4))
	refused(t, v.promote(2), "STALE_EPOCH", "a Promote of the source")
	w.settle()
	_ = v.withdraw(4)
	w.settle()
	must(t, v.withdraw(4))
	if e := w.record("v"); len(e.runs) > 1 {
		t.Fatalf("the record still has %v", e.runs)
	}
	must(t, v.promote(4))
}

// A record of another version cannot be read, so what it fences is unknown. No call about it is
// answered, and each host reports it as an incident. Other VMs are not held up.
func TestARecordThatCannotBeRead(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	w.machines["y"] = true
	v, y := w.vm("v", "n"), w.vm("y", "m")
	must(t, v.commit(2, "h1", active))
	must(t, y.commit(2, "h1", active))
	w.settle()
	o := &recordv1alpha1.InterfaceRecord{}
	must(t, w.c.Get(t.Context(), client.ObjectKey{Name: "v.eth0"}, o))
	o.Spec.Subject.Raw = []byte(`{"version":999}`)
	must(t, w.c.Update(t.Context(), o))
	if v.fence(2) == nil || v.withdraw(2) == nil {
		t.Fatal("a call was answered without the record")
	}
	must(t, w.b.Collect(t.Context()))
	must(t, w.c.Get(t.Context(), client.ObjectKey{Name: "v.eth0"}, o))
	if w.b.ReconcileInterface(t.Context(), "v.eth0") == nil {
		t.Fatal("the controller does not say so")
	}
	for h, r := range w.assess() {
		if r.GetFenceIntegrityHealthy() || len(r.GetIncidents()) != 1 {
			t.Errorf("%s: healthy %v, incidents %v", h, r.GetFenceIntegrityHealthy(), r.GetIncidents())
		}
	}
	later(t, y.fence(2), "a Fence, before its host closed the port")
	w.settle()
	must(t, y.fence(2))
}
