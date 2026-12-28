// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// central is where the grants of central are in grants. A cell's are under its UID.
const central = ""

// grant is what the controllers have to know of a NetworkAttachment. It never changes.
type grant struct {
	client.ObjectKey
	uid types.UID
	// user is the VM and its interface.
	user ovnv1alpha1.InterfaceUser
	// network is what is in its context; nil until Prepare was answered.
	network *ovncontext.Context
	// leaving: it is being deleted.
	leaving bool

	// The rest is of a cell's only: the TunnelHost that it is bound to, its name in the backend,
	// and whether the VM runs there with an interface that the backend said it has.
	host, attachment string
	runs             bool
}

// grantOf is what na says; cell is the name of its cell, "" in central.
func grantOf(cell string, na *runtimev1alpha1.NetworkAttachment) *grant {
	g := &grant{
		ObjectKey: client.ObjectKeyFromObject(na), uid: na.UID, leaving: !na.DeletionTimestamp.IsZero(),
		user: ovnv1alpha1.InterfaceUser{Kind: ovnv1alpha1.KindMachine, Name: na.Labels[runtimev1alpha1.LabelMachine],
			UID: types.UID(na.Labels[runtimev1alpha1.LabelMachineUID]), Interface: na.Spec.Interface},
	}
	if c, err := ovncontext.Decode(na.Status.Context); err == nil {
		g.network = &c
	}
	if b := na.Status.HostBinding; cell != "" && na.Spec.Delegation == nil && b != nil {
		g.host, g.attachment = dataplane.HostName(cell, b.HostRef.Name), na.BackendAttachmentID()
		g.runs = !g.leaving && na.Spec.Mode == runtimev1alpha1.GrantModeActive && na.Status.CommittedEpoch == na.Spec.Epoch
	}
	return g
}

// What a grant is found by, and who hears of its changes.
func idKey(id types.UID) string    { return "id/" + string(id) }
func sourceKey(from string) string { return "source/" + from } // all of it was seen once more
func hostKey(host string) string   { return "host/" + host }
func objectKey(kind string, k types.NamespacedName) string {
	return kind + "/" + k.Namespace + "/" + k.Name
}

// kindGrant is the kind of a grant of central itself, in objectKey.
const kindGrant = "Grant"

func (g *grant) keys(from string) []string {
	var ks []string
	if from == central {
		ks = append(ks, objectKey(kindGrant, g.ObjectKey))
	}
	if g.host != "" {
		ks = append(ks, hostKey(g.host))
	}
	if c := g.network; c != nil {
		in := func(name string) types.NamespacedName {
			return types.NamespacedName{Namespace: c.Namespace, Name: name}
		}
		ks = append(ks, idKey(c.VPC.UID), idKey(c.Subnet.UID), idKey(c.Interface.UID),
			objectKey(kindVPC, in(c.VPC.Name)), objectKey(kindSubnet, in(c.Subnet.Name)), objectKey(kindInterface, in(c.Interface.Name)))
		for _, a := range c.Addresses {
			ks = append(ks, objectKey(kindAddress, in(a.Name)))
		}
	}
	return ks
}

// grants are those of central and of all cells, as they were last seen. A cell that is away keeps
// what it had: what its VMs use is not taken away for that.
type grants struct {
	topic
	mu   sync.Mutex
	from map[string]map[client.ObjectKey]*grant
	by   map[string]map[*grant]bool
}

func newGrants() *grants {
	return &grants{from: map[string]map[client.ObjectKey]*grant{}, by: map[string]map[*grant]bool{}}
}

// put notes g, or that there is none under this name any more.
func (s *grants) put(from string, k client.ObjectKey, g *grant) {
	s.mu.Lock()
	var changed []string
	if s.from[from] != nil {
		changed = s.change(from, k, g)
	}
	s.mu.Unlock()
	s.tell(changed)
}

func (s *grants) change(from string, k client.ObjectKey, g *grant) (changed []string) {
	if old := s.from[from][k]; old != nil {
		for _, key := range old.keys(from) {
			if delete(s.by[key], old); len(s.by[key]) == 0 {
				delete(s.by, key)
			}
			changed = append(changed, key)
		}
		delete(s.from[from], k)
	}
	if g != nil {
		s.from[from][k] = g
		for _, key := range g.keys(from) {
			if s.by[key] == nil {
				s.by[key] = map[*grant]bool{}
			}
			s.by[key][g] = true
			changed = append(changed, key)
		}
	}
	return changed
}

// replace notes all that there are, after a list. From then on the source is known.
func (s *grants) replace(from string, all []*grant) {
	s.mu.Lock()
	if s.from[from] == nil {
		s.from[from] = map[client.ObjectKey]*grant{}
	}
	left := maps.Clone(s.from[from])
	var changed []string
	for _, g := range all {
		delete(left, g.ObjectKey)
		changed = append(changed, s.change(from, g.ObjectKey, g)...)
	}
	for k := range left {
		changed = append(changed, s.change(from, k, nil)...)
	}
	changed = append(changed, sourceKey(from))
	s.mu.Unlock()
	s.tell(changed)
}

// cells are those of which there are grants, by UID.
func (s *grants) cells() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Sorted(maps.Keys(s.from)), func(from string) bool { return from == central })
}

// forget drops a cell that is gone.
func (s *grants) forget(from string) {
	s.mu.Lock()
	known := s.from[from] != nil
	s.mu.Unlock()
	if known {
		s.replace(from, nil)
		s.mu.Lock()
		delete(s.from, from)
		s.mu.Unlock()
	}
}

// known says whether all grants of a source were seen once.
func (s *grants) known(from string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from[from] != nil
}

// all are the keys that there are.
func (s *grants) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ks := slices.Collect(maps.Keys(s.by))
	for from := range s.from {
		ks = append(ks, sourceKey(from))
	}
	return ks
}

// using are the grants under a key, in a fixed order.
func (s *grants) using(key string) []*grant {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.SortedFunc(maps.Keys(s.by[key]), func(a, b *grant) int {
		return strings.Compare(a.Namespace+"/"+a.Name+"/"+string(a.uid), b.Namespace+"/"+b.Name+"/"+string(b.uid))
	})
}

func (s *grants) get(k client.ObjectKey) *grant {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.from[central][k]
}

// ofKind is for events: the objects of a kind that a grant names.
func ofKind(kind string) func(string) []reconcile.Request {
	return func(key string) []reconcile.Request {
		if p := strings.SplitN(key, "/", 3); len(p) == 3 && p[0] == kind {
			return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: p[1], Name: p[2]}}}
		}
		return nil
	}
}
