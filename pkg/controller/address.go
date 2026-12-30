// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"net/netip"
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
	vm := ""
	if gone(a) || a.Spec.Ephemeral && a.Status.UsedBy == nil {
		if vm, err = n.addressOfVM(a); err != nil {
			return err
		}
	}
	if a.Status.UsedBy == nil && vm == "" {
		switch {
		case gone(a):
			return n.letGo(ctx, a)
		case a.Spec.Ephemeral && (had || n.leftOver(ctx, a)):
			return client.IgnoreNotFound(n.c.Delete(ctx, a, client.Preconditions{UID: &a.UID}))
		}
	}
	state := n.address(ctx, a)
	if state == nil && gone(a) {
		if u := a.Status.UsedBy; u != nil {
			vm = "the " + u.Kind + " " + u.Name
		}
		state = busy("%s uses it", vm)
	}
	n.nameTaken(&a.Status.Conditions, kindAddress, a, func(g *grant) string {
		if has := addressIn(g, a.Name); has != a.Status.Address {
			return has
		}
		return ""
	})
	return n.say(ctx, before, a, &a.Status.Conditions, state)
}

// addressIn is the address that a grant has under the name of an IPAddress.
func addressIn(g *grant, name string) string {
	for _, x := range g.network.Addresses {
		if x.Name == name {
			return x.Address
		}
	}
	return ""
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
	}
	o, there, err := get(ctx, n.live, a.Namespace, u.Name, o)
	return there && o.GetUID() == u.UID, err
}

// addressOfVM is the VM that has an address by its grant: also one whose NetworkInterface a restore
// lost.
func (n *network) addressOfVM(a *ovnv1alpha1.IPAddress) (string, error) {
	address := a.Status.Address
	if address == "" && a.Annotations[ovnv1alpha1.AnnotationMadeAgain] != "" {
		address = a.Spec.Address // it gets it in a moment
	}
	if address == "" {
		return "", nil
	}
	if !n.grants.known(central) {
		return "", errNotYet
	}
	if g := find(n.grants.using(objectKey(kindAddress, client.ObjectKeyFromObject(a))), func(g *grant) bool { return addressIn(g, a.Name) == address }); g != nil {
		return "the Machine " + (*g).user.Name, nil
	}
	return "", nil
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
	} else if wanted != "" && a.Annotations[ovnv1alpha1.AnnotationMadeAgain] != "" {
		// After a restore its claim was there before it was.
		c := &recordv1alpha1.Claim{}
		if err := n.live.Get(ctx, client.ObjectKey{Name: record.ClaimName(scope, wanted)}, c); client.IgnoreNotFound(err) != nil {
			return err
		}
		if c.Spec.Owner == object && c.Spec.FreedAt == nil {
			owner = object
		}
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

// claimUsed says whether the owner of a claim is there, by what is stored now, or whether a VM uses
// the value whose object a restore lost (claims.Config.Used).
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
	case kindInterface:
		var o *ovnv1alpha1.NetworkInterface
		if o, there, err = get(ctx, n.live, ns, name, &ovnv1alpha1.NetworkInterface{}); there && is(o, o.Status.ID) {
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
	// Only a VM can have it now, of which central knows, and what the hosts have of that.
	if kind == kindAddress {
		if !n.grants.known(central) {
			return true, errNotYet
		}
		if find(n.grants.using(c.Spec.Object), func(g *grant) bool { return addressIn(g, name) == c.Spec.Value }) != nil {
			return true, nil
		}
		return n.have(ctx, &dataplanev1alpha1.EndpointList{}, client.MatchingFields{byValue: strings.TrimPrefix(c.Spec.Scope, record.AddressScope("")) + "/" + c.Spec.Value})
	}
	if vm, err := n.usedByGrant(idKey(owner)); err != nil || vm != "" {
		return true, err
	}
	switch kind {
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
