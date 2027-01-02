// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
)

// edgeStore is an API with a Forwarder, one host, and one piece of it that begins at first.
type edgeStore struct {
	client.WithWatch
	mu      sync.Mutex
	life    string
	object  bool
	first   int32
	version int
	ports   []*watch.FakeWatcher
}

func (s *edgeStore) Get(_ context.Context, _ client.ObjectKey, o client.Object, _ ...client.GetOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch o := o.(type) {
	case *recordv1alpha1.History:
		o.Spec = recordv1alpha1.HistorySpec{ID: s.life, Served: true}
	case *ovnv1alpha1.Forwarder:
		if !s.object {
			return apierrors.NewNotFound(ovnv1alpha1.SchemeGroupVersion.WithResource("forwarders").GroupResource(), "edge")
		}
		o.Name = "edge"
	}
	return nil
}

func (s *edgeStore) hostPorts() *v1alpha1.HostPorts {
	return &v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: "a.h", ResourceVersion: fmt.Sprint(s.version)},
		Spec: v1alpha1.HostPortsSpec{Pieces: []v1alpha1.HostPiece{{Address: "192.0.2.1", First: s.first, Ports: 64}}}}
}

func (s *edgeStore) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list.SetResourceVersion(fmt.Sprint(s.version))
	switch l := list.(type) {
	case *v1alpha1.TunnelHostList:
		l.Items = []v1alpha1.TunnelHost{{ObjectMeta: metav1.ObjectMeta{Name: "a.h"}, Spec: v1alpha1.TunnelHostSpec{Number: 2}},
			{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: v1alpha1.TunnelHostSpec{Forwarder: "edge", ForwarderNumber: 3, ForwarderMTU: 1400}}}
	case *v1alpha1.HostPortsList:
		l.Items = []v1alpha1.HostPorts{*s.hostPorts()}
	}
	return nil
}

func (s *edgeStore) Watch(_ context.Context, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	if o := (&client.ListOptions{}).ApplyOptions(opts); o.Raw != nil && o.Raw.SendInitialEvents != nil {
		return nil, apierrors.NewInvalid(v1alpha1.SchemeGroupVersion.WithKind("ListOptions").GroupKind(), "", nil) // so it lists
	}
	w := watch.NewFakeWithChanSize(10, false)
	if _, is := list.(*v1alpha1.HostPortsList); is {
		s.mu.Lock()
		s.ports = append(s.ports, w)
		s.mu.Unlock()
	}
	return w, nil
}

// fakeEdge writes down what it is told.
type fakeEdge struct {
	Edge
	did     []string
	late    error // of Settled
	same    bool  // Write finds all as it should be
	settled int
	flows   bool // of There
	silent  bool // the next router
}

func (e *fakeEdge) Found(context.Context) (forward.Found, error) { return forward.Found{}, nil }

func (e *fakeEdge) Write(_ context.Context, t *forward.Table) (bool, error) {
	s := t.History
	for g := range t.Grains {
		s += fmt.Sprintf(" %s:%d", g.Address, g.First)
	}
	if e.same || len(e.did) > 0 && e.did[len(e.did)-1] == s {
		return false, nil
	}
	e.did = append(e.did, s)
	return true, nil
}

func (e *fakeEdge) Settled(context.Context) error {
	e.settled++
	return e.late
}

func (e *fakeEdge) There(ctx context.Context) (bool, error) { return e.flows, ctx.Err() }

func (e *fakeEdge) Routers() (map[bool][]forward.Hop, error) {
	return map[bool][]forward.Hop{true: {{}}}, nil
}
func (e *fakeEdge) Router(ctx context.Context, _ forward.Hop, _ time.Duration) error {
	if e.silent {
		<-ctx.Done()
		return errors.New("it does not answer")
	}
	return nil
}
func (e *fakeEdge) Hosts(context.Context, []int32, time.Duration) (int32, error) {
	return 2, nil
}

func (e *fakeEdge) Needs(map[bool][]forward.Hop, map[bool]bool) (missing, better []string) {
	return nil, nil
}

func (e *fakeEdge) Announce(_ context.Context, ready bool, _ []netip.Prefix) error {
	e.did = append(e.did, fmt.Sprintf("announce %v", ready))
	return nil
}

func (e *fakeEdge) Remove(context.Context) error {
	e.did = append(e.did, "remove")
	return nil
}

// fakeLocal is an OVN that answers.
type fakeLocal struct{ Local }

func (fakeLocal) Answers(context.Context) error { return nil }

// A table is never of two lives of the store, and one that nobody waits for passes nothing on.
func TestForwarderLives(t *testing.T) {
	s, e := &edgeStore{life: "one", object: true, first: 1024, version: 900}, &fakeEdge{}
	f, err := NewForwarder(t.Context(), ForwarderConfig{Name: "edge", API: s, Ask: s, Edge: e, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	pass := func() {
		t.Helper()
		if err := f.bring(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	did := func(want ...string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); len(e.did) < len(want) && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			pass()
		}
		if got := strings.Join(e.did, ", "); got != strings.Join(want, ", ") {
			t.Fatalf("it did %s, not %s", got, strings.Join(want, ", "))
		}
		e.did = nil
	}
	ask := func() {
		t.Helper()
		if err := f.ask(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	did() // it knows nothing yet
	ask()
	did("one 192.0.2.1:1024")

	// The store is restored. A watch already has something from after that, and the agent did not ask again yet.
	s.mu.Lock()
	s.life, s.first, s.version = "two", 2048, 1000
	changes := f.feeds.changes.Load()
	for _, w := range s.ports {
		w.Modify(s.hostPorts())
	}
	s.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); f.feeds.changes.Load() == changes; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the change does not come")
		}
	}
	pass()
	did("two 192.0.2.1:2048")
	if f.applied.History != "two" {
		t.Errorf("it says that it goes by %+v", f.applied)
	}

	// And once more, now without its object.
	s.mu.Lock()
	s.life, s.object = "three", false
	s.mu.Unlock()
	ask()
	pass()
	did("two", "announce false", "remove")
	pass()
	did()

	// Deleted in the same life: it tells everybody, and its table stays for a while.
	s.mu.Lock()
	s.object = true
	s.mu.Unlock()
	ask()
	did("three 192.0.2.1:2048")
	s.mu.Lock()
	s.object = false
	s.mu.Unlock()
	ask()
	pass()
	did("announce false")
	f.mu.Lock()
	f.k.gone = f.k.gone.Add(-drainFor)
	f.mu.Unlock()
	pass()
	did("three", "announce false", "remove")
}

// The provider gives ports to others once every forwarder says that it has the table. So it says that only when no packet goes by an older one.
func TestForwarderSaysTheTableOnceSettled(t *testing.T) {
	s, e := &edgeStore{life: "one", object: true, first: 1024, version: 900}, &fakeEdge{late: errors.New("a round is missing")}
	f, err := NewForwarder(t.Context(), ForwarderConfig{Name: "edge", API: s, Ask: s, Edge: e, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ask(t.Context()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); e.settled < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it asked only %d times whether all packets go by the table", e.settled)
		}
		err = f.bring(t.Context(), false)
	}
	if f.applied != nil || err == nil {
		t.Errorf("packets may still go by an older table, and it says %+v, %v", f.applied, err)
	}
	if f.k.table != "one" {
		t.Error("new packets go by the table, and it does not know")
	}
	e.late = nil
	if err := f.bring(t.Context(), false); err != nil || f.applied == nil || f.applied.History != "one" {
		t.Errorf("all is in effect, and it says %+v, %v", f.applied, err)
	}
	asked := e.settled
	if err := f.bring(t.Context(), true); err != nil || e.settled != asked {
		t.Errorf("nothing changed, and it waits again: %v", err)
	}
}

// The agent before may have ended between its write and the check. So the flows being right is not enough.
func TestForwarderChecksWhatTheLastAgentWrote(t *testing.T) {
	s, e := &edgeStore{life: "one", object: true, first: 1024, version: 900}, &fakeEdge{same: true, late: errors.New("a round is missing")}
	f, err := NewForwarder(t.Context(), ForwarderConfig{Name: "edge", API: s, Ask: s, Edge: e, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ask(t.Context()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); e.settled == 0; time.Sleep(5 * time.Millisecond) {
		if err = f.bring(t.Context(), false); f.applied != nil || time.Now().After(end) {
			t.Fatalf("it did not check, and it says %+v, %v", f.applied, err)
		}
	}
	e.late = nil
	if err := f.bring(t.Context(), false); err != nil || f.applied == nil {
		t.Errorf("all is in effect, and it says %+v, %v", f.applied, err)
	}
}

// An agent that starts leaves what the last one did, as long as the flows are there.
func TestForwarderStartsAndLosesItsFlows(t *testing.T) {
	e := &fakeEdge{flows: true}
	f, err := NewForwarder(t.Context(), ForwarderConfig{Name: "edge", Edge: e, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	f.k, f.numbers, f.public = known{life: "one", object: true, table: "one"}, []int32{2}, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")} // and no OVN yet
	f.s.ready = true
	l := looks{f: f}
	rounds := func() string {
		t.Helper()
		e.did = nil
		for range 20 {
			if err := l.round(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		return strings.Join(slices.Compact(e.did), ", ")
	}
	if did := rounds(); did != "" || !f.s.ready {
		t.Errorf("the flows are there, and it did %q", did)
	}
	e.flows = false
	if did := rounds(); !strings.HasSuffix(did, "announce false") || f.s.ready {
		t.Errorf("the flows are gone, and it did %q", did)
	}
}

// Nobody sends to a forwarder before its flows are in.
func TestForwarderIsNotReadyWithoutFlows(t *testing.T) {
	e := &fakeEdge{}
	f, err := NewForwarder(t.Context(), ForwarderConfig{Name: "edge", Edge: e, Log: logr.Discard()})
	if err != nil {
		t.Fatal(err)
	}
	f.local, f.k, f.numbers, f.public = &fakeLocal{}, known{life: "one", object: true, table: "one"}, []int32{2}, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}
	l := looks{f: f}
	rounds := func() string {
		t.Helper()
		e.did = nil
		for range 20 {
			if err := l.round(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		return strings.Join(slices.Compact(e.did), ", ")
	}
	if did := rounds(); strings.Contains(did, "true") || f.s.ready || f.reason != "NoRules" {
		t.Errorf("it has no flows, and it did %q and is %q", did, f.reason)
	}
	e.flows = true
	if did := rounds(); !strings.Contains(did, "announce true") || !f.s.ready {
		t.Errorf("it has its flows, and it did %q and is %q", did, f.reason)
	}
	e.silent = true // that takes all the time there is, and the other looks are still good
	if did := rounds(); did != "announce false" || f.reason != "NoNextRouter" {
		t.Errorf("the next router does not answer, and it did %q and is %q", did, f.reason)
	}
	e.silent = false
	rounds()
	e.flows = false // Open vSwitch started again, and the flows are not in yet
	if did := rounds(); did != "announce false" || f.s.ready {
		t.Errorf("it lost its flows, and it did %q and is %q", did, f.reason)
	}
}
