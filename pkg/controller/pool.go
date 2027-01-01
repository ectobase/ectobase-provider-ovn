// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
)

// How full the pools are, for an alert before one has nothing left.
var (
	poolTotal = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_address_pool_addresses", Help: "How many addresses the ranges of an AddressPool have."}, []string{"pool", "family"})
	poolInUse = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_address_pool_addresses_in_use", Help: "How many of them nobody can get now."}, []string{"pool", "family"})
)

func init() { metrics.Registry.MustRegister(poolTotal, poolInUse) }

// rangesOf are the ranges of a pool in one family.
func rangesOf(p *ovnv1alpha1.AddressPool, f ovnv1alpha1.IPFamily) (rs []netip.Prefix) {
	for _, s := range p.Spec.Ranges {
		if r, err := netip.ParsePrefix(s); err == nil && r.Addr().Is4() == (f == ovnv1alpha1.IPv4) {
			rs = append(rs, r)
		}
	}
	return rs
}

func inRanges(rs []netip.Prefix, address string) bool {
	a, err := netip.ParseAddr(address)
	return err == nil && slices.ContainsFunc(rs, func(r netip.Prefix) bool { return r.Contains(a) })
}

// poolAddress claims a public address. Who may take one is asked only the first time: what was given stays with its
// owner, whatever becomes of the namespace's labels and the pool.
func (n *network) poolAddress(ctx context.Context, a *ovnv1alpha1.IPAddress) error {
	has := a.Status.Address
	if has == "" { // the claim may be there already, and only the status was not written
		var err error
		if has, err = n.claimed(ctx, a.UID); err != nil {
			return err
		}
	}
	object := objectKey(kindAddress, client.ObjectKeyFromObject(a))
	if has != "" {
		// A pool without ranges takes no part in this: it is this address or none.
		if _, err := n.claims.Take(ctx, record.ScopePublic, string(a.UID), object, has, claims.Range{}); err != nil {
			return public(err, has)
		}
		a.Status.Address = has
		return n.noRange(ctx, a)
	}
	pool := a.Spec.PoolRef.Name
	p, err := n.poolFor(ctx, a.Namespace, pool)
	if err != nil {
		return err
	}
	rs := rangesOf(p, a.Spec.Family)
	switch wish := a.Spec.Address; {
	case len(rs) == 0:
		return because(reasonWrong, "the AddressPool %s has no %s", pool, a.Spec.Family)
	case wish != "" && !inRanges(rs, wish):
		return because(reasonWrong, "%s is not in the AddressPool %s", wish, pool)
	}
	got, err := n.claims.Take(ctx, record.ScopePublic, string(a.UID), object, a.Spec.Address, claims.Pool(rs))
	if err != nil {
		return public(err, a.Spec.Address)
	}
	a.Status.Address = got
	return nil
}

// poolFor is an AddressPool from which a namespace may take an address now, or why it may not.
func (n *network) poolFor(ctx context.Context, ns, name string) (*ovnv1alpha1.AddressPool, error) {
	labels, known := n.namespaces.labels(ns)
	if !known { // the same for every name
		return nil, because(reasonNotReady, "central did not say yet which labels the namespace %s has", ns)
	}
	// By what is stored now: nothing more comes from a range that was taken away.
	p, there, err := get(ctx, n.live, "", name, &ovnv1alpha1.AddressPool{})
	if err != nil {
		return nil, err
	}
	may, err := metav1.LabelSelectorAsSelector(p.Spec.Namespaces) // without one it is nobody
	if err != nil {
		return nil, err
	}
	if !there || !may.Matches(labels) { // nobody learns the names of those that are for others
		return nil, because(reasonMissing, "there is no AddressPool %s for this namespace", name)
	}
	if gone(p) {
		return nil, because(reasonMissing, "the AddressPool %s is being deleted", name)
	}
	return p, nil
}

// public says what is wrong with a claim without a word about who has the address: it may be another customer.
func public(err error, address string) error {
	switch {
	case !errors.Is(err, claims.ErrTaken):
		return err
	case address == "":
		return errNotYet // another one was a moment faster, and the next address is tried
	}
	return because(reasonTaken, "somebody else has %s, or gave it back a moment ago", address)
}

// claimed is the public address that an IPAddress has a claim for. Two leaders at once may have made two: it is the
// older one, and the other goes back.
func (n *network) claimed(ctx context.Context, owner types.UID) (string, error) {
	l := &recordv1alpha1.ClaimList{}
	if err := n.c.List(ctx, l, client.MatchingFields{about: idKey(owner)}); err != nil {
		return "", err
	}
	var first *recordv1alpha1.Claim
	for i := range l.Items {
		c := &l.Items[i]
		if c.Spec.Scope == record.ScopePublic && c.Spec.FreedAt == nil && (first == nil || before(c, first)) {
			first = c
		}
	}
	if first == nil {
		return "", nil
	}
	return first.Spec.Value, nil
}

// noRange sets the condition NoRange.
func (n *network) noRange(ctx context.Context, a *ovnv1alpha1.IPAddress) error {
	p, there, err := get(ctx, n.c, "", a.Spec.PoolRef.Name, &ovnv1alpha1.AddressPool{})
	if err != nil {
		return err
	}
	if there && inRanges(rangesOf(p, a.Spec.Family), a.Status.Address) {
		meta.RemoveStatusCondition(&a.Status.Conditions, ovnv1alpha1.ConditionNoRange)
		return nil
	}
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: ovnv1alpha1.ConditionNoRange, Status: metav1.ConditionTrue, Reason: "RangeGone", ObservedGeneration: a.Generation,
		Message: fmt.Sprintf("The AddressPool %s does not have %s any more. It stays yours until you delete this IPAddress. Then you do not get it again.", a.Spec.PoolRef.Name, a.Status.Address)})
	return nil
}

// before says which of two objects is older. Of two of the same second it is always the same one.
func before(a, b client.Object) bool {
	x, y := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	return x.Before(&y) || x.Equal(&y) && a.GetUID() < b.GetUID()
}

// reconcilePool says how full a pool is and which other one has the same addresses, and holds it while somebody has
// one of its addresses.
func (n *network) reconcilePool(ctx context.Context, name string) error {
	forget := func() {
		for _, m := range []*prometheus.GaugeVec{poolTotal, poolInUse} {
			m.DeletePartialMatch(prometheus.Labels{"pool": name})
		}
	}
	p, there, err := get(ctx, n.c, "", name, &ovnv1alpha1.AddressPool{})
	if err != nil {
		return err
	}
	if !there {
		forget()
		return nil
	}
	was := p.DeepCopy()
	var state error
	if gone(p) {
		used, shared, err := n.poolUsed(ctx, p)
		if err != nil {
			return err
		}
		// Whoever may read the pool may not know the others, so there is no name.
		switch {
		case used+shared == 0:
			forget()
			return n.letGo(ctx, p)
		case shared == 0:
			state = busy("%d of its addresses are still somebody's", used)
		default:
			state = busy("%d of its addresses are still somebody's, and shared NAT has %d", used, shared)
		}
	}
	if err := n.usage(ctx, p); err != nil {
		return err
	}
	if err := n.overlaps(ctx, p); err != nil {
		return err
	}
	return n.say(ctx, was, p, &p.Status.Conditions, state)
}

// poolUsed is how many IPAddresses have an address of a pool, and how many shared NAT has. Only the last look is at what is stored now.
func (n *network) poolUsed(ctx context.Context, p *ovnv1alpha1.AddressPool) (used, shared int, err error) {
	for _, r := range []client.Reader{n.c, n.live} {
		l := &ovnv1alpha1.IPAddressList{}
		if err := r.List(ctx, l, client.MatchingFields{byPool: p.Name}, client.UnsafeDisableDeepCopy); err != nil {
			return 0, 0, err
		}
		for i := range l.Items {
			if l.Items[i].Status.Address != "" {
				used++
			}
		}
		cs := &recordv1alpha1.ClaimList{}
		if err := r.List(ctx, cs, client.MatchingFields{claims.ByScope: record.ScopePublic}, client.UnsafeDisableDeepCopy); err != nil {
			return 0, 0, err
		}
		for i := range cs.Items {
			if c := &cs.Items[i].Spec; c.Owner == string(p.UID) && c.FreedAt == nil {
				shared++
			}
		}
		if used+shared > 0 {
			break
		}
	}
	return used, shared, nil
}

// usage counts the claims in the ranges of a pool, whichever pool gave them out.
func (n *network) usage(ctx context.Context, p *ovnv1alpha1.AddressPool) error {
	l := &recordv1alpha1.ClaimList{}
	if err := n.c.List(ctx, l, client.MatchingFields{claims.ByScope: record.ScopePublic}, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	for f, at := range map[ovnv1alpha1.IPFamily]**ovnv1alpha1.AddressPoolUsage{ovnv1alpha1.IPv4: &p.Status.IPv4, ovnv1alpha1.IPv6: &p.Status.IPv6} {
		rs := rangesOf(p, f)
		if len(rs) == 0 {
			*at = nil
			poolTotal.DeleteLabelValues(p.Name, string(f))
			poolInUse.DeleteLabelValues(p.Name, string(f))
			continue
		}
		total, used := new(big.Int), int64(0)
		for _, r := range rs {
			total.Add(total, new(big.Int).Lsh(big.NewInt(1), uint(r.Addr().BitLen()-r.Bits()))) //nolint:gosec // 0 to 128
		}
		for i := range l.Items {
			if inRanges(rs, l.Items[i].Spec.Value) {
				used++
			}
		}
		*at = &ovnv1alpha1.AddressPoolUsage{InUse: used, Total: total.String()}
		all, _ := new(big.Float).SetInt(total).Float64()
		poolTotal.WithLabelValues(p.Name, string(f)).Set(all)
		poolInUse.WithLabelValues(p.Name, string(f)).Set(float64(used))
	}
	return nil
}

// overlaps sets the condition Overlaps, on the younger one of two pools. Both go on: a claim has one owner in all
// pools, and to stop a pool that is in use for a mistake in another one helps nobody.
func (n *network) overlaps(ctx context.Context, p *ovnv1alpha1.AddressPool) error {
	l := &ovnv1alpha1.AddressPoolList{} // all of them: an operator has a few
	if err := n.c.List(ctx, l); err != nil {
		return err
	}
	for _, f := range []ovnv1alpha1.IPFamily{ovnv1alpha1.IPv4, ovnv1alpha1.IPv6} {
		for i := range l.Items {
			o := &l.Items[i]
			if o.UID == p.UID || !before(o, p) {
				continue
			}
			for _, r := range rangesOf(p, f) {
				if other := find(rangesOf(o, f), r.Overlaps); other != nil {
					meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: ovnv1alpha1.ConditionOverlaps, Status: metav1.ConditionTrue, Reason: reasonOverlaps, ObservedGeneration: p.Generation,
						Message: fmt.Sprintf("%s overlaps with %s of the AddressPool %s, which is older. No address is given out twice, and those that are in both count in both.", r, other, o.Name)})
					return nil
				}
			}
		}
	}
	meta.RemoveStatusCondition(&p.Status.Conditions, ovnv1alpha1.ConditionOverlaps)
	return nil
}
