// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
)

// What follows is shared NAT from an AddressPool (Options.SharedPool): the VMs of all VPCs with a NATGateway of type Shared get ports of the same
// public addresses. It is dedicated NAT, and the rules are those of ports.go. What is different:
//
//   - An address belongs to the pool, by its claim and by its AddressPorts. One is taken when a VM needs ports and none in use has room, and it goes back
//     once nobody has or had ports of it.
//   - The claim comes first. So whoever leads next finds an address that was taken and is not in use yet, and uses it or gives it back.
//   - An address that is not for this any more rests until it is empty, however long that takes: another pool is named now or none, or the pool does not
//     have it any more.

// wayOf is what the hosts are told of a NATGateway. They cannot tell shared NAT from a pool and dedicated NAT apart.
func (n *network) wayOf(g *ovnv1alpha1.NATGateway) dataplanev1alpha1.NATType {
	if g.Spec.Type == ovnv1alpha1.NATGatewayShared && n.shared != "" {
		return dataplanev1alpha1.NATDedicated
	}
	return dataplanev1alpha1.NATType(g.Spec.Type)
}

func poolKey(name string) string { return objectKey(kindPool, client.ObjectKey{Name: name}) }

// pools are those that VMs get ports from, or still have some of.
func (n *network) pools() []string {
	all := sets.New[string]()
	if n.shared != "" {
		all.Insert(n.shared)
	}
	for _, object := range n.book.objects() {
		if name, is := strings.CutPrefix(object, poolKey("")); is {
			all.Insert(name)
		}
	}
	return sets.List(all)
}

// sharing is what a pass knows of a pool.
type sharing struct {
	name string
	// pool is that of shared NAT, if it is there. Also one that is being deleted: nothing more comes from it, and it goes once nobody has ports of it.
	pool *ovnv1alpha1.AddressPool
	// vpcs are those with a NATGateway of type Shared, with the key of that.
	vpcs map[types.UID]string
	// spare are the addresses that the pool has claimed and that are not on record.
	spare []string
	// lost are those on record that the pool has no claim for. Only a leader that had lost its Lease leaves that behind.
	lost sets.Set[string]
}

// offers says whether the pool has addresses of a family.
func (s *sharing) offers(v4 bool) bool {
	return s != nil && s.pool != nil && len(rangesOf(s.pool, family(v4))) > 0
}

// reconcileShared is reconcilePorts for a pool.
func (n *network) reconcileShared(ctx context.Context, name string) (time.Duration, error) {
	p := n.pass(poolKey(name))
	p.shared = &sharing{name: name, vpcs: map[types.UID]string{}, lost: sets.New[string]()}
	if name != n.shared && len(p.entries()) == 0 {
		sharedPorts.DeletePartialMatch(prometheus.Labels{"pool": name})
		return 0, nil
	}
	if err := p.readShared(ctx); err != nil {
		return 0, err
	}
	if err := p.takeBack(ctx); err != nil {
		return 0, err
	}
	if err := p.give(ctx); err != nil {
		return 0, err
	}
	if err := errors.Join(p.end(ctx), p.giveBack(ctx)); err != nil {
		return 0, err
	}
	p.count()
	return p.next, nil
}

func (p *pass) readShared(ctx context.Context) error {
	n, s := p.n, p.shared
	if err := p.readAllHosts(ctx); err != nil {
		return err
	}
	all := &ovnv1alpha1.NATGatewayList{}
	if err := n.c.List(ctx, all, client.MatchingFields{byType: string(ovnv1alpha1.NATGatewayShared)}, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	for i := range all.Items {
		g := &all.Items[i]
		if counts, err := n.gatewayOf(ctx, g.Namespace, g.Spec.VPCRef.Name); err != nil {
			return err
		} else if counts == nil || counts.UID != g.UID {
			continue
		}
		v, _, err := get(ctx, n.c, g.Namespace, g.Spec.VPCRef.Name, &ovnv1alpha1.VPC{})
		if err != nil {
			return err
		}
		if v.Status.ID == "" {
			continue
		}
		s.vpcs[v.Status.ID] = objectKey(kindGateway, client.ObjectKeyFromObject(g))
		if err := p.readVMs(ctx, v.Status.ID, client.ObjectKeyFromObject(v)); err != nil {
			return err
		}
	}
	if s.name != n.shared {
		return nil
	}
	pool, there, err := get(ctx, n.c, "", s.name, &ovnv1alpha1.AddressPool{})
	if err != nil || !there {
		return err
	}
	s.pool, p.gives = pool, true
	has, err := n.claims.Of(ctx, record.ScopePublic, string(pool.UID))
	if err != nil {
		return err
	}
	for _, e := range p.entries() {
		a := e.Spec.Address
		if e.Spec.Owner != string(pool.UID) { // one of this name was here before
			continue
		}
		if !slices.Contains(has, a) { // or the cache is behind
			if is, err := n.claims.Has(ctx, record.ScopePublic, string(pool.UID), a); err != nil {
				return err
			} else if !is {
				s.lost.Insert(a)
				continue
			}
		}
		if inRanges(rangesOf(pool, family(is4(a))), a) {
			p.uses.Insert(a)
		}
	}
	for _, a := range has {
		if len(n.book.one(a)) == 0 {
			s.spare = append(s.spare, a)
		}
	}
	return nil
}

// inShared says whether a VPC has a NATGateway of type Shared, by what is stored now.
func (n *network) inShared(ctx context.Context, vpc types.UID) (bool, error) {
	l := &ovnv1alpha1.VPCList{} // its name never changes
	if err := n.c.List(ctx, l, client.MatchingFields{byID: string(vpc)}); err != nil {
		return false, err
	}
	for _, v := range l.Items {
		all := &ovnv1alpha1.NATGatewayList{}
		if err := n.live.List(ctx, all, client.InNamespace(v.Namespace), client.MatchingFields{byVPC: v.Name}); err != nil {
			return false, err
		}
		if g := oldest(all.Items); g != nil && g.Spec.Type == ovnv1alpha1.NATGatewayShared {
			return true, nil
		}
	}
	return false, nil
}

// another is one more address of the pool, or "" if there is none. It is claimed, and not on record yet.
func (p *pass) another(ctx context.Context, v4 bool) (string, error) {
	n, s := p.n, p.shared
	if s == nil || s.pool == nil || gone(s.pool) {
		return "", nil
	}
	rs := rangesOf(s.pool, family(v4))
	if i := slices.IndexFunc(s.spare, func(a string) bool { return inRanges(rs, a) }); i >= 0 {
		a := s.spare[i]
		s.spare = slices.Delete(s.spare, i, i+1)
		if has, err := n.claims.Has(ctx, record.ScopePublic, string(s.pool.UID), a); err != nil {
			return "", err
		} else if !has {
			return "", errNotYet // it was given back a moment ago
		}
		return a, nil
	}
	if len(rs) == 0 {
		return "", nil
	}
	// By what is stored now: nothing more comes from a range that was taken away.
	pool, there, err := get(ctx, n.live, "", s.name, &ovnv1alpha1.AddressPool{})
	if err != nil {
		return "", err
	}
	if !there || gone(pool) || pool.UID != s.pool.UID || pool.Generation != s.pool.Generation {
		return "", errNotYet
	}
	// A new claim is on no version. So a leader that is none any more stops here, and if it got past this already, the next one sees that claim, and
	// uses it or gives it back.
	if err := n.leads(ctx); err != nil {
		return "", err
	}
	a, err := n.claims.Another(ctx, record.ScopePublic, string(pool.UID), poolKey(s.name), claims.Pool(rs))
	switch {
	case errors.Is(err, claims.ErrFull):
		return "", nil
	case errors.Is(err, claims.ErrTaken): // somebody else was a moment faster
		return "", errNotYet
	case err != nil:
		return "", err
	}
	n.log.Info("shared NAT takes one more address", "pool", s.name, "address", a)
	return a, nil
}

// giveBack gives back the addresses that the pool has claimed and of which nobody has or had ports.
func (p *pass) giveBack(ctx context.Context) error {
	n, s := p.n, p.shared
	if s.pool == nil {
		return nil
	}
	has, err := n.claims.Of(ctx, record.ScopePublic, string(s.pool.UID))
	if err != nil {
		return err
	}
	for _, a := range has {
		if len(n.book.one(a)) > 0 {
			continue
		}
		// A leader that had lost its Lease may have put it on record.
		if _, there, err := get(ctx, n.live, "", record.AddressPortsName(a), &recordv1alpha1.AddressPorts{}); err != nil {
			return err
		} else if there {
			return n.book.reread(ctx, a)
		}
		if err := n.leads(ctx); err != nil {
			return err
		}
		if err := n.claims.GiveBack(ctx, record.ScopePublic, string(s.pool.UID), a); err != nil {
			return err
		}
	}
	return nil
}

func family(v4 bool) ovnv1alpha1.IPFamily {
	if v4 {
		return ovnv1alpha1.IPv4
	}
	return ovnv1alpha1.IPv6
}

// sharedState is what is wrong with a NATGateway of type Shared whose VMs get their ports from the pool, or nil.
func (n *network) sharedState(ctx context.Context, g *ovnv1alpha1.NATGateway) error {
	if err := n.noForwarder(ctx, "no VM gets out"); err != nil {
		return err
	}
	if _, there, err := get(ctx, n.c, "", n.shared, &ovnv1alpha1.AddressPool{}); err != nil {
		return err
	} else if !there {
		return because(reasonNotReady, "the addresses for shared NAT are not there. That is up to the operator")
	}
	if short := n.book.lacking(objectKey(kindGateway, client.ObjectKeyFromObject(g))); short > 0 {
		return because(reasonFull, "%d times a VM asked for ports, and there are none left. It gets some as soon as those of others are free. More addresses are up to the operator", short)
	}
	return nil
}

// sharedPorts are the ports of the addresses that shared NAT has of its pool, for an alert before a VM gets none.
var sharedPorts = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_shared_nat_ports",
	Help: "Ports of the addresses that shared NAT has of its AddressPool, by state: in_use, waiting or free. When none is free, it takes one more address."}, []string{"pool", "family", "state"})

func init() { metrics.Registry.MustRegister(sharedPorts) }

// count sets that metric. Of an address that rests nobody gets ports: those are not among the free ones.
func (p *pass) count() {
	all := p.entries()
	for _, v4 := range []bool{true, false} {
		has := p.shared.offers(v4)
		of := map[string]int32{"in_use": 0, "waiting": 0, "free": 0}
		for _, e := range all {
			if is4(e.Spec.Address) != v4 {
				continue
			}
			has = true
			free := int32(65536 - firstPiecePort)
			for _, x := range e.Spec.Pieces {
				free -= x.Ports
				if x.Waits {
					of["waiting"] += x.Ports
				} else {
					of["in_use"] += x.Ports
				}
			}
			if p.uses.Has(e.Spec.Address) {
				of["free"] += free
			}
		}
		for state, v := range of {
			if has {
				sharedPorts.WithLabelValues(p.shared.name, string(family(v4)), state).Set(float64(v))
			} else {
				sharedPorts.DeleteLabelValues(p.shared.name, string(family(v4)), state)
			}
		}
	}
}
