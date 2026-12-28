// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/fabric"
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

// without is a backup from before the objects of these resources were made.
func (b backup) without(resources ...string) backup {
	b = maps.Clone(b)
	maps.DeleteFunc(b, func(k, _ string) bool {
		return slices.ContainsFunc(resources, func(r string) bool { return strings.Contains(k, "/"+r+"/") })
	})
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
			return fmt.Errorf("it waits for %v %w", h.Spec.WaitsFor, err)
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

// users are the objects of a user that a VM has, and how they were.
type users struct {
	v  *ovnv1alpha1.VPC
	s  *ovnv1alpha1.Subnet
	i  *ovnv1alpha1.NetworkInterface
	as []*ovnv1alpha1.IPAddress
}

func (w *world) of(nic string) users {
	w.Helper()
	u := users{v: vpc("tenant", "main"), s: subnet("tenant", "web", "", "", ""), i: &ovnv1alpha1.NetworkInterface{ObjectMeta: at("tenant", nic)}}
	w.ready(reasonAvailable, u.v, u.s, u.i)
	l := &ovnv1alpha1.IPAddressList{}
	must(w, w.own.List(w.Context(), l, client.InNamespace("tenant")))
	for i := range l.Items {
		if x := &l.Items[i]; x.Status.UsedBy != nil && x.Status.UsedBy.UID == u.i.UID {
			w.ready(reasonAvailable, x)
			u.as = append(u.as, x)
		}
	}
	return u
}

// same waits until the objects are what they were, for the hosts and the VM: at first they are those of
// the backup.
func (w *world) same(u users, nic string) {
	w.Helper()
	eventually(w, "all is as it was", func() error {
		o := w.of(nic)
		if u.v.Status.ID != o.v.Status.ID || u.s.Status.ID != o.s.Status.ID || u.i.Status.ID != o.i.Status.ID || !slices.Equal(u.i.Status.Addresses, o.i.Status.Addresses) ||
			u.s.Spec != o.s.Spec || len(u.as) != len(o.as) || o.i.Status.UsedBy == nil || *u.i.Status.UsedBy != *o.i.Status.UsedBy {
			return fmt.Errorf("they were\n%+v %+v %+v, and are\n%+v %+v %+v", u.v.Status, u.s.Status, u.i, o.v.Status, o.s.Status, o.i)
		}
		for i := range u.as {
			if a, b := u.as[i], o.as[i]; a.Name != b.Name || a.Status.Address != b.Status.Address {
				return fmt.Errorf("it had %+v, and has %+v", a, b)
			}
		}
		return nil
	})
}

// A backup lacks what a running VM uses. The VM stays on the network all the time, all of it is
// made again as it was, and works as if nothing had happened: nobody gets what the VM has, and it
// can be deleted.
func TestMadeAgain(t *testing.T) {
	all := []string{"vpcs", "subnets", "ipaddresses", "networkinterfaces"}
	for name, lost := range map[string][]string{
		"nothing": nil, "VPC": all[:1], "Subnet": all[1:2], "IPAddress": all[2:3], "NetworkInterface": all[3:], "all four": all,
		"everything": append([]string{"vpcstates", "endpoints", "tunnelhosts", "hoststates", "interfacerecords", "claims", "clientcas"}, all...),
	} {
		t.Run(name, func(t *testing.T) {
			w, _, _ := tenant(t)
			w.create(&ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "own"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: "10.0.0.77"}},
				nic("tenant", "nic", "web", "own"))
			m, x := w.up("tenant", "vm", kindInterface, "nic", "a", "h1"), w.up("tenant", "other", kindSubnet, "web", "b", "h1")
			auto := x.interfaceName()
			before, other := w.of("nic"), w.of(auto)
			end, endOther := m.stays(2), x.stays(2)
			w.restore(w.backup().without(lost...))
			w.lead()
			w.served()
			w.same(before, "nic")
			w.same(other, auto)
			late := w.up("tenant", "late", kindSubnet, "web", "a", "h2")
			end()
			endOther()
			for _, i := range w.of(late.interfaceName()).i.Status.Addresses {
				if slices.Contains(before.i.Status.Addresses, i) || slices.Contains(other.i.Status.Addresses, i) {
					t.Fatalf("two VMs have the address %s", i)
				}
			}
			// The user deletes them: that works, and they are not made again.
			x.down()
			late.down()
			must(t, w.own.Delete(t.Context(), before.s))
			w.ready(reasonDeleting, before.s)
			m.down()
			w.nothingBut(before.v)
		})
	}
}

func (v *vm) interfaceName() string {
	return nameOf(kindSubnet, "", ovnv1alpha1.InterfaceUser{UID: v.m.UID, Interface: "eth0"})
}

// The controller is killed after each of its writes, from the first of the restore on until all is
// made again.
func TestMadeAgainInSteps(t *testing.T) {
	w, _, _ := tenant(t)
	w.create(nic("tenant", "nic", "web"))
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	before := w.of("nic")
	end := m.stays(2)
	w.restore(w.backup().without("vpcs", "subnets", "ipaddresses", "networkinterfaces", "vpcstates", "endpoints", "tunnelhosts", "hoststates", "interfacerecords", "claims", "clientcas"))
	lives := 0
	for w.life(1) {
		if lives++; lives == 300 {
			t.Fatal("it does not come to an end")
		}
	}
	t.Logf("%d lives", lives)
	w.lead()
	w.served()
	w.same(before, "nic")
	end()
	m.down()
	w.nothingBut(before.i, before.s, before.v)
}

// nothingBut deletes these and all interfaces and addresses, which stay if they were made again, and
// waits until nothing is left.
func (w *world) nothingBut(os ...client.Object) {
	w.Helper()
	for _, o := range os {
		must(w, client.IgnoreNotFound(w.own.Delete(w.Context(), o)))
	}
	must(w, w.own.DeleteAllOf(w.Context(), &ovnv1alpha1.NetworkInterface{}, client.InNamespace("tenant")))
	must(w, w.own.DeleteAllOf(w.Context(), &ovnv1alpha1.IPAddress{}, client.InNamespace("tenant")))
	w.nothing()
}

// After the restore, and before the lost Subnet is made again, a user makes another one of its
// name. The two are never mixed: the VM keeps its network, and the user is told.
func TestNameTaken(t *testing.T) {
	for name, x := range map[string]struct{ v4, reason, after string }{
		"the same range": {"10.0.0.0/24", reasonOverlaps, reasonAvailable}, "another range": {"10.7.0.0/24", reasonAvailable, reasonAvailable},
	} {
		t.Run(name, func(t *testing.T) {
			w, _, s := tenant(t)
			m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
			end := m.stays(2)
			w.restore(w.backup().without("subnets"))
			taken := subnet("tenant", "web", "main", x.v4, "")
			w.create(taken)
			w.lead()
			w.served()
			w.ready(x.reason, taken)
			eventually(t, "the user is told", func() error {
				must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(taken), taken))
				if c := meta.FindStatusCondition(taken.Status.Conditions, ovnv1alpha1.ConditionNameTaken); c == nil || !strings.Contains(c.Message, "vm") {
					return fmt.Errorf("%+v", taken.Status)
				}
				return nil
			})
			if taken.Status.ID == s.Status.ID {
				t.Fatal("the new Subnet is the lost one")
			}
			// Its VM still moves.
			m.start(3, "h2", target)
			eventually(t, "the target is on record", func() error { return m.committed(3) })
			end()
			m.promote(3)
			eventually(t, "it is on the network at the other host", func() error { return m.on(3) })
			m.down()
			w.ready(x.after, taken)
			eventually(t, "the user is told no more", func() error {
				must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(taken), taken))
				if meta.FindStatusCondition(taken.Status.Conditions, ovnv1alpha1.ConditionNameTaken) != nil {
					return fmt.Errorf("%+v", taken.Status)
				}
				return nil
			})
			n := w.up("tenant", "new", kindSubnet, "web", "a", "h1")
			n.down()
			w.nothingBut(taken, vpc("tenant", "main"))
		})
	}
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
	w.restore(b.without("networkinterfaces")) // it cannot come back below what is being deleted
	w.lead()
	w.served()
	w.says(s, "the Machine vm uses it")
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

// Since the backup a VM moved, and another one got the interface and the address of one that ended.
func TestOldBackup(t *testing.T) {
	w, _, _ := tenant(t)
	w.create(nic("tenant", "nic", "web"))
	moved, first := w.up("tenant", "moved", kindSubnet, "web", "a", "h1"), w.up("tenant", "first", kindInterface, "nic", "b", "h1")
	b := w.backup()
	moved.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return moved.committed(3) })
	moved.promote(3)
	eventually(t, "it is on the network at h2", func() error { return moved.on(3) })
	moved.stop(2)
	first.down()
	second := w.up("tenant", "second", kindInterface, "nic", "b", "h2")
	before := w.of("nic")
	end, end2 := moved.stays(3), second.stays(2)
	w.restore(b)
	w.lead()
	w.served()
	w.same(before, "nic")
	time.Sleep(3 * time.Second)
	end()
	end2()
	moved.down()
	second.down()
	w.nothingBut(before.i, before.s, before.v)
}

// A cell does not answer after a restore. The History names it, and an operator says that it is
// gone. When it comes back, a VM that ran there does not get on the network by itself, and one
// that runs elsewhere by now is safe from it.
func TestLateCell(t *testing.T) {
	w, _, _ := tenant(t)
	here, there := w.up("tenant", "here", kindSubnet, "web", "a", "h1"), w.up("tenant", "there", kindSubnet, "web", "b", "h1")
	both, moved := w.up("tenant", "both", kindSubnet, "web", "b", "h2"), w.up("tenant", "moved", kindSubnet, "web", "b", "h1")
	b := w.cells["b"]
	id := w.history().Spec.ID
	end := here.stays(2)
	old := w.backup()
	moved.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return moved.committed(3) })
	moved.promote(3)
	eventually(t, "it is on the network at h2", func() error { return moved.on(3) })
	moved.stop(2)
	w.restore(old)
	b.away.Store(true)
	for _, h := range b.hosts {
		h.silent.Store(true)
	}
	w.lead()
	eventually(t, "the History names the cell", func() error {
		if h := w.history(); !slices.Equal(h.Spec.WaitsFor, []string{"b"}) || h.Spec.Served {
			return fmt.Errorf("%+v", h.Spec)
		}
		return nil
	})
	time.Sleep(4 * time.Second) // longer than anything else has to wait for
	if h := w.history(); h.Spec.Served || h.Spec.ID == id {
		t.Fatalf("%+v", h.Spec)
	}
	must(t, w.own.Patch(t.Context(), w.history(), client.RawPatch(types.MergePatchType, []byte(`{"spec":{"goneCells":["b"]}}`))))
	w.served()
	end()

	// Central gives one of its VMs to the other cell.
	first := both.runs[2]
	both.lost()
	both.give("a", 3000, nil)
	eventually(t, "it is delegated again", both.delegated)
	both.start(3001, "h2", active)
	eventually(t, "it is on the network in the other cell", func() error { return both.on(3001) })
	end = both.stays(3001)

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
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		if b.hosts["h1"].has(there.runs[2].BackendAttachmentID()) || b.hosts["h2"].has(first.BackendAttachmentID()) {
			t.Fatal("a VM of the late cell got on the network by itself")
		}
	}
	end()
	i := &ovnv1alpha1.NetworkInterface{ObjectMeta: at("tenant", there.interfaceName())}
	eventually(t, "the user of the VM that is off is told", func() error {
		must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(i), i))
		if !meta.IsStatusConditionTrue(i.Status.Conditions, ovnv1alpha1.ConditionOffNetwork) {
			return fmt.Errorf("%+v", i.Status)
		}
		return nil
	})
	// The backup does not know the run of the third one, so nobody cut it off. Its cell commits it
	// anew, and may, as central still says that the VM runs there.
	eventually(t, "it is on the network", func() error { return moved.on(3) })
	// A new start of the first one works.
	there.stop(2)
	there.start(3, "h1", active)
	eventually(t, "it is on the network", func() error { return there.on(3) })
}

// A second try of the step changes nothing but the ID, and another etcd is refused.
func TestRestored(t *testing.T) {
	w := newWorld(t)
	e := w.etcd()
	if err := Restored(t.Context(), e); err == nil {
		t.Fatal("an etcd without a History was taken")
	}
	w.create(&recordv1alpha1.History{ObjectMeta: at("", recordv1alpha1.HistoryName), Spec: recordv1alpha1.HistorySpec{ID: "first", Served: true, WaitsFor: []string{"a"}, GoneCells: []string{"b"}}})
	for range 2 {
		must(t, Restored(t.Context(), e))
		if h := w.history().Spec; h.ID == "" || h.ID == "first" || h.Served || len(h.WaitsFor)+len(h.GoneCells) > 0 {
			t.Fatalf("%+v", h)
		}
	}
}

// What the restore does before anything is served, without the controllers that come after it and
// would do much of it again.
func TestRestoreFirst(t *testing.T) {
	w, _, _ := tenant(t)
	here, there := w.up("tenant", "here", kindSubnet, "web", "a", "h1"), w.up("tenant", "there", kindSubnet, "web", "b", "h2")
	there.start(3, "h1", target)
	eventually(t, "the target is on record", func() error { return there.committed(3) })
	contexts := map[string]ovncontext.Context{}
	for _, v := range []*vm{here, there} {
		c, err := ovncontext.Decode(v.base.Status.Context)
		must(t, err)
		contexts[string(v.m.UID)] = c
	}
	states := &dataplanev1alpha1.VPCStateList{}
	must(t, w.own.List(t.Context(), states))
	w.restore(w.backup().without("vpcs", "subnets", "ipaddresses", "networkinterfaces", "vpcstates", "endpoints", "tunnelhosts", "hoststates", "interfacerecords", "claims"))

	var found []fabric.Found
	r := &restore{c: w.own, live: w.own, central: w.central, claims: claims.New(claims.Config{Client: w.own, Live: w.own}), plugin: plugin, mtu: DefaultMTU, log: slog.New(slog.DiscardHandler),
		cell: func(_ context.Context, c *computev1alpha1.ComputeCell) (client.Reader, error) {
			return admin(c.Name), nil
		},
		reopen: func(_ context.Context, f []fabric.Found) ([]fabric.Held, error) { found = f; return nil, nil }}
	var none []fabric.Found
	served, err := r.step(t.Context(), &none)
	if must(t, err); !served || len(found) != 2 {
		t.Fatalf("served %v, found %+v", served, found)
	}
	for _, f := range found {
		c := contexts[f.MachineID]
		v, runs := here, []recordv1alpha1.RunState{recordv1alpha1.RunPlaced}
		if f.MachineID == string(there.m.UID) {
			v, runs = there, []recordv1alpha1.RunState{recordv1alpha1.RunPlaced, recordv1alpha1.RunTarget}
		}
		if d := f.Delegation; d == nil || d.AssignmentUID != string(v.base.Spec.InstanceUID) || d.UpToEpoch != v.base.Spec.Delegation.UpToEpoch || d.Ended || f.Prepared != nil || f.FencedUpTo != 0 {
			t.Errorf("%s: %+v", v.m.Name, f)
		}
		var states []recordv1alpha1.RunState
		for _, x := range f.Runs {
			if states = append(states, x.State); x.Over || !reflect.DeepEqual(x.Network, c) || !strings.HasPrefix(x.Host, v.cell.cc.Name+".") {
				t.Errorf("%s: %+v", v.m.Name, x)
			}
			h := &dataplanev1alpha1.HostState{}
			must(t, w.own.Get(t.Context(), client.ObjectKey{Name: x.Host}, h))
			if !slices.Equal(h.Spec.VPCs, []types.UID{c.VPC.UID}) {
				t.Errorf("%s may not read the VPC of its VM: %+v", x.Host, h.Spec)
			}
		}
		if slices.Sort(states); !slices.Equal(states, runs) {
			t.Errorf("%s: %v, want %v", v.m.Name, states, runs)
		}
		has := func(scope, value, owner string) {
			t.Helper()
			x := &recordv1alpha1.Claim{}
			must(t, w.own.Get(t.Context(), client.ObjectKey{Name: record.ClaimName(scope, value)}, x))
			if x.Spec.Owner != owner {
				t.Errorf("%s has %s: %+v", owner, value, x.Spec)
			}
		}
		has(record.ScopeNumbers, strconv.Itoa(int(c.VPC.Number)), string(c.VPC.UID))
		has(record.ScopeNumbers, strconv.Itoa(int(c.Subnet.Number)), string(c.Subnet.UID))
		has(record.PortScope(c.Subnet.UID), strconv.Itoa(int(c.Interface.Number)), string(c.Interface.UID))
		for _, a := range c.Addresses {
			has(record.AddressScope(c.Subnet.UID), a.Address, "IPAddress/tenant/"+a.Name)
		}
	}
	again := &dataplanev1alpha1.VPCStateList{}
	must(t, w.own.List(t.Context(), again))
	if len(again.Items) != 1 || !reflect.DeepEqual(again.Items[0].Spec, states.Items[0].Spec) {
		t.Fatalf("%+v, was %+v", again.Items, states.Items)
	}
}

// Which of the ranges that central gave to cells counts.
func TestDelegations(t *testing.T) {
	is := func(assignment string, from, upTo int64, by string, withdrawn bool) given {
		return given{DelegationState: subject.DelegationState{AssignmentUID: assignment, BaseEpoch: from, UpToEpoch: upTo, CellUID: "a", BaseAttachmentID: assignment + "-base"}, from: by, withdrawn: withdrawn}
	}
	one, two := is("one", 1, 100, "", false), is("two", 101, 200, "one", false)
	for name, x := range map[string]struct {
		ranges          []given
		active          []string
		ends            []end
		valid, prepared string // "" none, and with a ! at the end that it ended
		fenced          int64
	}{
		"none":                                {},
		"only a Fence":                        {ends: []end{{"one", 100}}, fenced: 100},
		"one":                                 {ranges: []given{one}, valid: "one"},
		"a later one after the first ended":   {ranges: []given{is("two", 101, 200, "", false), one}, valid: "two"},
		"a move that is prepared":             {ranges: []given{two, one}, active: []string{"one"}, valid: "one", prepared: "two"},
		"a move that is done":                 {ranges: []given{one, two}, active: []string{"two"}, valid: "two"},
		"both runs are active for a moment":   {ranges: []given{one, two}, active: []string{"one", "two"}, valid: "two"},
		"a move that was given up":            {ranges: []given{one, is("two", 101, 200, "one", true)}, valid: "one", prepared: "two!"},
		"a move whose source is gone":         {ranges: []given{two}, valid: "one!", prepared: "two"},
		"the source of a move is cut off":     {ranges: []given{one, two}, ends: []end{{"one", 100}}, valid: "one!", prepared: "two", fenced: 100},
		"the target of a move is cut off":     {ranges: []given{one, two}, ends: []end{{"two", 200}}, valid: "one", prepared: "two!"},
		"a target that is cut off, and gone":  {ranges: []given{one}, ends: []end{{"two", 200}}, valid: "one", prepared: "two!"},
		"an earlier one is cut off, and gone": {ranges: []given{is("two", 101, 200, "", false)}, ends: []end{{"one", 100}}, valid: "two", fenced: 100},
		"the only one is cut off":             {ranges: []given{one}, ends: []end{{"one", 100}}, valid: "one!", fenced: 100},
	} {
		t.Run(name, func(t *testing.T) {
			active := map[string]bool{}
			for _, a := range x.active {
				active[a] = true
			}
			valid, prepared, fenced := delegations(x.ranges, active, x.ends)
			say := func(d *subject.DelegationState) string {
				switch {
				case d == nil:
					return ""
				case d.Ended:
					return d.AssignmentUID + "!"
				}
				return d.AssignmentUID
			}
			if say(valid) != x.valid || say(prepared) != x.prepared || fenced != x.fenced {
				t.Errorf("valid %q, prepared %q, fenced %d; want %+v", say(valid), say(prepared), fenced, x)
			}
			if valid != nil && valid.Ended {
				fenced = max(fenced, valid.UpToEpoch) // as Reopen does
			}
			if valid != nil || prepared != nil {
				if _, err := subject.LoadRecord("x", &subject.SubjectState{Version: subject.SubjectStateVersion, Delegation: valid, Prepared: prepared, FencedUpTo: fenced}); err != nil {
					t.Errorf("the backend cannot load it: %v", err)
				}
			}
		})
	}
}

// What the controller has seen of central may be old: a VM ended, and its user deleted all that it
// had. Central is asked before anything is made again.
func TestDeletedIsNotMadeAgain(t *testing.T) {
	w, v, s := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	n, old := w.asks(), grantOf("", m.base)
	n.log = slog.New(slog.DiscardHandler)
	n.grants.replace(central, []*grant{old})
	m.down()
	w.nothingBut(v, s)
	if after, err := n.makeAgain(t.Context(), old.ObjectKey); err != nil || after != 0 {
		t.Fatalf("%v %v", after, err)
	}
	w.nothing()
}
