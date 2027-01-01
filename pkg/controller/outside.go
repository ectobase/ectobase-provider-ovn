// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// What follows is for load balancers with public addresses (LoadBalancer.spec.poolRef). Most of it is as inside a VPC (balancer.go). What is
// different:
//
//   - The forwarders read its BalancerState, and it says where each target is.
//   - A target that leaves stays there for a while, and gets nothing new.
//   - Who may use its addresses is up to own.go: it has each of them as a whole piece on each host with a target. Another load balancer, also one of
//     the same VPC, waits as everybody does.

// defaultTargetDrain is LoadBalancer.spec.drainSeconds, if that is not set.
const defaultTargetDrain = 300 * time.Second

// reasonNoRule: the targets are healthy, as the health checks need no rule, and nobody gets in.
const reasonNoRule = "NoRuleForOutside"

// publicFamilies are those of which a public load balancer gets an address that the provider makes: at first those of its pool, and then
// those that it has. Before that it refuses to go on if this is not the time to give somebody a public address.
func (n *network) publicFamilies(ctx context.Context, b *ovnv1alpha1.LoadBalancer, has []string) (sets.Set[ovnv1alpha1.IPFamily], error) {
	if !n.served.Load() {
		return nil, errNotYet // the VMs do not have their places again, so all targets would be nowhere
	}
	if err := n.leads(ctx); err != nil {
		return nil, err
	}
	of := sets.New[ovnv1alpha1.IPFamily]()
	if len(b.Spec.Addresses) > 0 {
		return of, nil
	}
	for _, a := range has {
		of.Insert(family(is4(a)))
	}
	if len(has) > 0 {
		return of, nil
	}
	p, err := n.poolFor(ctx, b.Namespace, b.Spec.PoolRef.Name)
	if err != nil {
		return nil, err
	}
	for _, f := range []ovnv1alpha1.IPFamily{ovnv1alpha1.IPv4, ovnv1alpha1.IPv6} {
		if len(rangesOf(p, f)) > 0 {
			of.Insert(f)
		}
	}
	return of, nil
}

// withLeaving are the targets of a public load balancer: those with these ids, by their UID, and then those that left, in the order in which they
// did. Those stay for drainSeconds, and a new leader begins that time anew. It returns when the next one goes.
// At most as many can be leaving as can be targets. Of more, those go that left first: so no target ever waits for the place of one that left.
func (n *network) withLeaving(b *ovnv1alpha1.LoadBalancer, was []dataplanev1alpha1.BalancerTarget, ids []types.UID, now time.Time) (all []dataplanev1alpha1.BalancerTarget, next time.Duration) {
	drain := defaultTargetDrain
	if s := b.Spec.DrainSeconds; s != nil {
		drain = time.Duration(*s) * time.Second
	}
	wanted, has := sets.New(ids...), sets.New[types.UID]()
	for _, t := range was {
		if !t.Leaving && wanted.Has(t.Endpoint) {
			all = append(all, t)
			has.Insert(t.Endpoint)
		}
	}
	for _, id := range ids {
		if !has.Has(id) && len(all) < ovn.MaxTargets {
			all = append(all, dataplanev1alpha1.BalancerTarget{Endpoint: id})
			has.Insert(id)
		}
	}
	slices.SortFunc(all, func(x, y dataplanev1alpha1.BalancerTarget) int { return cmp.Compare(x.Endpoint, y.Endpoint) })

	left := slices.DeleteFunc(slices.Clone(was), func(t dataplanev1alpha1.BalancerTarget) bool { return has.Has(t.Endpoint) })
	slices.SortStableFunc(left, func(x, y dataplanev1alpha1.BalancerTarget) int {
		return cmp.Compare(map[bool]int{false: 1}[x.Leaving], map[bool]int{false: 1}[y.Leaving]) // those before that leave only now
	})
	left = left[max(0, len(left)-ovn.MaxTargets):]
	known, since := map[types.UID]time.Time{}, map[types.UID]time.Time{}
	if k, ok := n.drains.Load(b.UID); ok {
		known = k.(map[types.UID]time.Time)
	}
	for _, t := range left {
		at, ok := known[t.Endpoint]
		if !ok {
			at = now
		}
		since[t.Endpoint] = at // also of one that goes now: the write may fail
		wait := at.Add(drain).Sub(now)
		if wait <= 0 {
			continue
		}
		if next == 0 || wait < next {
			next = wait
		}
		t.Leaving = true
		all = append(all, t)
	}
	n.drains.Store(b.UID, since) // nobody else has this load balancer at the same time
	return all, next
}

// mayServe says why nobody outside reaches the load balancer, whatever its targets do.
func (n *network) mayServe(ctx context.Context, b *ovnv1alpha1.LoadBalancer, s *dataplanev1alpha1.BalancerStateSpec) error {
	for _, a := range s.Addresses {
		for _, e := range n.book.one(a) {
			if e.Spec.Owner != string(b.UID) {
				return because(reasonNotReady, "%s: %s", a, n.had(e, "a VM"))
			}
		}
	}
	return n.noForwarder(ctx, "nobody reaches it from outside")
}

// letsIn says why clients do not get through to a healthy target: no host has the address yet, or no group lets them in.
func (n *network) letsIn(ctx context.Context, b *ovnv1alpha1.LoadBalancer, s *dataplanev1alpha1.BalancerStateSpec, nics []ovnv1alpha1.NetworkInterface) error {
	for _, a := range s.Addresses {
		if !n.book.looked(a) {
			return errNotYet // a new leader does not know it yet
		}
		at := sets.New[string]() // the hosts that get something
		for _, t := range s.Targets {
			if slices.ContainsFunc(t.Healthy, func(c dataplanev1alpha1.Check) bool { return c.Family == dataplanev1alpha1.FamilyOf(a) }) {
				at.Insert(t.Host)
			}
		}
		if slices.ContainsFunc(n.book.one(a), func(e entry) bool {
			return slices.ContainsFunc(e.Spec.Pieces, func(x recordv1alpha1.AddressPiece) bool {
				return at.Has(x.Host) && !x.Waits && !e.closing.Has(x.Giving) && e.opens[x.Giving].IsZero()
			})
		}) {
			continue
		}
		if n.tables.wait() {
			return because(reasonNotReady, "%s: the provider was restored just now, and nobody gets an address before the forwarders know that: %v at most", a, tablesWait)
		}
		return because(reasonNotReady, "no host of a healthy target has taken %s yet", a)
	}
	return n.hasRule(ctx, b, s, nics)
}

// hasRule is a why if no group of any target lets in anybody from outside the VPC, at one of the ports.
func (n *network) hasRule(ctx context.Context, b *ovnv1alpha1.LoadBalancer, s *dataplanev1alpha1.BalancerStateSpec, nics []ovnv1alpha1.NetworkInterface) error {
	v, _, err := get(ctx, n.c, "", string(s.VPC), &dataplanev1alpha1.VPCState{})
	if err != nil {
		return err
	}
	outside := func(p netip.Prefix) bool {
		return !slices.ContainsFunc(v.Spec.Subnets, func(x dataplanev1alpha1.SubnetState) bool {
			return slices.ContainsFunc([]string{x.IPv4, x.IPv6}, func(r string) bool {
				in, err := netip.ParsePrefix(r)
				return err == nil && in.Bits() <= p.Bits() && in.Contains(p.Addr())
			})
		})
	}
	names := sets.New[string]()
	for _, i := range nics {
		names.Insert(i.Spec.SecurityGroups...)
	}
	for name := range names {
		g, there, err := get(ctx, n.c, b.Namespace, name, &ovnv1alpha1.SecurityGroup{})
		if err != nil {
			return err
		}
		if !there || g.Spec.VPCRef.Name != b.Spec.VPCRef.Name { // it allows nothing
			continue
		}
		for _, r := range g.Spec.Ingress {
			p, err := netip.ParsePrefix(r.From.Prefix)
			if err != nil || !outside(p) || !slices.ContainsFunc(s.Addresses, func(a string) bool { return is4(a) == p.Addr().Is4() }) {
				continue
			}
			if len(r.Ports) == 0 || slices.ContainsFunc(r.Ports, func(x ovnv1alpha1.PortRange) bool {
				return slices.ContainsFunc(s.Ports, func(to dataplanev1alpha1.BalancerPort) bool {
					return string(x.Protocol) == to.Protocol && (x.Port == 0 || x.Port <= to.TargetPort && to.TargetPort <= max(x.Port, x.EndPort))
				})
			}) {
				return nil
			}
		}
	}
	return because(reasonNoRule, "no SecurityGroup of a target lets anybody in from outside the VPC at a targetPort, so nobody gets through. The health checks need no rule, and pass")
}

// balancerAt is a public load balancer as the user of one of its addresses, by what r reads. It has the address on each host with a target, also
// with one that left and has open connections, and where one is coming to. Nil: it is not there.
func (n *network) balancerAt(ctx context.Context, r client.Reader, ns string, u *ovnv1alpha1.AddressUser) (*own, error) {
	b, there, err := get(ctx, r, ns, u.Name, &ovnv1alpha1.LoadBalancer{})
	if err != nil || !there || b.UID != u.UID {
		return nil, err
	}
	o := &own{endpoint: b.UID, owner: b.UID, object: objectKey(kindBalancer, client.ObjectKeyFromObject(b)), hosts: sets.New[string]()}
	s, _, err := get(ctx, r, "", string(b.UID), &dataplanev1alpha1.BalancerState{})
	if err != nil {
		return nil, err
	}
	for _, t := range s.Spec.Targets {
		e, there, err := get(ctx, r, "", string(t.Endpoint), &dataplanev1alpha1.Endpoint{})
		if err != nil {
			return nil, err
		}
		if !there {
			continue
		}
		if err := n.hostsOf(ctx, r, e, o.hosts); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// balancersIn are the public addresses of these load balancers.
func balancersIn(all []dataplanev1alpha1.BalancerState) (addresses []string) {
	for i := range all {
		if all[i].Spec.Public {
			addresses = append(addresses, all[i].Spec.Addresses...)
		}
	}
	return addresses
}

// isBalancers says whether an address is that of a load balancer.
func isBalancers(o *recordv1alpha1.AddressPorts) bool {
	return strings.HasPrefix(o.Spec.Object, kindBalancer+"/")
}
