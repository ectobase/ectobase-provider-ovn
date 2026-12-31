// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// restored is what `ectobase-ovn-controller restored` leaves of a backup, whatever that had, and
// then a leader and the HostStates that the controller makes. Nothing is served yet.
func (w *world) restored() {
	ctx := w.t.Context()
	for _, o := range []client.Object{&dataplanev1alpha1.Endpoint{}, &dataplanev1alpha1.TunnelHost{}, &dataplanev1alpha1.HostState{}, &recordv1alpha1.InterfaceRecord{}} {
		must(w.t, w.c.DeleteAllOf(ctx, o))
	}
	h := &recordv1alpha1.History{}
	must(w.t, w.c.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	h.Spec = recordv1alpha1.HistorySpec{ID: string(uuid.NewUUID())}
	must(w.t, w.c.Update(ctx, h))
	for _, a := range w.hosts {
		must(w.t, w.c.Create(ctx, &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: a.name}}))
	}
	w.lead()
}

// serve lets the hosts have the state.
func (w *world) serve() {
	h := &recordv1alpha1.History{}
	must(w.t, w.c.Get(w.t.Context(), client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	h.Spec.Served = true
	must(w.t, w.c.Update(w.t.Context(), h))
}

// right is what central says after a restore: that v has the delegations from these epochs.
func (v vm) right(epochs ...int64) error {
	var valid []*corev1alpha1.Delegation
	for _, e := range epochs {
		d := v.delegation()
		d.BaseEpoch, d.UpToEpoch = e, e+999
		if len(valid) > 0 {
			d.AssignmentUid, d.BaseAttachmentId, d.HandoverFromAssignmentUid = v.name+"-next", v.name+"-next", v.name
		}
		valid = append(valid, d)
	}
	return v.w.b.Restore(v.w.t.Context(), v.name, "eth0", valid)
}

// port is the state of a port of v.
func (v vm) port(epoch int64, host string) string { return v.w.hosts[host].port[v.id(epoch)] }

// The VMs that run on are in the first state that their hosts get. So no port is closed for the
// restore, and no host is ready before that.
func TestARestore(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.restored()
	must(t, v.right(1))
	if r := w.assess(); r != nil {
		t.Fatalf("hosts are ready: %v", r)
	}
	must(t, v.commit(2, "h1", active)) // what core repeats
	w.settle()
	if v.port(2, "h1") != "open" {
		t.Fatal("the port was closed before the host got anything")
	}
	w.serve()
	w.settle()
	if v.port(2, "h1") != "open" || w.place("n") != v.id(2) || len(w.tunnel("h1").Spec.DroppedFor) > 0 {
		t.Fatalf("the VM is off the network: %s, %s, %v", v.port(2, "h1"), w.place("n"), w.tunnel("h1").Spec.DroppedFor)
	}
	w.assess()
	must(t, v.commit(3, "h2", target))
	must(t, v.promote(3))
	w.settle()
	if v.port(2, "h1") == "open" || v.port(3, "h2") != "open" {
		t.Fatal("it does not move any more")
	}
}

// The backup knows nothing of x, which has the interface and the address of v by now, and runs on a
// host without contact. That takes part in nothing before it closed the port.
func TestARestoreGivesOutWhatASilentHostHas(t *testing.T) {
	w := newWorld(t, "h1", "h2", "h3")
	x := w.vm("x", "n")
	must(t, x.commit(2, "h1", active))
	w.settle()
	w.hosts["h1"].silent = true
	w.restored()
	v := w.vm("v", "n")
	w.serve()
	w.settle()
	w.assess()
	must(t, v.commit(2, "h2", active)) // at once: nobody waits for h1
	w.settle()
	if v.port(2, "h2") != "open" || x.port(2, "h1") != "open" {
		t.Fatal("this shows nothing")
	}
	for _, h := range []string{"h2", "h3"} {
		if w.hosts[h].in["c.h1"] {
			t.Fatalf("%s takes packets from h1, which has the address of v too", h)
		}
	}
	// It is back, with a version of the store's first life, which has a higher number.
	h1 := w.hosts["h1"]
	h1.silent, h1.applied = false, &dataplanev1alpha1.Version{History: "first", ResourceVersion: "999999999"}
	h1.say()
	w.reconcile("h1")
	if len(w.tunnel("h1").Spec.DroppedFor) == 0 {
		t.Fatal("it takes part by a version of another history")
	}
	w.settle()
	if x.port(2, "h1") == "open" || len(w.tunnel("h1").Spec.DroppedFor) > 0 {
		t.Fatalf("h1 does not come back as it should: %s, %v", x.port(2, "h1"), w.tunnel("h1").Spec.DroppedFor)
	}
}

// A cell that was away for longer says it later: its VM lost the network until then.
func TestARestoreAndALateCell(t *testing.T) {
	w := newWorld(t, "h1")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.restored()
	must(t, v.right(1))
	w.serve()
	w.settle()
	if v.port(2, "h1") == "open" {
		t.Fatal("the port of a VM that nobody named is open")
	}
	w.assess()
	must(t, v.commit(2, "h1", active))
	w.settle()
	if v.port(2, "h1") != "open" {
		t.Fatal("it does not come back")
	}
}

// What was cut off since the backup stays off: its cell does not repeat its Commit, and its host has
// to close the port to get in again. The Fence is answered at once.
func TestARestoreAfterACutOff(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.hosts["h1"].silent = true
	w.restored()
	must(t, v.right(1))
	w.serve()
	w.settle()
	w.assess()
	must(t, v.fence(2))
	must(t, v.commit(3, "h2", active))
	w.hosts["h1"].silent = false
	w.settle()
	if v.port(2, "h1") == "open" || v.port(3, "h2") != "open" {
		t.Fatalf("%s and %s", v.port(2, "h1"), v.port(3, "h2"))
	}
	refused(t, v.commit(2, "h1", active), eristatus.ReasonFenced, "the run that was cut off")
}

// In the middle of a live move both runs come back, and it goes on. If the target is to be the active
// one already, it is once the source is gone, whoever comes first.
func TestARestoreInTheMiddleOfAMove(t *testing.T) {
	for name, again := range map[string]func(t *testing.T, w *world, v vm){
		"before the Promote": func(t *testing.T, w *world, v vm) {
			refused(t, v.commit(3, "h2", target), eristatus.ReasonModeConflict, "a target before its source") // it asks again
			must(t, v.commit(2, "h1", active))
			must(t, v.commit(3, "h2", target))
			w.serve()
			w.settle()
			w.assess()
			must(t, v.promote(3))
		},
		"the source first": func(t *testing.T, w *world, v vm) {
			must(t, v.commit(2, "h1", active))
			refused(t, v.commit(3, "h2", active), eristatus.ReasonInUse, "the target before the source is released") // it asks again
			w.serve()
			w.settle()
			w.assess()
			later(t, v.withdraw(2), "the release of the source")
			w.settle()
			must(t, v.withdraw(2))
			must(t, v.commit(3, "h2", active))
		},
		"the target first": func(t *testing.T, w *world, v vm) {
			must(t, v.commit(3, "h2", active))
			refused(t, v.commit(2, "h1", active), eristatus.ReasonStaleEpoch, "the source")
			w.serve()
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "h1", "h2")
			v := w.vm("v", "n")
			must(t, v.commit(2, "h1", active))
			must(t, v.commit(3, "h2", target))
			w.settle()
			w.restored()
			must(t, v.right(1))
			again(t, w, v)
			w.settle()
			if v.port(2, "h1") == "open" || v.port(3, "h2") != "open" {
				t.Fatalf("%s and %s", v.port(2, "h1"), v.port(3, "h2"))
			}
		})
	}
}

// A cell may end a run before anything is served. It is answered at once, as the host takes part in
// nothing, and gets in only with the port closed.
func TestARestoreAndAnEndAtOnce(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.restored()
	must(t, v.right(1))
	must(t, v.commit(2, "h1", active))
	w.reconcile("h1")
	must(t, v.withdraw(2))
	must(t, v.fence(2))
	w.serve()
	w.settle()
	if v.port(2, "h1") == "open" || w.place("n") != "" || len(w.tunnel("h1").Spec.DroppedFor) > 0 {
		t.Fatalf("%s, %q, %v", v.port(2, "h1"), w.place("n"), w.tunnel("h1").Spec.DroppedFor)
	}
}

// Without a right to the interface, a run does not get in, and its cell can clean up. The same right,
// if central gives it later, counts for the next run.
func TestARestoreWithoutARight(t *testing.T) {
	w := newWorld(t, "h1")
	v := w.vm("v", "n")
	must(t, v.commit(2, "h1", active))
	w.settle()
	w.restored()
	must(t, v.right())
	refused(t, v.commit(2, "h1", active), eristatus.ReasonNotDelegated, "a run without a right")
	w.serve()
	w.settle()
	if v.port(2, "h1") == "open" {
		t.Fatal("the port is open")
	}
	refused(t, v.withdraw(2), eristatus.ReasonDelegationEnded, "its end")
	refused(t, v.fence(2), eristatus.ReasonDelegationEnded, "its Fence")
	must(t, v.delegate(v.delegation()))
	w.assess()
	must(t, v.commit(3, "h1", active))
	w.settle()
	if v.port(3, "h1") != "open" {
		t.Fatal("it is not back on the network")
	}
}

// A move to another cell was being prepared: both may be there, and the next one takes over.
func TestARestoreWithTwoRights(t *testing.T) {
	w := newWorld(t, "h1", "h2")
	v := w.vm("v", "n")
	w.restored()
	must(t, v.right(1, 1001))
	must(t, v.right(1, 1001)) // the leader died, and the next one does it once more
	must(t, v.commit(2, "h1", active))
	st := w.record("v").st
	if st.Delegation.AssignmentUID != "v" || st.Prepared == nil || st.Prepared.AssignmentUID != "v-next" {
		t.Fatalf("%+v", st)
	}
}

// What central says wrongly of one interface holds nobody else.
func TestARestoreWithAWrongRight(t *testing.T) {
	w := newWorld(t, "h1")
	v := w.vm("v", "n")
	w.restored()
	must(t, v.right(0))
	if e := w.record("v"); e.st != nil {
		t.Fatalf("it is on record: %+v", e.st)
	}
}
