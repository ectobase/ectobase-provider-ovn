// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	"github.com/ectobase/ectobase/pkg/networkprovider"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

const (
	active = runtimev1alpha1.GrantModeActive
	target = runtimev1alpha1.GrantModeMigrationTarget
)

// tenant is a world with the VPC main and the Subnet web.
func tenant(t *testing.T) (w *world, v *ovnv1alpha1.VPC, s *ovnv1alpha1.Subnet) {
	w, v, s = newWorld(t), vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64")
	w.lead()
	w.create(s, v)
	w.ready(reasonAvailable, v, s)
	return w, v, s
}

// says waits until Ready has a word in its message.
func (w *world) says(o client.Object, word string) {
	w.Helper()
	eventually(w, "Ready says "+word, func() error {
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(o), o); err != nil {
			return err
		}
		if m := w.message(o); !strings.Contains(m, word) {
			return fmt.Errorf("it says %q", m)
		}
		return nil
	})
}

// asks answers Prepare as the controller does.
func (w *world) asks() *network {
	return &network{c: w.own, live: w.own, central: w.central, grants: newGrants(), plugin: plugin, claims: claims.New(claims.Config{Client: w.own, Live: w.own})}
}

// waits says that the grant of v is not given, and that it says why.
func (v *vm) waits(word string) {
	v.w.Helper()
	eventually(v.w, v.m.Name+" waits and is told why", func() error {
		if err := v.delegated(); err == nil {
			v.w.Fatalf("%s got it", v.m.Name)
		}
		// What Prepare says, and nothing before or after it.
		_, says := v.w.asks().Prepare(v.w.Context(), v.base)
		c := meta.FindStatusCondition(v.base.Status.Conditions, runtimev1alpha1.ConditionReady)
		if !errors.Is(says, networkprovider.ErrNotPrepared) || !strings.Contains(says.Error(), word) ||
			c == nil || c.Status != metav1.ConditionFalse || c.Reason != runtimev1alpha1.ReasonAttachmentNotPrepared || c.Message != says.Error() {
			return fmt.Errorf("the grant shows %+v, and Prepare says: %w", c, says)
		}
		return nil
	})
}

// A VM that names a Subnet gets on the network, keeps its interface while it is switched off, and
// all goes with it.
func TestVM(t *testing.T) {
	w, v, s := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	i := nic("tenant", nameOf(kindSubnet, "web", ovnv1alpha1.InterfaceUser{UID: m.m.UID, Interface: "eth0"}), "web")
	w.ready(reasonAvailable, i)
	id, addresses := i.Status.ID, i.Status.Addresses
	if len(addresses) != 2 || i.Status.UsedBy == nil || i.Status.UsedBy.Name != "vm" {
		t.Fatalf("%+v", i.Status)
	}
	m.off()
	w.ready(reasonAvailable, i)
	m.give("b", 2000, nil)
	eventually(t, "it is delegated again", m.delegated)
	m.start(2001, "h2", active)
	eventually(t, "it is on the network", func() error { return m.on(2001) })
	if w.ready(reasonAvailable, i); i.Status.ID != id || !slices.Equal(i.Status.Addresses, addresses) {
		t.Fatalf("it has another interface: %+v", i.Status)
	}
	m.down()
	must(t, w.own.Delete(t.Context(), s))
	must(t, w.own.Delete(t.Context(), v))
	w.nothing()

	for name, cell := range map[string]string{record.FrontProxy: "", record.CellCA("a"): "a", record.CellCA("b"): "b"} {
		ca := &recordv1alpha1.ClientCA{}
		must(t, w.own.Get(t.Context(), client.ObjectKey{Name: name}, ca))
		if ca.Spec.Cell != cell || len(ca.Spec.CABundle) == 0 || cell == "" && !slices.Equal(ca.Spec.Names, []string{"front"}) {
			t.Errorf("%s: %+v", name, ca.Spec)
		}
	}
}

// Who gives up the interface in its spec gives it back, though the VM is there.
func TestInterfaceGivenUp(t *testing.T) {
	w, _, _ := tenant(t)
	i := nic("tenant", "nic", "web")
	w.create(i)
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	m.off()
	if w.ready(reasonAvailable, i); i.Status.UsedBy == nil {
		t.Fatal("a VM that is off lost its interface")
	}
	m.m.Spec.Interfaces = nil
	must(t, w.central.Patch(t.Context(), m.m, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"interfaces":null}}`))))
	eventually(t, "it is free", func() error {
		w.ready(reasonAvailable, i)
		if i.Status.UsedBy != nil {
			return fmt.Errorf("%+v", i.Status.UsedBy)
		}
		return nil
	})
}

// A user deletes what a running VM uses. It stays, says who uses it, takes nobody new, goes by
// itself with the last VM, and is not made again.
func TestDeletedInUse(t *testing.T) {
	for _, what := range []string{"Subnet", "VPC", "NetworkInterface"} {
		t.Run(what, func(t *testing.T) {
			w, v, s := tenant(t)
			i := nic("tenant", "nic", "web")
			w.create(i)
			m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
			var o client.Object
			switch what {
			case "Subnet":
				o = s
			case "VPC":
				o = v
			default:
				o = i
			}
			must(t, w.own.Delete(t.Context(), o))
			w.ready(reasonDeleting, o)
			switch what {
			case "VPC":
				w.says(o, "the Subnet web")
				late := subnet("tenant", "late", "main", "10.9.0.0/24", "")
				w.create(late)
				w.ready(reasonMissing, late)
				w.says(late, "being deleted")
				must(t, w.own.Delete(t.Context(), late))
				w.gone(late)
			case "Subnet":
				w.says(o, "the Machine vm")
				late := nic("tenant", "late", "web")
				w.create(late)
				w.ready(reasonDeleting, late)
				must(t, w.own.Delete(t.Context(), late))
				w.gone(late)
			default:
				w.says(o, "the Machine vm")
			}
			kind, ref := kindInterface, "nic"
			if what == "Subnet" {
				kind, ref = kindSubnet, "web"
			}
			x := w.machine("tenant", "late", kind, ref)
			x.give("a", 1, nil)
			if what == "NetworkInterface" || what == "VPC" {
				x.waits("the Machine vm uses")
			} else {
				x.waits("being deleted")
			}
			// It still moves.
			must(t, m.on(2))
			m.start(3, "h2", target)
			eventually(t, "the target is on record", func() error { return m.committed(3) })
			m.promote(3)
			eventually(t, "it is on the network at the other host", func() error { return m.on(3) })
			x.down()
			m.down()
			if what == "VPC" {
				must(t, w.own.Delete(t.Context(), s))
			}
			if what == "NetworkInterface" {
				w.gone(o)
				must(t, w.own.Delete(t.Context(), s))
				w.gone(s)
			} else {
				must(t, w.own.Delete(t.Context(), i))
				w.gone(i, o)
			}
			must(t, client.IgnoreNotFound(w.own.Delete(t.Context(), v)))
			w.nothing()
		})
	}
}

// All of a namespace goes, in whatever order the deletes come, and whenever its VMs end.
func TestNamespaceGoes(t *testing.T) {
	w := newWorld(t)
	w.lead()
	for round := range 4 {
		a := &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", "own"), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: "10.0.0.77"}}
		all := []client.Object{vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64"), subnet("tenant", "db", "main", "10.0.1.0/24", ""), a, nic("tenant", "nic", "web", "own")}
		rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		w.create(all...)
		w.ready(reasonAvailable, all...)
		ms := []*vm{w.up("tenant", "one", kindInterface, "nic", "a", "h1"), w.up("tenant", "two", kindSubnet, "db", "b", "h1")}
		var steps []func()
		var names []string
		for _, o := range all {
			names = append(names, "delete "+o.GetName())
			steps = append(steps, func() { must(t, client.IgnoreNotFound(w.own.Delete(t.Context(), o))) })
		}
		steps, names = append(steps, func() { // the namespace has these too
			must(t, w.own.DeleteAllOf(t.Context(), &ovnv1alpha1.NetworkInterface{}, client.InNamespace("tenant")))
			must(t, w.own.DeleteAllOf(t.Context(), &ovnv1alpha1.IPAddress{}, client.InNamespace("tenant")))
		}), append(names, "delete the rest")
		for _, m := range ms {
			steps, names = append(steps, m.down), append(names, m.m.Name+" ends")
		}
		order := rand.Perm(len(steps))
		for _, i := range order {
			steps[i]()
		}
		var said []string
		for _, i := range order {
			said = append(said, names[i])
		}
		t.Logf("round %d: %s", round, strings.Join(said, ", "))
		w.nothing()
	}
}

// Two VMs ask for one interface at the same time: one has it, and the other gets it after that.
func TestTwoAsk(t *testing.T) {
	w, _, _ := tenant(t)
	for range 3 {
		i := nic("tenant", "nic", "web")
		w.create(i)
		one, two := w.machine("tenant", "one", kindInterface, "nic"), w.machine("tenant", "two", kindInterface, "nic")
		one.give("a", 1, nil)
		two.give("b", 1, nil)
		var first, second *vm
		eventually(t, "one of them has it", func() error {
			if one.delegated() == nil {
				first, second = one, two
			} else if two.delegated() == nil {
				first, second = two, one
			} else {
				return fmt.Errorf("nobody has it")
			}
			return nil
		})
		second.waits("the Machine " + first.m.Name + " uses")
		first.start(2, "h1", active)
		eventually(t, "it is on the network", func() error { return first.on(2) })
		first.down()
		eventually(t, "the other one has it", second.delegated)
		second.start(2, "h1", active)
		eventually(t, "it is on the network", func() error { return second.on(2) })
		second.down()
		must(t, w.own.Delete(t.Context(), i))
		w.gone(i)
	}
}

// Core serves 16 grants at once, also two of one interface. Those two get the same, and no two VMs do.
func TestAtOnce(t *testing.T) {
	w, v, s := tenant(t)
	var ms []*vm
	var grants []*runtimev1alpha1.NetworkAttachment
	for i := range 8 {
		m := w.machine("tenant", fmt.Sprintf("vm%d", i), kindSubnet, "web")
		for _, epoch := range []int64{1, 2000} {
			m.give("a", epoch, nil)
			grants = append(grants, m.base)
		}
		ms = append(ms, m)
	}
	of := map[string]string{}
	for i, g := range grants {
		eventually(t, g.Name+" is prepared", func() error {
			if err := w.central.Get(t.Context(), client.ObjectKeyFromObject(g), g); err != nil || len(g.Status.Context) > 0 {
				return err
			}
			return fmt.Errorf("%+v", g.Status)
		})
		c, err := ovncontext.Decode(g.Status.Context)
		if other := grants[i/2*2].Status.Context; err != nil || !bytes.Equal(g.Status.Context, other) {
			t.Fatalf("%s got %s and the other grant of its VM %s: %v", g.Name, g.Status.Context, other, err)
		}
		m := ms[i/2].m.Name
		for _, has := range []string{fmt.Sprint("port ", c.Interface.Number), c.Addresses[0].Address, c.Addresses[1].Address} {
			if o := of[has]; o != "" && o != m {
				t.Errorf("%s and %s have both %s", o, m, has)
			}
			of[has] = m
		}
	}
	for i, m := range ms {
		must(t, w.central.Delete(t.Context(), grants[2*i]))
		eventually(t, m.m.Name+" is delegated", m.delegated)
		m.down()
	}
	must(t, w.own.Delete(t.Context(), s))
	must(t, w.own.Delete(t.Context(), v))
	w.nothing()
}

// Of two Subnets that overlap the later one waits, and gets its place when the first goes.
func TestOverlap(t *testing.T) {
	w, _, s := tenant(t)
	late, other := subnet("tenant", "late", "main", "10.0.0.128/25", ""), subnet("tenant", "fine", "main", "10.0.1.0/24", "")
	w.create(late, other)
	w.ready(reasonOverlaps, late)
	w.ready(reasonAvailable, other)
	must(t, w.own.Delete(t.Context(), s))
	w.gone(s)
	w.ready(reasonAvailable, late)
}

func TestAddresses(t *testing.T) {
	w, _, s := tenant(t)
	address := func(name, value string, f ovnv1alpha1.IPFamily) *ovnv1alpha1.IPAddress {
		return &ovnv1alpha1.IPAddress{ObjectMeta: at("tenant", name), Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: "web"}, Address: value, Family: f}}
	}
	mine, any6 := address("mine", "10.0.0.9", ""), address("any6", "", ovnv1alpha1.IPv6)
	same, gateway, last, outside := address("same", "10.0.0.9", ""), address("gw", "10.0.0.1", ""), address("last", "10.0.0.255", ""), address("outside", "10.0.1.1", "")
	w.create(mine)
	w.ready(reasonAvailable, mine)
	w.create(any6, same, gateway, last, outside)
	w.ready(reasonAvailable, any6)
	w.ready(reasonTaken, same)
	w.ready(reasonWrong, gateway, last, outside)

	one, two := nic("tenant", "one", "web", "mine", "any6"), nic("tenant", "two", "web", "mine")
	w.create(one)
	w.ready(reasonAvailable, one)
	if !slices.Equal(one.Status.Addresses, []string{"10.0.0.9", any6.Status.Address}) {
		t.Fatalf("%v", one.Status.Addresses)
	}
	w.create(two)
	w.ready(reasonTaken, two)
	must(t, w.own.Delete(t.Context(), one))
	w.gone(one)
	w.ready(reasonAvailable, two, mine) // it is the user's, and stays
	must(t, w.own.Delete(t.Context(), two))
	must(t, w.own.Delete(t.Context(), mine))
	w.gone(two, mine)
	w.ready(reasonAvailable, same) // once each host applied that it is free

	// A name that the controller would take is the user's.
	w.create(address("three.ipv4", "10.0.0.33", ""))
	three := nic("tenant", "three", "web")
	w.create(three)
	w.ready(reasonTaken, three)
	_ = s
}

// A full Subnet holds only those that find no place.
func TestFull(t *testing.T) {
	w, _, _ := tenant(t)
	small := subnet("tenant", "small", "main", "10.0.2.0/29", "")
	w.create(small)
	w.ready(reasonAvailable, small)
	var all []client.Object
	for i := range 5 {
		all = append(all, nic("tenant", fmt.Sprintf("n%d", i), "small"))
	}
	w.create(all...)
	w.ready(reasonAvailable, all...)
	late := nic("tenant", "late", "small")
	w.create(late)
	w.ready(reasonNotReady, late)
	w.says(late, "none is free")
	must(t, w.own.Delete(t.Context(), all[2]))
	w.ready(reasonAvailable, late)
}

// The number of a Subnet goes back once its VPCState lost it, also if the controller looked at the claim before
// it saw that. Here a Subnet went while there was no controller.
func TestNumberGoesBack(t *testing.T) {
	w, v, _ := tenant(t)
	w.stop()
	state := &dataplanev1alpha1.VPCState{}
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: string(v.Status.ID)}, state))
	const number = dataplane.LastNumber
	state.Spec.Subnets = append(state.Spec.Subnets, dataplanev1alpha1.SubnetState{UID: "lost", Number: number, IPv4: "10.9.0.0/24"})
	must(t, w.own.Update(t.Context(), state))
	value := strconv.Itoa(int(number))
	claim := &recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: record.ClaimName(record.ScopeNumbers, value)},
		Spec: recordv1alpha1.ClaimSpec{Scope: record.ScopeNumbers, Value: value, Owner: "lost", Object: objectKey(kindSubnet, client.ObjectKey{Namespace: "tenant", Name: "lost"})}}
	w.create(claim)
	w.lead()
	eventually(t, "the number goes back", func() error {
		if err := w.own.Get(t.Context(), client.ObjectKeyFromObject(claim), claim); !apierrors.IsNotFound(err) {
			return fmt.Errorf("%v, %+v", err, claim.Spec)
		}
		return nil
	})
}

// A VM moves live, within a cell and to another one, and keeps all that it has.
func TestMoves(t *testing.T) {
	w, _, _ := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	before := m.base.Status.Context
	m.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	m.promote(3)
	eventually(t, "it is on the network at h2", func() error { return m.on(3) })
	m.stop(2)

	from, runs := m.base, m.runs
	a := m.cell
	m.runs = map[int64]*runtimev1alpha1.NetworkAttachment{}
	m.give("b", 2000, from)
	eventually(t, "it is prepared", m.delegated)
	if string(m.base.Status.Context) != string(before) {
		t.Fatalf("it got something else: %s, and had %s", m.base.Status.Context, before)
	}
	m.start(2001, "h1", target)
	eventually(t, "the target is on record", func() error { return m.committed(2001) })
	m.promote(2001)
	must(t, a.Delete(t.Context(), runs[3])) // the source stopped
	eventually(t, "it is on the network in b", func() error { return m.on(2001) })
	eventually(t, "the source lets go", func() error { return isGone(t.Context(), a, runs[3]) })
	wipe(t, a, &runtimev1alpha1.NetworkAttachment{ObjectMeta: at(from.Namespace, from.Name)})
	must(t, w.central.Delete(t.Context(), from))
	eventually(t, "the first grant ends", func() error { return isGone(t.Context(), w.central, from) })
	must(t, m.on(2001))
	m.down()
}

// A host is lost: the VM starts elsewhere with the same interface, and the host gets back in.
func TestLostHost(t *testing.T) {
	w, _, _ := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	h := m.cell.hosts["h1"]
	h.silent.Store(true)
	m.fence(2)
	m.start(3, "h2", active)
	eventually(t, "it is on the network at h2", func() error { return m.on(3) })
	h.silent.Store(false)
	eventually(t, "the host takes part again", func() error {
		th := &dataplanev1alpha1.TunnelHost{}
		if err := w.own.Get(t.Context(), client.ObjectKey{Name: h.name}, th); err != nil {
			return err
		}
		if len(th.Spec.DroppedFor) > 0 {
			return fmt.Errorf("%v", th.Spec.DroppedFor)
		}
		return nil
	})
	if h.has(m.runs[2].BackendAttachmentID()) {
		t.Fatal("the old run is on the network")
	}
	m.down()
}

// What the provider has of a host goes when central has no such host, once nothing of it can be on
// the network. What it has of a cell goes with that.
func TestHostGoes(t *testing.T) {
	w, _, _ := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "b", "h1")
	c := w.cells["b"]
	c.cc.Status.Hosts = nil
	must(t, w.central.Status().Update(t.Context(), c.cc))
	state := func(h string) client.Object {
		return &dataplanev1alpha1.HostState{ObjectMeta: at("", "b."+h)}
	}
	w.gone(state("h2"), &dataplanev1alpha1.TunnelHost{ObjectMeta: at("", "b.h2")})
	if err := isGone(t.Context(), w.own, state("h1")); err == nil {
		t.Fatal("the host went under its VM")
	}
	m.down()
	w.gone(state("h1"))
	must(t, w.central.Delete(t.Context(), c.cc))
	w.gone(&recordv1alpha1.ClientCA{ObjectMeta: at("", record.CellCA("b"))})
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: "a.h1"}, &dataplanev1alpha1.HostState{}))
}

// While a cell does not answer nothing is taken from its VMs, also by a leader that begins then.
func TestCellAway(t *testing.T) {
	w, _, _ := tenant(t)
	m := w.up("tenant", "vm", kindSubnet, "web", "b", "h1")
	w.cells["b"].away.Store(true)
	w.lead()
	other := w.up("tenant", "other", kindSubnet, "web", "a", "h1") // the leader works
	h := &dataplanev1alpha1.HostState{ObjectMeta: at("", "b.h1")}
	// It is looked at again.
	must(t, w.own.Patch(t.Context(), h, client.RawPatch(types.MergePatchType, []byte(`{"spec":{"close":["x"]}}`))))
	time.Sleep(time.Second)
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: "b.h1"}, h))
	if len(h.Spec.VPCs) != 1 || !m.cell.hosts["h1"].has(m.runs[2].BackendAttachmentID()) {
		t.Fatalf("the VM in the cell that is away lost its network: %+v", h.Spec)
	}
	w.cells["b"].away.Store(false)
	other.down()
	m.down()
	eventually(t, "the host has no VPC left", func() error {
		if err := w.own.Get(t.Context(), client.ObjectKey{Name: "b.h1"}, h); err != nil || len(h.Spec.VPCs) > 0 {
			return fmt.Errorf("%v %w", h.Spec.VPCs, err)
		}
		return nil
	})
}

// The controller is killed after a few writes each, all the time that a VM lives, and another one
// goes on. Two are the least for a Commit: without its record, an Endpoint is a leftover for the next
// one.
func TestLifeInSteps(t *testing.T) {
	w := newWorld(t)
	ended, done := make(chan struct{}), make(chan struct{})
	lives := 0
	go func() {
		defer close(done)
		for {
			select {
			case <-ended:
				return
			default:
				w.life(1 + rand.Int64N(4)) // some things need two
				lives++
			}
		}
	}()
	defer func() { close(ended); <-done; t.Logf("%d lives", lives) }()
	v, s := vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", "fd00:0:0:1::/64")
	w.create(s, v)
	w.ready(reasonAvailable, v, s)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	must(t, w.own.Delete(t.Context(), v))
	m.start(3, "h2", target)
	eventually(t, "the target is on record", func() error { return m.committed(3) })
	m.promote(3)
	eventually(t, "it is on the network at the other host", func() error { return m.on(3) })
	m.down()
	must(t, w.own.Delete(t.Context(), s))
	w.nothing()
}

// Of two controllers one leads, by a Lease in the provider's own API, and the other goes on when it
// ends.
func TestLeader(t *testing.T) {
	c, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
	must(t, err)
	l := &coordinationv1.Lease{ObjectMeta: at(DefaultNamespace, LeaderElectionID)}
	must(t, client.IgnoreNotFound(c.Delete(t.Context(), l)))
	w := newWorld(t)
	w.elect = true
	w.lead()
	stop := w.stop
	w.served()
	w.stop = func() {}
	w.lead()
	v, s := vpc("tenant", "main"), subnet("tenant", "web", "main", "10.0.0.0/24", "")
	w.create(v)
	w.ready(reasonAvailable, v)
	second := w.stop
	stop()
	w.stop = second
	w.create(s)
	w.ready(reasonAvailable, s)
	must(t, c.Get(t.Context(), client.ObjectKeyFromObject(l), l))
	if n := l.Spec.LeaseTransitions; n == nil || *n < 1 {
		t.Fatalf("%+v", l.Spec)
	}
}
