// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	"github.com/ectobase/ectobase/pkg/computelet"
	"github.com/ectobase/ectobase/pkg/networkprovider"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// Constrain: any cell, and a live move is possible. Core gives a VM only to a host on which the
// provider said that it is ready.
func (n *network) Constrain(_ context.Context, g *runtimev1alpha1.NetworkAttachment) ([]metav1.LabelSelector, bool, error) {
	_, _, err := attachment(g)
	return nil, true, err
}

// attachment is who wants to be attached to what.
func attachment(g *runtimev1alpha1.NetworkAttachment) (u ovnv1alpha1.InterfaceUser, ref runtimev1alpha1.TypedObjectReference, err error) {
	if g.Spec.BackendRef != nil {
		ref = *g.Spec.BackendRef
	}
	if err := ovnv1alpha1.ValidateAttachment(ref.APIGroup, ref.Kind); err != nil {
		return u, ref, fmt.Errorf("%w: %v", computelet.ErrInvalid, err)
	}
	u = ovnv1alpha1.InterfaceUser{Kind: ovnv1alpha1.KindMachine, Name: g.Labels[runtimev1alpha1.LabelMachine],
		UID: types.UID(g.Labels[runtimev1alpha1.LabelMachineUID]), Interface: g.Spec.Interface}
	if u.Name == "" || u.UID == "" || u.Interface == "" {
		return u, ref, fmt.Errorf("%w: grant %s does not say of which Machine and interface it is", computelet.ErrInvalid, g.Name)
	}
	return u, ref, nil
}

const (
	// forInterface is how long Prepare waits for a NetworkInterface that was just made. It is
	// called again after an error, but only later.
	forInterface = 2 * time.Second
	look         = 50 * time.Millisecond
)

// Prepare finds the NetworkInterface of a VM, or makes the one of a VM that names a Subnet, and
// gives it to the VM once it is ready. Two VMs may ask for one at once: the write is on the version
// that was read, so one of them has it, and the other waits until it is free again.
func (n *network) Prepare(ctx context.Context, g *runtimev1alpha1.NetworkAttachment) ([]byte, error) {
	u, ref, err := attachment(g)
	if err != nil {
		return nil, err
	}
	// A VM that moves keeps what it has, also if a restore lost the object.
	others, err := n.grantsOf(ctx, g.Namespace, u)
	if err != nil {
		return nil, err
	}
	for _, o := range others {
		if o.UID != g.UID && o.DeletionTimestamp.IsZero() && o.Spec.BackendRef != nil && *o.Spec.BackendRef == ref && len(o.Status.Context) > 0 {
			return o.Status.Context, nil
		}
	}
	for until := time.Now().Add(forInterface); ; {
		c, err := n.prepare(ctx, g.Namespace, u, ref)
		if err == nil {
			return c.Encode()
		}
		if !errors.Is(err, errNotYet) || time.Now().After(until) {
			return nil, told(err)
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), err)
		case <-time.After(look):
		}
	}
}

// told leaves of an error only what the user of the VM should know, if there is something: a why. It
// names the object that is in the way, and stays the same as long as the cause does. core shows it on
// the grant and the Machine as it is. Any other error is internal, and core only logs it.
func told(err error) error {
	if w := (why{}); errors.As(err, &w) {
		return notPrepared{w}
	}
	return err
}

// notPrepared is a networkprovider.ErrNotPrepared that says nothing more than the why.
type notPrepared struct{ why }

func (notPrepared) Unwrap() error { return networkprovider.ErrNotPrepared }

// usable says of what a VM or an object wants to join that it is not there, or takes nobody new.
func usable(kind, name string, there, leaves bool) error {
	switch {
	case !there:
		return because(reasonMissing, "there is no %s %s", kind, name)
	case leaves:
		return because(reasonDeleting, "the %s %s is being deleted", kind, name)
	}
	return nil
}

// Release has nothing to do: a NetworkInterface goes back once its VM is off the network and does
// not want it any more (takeBack), which a grant alone does not say.
func (n *network) Release(context.Context, *runtimev1alpha1.NetworkAttachment) error { return nil }

func (n *network) prepare(ctx context.Context, ns string, u ovnv1alpha1.InterfaceUser, ref runtimev1alpha1.TypedObjectReference) (c ovncontext.Context, err error) {
	i, there, err := get(ctx, n.live, ns, nameOf(ref.Kind, ref.Name, u), &ovnv1alpha1.NetworkInterface{})
	switch {
	case err != nil:
		return c, err
	case !there && ref.Kind != kindSubnet:
		return c, because(reasonMissing, "there is no NetworkInterface %s", ref.Name)
	case !there:
		s, there, err := get(ctx, n.live, ns, ref.Name, &ovnv1alpha1.Subnet{})
		if err != nil {
			return c, err
		}
		if err := usable(kindSubnet, ref.Name, there, gone(s)); err != nil {
			return c, err
		}
		if err := n.c.Create(ctx, ovnv1alpha1.NewInterface(ns, ref.Name, u)); err != nil && !apierrors.IsAlreadyExists(err) {
			return c, err
		}
		return c, fmt.Errorf("%w: its NetworkInterface is being made", errNotYet)
	case ref.Kind == kindSubnet && !i.IsFor(ref.Name, u):
		return c, because(reasonTaken, "the NetworkInterface %s is somebody else's: delete it", i.Name)
	}
	has := i.Status.UsedBy != nil
	if has && *i.Status.UsedBy != u {
		return c, because(reasonTaken, "the Machine %s uses the NetworkInterface %s", i.Status.UsedBy.Name, i.Name)
	}
	if err := usable(kindInterface, i.Name, true, gone(i) && !has); err != nil {
		return c, err
	}
	if why, ok := isReady(i.Status.Conditions, has); !ok {
		return c, fmt.Errorf("%w: %w", errNotYet, because(reasonNotReady, "the NetworkInterface %s: %s", i.Name, why))
	}
	if c, err = n.contextOf(ctx, i, has); err != nil || has {
		return c, err
	}
	i.Status.UsedBy = &u
	return c, n.c.Status().Update(ctx, i)
}

// contextOf is what the hosts and a restore need of an interface, by what is stored now. It looks
// at the claims themselves: after a restore, Ready may be from before it.
func (n *network) contextOf(ctx context.Context, i *ovnv1alpha1.NetworkInterface, has bool) (c ovncontext.Context, err error) {
	s, there, err := get(ctx, n.live, i.Namespace, i.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{})
	if err != nil {
		return c, err
	}
	if err := usable(kindSubnet, i.Spec.SubnetRef.Name, there, gone(s) && !has); err != nil {
		return c, err
	}
	v, there, err := get(ctx, n.live, i.Namespace, s.Spec.VPCRef.Name, &ovnv1alpha1.VPC{})
	if err != nil {
		return c, err
	}
	if err := usable(kindVPC, s.Spec.VPCRef.Name, there, gone(v) && !has); err != nil {
		return c, err
	}
	state, there, err := get(ctx, n.live, "", string(v.Status.ID), &dataplanev1alpha1.VPCState{})
	if err != nil {
		return c, err
	}
	in := find(state.Spec.Subnets, func(e dataplanev1alpha1.SubnetState) bool { return e.UID == s.Status.ID })
	if !there || in == nil {
		return c, fmt.Errorf("%w: the hosts do not have the Subnet %s yet", errNotYet, s.Name)
	}
	port, err := n.number(ctx, record.PortScope(s.Status.ID), i.Status.ID, objectKey(kindInterface, client.ObjectKeyFromObject(i)), "", claims.PortNumbers)
	if err != nil {
		return c, err
	}
	c = ovncontext.Context{
		Namespace: i.Namespace,
		VPC:       ovncontext.Numbered{UID: v.Status.ID, Number: state.Spec.Number, Name: v.Name},
		Subnet:    ovncontext.Subnet{Numbered: ovncontext.Numbered{UID: s.Status.ID, Number: in.Number, Name: s.Name}, IPv4: s.Spec.IPv4, IPv6: s.Spec.IPv6},
		Interface: ovncontext.Numbered{UID: i.Status.ID, Number: port, Name: i.Name},
		Groups:    i.Spec.SecurityGroups,
	}
	as, err := n.addressesOf(ctx, interfaceAt(i), s)
	if err != nil {
		return c, fmt.Errorf("%w: %w", errNotYet, err)
	}
	for _, a := range as {
		claim, there, err := get(ctx, n.live, "", record.ClaimName(record.AddressScope(s.Status.ID), a.Status.Address), &recordv1alpha1.Claim{})
		if err != nil {
			return c, err
		}
		if o := claim.Spec.Owner; !there || claim.Spec.FreedAt != nil || o != string(a.UID) && o != objectKey(kindAddress, client.ObjectKeyFromObject(a)) {
			return c, because(reasonTaken, "somebody else has the address %s of the IPAddress %s", a.Status.Address, a.Name)
		}
		c.Addresses = append(c.Addresses, ovncontext.Address{Name: a.Name, Address: a.Status.Address})
	}
	return c, nil
}
