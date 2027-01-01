// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	"github.com/ectobase/ectobase/pkg/providercell"
)

// topic tells controllers what changed, by a key.
type topic struct {
	mu    sync.Mutex
	heard []func(key string)
}

func (t *topic) tell(changed []string) {
	t.mu.Lock()
	heard := slices.Clone(t.heard)
	t.mu.Unlock()
	slices.Sort(changed)
	for _, k := range slices.Compact(changed) {
		for _, f := range heard {
			f(k)
		}
	}
}

func (t *topic) hear(f func(key string)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.heard = append(t.heard, f)
}

// events are all keys that there are, and then the changes, for a controller: requests says whom a
// key is about. It hears of the changes that much later, so that many at once are one.
func (t *topic) events(all func() []string, requests func(key string) []reconcile.Request, later ...time.Duration) source.Source {
	return source.Func(func(_ context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		hear := func(key string) {
			for _, r := range requests(key) {
				if len(later) > 0 && later[0] > 0 {
					q.AddAfter(r, later[0])
				} else {
					q.Add(r)
				}
			}
		}
		t.hear(hear)
		for _, k := range all() {
			hear(k)
		}
		return nil
	})
}

// view is what one connection has seen of a kind. It tells of single changes only after it has
// seen all, so that what was known before stays until then.
type view[K comparable, V any] struct {
	mu      sync.Mutex
	all     map[K]V // nil once replace was called
	put     func(K, V, bool)
	replace func(map[K]V)
}

func newView[K comparable, V any](put func(K, V, bool), replace func(map[K]V)) *view[K, V] {
	return &view[K, V]{all: map[K]V{}, put: put, replace: replace}
}

func (v *view[K, V]) on(k K, x V, there bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case v.all == nil:
		v.put(k, x, there)
	case there:
		v.all[k] = x
	default:
		delete(v.all, k)
	}
}

func (v *view[K, V]) synced() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.replace(v.all)
	v.all = nil
}

// watched is a kind that is followed: on hears of each object, and synced once all were seen.
type watched struct {
	kind   client.Object
	of     labels.Selector
	on     func(o client.Object, there bool)
	synced func()
}

func grantsOf(s *grants, from, cell, plugin string) watched {
	v := newView(func(k client.ObjectKey, g *grant, there bool) {
		if !there {
			g = nil
		}
		s.put(from, k, g)
	}, func(all map[client.ObjectKey]*grant) { s.replace(from, slices.Collect(maps.Values(all))) })
	return watched{&runtimev1alpha1.NetworkAttachment{}, labels.SelectorFromSet(labels.Set{runtimev1alpha1.LabelProvider: plugin}), func(o client.Object, there bool) {
		na := o.(*runtimev1alpha1.NetworkAttachment)
		v.on(client.ObjectKeyFromObject(o), grantOf(cell, na), there)
	}, v.synced}
}

func machinesOf(s *machines) watched {
	v := newView(s.put, s.replace)
	return watched{machineKind(), nil, func(o client.Object, there bool) {
		v.on(o.GetUID(), machine{o.GetName(), o.GetResourceVersion()}, there)
	}, v.synced}
}

// centralCells are the ComputeCells that central has. Its topic is their names.
type centralCells struct {
	topic
	mu sync.Mutex
	of map[types.UID]string // nil until central said it once
}

func (s *centralCells) gone(uid types.UID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.of != nil && s.of[uid] == ""
}

func (s *centralCells) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Values(s.of))
}

func cellsOf(s *centralCells) watched {
	v := newView(func(uid types.UID, name string, there bool) {
		s.mu.Lock()
		if there {
			s.of[uid] = name
		} else {
			delete(s.of, uid)
		}
		s.mu.Unlock()
		s.tell([]string{name})
	}, func(all map[types.UID]string) {
		s.mu.Lock()
		old := s.of
		s.of = maps.Clone(all)
		s.mu.Unlock()
		s.tell(append(slices.Collect(maps.Values(all)), slices.Collect(maps.Values(old))...))
	})
	return watched{&computev1alpha1.ComputeCell{}, nil, func(o client.Object, there bool) { v.on(o.GetUID(), o.GetName(), there) }, v.synced}
}

// follow keeps a connection to an API server, and hears of all in ws, until ctx is done. While the
// server is away, what was heard stays.
func follow(ctx context.Context, log *slog.Logger, name string, scheme *runtime.Scheme, ws []func() watched, config func(context.Context) (*rest.Config, error)) {
	for {
		err := connect(ctx, scheme, ws, config)
		if ctx.Err() != nil {
			return
		}
		log.Error("an API server cannot be followed; what is known of it stays", "server", name, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func connect(ctx context.Context, scheme *runtime.Scheme, ws []func() watched, config func(context.Context) (*rest.Config, error)) error {
	cfg, err := config(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	by, all := map[client.Object]cache.ByObject{}, []watched{}
	for _, f := range ws {
		w := f()
		all, by[w.kind] = append(all, w), cache.ByObject{Label: w.of, Transform: slim}
	}
	c, err := cache.New(cfg, cache.Options{Scheme: scheme, ByObject: by})
	if err != nil {
		return err
	}
	var seen []toolscache.InformerSynced
	for _, w := range all {
		i, err := c.GetInformer(ctx, w.kind, cache.BlockUntilSynced(false))
		if err != nil {
			return err
		}
		r, err := i.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
			AddFunc:    func(o any) { w.on(o.(client.Object), true) },
			UpdateFunc: func(_, o any) { w.on(o.(client.Object), true) },
			DeleteFunc: func(o any) {
				if d, ok := o.(toolscache.DeletedFinalStateUnknown); ok {
					o = d.Obj
				}
				if o, ok := o.(client.Object); ok {
					w.on(o, false)
				}
			},
		})
		if err != nil {
			return err
		}
		seen = append(seen, r.HasSynced)
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = c.Start(ctx) // it only says that ctx is done
	}()
	defer func() {
		cancel()
		<-ended
	}()
	for i, w := range all {
		if !toolscache.WaitForCacheSync(ctx.Done(), seen[i]) {
			return ctx.Err()
		}
		w.synced()
	}
	<-ctx.Done()
	return ctx.Err()
}

// slim leaves out what nobody here reads: there may be 10,000 of each.
func slim(o any) (any, error) {
	switch o := o.(type) {
	case *runtimev1alpha1.NetworkAttachment:
		o.ManagedFields, o.Annotations, o.OwnerReferences, o.Status.Conditions = nil, nil, nil, nil
	case *metav1.PartialObjectMetadata:
		slim := metav1.ObjectMeta{Namespace: o.Namespace, Name: o.Name, UID: o.UID, ResourceVersion: o.ResourceVersion}
		if o.Kind == namespaceKind().Kind {
			slim.Labels = o.Labels
		}
		o.ObjectMeta = slim
	case *computev1alpha1.ComputeCell:
		o.ManagedFields = nil
	}
	return o, nil
}

// cellConfig is a connection to a cell, once that said that it is the one that central means.
func cellConfig(cells *providercell.Cells, scheme *runtime.Scheme, cell providercell.Cell) func(context.Context) (*rest.Config, error) {
	return func(ctx context.Context) (*rest.Config, error) {
		cfg := cells.RESTConfig(cell)
		c, err := client.New(cfg, client.Options{Scheme: scheme})
		if err != nil {
			return nil, err
		}
		return cfg, isCell(ctx, c, cell.UID)
	}
}

// askCell is how long a cell has to say who it is.
const askCell = 10 * time.Second

func isCell(ctx context.Context, c client.Reader, uid types.UID) error {
	ctx, cancel := context.WithTimeout(ctx, askCell)
	defer cancel()
	id := &runtimev1alpha1.CellIdentity{}
	if err := c.Get(ctx, client.ObjectKey{Name: runtimev1alpha1.CellIdentityName}, id); err != nil {
		return err
	}
	if has := id.Spec.ComputeCellRef.UID; has != uid {
		return fmt.Errorf("it is another cell: %s, and not %s", has, uid)
	}
	return nil
}

// followCells follows the grants of each cell that the provider serves. Those of a cell go only
// when central says that there is no such cell.
func followCells(ctx context.Context, log *slog.Logger, cells *providercell.Cells, there *centralCells, scheme *runtime.Scheme, s *grants, plugin string) {
	type running struct {
		cell providercell.Cell
		stop func()
	}
	at := map[types.UID]running{}
	defer func() {
		for _, r := range at {
			r.stop()
		}
	}()
	moved := make(chan struct{}, 1)
	there.hear(func(string) {
		select {
		case moved <- struct{}{}:
		default:
		}
	})
	for {
		served, changed := cells.Served()
		for uid, r := range at {
			if c := find(served, func(c providercell.Cell) bool { return c.UID == uid }); c == nil || !c.Equal(r.cell) {
				r.stop()
				delete(at, uid)
			}
		}
		for _, from := range s.cells() {
			if uid := types.UID(from); there.gone(uid) {
				if r, on := at[uid]; on {
					r.stop()
					delete(at, uid)
				}
				s.forget(from)
			}
		}
		for _, c := range served {
			if _, on := at[c.UID]; on || there.gone(c.UID) {
				continue
			}
			cctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				follow(cctx, log, "cell "+c.Name, scheme, []func() watched{func() watched { return grantsOf(s, string(c.UID), c.Name, plugin) }}, cellConfig(cells, scheme, c))
			}()
			at[c.UID] = running{c, func() { cancel(); <-done }}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-moved:
		case <-time.After(time.Minute):
		}
	}
}
