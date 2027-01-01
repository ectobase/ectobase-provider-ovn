// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
)

// reconcileAddress claims the address of an IPAddress, and takes it back from who is gone.
func (n *network) reconcileAddress(ctx context.Context, key client.ObjectKey) error {
	a, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.IPAddress{})
	if err != nil || !there {
		return err
	}
	before := a.DeepCopy()
	had := a.Status.UsedBy != nil
	if there, err := n.addressUser(ctx, a); err != nil {
		return err
	} else if !there {
		a.Status.UsedBy = nil
	}
	if a.Status.UsedBy == nil {
		switch {
		case gone(a):
			return n.letGo(ctx, a)
		case a.Spec.Ephemeral && (had || n.leftOver(ctx, a)):
			return client.IgnoreNotFound(n.c.Delete(ctx, a, client.Preconditions{UID: &a.UID}))
		}
	}
	state := n.address(ctx, a)
	if state == nil && gone(a) {
		state = busy("the %s %s uses it", a.Status.UsedBy.Kind, a.Status.UsedBy.Name)
	}
	return n.say(ctx, before, a, &a.Status.Conditions, state)
}

// addressUser says whether who uses an address is there, by what is stored now.
func (n *network) addressUser(ctx context.Context, a *ovnv1alpha1.IPAddress) (bool, error) {
	u := a.Status.UsedBy
	if u == nil {
		return false, nil
	}
	var o client.Object = &ovnv1alpha1.NetworkInterface{}
	switch u.Kind {
	case kindSubnet:
		o = &ovnv1alpha1.Subnet{}
	case kindBalancer:
		// The hosts have the address until its BalancerState is gone.
		if _, there, err := get(ctx, n.live, "", string(u.UID), &dataplanev1alpha1.BalancerState{}); err != nil || there {
			return there, err
		}
		o = &ovnv1alpha1.LoadBalancer{}
	case kindGateway:
		// Nobody else gets it before the last of its ports has waited, whatever became of the NATGateway.
		if is, there, err := get(ctx, n.live, "", record.AddressPortsName(a.Status.Address), &recordv1alpha1.AddressPorts{}); err != nil || there && is.Spec.Owner == string(u.UID) {
			return there, err
		}
		g, there, err := get(ctx, n.live, a.Namespace, u.Name, &ovnv1alpha1.NATGateway{})
		return there && g.UID == u.UID && slices.Contains(g.Spec.Addresses, a.Name), err
	}
	o, there, err := get(ctx, n.live, a.Namespace, u.Name, o)
	return there && o.GetUID() == u.UID, err
}

// leftOver says whether an address was made for something that went before it had it.
func (n *network) leftOver(ctx context.Context, a *ovnv1alpha1.IPAddress) bool {
	if !a.Spec.Ephemeral || a.Status.UsedBy != nil {
		return false
	}
	name, was := strings.CutSuffix(a.Name, ipv4)
	if !was {
		name, was = strings.CutSuffix(a.Name, ipv6)
	}
	if !was {
		return false
	}
	left := func(name string, o client.Object) bool {
		o, there, err := get(ctx, n.live, a.Namespace, name, o)
		return err == nil && (!there || gone(o))
	}
	if s, of := strings.CutSuffix(name, ofGateway); of && a.Spec.Address != "" {
		return left(s, &ovnv1alpha1.Subnet{})
	}
	if forChecks(a) {
		return left(a.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{})
	}
	if b, of := strings.CutSuffix(name, ofBalancer); of && !left(b, &ovnv1alpha1.LoadBalancer{}) {
		return false
	}
	return left(name, &ovnv1alpha1.NetworkInterface{}) // also one whose name ends like that
}

// forChecks says whether an address was made for the health checks in its Subnet.
func forChecks(a *ovnv1alpha1.IPAddress) bool {
	return a.Spec.Ephemeral && a.Name == a.Spec.SubnetRef.Name+ofChecks+suffix(a.Spec.Family)
}

// address claims the address. The gateway's comes before all others of a Subnet.
func (n *network) address(ctx context.Context, a *ovnv1alpha1.IPAddress) error {
	if a.Spec.PoolRef.Name != "" {
		return n.poolAddress(ctx, a)
	}
	s, there, err := get(ctx, n.c, a.Namespace, a.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{})
	switch {
	case err != nil:
		return err
	case !there || s.Status.ID == "":
		return because(reasonMissing, "there is no Subnet %s that is ready", a.Spec.SubnetRef.Name)
	case gone(s) && a.Status.Address == "":
		return because(reasonMissing, "the Subnet %s is being deleted", s.Name)
	}
	r, has := ranges(s)[a.Spec.Family]
	if !has {
		return because(reasonWrong, "the Subnet %s has no %s", s.Name, a.Spec.Family)
	}
	gateway := ovn.Gateway(r)
	isGateway := a.Name == s.Name+ofGateway+suffix(a.Spec.Family) && a.Spec.Address == gateway.String()
	if why, ok := isReady(s.Status.Conditions, a.Status.Address != ""); !ok && !isGateway {
		return because(reasonNotReady, "the Subnet %s: %s", s.Name, why)
	}
	wanted := a.Status.Address
	if wanted == "" {
		wanted = a.Spec.Address
	}
	if wanted != "" {
		ip, err := netip.ParseAddr(wanted)
		switch {
		case err != nil || !r.Contains(ip):
			return because(reasonWrong, "%s is not in the Subnet %s (%s)", wanted, s.Name, r)
		case ip == gateway && !isGateway, ip == r.Masked().Addr(), ip.Is4() && !r.Contains(ip.Next()):
			return because(reasonWrong, "%s is not for an interface", wanted)
		}
	}
	scope, object := record.AddressScope(s.Status.ID), objectKey(kindAddress, client.ObjectKeyFromObject(a))
	owner := string(a.UID)
	if isGateway {
		owner = object // also of one that is made anew: it is the address of the Subnet
	}
	got, err := n.claims.Take(ctx, scope, owner, object, wanted, claims.Addresses(r))
	if err != nil {
		return err
	}
	a.Status.Address = got
	if (isGateway || forChecks(a)) && a.Status.UsedBy == nil {
		a.Status.UsedBy = &ovnv1alpha1.AddressUser{Kind: kindSubnet, Name: s.Name, UID: s.UID}
	}
	return nil
}

// claimUsed says whether the owner of a claim is there, or what the hosts have of it, by what is stored
// now (claims.Config.Used).
func (n *network) claimUsed(ctx context.Context, c *recordv1alpha1.Claim) (bool, error) {
	p := strings.SplitN(c.Spec.Object, "/", 3)
	if len(p) != 3 {
		return true, nil
	}
	kind, ns, name, owner := p[0], p[1], p[2], types.UID(c.Spec.Owner)
	var there bool
	var err error
	is := func(o client.Object, id types.UID) bool { return o.GetUID() == owner || id == owner }
	switch kind {
	case kindVPC:
		var o *ovnv1alpha1.VPC
		if o, there, err = get(ctx, n.live, ns, name, &ovnv1alpha1.VPC{}); there && is(o, o.Status.ID) {
			return true, nil
		}
	case kindSubnet:
		var o *ovnv1alpha1.Subnet
		if o, there, err = get(ctx, n.live, ns, name, &ovnv1alpha1.Subnet{}); there && is(o, o.Status.ID) {
			return true, nil
		}
	case kindHost, kindForwarder:
		return n.numberUsed(ctx, c, kind, name)
	case kindInterface:
		var o *ovnv1alpha1.NetworkInterface
		if o, there, err = get(ctx, n.live, ns, name, &ovnv1alpha1.NetworkInterface{}); there && is(o, o.Status.ID) {
			return true, nil
		}
	case kindPool:
		// As long as it is the one for shared NAT, it gives its addresses back by itself (shared.go).
		var o *ovnv1alpha1.AddressPool
		if o, there, err = get(ctx, n.live, "", name, &ovnv1alpha1.AddressPool{}); there && o.UID == owner && name == n.shared {
			return true, nil
		}
	case kindAddress:
		var o *ovnv1alpha1.IPAddress
		if o, there, err = get(ctx, n.live, ns, name, &ovnv1alpha1.IPAddress{}); there && (o.UID == owner || c.Spec.Owner == c.Spec.Object) &&
			(o.Status.Address == "" || o.Status.Address == c.Spec.Value) {
			return true, nil
		}
	}
	if err != nil {
		return true, err
	}
	if c.Spec.Scope == record.ScopePublic { // somebody has ports of it, or had some a moment ago
		_, there, err = get(ctx, n.live, "", record.AddressPortsName(c.Spec.Value), &recordv1alpha1.AddressPorts{})
		return there || err != nil, err
	}
	switch kind {
	case kindAddress:
		return n.have(ctx, &dataplanev1alpha1.EndpointList{}, client.MatchingFields{byValue: strings.TrimPrefix(c.Spec.Scope, record.AddressScope("")) + "/" + c.Spec.Value})
	case kindInterface:
		_, there, err = get(ctx, n.live, "", string(owner), &dataplanev1alpha1.Endpoint{})
		return there, err
	case kindVPC:
		_, there, err = get(ctx, n.live, "", string(owner), &dataplanev1alpha1.VPCState{})
		return there, err
	}
	return n.have(ctx, &dataplanev1alpha1.VPCStateList{}, client.MatchingFields{bySubnets: string(owner)})
}

func (n *network) have(ctx context.Context, l client.ObjectList, by client.MatchingFields) (bool, error) {
	if err := n.c.List(ctx, l, by); err != nil {
		return true, err
	}
	return meta.LenList(l) > 0, nil
}
