// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
)

// reconcileVPC sees to a VPC, all of its Subnets and its way out: they are one VPCState, which only this
// writes, and whether Subnets overlap is a question about all of them. What is wrong with one Subnet
// holds only that one.
func (n *network) reconcileVPC(ctx context.Context, key client.ObjectKey) error {
	v, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.VPC{})
	if err != nil {
		return err
	}
	l := &ovnv1alpha1.SubnetList{}
	if err := n.c.List(ctx, l, client.InNamespace(key.Namespace), client.MatchingFields{byVPC: key.Name}); err != nil {
		return err
	}
	subnets := l.Items
	slices.SortFunc(subnets, func(a, b ovnv1alpha1.Subnet) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	if !there {
		return n.withoutVPC(ctx, key.Name, subnets)
	}
	before := v.DeepCopy()
	if v.Status.ID, err = n.identity(kindVPC, v, v.Status.ID, func(g *grant) types.UID { return g.network.VPC.UID }); err != nil {
		return err
	}
	var errs []error
	if before.Status.ID == "" && gone(v) {
		errs = append(errs, n.withoutVPC(ctx, key.Name, subnets)) // nothing ever joined it
	} else {
		if before.Status.ID == "" {
			if err := n.keep(ctx, before, v); err != nil {
				return err
			}
			before = v.DeepCopy()
		}
		errs = append(errs, n.subnetsOf(ctx, v, subnets))
	}
	var state error
	if gone(v) {
		done, err := n.endVPC(ctx, v)
		if done || err != nil && !errors.As(err, new(why)) {
			return errors.Join(append(errs, err)...)
		}
		state = err
	}
	n.nameTaken(&v.Status.Conditions, kindVPC, v, func(g *grant) string { return other(g.network.VPC.UID, v.Status.ID) })
	errs = append(errs, n.say(ctx, before, v, &v.Status.Conditions, state))
	return errors.Join(errs...)
}

// other is the ID of something else than id.
func other(has, id types.UID) string {
	if has == id {
		return ""
	}
	return string(has)
}

// withoutVPC is for Subnets whose VPC is not there, or not yet.
func (n *network) withoutVPC(ctx context.Context, vpc string, subnets []ovnv1alpha1.Subnet) error {
	var errs []error
	for i := range subnets {
		s := &subnets[i]
		before := s.DeepCopy()
		err := because(reasonMissing, "there is no VPC %s", vpc)
		if gone(s) {
			if err = n.subnetUsed(ctx, s); err == nil {
				errs = append(errs, n.letGo(ctx, s))
				continue
			}
		}
		errs = append(errs, n.say(ctx, before, s, &s.Status.Conditions, err))
	}
	return errors.Join(errs...)
}

// endVPC lets a VPC go that is being deleted, once nothing is in it.
func (n *network) endVPC(ctx context.Context, v *ovnv1alpha1.VPC) (done bool, err error) {
	// By what is there now. One that never got an ID did not join: its VPC was being deleted.
	l := &ovnv1alpha1.SubnetList{}
	if err := n.live.List(ctx, l, client.InNamespace(v.Namespace), client.MatchingFields{byVPC: v.Name}); err != nil {
		return false, err
	}
	if s := find(l.Items, func(s ovnv1alpha1.Subnet) bool { return s.Status.ID != "" }); s != nil {
		return false, busy("the Subnet %s is in it", s.Name)
	}
	if vm, err := n.usedByGrant(idKey(v.Status.ID)); err != nil {
		return false, err
	} else if vm != "" {
		return false, busy("%s uses it", vm)
	}
	if err := client.IgnoreNotFound(n.c.Delete(ctx, &dataplanev1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(v.Status.ID)}})); err != nil {
		return false, err
	}
	return true, n.letGo(ctx, v)
}

// subnetsOf makes the VPCState what the Subnets say, and says of each how it is.
func (n *network) subnetsOf(ctx context.Context, v *ovnv1alpha1.VPC, subnets []ovnv1alpha1.Subnet) error {
	id := v.Status.ID
	state := &dataplanev1alpha1.VPCState{}
	if err := n.live.Get(ctx, client.ObjectKey{Name: string(id)}, state); client.IgnoreNotFound(err) != nil {
		return err
	}
	before := state.DeepCopy()
	ends := gone(v) && before.UID == "" // it was deleted already
	if !ends {
		wanted := ""
		if state.Spec.Number != 0 {
			wanted = strconv.Itoa(int(state.Spec.Number))
		}
		number, err := n.number(ctx, record.ScopeNumbers, id, objectKey(kindVPC, client.ObjectKeyFromObject(v)), wanted, claims.RouterNumbers)
		if err != nil {
			return err
		}
		nat, err := n.natOf(ctx, v)
		if err != nil {
			return err
		}
		state.Name, state.Spec.Number, state.Spec.MTU, state.Spec.NAT = string(id), number, n.mtu, nat
	}
	for i := range subnets {
		if s := &subnets[i]; s.Status.ID == "" && s.Annotations[ovnv1alpha1.AnnotationMadeAgain] != "" && !gone(s) {
			if err := n.identify(ctx, v, s); err != nil {
				return err
			}
		}
	}

	// Those that it has stay, but for one that is being deleted and that nobody uses, or that a
	// restore lost and nobody uses any more.
	verdicts := make([]error, len(subnets))
	var errs []error
	has, finished := []dataplanev1alpha1.SubnetState(nil), map[int]bool{}
	for _, e := range state.Spec.Subnets {
		i := slices.IndexFunc(subnets, func(s ovnv1alpha1.Subnet) bool { return s.Status.ID == e.UID })
		if i < 0 {
			used, err := n.lostSubnetUsed(ctx, id, e.UID)
			if err != nil {
				errs = append(errs, err)
			}
			if used || err != nil {
				has = append(has, e)
			}
			continue
		}
		if gone(&subnets[i]) {
			if verdicts[i] = n.subnetUsed(ctx, &subnets[i]); verdicts[i] == nil {
				finished[i] = true
				continue
			}
		}
		has = append(has, e)
	}
	for i := range subnets {
		s := &subnets[i]
		if finished[i] || find(has, func(e dataplanev1alpha1.SubnetState) bool { return e.UID == s.Status.ID }) != nil {
			continue
		}
		if gone(s) {
			verdicts[i] = n.subnetUsed(ctx, s)
			finished[i] = verdicts[i] == nil
			continue
		}
		e, err := n.join(ctx, v, s, has)
		if verdicts[i] = err; err == nil {
			has = append(has, *e)
		}
	}
	state.Spec.Subnets = has
	var err error
	switch {
	case ends:
	case before.UID == "":
		err = n.c.Create(ctx, state)
	case !equality.Semantic.DeepEqual(before.Spec, state.Spec):
		err = n.c.Update(ctx, state)
	}
	if err != nil {
		return errors.Join(append(errs, err)...)
	}

	for i := range subnets {
		s := &subnets[i]
		if finished[i] {
			errs = append(errs, n.letGo(ctx, s))
			continue
		}
		before := s.DeepCopy()
		if verdicts[i] == nil {
			verdicts[i] = n.gateways(ctx, s)
		}
		n.nameTaken(&s.Status.Conditions, kindSubnet, s, func(g *grant) string { return other(g.network.Subnet.UID, s.Status.ID) })
		errs = append(errs, n.say(ctx, before, s, &s.Status.Conditions, verdicts[i]))
	}
	return errors.Join(errs...)
}

// join takes a Subnet into its VPC.
func (n *network) join(ctx context.Context, v *ovnv1alpha1.VPC, s *ovnv1alpha1.Subnet, has []dataplanev1alpha1.SubnetState) (*dataplanev1alpha1.SubnetState, error) {
	if gone(v) {
		return nil, because(reasonMissing, "the VPC %s is being deleted", v.Name)
	}
	for _, e := range has {
		if overlap(dataplanev1alpha1.SubnetState{IPv4: s.Spec.IPv4, IPv6: s.Spec.IPv6}, e) {
			return nil, because(reasonOverlaps, "it overlaps with another Subnet of the VPC (%s %s)", e.IPv4, e.IPv6)
		}
	}
	if err := n.identify(ctx, v, s); err != nil {
		return nil, err
	}
	id := s.Status.ID
	number, err := n.number(ctx, record.ScopeNumbers, id, objectKey(kindSubnet, client.ObjectKeyFromObject(s)), "", claims.RouterNumbers)
	if err != nil {
		return nil, err
	}
	return &dataplanev1alpha1.SubnetState{UID: id, Number: number, IPv4: s.Spec.IPv4, IPv6: s.Spec.IPv6}, nil
}

// identify gives a Subnet its ID.
func (n *network) identify(ctx context.Context, v *ovnv1alpha1.VPC, s *ovnv1alpha1.Subnet) (err error) {
	before := s.DeepCopy()
	s.Status.ID, err = n.identity(kindSubnet, s, s.Status.ID, func(g *grant) types.UID {
		if c := g.network; c.VPC.UID == v.Status.ID && c.Subnet.IPv4 == s.Spec.IPv4 && c.Subnet.IPv6 == s.Spec.IPv6 {
			return c.Subnet.UID
		}
		return ""
	})
	return errors.Join(err, n.keep(ctx, before, s))
}

func (n *network) number(ctx context.Context, scope string, id types.UID, object, wanted string, r claims.Range) (int32, error) {
	s, err := n.claims.Take(ctx, scope, string(id), object, wanted, r)
	if err != nil {
		return 0, fmt.Errorf("a number for %s: %w", object, err)
	}
	i, err := strconv.ParseInt(s, 10, 32)
	return int32(i), err
}

// ranges are those of a Subnet, by family.
func ranges(s *ovnv1alpha1.Subnet) map[ovnv1alpha1.IPFamily]netip.Prefix {
	of := map[ovnv1alpha1.IPFamily]netip.Prefix{}
	for f, r := range map[ovnv1alpha1.IPFamily]string{ovnv1alpha1.IPv4: s.Spec.IPv4, ovnv1alpha1.IPv6: s.Spec.IPv6} {
		if p, err := netip.ParsePrefix(r); err == nil {
			of[f] = p
		}
	}
	return of
}

// The names of the IPAddresses that the controller makes.
const (
	ofGateway  = ".gateway"      // after the name of the Subnet
	ofChecks   = ".health"       // also after that
	ofBalancer = ".loadbalancer" // after the name of the LoadBalancer
	ipv4       = ".ipv4"
	ipv6       = ".ipv6"
)

func suffix(f ovnv1alpha1.IPFamily) string {
	if f == ovnv1alpha1.IPv4 {
		return ipv4
	}
	return ipv6
}

// gateways makes the IPAddress of the gateway in each range. The subnet is ready once it has them:
// before, a VM could get that address.
func (n *network) gateways(ctx context.Context, s *ovnv1alpha1.Subnet) error {
	for f, r := range ranges(s) {
		name, address := s.Name+ofGateway+suffix(f), ovn.Gateway(r).String()
		a, there, err := get(ctx, n.c, s.Namespace, name, &ovnv1alpha1.IPAddress{})
		if err != nil {
			return err
		}
		if !there && !gone(s) {
			a = &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: name},
				Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: s.Name}, Family: f, Address: address, Ephemeral: true}}
			if err := n.c.Create(ctx, a); err != nil && !apierrors.IsAlreadyExists(err) {
				return err
			}
		}
		if a.Spec.SubnetRef.Name != s.Name || a.Spec.Address != address {
			return because(reasonTaken, "the IPAddress %s is not that of the gateway, %s: delete it", name, address)
		}
		if u := a.Status.UsedBy; u == nil || u.UID != s.UID || a.Status.Address == "" {
			return because(reasonNotReady, "the gateway does not have its address %s yet", address)
		}
	}
	return nil
}

// subnetUsed is a why while something is in a Subnet that is being deleted, by what is there now.
// Only what has an ID or an address has joined.
func (n *network) subnetUsed(ctx context.Context, s *ovnv1alpha1.Subnet) error {
	in := []client.ListOption{client.InNamespace(s.Namespace), client.MatchingFields{bySubnet: s.Name}}
	nics := &ovnv1alpha1.NetworkInterfaceList{}
	if err := n.live.List(ctx, nics, in...); err != nil {
		return err
	}
	if i := find(nics.Items, func(i ovnv1alpha1.NetworkInterface) bool { return i.Status.ID != "" }); i != nil {
		if u := i.Status.UsedBy; u != nil {
			return busy("the NetworkInterface %s is in it, and the Machine %s uses that", i.Name, u.Name)
		}
		return busy("the NetworkInterface %s is in it", i.Name)
	}
	if s.Status.ID != "" { // also a VM whose NetworkInterface a restore lost
		if vm, err := n.usedByGrant(idKey(s.Status.ID)); err != nil {
			return err
		} else if vm != "" {
			return busy("%s uses it", vm)
		}
	}
	addresses := &ovnv1alpha1.IPAddressList{}
	if err := n.live.List(ctx, addresses, in...); err != nil {
		return err
	}
	if a := find(addresses.Items, func(a ovnv1alpha1.IPAddress) bool {
		return a.Status.Address != "" && (a.Status.UsedBy == nil || a.Status.UsedBy.UID != s.UID)
	}); a != nil {
		return busy("the IPAddress %s is of it", a.Name)
	}
	return nil
}

// lostSubnetUsed says whether VMs use a subnet that a restore lost.
func (n *network) lostSubnetUsed(ctx context.Context, vpc, subnet types.UID) (bool, error) {
	l := &dataplanev1alpha1.EndpointList{}
	if err := n.live.List(ctx, l, client.MatchingFields{inVPC: string(vpc)}); err != nil {
		return true, err
	}
	if find(l.Items, func(e dataplanev1alpha1.Endpoint) bool { return e.Spec.Subnet == subnet }) != nil {
		return true, nil
	}
	vm, err := n.usedByGrant(idKey(subnet))
	return vm != "", err
}

// reconcileState deletes a VPCState whose VPC a restore lost, and was not made again, once no VM
// uses it. The others go with their VPC.
func (n *network) reconcileState(ctx context.Context, name string) error {
	state := &dataplanev1alpha1.VPCState{}
	if err := n.c.Get(ctx, client.ObjectKey{Name: name}, state); err != nil {
		return client.IgnoreNotFound(err)
	}
	l := &ovnv1alpha1.VPCList{}
	if err := n.c.List(ctx, l, client.MatchingFields{byID: name}); err != nil || len(l.Items) > 0 {
		return err
	}
	if vm, err := n.usedByGrant(idKey(types.UID(name))); err != nil || vm != "" {
		return err
	}
	es := &dataplanev1alpha1.EndpointList{}
	if err := n.live.List(ctx, es, client.MatchingFields{inVPC: name}, client.Limit(1)); err != nil || len(es.Items) > 0 {
		return err
	}
	return client.IgnoreNotFound(n.c.Delete(ctx, state, client.Preconditions{UID: &state.UID, ResourceVersion: &state.ResourceVersion}))
}
