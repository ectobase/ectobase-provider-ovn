// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"maps"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
)

// machine is all that is kept of one.
type machine struct {
	name string
	// version is that of the object: core does not count the generation of a Machine, so nothing
	// smaller tells that its spec changed.
	version string
}

// machines are central's Machines by UID. Its topic are the UIDs of those that are gone, or that
// changed.
type machines struct {
	topic
	mu sync.Mutex
	of map[types.UID]machine // nil until central said it once
}

// name is that of a Machine, "" if there is none.
func (m *machines) name(uid types.UID) (name string, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.of[uid].name, m.of != nil
}

func (m *machines) put(uid types.UID, x machine, there bool) {
	m.mu.Lock()
	before := m.of[uid]
	if there {
		m.of[uid] = x
	} else {
		delete(m.of, uid)
	}
	m.mu.Unlock()
	if !there || before != x {
		m.tell([]string{string(uid)})
	}
}

func (m *machines) replace(all map[types.UID]machine) {
	m.mu.Lock()
	old := m.of
	m.of = maps.Clone(all)
	m.mu.Unlock()
	var changed []string
	for uid, x := range old {
		if all[uid] != x {
			changed = append(changed, string(uid))
		}
	}
	m.tell(changed)
}

// machineKind is a Machine with nothing but its metadata.
func machineKind() *metav1.PartialObjectMetadata {
	o := &metav1.PartialObjectMetadata{}
	o.SetGroupVersionKind(computev1alpha1.SchemeGroupVersion.WithKind("Machine"))
	return o
}

// machineUIDs are those of all Machines, by what central has now: before a record of one is
// deleted for good (fabric.Config.Machines). It reads them in pages.
func machineUIDs(ctx context.Context, c client.Reader) (map[string]bool, error) {
	all, next := map[string]bool{}, ""
	for {
		l := &metav1.PartialObjectMetadataList{}
		l.SetGroupVersionKind(computev1alpha1.SchemeGroupVersion.WithKind("MachineList"))
		if err := c.List(ctx, l, client.Limit(500), client.Continue(next)); err != nil {
			return nil, err
		}
		for _, m := range l.Items {
			all[string(m.UID)] = true
		}
		if next = l.Continue; next == "" {
			return all, nil
		}
	}
}
