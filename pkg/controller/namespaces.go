// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"maps"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// namespaces are the labels of central's namespaces, which say who may take addresses of a pool. Its topic are
// the names of those that come, go or get other labels.
type namespaces struct {
	topic
	mu sync.Mutex
	of map[string]labels.Set // nil until central said it once
}

// labels are those of a namespace. One that central did not speak of yet is not known: a selector may ask for a
// label that is not there.
func (s *namespaces) labels(name string) (labels.Set, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, known := s.of[name]
	return l, known
}

func (s *namespaces) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.of))
}

func (s *namespaces) put(name string, l labels.Set, there bool) {
	s.mu.Lock()
	before, was := s.of[name]
	if there {
		s.of[name] = l
	} else {
		delete(s.of, name)
	}
	s.mu.Unlock()
	if was != there || !maps.Equal(before, l) {
		s.tell([]string{name})
	}
}

func (s *namespaces) replace(all map[string]labels.Set) {
	s.mu.Lock()
	old := s.of
	s.of = maps.Clone(all)
	s.mu.Unlock()
	var changed []string
	for name, l := range all {
		if before, was := old[name]; !was || !maps.Equal(before, l) {
			changed = append(changed, name)
		}
	}
	s.tell(changed) // of one that is gone nobody is left who asks
}

func namespacesOf(s *namespaces) watched {
	v := newView(s.put, s.replace)
	return watched{namespaceKind(), nil, func(o client.Object, there bool) { v.on(o.GetName(), o.GetLabels(), there) }, v.synced}
}

// namespaceKind is a Namespace with nothing but its metadata.
func namespaceKind() *metav1.PartialObjectMetadata {
	o := &metav1.PartialObjectMetadata{}
	o.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Namespace"))
	return o
}
