// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// store is an API with one VPC and one Endpoint. Its watches say nothing, as those of a restored store do that go on from a version
// which it has not reached yet.
type store struct {
	client.WithWatch
	mu                    sync.Mutex
	id, version, endpoint string
	histories             []*watch.FakeWatcher
	// The next list of Endpoints is read, and then its answer waits for held.
	held    chan struct{}
	waiting chan struct{}
}

func (s *store) List(ctx context.Context, list client.ObjectList, _ ...client.ListOption) error {
	s.mu.Lock()
	list.SetResourceVersion(s.version)
	at := metav1.ObjectMeta{Name: "h", ResourceVersion: s.version}
	var held chan struct{}
	switch l := list.(type) {
	case *recordv1alpha1.HistoryList:
		l.Items = []recordv1alpha1.History{{ObjectMeta: at, Spec: recordv1alpha1.HistorySpec{ID: s.id, Served: true}}}
	case *v1alpha1.HostStateList:
		l.Items = []v1alpha1.HostState{{ObjectMeta: at, Spec: v1alpha1.HostStateSpec{VPCs: []types.UID{"v"}}}}
	case *v1alpha1.VPCStateList:
		l.Items = []v1alpha1.VPCState{{ObjectMeta: at}}
	case *v1alpha1.EndpointList:
		at.Name = s.endpoint
		l.Items = []v1alpha1.Endpoint{{ObjectMeta: at}}
		held, s.held = s.held, nil
	}
	s.mu.Unlock()
	if held != nil {
		close(s.waiting)
		<-held
	}
	return nil
}

func (s *store) Watch(_ context.Context, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	if o := (&client.ListOptions{}).ApplyOptions(opts); o.Raw != nil && o.Raw.SendInitialEvents != nil {
		return nil, apierrors.NewInvalid(v1alpha1.SchemeGroupVersion.WithKind("ListOptions").GroupKind(), "", nil) // so it lists
	}
	w := watch.NewFake()
	if _, is := list.(*recordv1alpha1.HistoryList); is {
		s.mu.Lock()
		s.histories = append(s.histories, w)
		s.mu.Unlock()
	}
	return w, nil
}

// The store is restored, and is at an older version than before. The host hears of it once its watch of the History ends, and reads
// everything anew. Nothing of the life before counts then, also not a copy that it was just reading again to catch up.
func TestFollowRestored(t *testing.T) {
	held := make(chan struct{})
	s := &store{id: "one", version: "900", endpoint: "old", waiting: make(chan struct{})}
	f := &follower{host: "h", api: s, changed: none, orders: none}
	f.run(t.Context())
	has := func(id, version, endpoint string) error {
		f.tend(t.Context())
		sees, err := f.see()
		if err != nil {
			return err
		}
		all := slices.Collect(maps.Keys(sees.vpcs["v"].Endpoints))
		if sees.version != (v1alpha1.Version{History: id, ResourceVersion: version}) || !slices.Equal(all, []string{endpoint}) {
			return fmt.Errorf("it is at %+v with %v", sees.version, all)
		}
		return nil
	}
	until := func(id, version, endpoint string) {
		t.Helper()
		var err error
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if err = has(id, version, endpoint); err == nil {
				return
			}
		}
		t.Fatal(err)
	}
	until("one", "900", "old")

	s.mu.Lock()
	s.version, s.held = "950", held
	s.mu.Unlock()
	f.mu.Lock()
	f.catchUpLocked(&v1alpha1.Version{History: "one", ResourceVersion: "950"})
	f.mu.Unlock()
	<-s.waiting
	time.Sleep(1100 * time.Millisecond) // after a watch that ended sooner, client-go lists by itself

	s.mu.Lock()
	s.id, s.version, s.endpoint = "two", "100", "new"
	for _, w := range s.histories {
		w.Stop()
	}
	s.mu.Unlock()
	until("two", "100", "new")
	close(held)
	for range 30 {
		time.Sleep(10 * time.Millisecond)
		if err := has("two", "100", "new"); err != nil {
			t.Fatal(err)
		}
	}
}

// The API server knows each kind by the name that the mapper gives it.
func TestMapper(t *testing.T) {
	m := Mapper()
	for kind, want := range map[schema.GroupVersionKind]string{
		v1alpha1.SchemeGroupVersion.WithKind("HostState"): "hoststates", v1alpha1.SchemeGroupVersion.WithKind("TunnelHost"): "tunnelhosts",
		v1alpha1.SchemeGroupVersion.WithKind("HostPorts"): "hostports", ovnv1alpha1.SchemeGroupVersion.WithKind("Forwarder"): "forwarders",
		ovnv1alpha1.SchemeGroupVersion.WithKind("AddressPool"): "addresspools", recordv1alpha1.SchemeGroupVersion.WithKind("History"): "histories",
	} {
		got, err := m.RESTMapping(kind.GroupKind(), kind.Version)
		if err != nil || got.Resource.Resource != want {
			t.Errorf("%s: %v, %v, not %s", kind.Kind, got, err, want)
		}
	}
}
