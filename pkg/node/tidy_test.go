// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// noOVN is a host whose OVN does all at once.
type noOVN struct{ taps map[string]bool }

func (noOVN) Apply(context.Context, ovnlocal.State) (ovnlocal.Mistakes, error) {
	return ovnlocal.Mistakes{}, nil
}
func (noOVN) Filled(context.Context) error                       { return nil }
func (noOVN) Settled(context.Context) error                      { return nil }
func (noOVN) Unlimited(context.Context) (string, error)          { return "", nil }
func (noOVN) Close(context.Context, string, string) error        { return nil }
func (noOVN) Health(context.Context) ([]v1alpha1.Checked, error) { return nil, nil }
func (noOVN) Answers(context.Context) error                      { return nil }
func (o noOVN) Ensure(name string, _ int32) error                { o.taps[name] = true; return nil }
func (o noOVN) Delete(name string) error                         { delete(o.taps, name); return nil }
func (o noOVN) List() ([]string, error)                          { return slices.Collect(maps.Keys(o.taps)), nil }
func (noOVN) InUse(string) (bool, error)                         { return false, nil }

// machine is a Node without its loops, whose VPC is in effect. Before the first order it does not know its
// HostState, and tidies nothing.
type machine struct {
	*Node
	t       *testing.T
	dir     string
	ovn     noOVN
	context []byte
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	b, err := ovncontext.Context{
		Namespace: "n", VPC: ovncontext.Numbered{UID: "v", Number: 1000100, Name: "v"},
		Subnet:    ovncontext.Subnet{Numbered: ovncontext.Numbered{UID: "s", Number: 1000101, Name: "s"}, IPv4: "10.0.1.0/24"},
		Interface: ovncontext.Numbered{UID: "i", Number: 5, Name: "i"}, Addresses: []ovncontext.Address{{Name: "a", Address: "10.0.1.5"}},
	}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, dir: t.TempDir(), ovn: noOVN{map[string]bool{}}, context: b}
	m.restart()
	return m
}

func (m *machine) restart() {
	m.t.Helper()
	n, err := New(Config{StateDir: m.dir, Taps: m.ovn, BootID: func() (string, error) { return "b", nil }})
	if err != nil {
		m.t.Fatal(err)
	}
	n.local, n.trouble = m.ovn, ""
	n.effect = &effect{vpcs: map[types.UID]ovnlocal.VPC{"v": {VPCStateSpec: v1alpha1.VPCStateSpec{MTU: 1400, Subnets: []v1alpha1.SubnetState{{UID: "s"}}}}}}
	if m.Node != nil {
		n.follow = m.follow
	}
	m.Node = n
}

func (m *machine) order(ids ...string) {
	items := cache.NewStore(cache.MetaNamespaceKeyFunc)
	_ = items.Add(&v1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: "h", UID: "u"}, Spec: v1alpha1.HostStateSpec{Close: ids}})
	m.follow.own = &feed{copied: copied{items: items}}
	for _, id := range ids {
		if !m.rec.Closed[id] {
			m.close(m.t.Context(), m.ovn, id)
		}
	}
}

func subjectFor(who owner) *corev1alpha1.NetworkSubject {
	return &corev1alpha1.NetworkSubject{MachineId: who.MachineID, Interface: who.Interface}
}

func (m *machine) attach(id string, who owner, mode corev1alpha1.GrantMode) error {
	_, err := m.Attach(m.t.Context(), &networkpluginv1alpha1.AttachRequest{AttachmentId: id, Subject: subjectFor(who), Epoch: who.Epoch, Mode: mode,
		Context: m.context, AcceptedDeviceKinds: []corev1alpha1.DeviceKind{corev1alpha1.DeviceKind_DEVICE_KIND_TAP}})
	return err
}

func (m *machine) promote(id string, who owner) error {
	_, err := m.Promote(m.t.Context(), &networkpluginv1alpha1.PromoteRequest{AttachmentId: id, Subject: subjectFor(who), Epoch: who.Epoch})
	return err
}

func (m *machine) detach(id string, who owner) error {
	_, err := m.Detach(m.t.Context(), &networkpluginv1alpha1.DetachRequest{AttachmentId: id, Subject: subjectFor(who), Epoch: who.Epoch})
	return err
}

const active, target = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE, corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET

// A VM comes to the host again and again. However it ends, only the last time stays in the record, and a
// late call of any other is refused and changes nothing.
func TestTidy(t *testing.T) {
	m := newMachine(t)
	m.order()
	const times = 40
	of := func(i int) (string, owner) { return fmt.Sprintf("x.%d", i), owner{"m", "eth0", int64(i)} }
	for i := 1; i <= times; i++ {
		id, who := of(i)
		switch i % 4 {
		case 0: // as usual
			must(t, m.attach(id, who, active))
			must(t, m.detach(id, who))
		case 1: // a live move that ends, and an order for it
			must(t, m.attach(id, who, target))
			must(t, m.promote(id, who))
			m.order(id)
			must(t, m.detach(id, who))
		case 2: // the Detach is here before the Attach
			must(t, m.detach(id, who))
		case 3: // a live move that comes to nothing, and an order that comes after the end
			must(t, m.attach(id, who, target))
			must(t, m.detach(id, who))
			m.order(id)
		}
	}
	m.order()
	last, who := of(times)
	must(t, m.detach(last, who)) // any change will do
	check := func() {
		t.Helper()
		want := newRecord("b")
		want.Released[last] = released{owner: who}
		s := m.rec.Subjects["m/eth0"]
		want.Subjects["m/eth0"] = s
		if !reflect.DeepEqual(m.rec, want) || s.Active != times || !slices.Equal(s.ReleasedIDs, []string{last}) || len(s.ReleasedTargets)+len(s.Holders) > 0 {
			t.Fatalf("the record is %+v", m.rec)
		}
		if len(m.ovn.taps) > 0 {
			t.Fatalf("taps: %v", m.ovn.taps)
		}
	}
	for range 2 {
		check()
		for i := 1; i < times; i++ {
			id, who := of(i)
			for what, err := range map[string]error{
				"Attach": m.attach(id, who, active), "Attach as target": m.attach(id, who, target), "Promote": m.promote(id, who),
			} {
				if eristatus.Reason(err) != eristatus.ReasonStaleEpoch {
					t.Errorf("a late %s of %s: %v", what, id, err)
				}
			}
			must(t, m.detach(id, who))
			check()
		}
		if err := m.attach(last, who, active); err == nil {
			t.Error("the last one is attached again")
		}
		must(t, m.promote(last, who))
		check()
		m.restart()
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// What is still ordered, or has no epoch, or no later one after it, stays.
func TestTidyKeeps(t *testing.T) {
	m := newMachine(t)
	one, two := owner{"m", "eth0", 1}, owner{"m", "eth0", 2}
	m.order("a.1", "unknown")
	must(t, m.detach("a.1", one))
	must(t, m.detach("no-epoch", owner{"m", "eth0", 0}))
	must(t, m.detach("ended.1", owner{"other", "eth0", 1}))
	must(t, m.attach("a.2", two, active))
	if !m.rec.Closed["a.1"] || len(m.rec.Released) != 3 {
		t.Errorf("a.1 is ordered, and the record is %+v", m.rec)
	}
	m.order("a.2")
	must(t, m.detach("whatever", one)) // any change will do
	if want := map[string]bool{"unknown": true, "a.2": true}; !maps.Equal(m.rec.Closed, want) {
		t.Errorf("closed are %v, not %v", m.rec.Closed, want)
	}
	if got := slices.Sorted(maps.Keys(m.rec.Released)); !slices.Equal(got, []string{"ended.1", "no-epoch"}) {
		t.Errorf("released are %v", got)
	}
	for id, who := range map[string]owner{"unknown": {"new", "eth0", 1}, "no-epoch": {"m", "eth0", 3}, "ended.1": {"other", "eth0", 1}} {
		if err := m.attach(id, who, active); err == nil {
			t.Errorf("%s is attached", id)
		}
	}
}

// One agent tidies, and the other one keeps everything, as it never hears of its HostState. Whatever calls
// come, in whatever order, late or twice, they give the same answers and have the same taps.
func TestTidyChangesNoAnswer(t *testing.T) {
	answers := map[string]int{}
	for seed := range uint64(30) {
		r := rand.New(rand.NewPCG(seed, 0))
		tidies, keeps := newMachine(t), newMachine(t)
		tidies.order()
		dropped := false
		for step := range 80 {
			// Epochs rise slowly, and any earlier one may still come.
			who := owner{fmt.Sprintf("m%d", r.IntN(2)), "eth0", 1 + int64(r.IntN(2+step/10))}
			id := fmt.Sprintf("%s.%d.%d", who.MachineID, who.Epoch, r.IntN(2))
			var what string
			var a, b error
			switch n := r.IntN(10); {
			case n < 3:
				what, a, b = "attach", tidies.attach(id, who, active), keeps.attach(id, who, active)
			case n < 5:
				what, a, b = "attach as target", tidies.attach(id, who, target), keeps.attach(id, who, target)
			case n < 6:
				what, a, b = "promote", tidies.promote(id, who), keeps.promote(id, who)
			case n < 9:
				what, a, b = "detach", tidies.detach(id, who), keeps.detach(id, who)
			default:
				what = "order"
				tidies.order(id)
				keeps.close(t.Context(), keeps.ovn, id)
			}
			if status.Code(a) != status.Code(b) || eristatus.Reason(a) != eristatus.Reason(b) {
				t.Fatalf("seed %d, step %d: %s of %s: %v, and without tidying: %v", seed, step, what, id, a, b)
			}
			if !maps.Equal(tidies.ovn.taps, keeps.ovn.taps) {
				t.Fatalf("seed %d, step %d: taps %v, and without tidying %v", seed, step, tidies.ovn.taps, keeps.ovn.taps)
			}
			answers[what+" "+status.Code(a).String()+" "+eristatus.Reason(a)]++
			dropped = dropped || len(tidies.rec.Released) < len(keeps.rec.Released)
		}
		if !dropped {
			t.Errorf("seed %d: nothing was dropped", seed)
		}
	}
	t.Logf("answers: %v", answers)
}

// fresh is the OVN of a machine whose Open vSwitch never had a bridge: ovn-controller makes it, and starts only once the file is there.
type fresh struct {
	noOVN
	file string
}

func (o fresh) Apply(context.Context, ovnlocal.State) (ovnlocal.Mistakes, error) {
	if _, err := os.Stat(o.file); err != nil {
		return ovnlocal.Mistakes{}, errors.Join(nil, ovnlocal.ErrNoBridge)
	}
	return ovnlocal.Mistakes{}, nil
}

// A new machine that gets a port at once, as there are forwarders, or as it is one.
func TestNewMachine(t *testing.T) {
	o := fresh{file: filepath.Join(t.TempDir(), "filled")}
	f := &ForwarderAgent{cfg: ForwarderConfig{Filled: o.file, Patience: time.Minute}}
	if err := f.tell(t.Context(), o, ovnlocal.State{}); !errors.Is(err, ovnlocal.ErrNoBridge) {
		t.Errorf("a port is there without a bridge: %v", err)
	}
	if err := f.tell(t.Context(), o, ovnlocal.State{}); err != nil {
		t.Errorf("ovn-controller waits for the agent, and the agent for ovn-controller: %v", err)
	}
	// Any other error may be one of OVN's databases, and then ovn-controller has to wait.
	other := filepath.Join(t.TempDir(), "filled")
	if err := filled(t.Context(), other, o, errors.New("no")); err == nil {
		t.Error("the error is gone")
	}
	if _, err := os.Stat(other); err == nil {
		t.Error("ovn-controller starts on databases that do not have everything")
	}
}

// Until the databases are there, there is no OVN. ovnlocal.New returns a pointer, and a nil one is no nil Local.
func TestNoOVNYet(t *testing.T) {
	tries := 0
	f := &ForwarderAgent{ovn: make(bell, 1), cfg: ForwarderConfig{Patience: time.Minute, Connect: func(context.Context) (Local, error) {
		if tries++; tries == 1 {
			return (*ovnlocal.Local)(nil), errors.New("not yet")
		}
		return noOVN{}, nil
	}}}
	done := make(chan struct{})
	go func() { f.connect(t.Context()); close(done) }()
	for over := false; !over; {
		select {
		case <-done:
			over = true
		default:
		}
		f.mu.Lock()
		if f.local != nil && f.noOVN != nil {
			t.Error("it has an OVN that is not there")
			over = true
		}
		f.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
}
