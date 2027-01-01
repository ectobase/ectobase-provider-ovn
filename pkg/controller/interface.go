// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// reconcileInterface gives a NetworkInterface its addresses and its number, and takes it back from
// a VM that is off the network.
func (n *network) reconcileInterface(ctx context.Context, key client.ObjectKey) error {
	i, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.NetworkInterface{})
	if err != nil || !there {
		if err == nil {
			n.public.count(key, nil)
		}
		return err
	}
	// First, as it may take a right away, and nothing else that is wrong may keep that up.
	if err := n.intoGroups(ctx, i); err != nil {
		return err
	}
	before := i.DeepCopy()
	public := n.publicAddresses(ctx, i) // whatever is wrong with that, its VM gets its network
	done, err := n.takeBack(ctx, i)
	if done || err != nil {
		return err
	}
	state := n.interfaceOf(ctx, i)
	if state == nil && gone(i) {
		state = busy("the Machine %s uses it", n.interfaceUser(i))
	}
	if err := n.offNetwork(ctx, i); err != nil {
		return err
	}
	if err := n.noWayOut(ctx, i); err != nil {
		return err
	}
	return errors.Join(public, n.say(ctx, before, i, &i.Status.Conditions, state))
}

func (n *network) interfaceUser(i *ovnv1alpha1.NetworkInterface) string {
	if u := i.Status.UsedBy; u != nil {
		return u.Name
	}
	if u := n.grantUser(i); u != nil {
		return u.Name
	}
	return "that had it" // until its Endpoint went
}

// takeBack clears usedBy once that VM is off the network and does not want the interface any more,
// and lets an interface go that nobody uses: an ephemeral one, or one that is being deleted.
func (n *network) takeBack(ctx context.Context, i *ovnv1alpha1.NetworkInterface) (done bool, err error) {
	u := i.Status.UsedBy
	if u == nil {
		uid, iface, made := madeFor(i)
		if made && !gone(i) { // made for a VM that went before it had it?
			u = &ovnv1alpha1.InterfaceUser{Kind: ovnv1alpha1.KindMachine, UID: uid, Interface: iface}
		}
	}
	if u != nil {
		wants, err := n.wants(ctx, i, *u)
		if err != nil {
			return false, err
		}
		if wants {
			if i.Status.UsedBy == nil {
				i.Status.UsedBy = n.grantUser(i) // a backup may be from just before the VM had it
			}
			return false, nil
		}
		if i.Spec.Ephemeral && !gone(i) {
			return true, client.IgnoreNotFound(n.c.Delete(ctx, i, client.Preconditions{UID: &i.UID}))
		}
		i.Status.UsedBy = nil
	}
	if i.Status.ID != "" && (gone(i) || i.Status.UsedBy == nil) {
		// After a restore, a VM may have it that the backup does not know as its user.
		if !n.grants.known(central) {
			return false, errNotYet
		}
		if user := n.grantUser(i); user != nil {
			if i.Status.UsedBy == nil && u == nil {
				i.Status.UsedBy = user
			}
			return false, nil
		}
	}
	if !gone(i) || i.Status.UsedBy != nil {
		return false, nil
	}
	if i.Status.ID != "" {
		if _, there, err := get(ctx, n.live, "", string(i.Status.ID), &dataplanev1alpha1.Endpoint{}); err != nil || there {
			return false, err // its end is an event
		}
	}
	return true, n.letGo(ctx, i)
}

// grantUser is the VM that has an interface by central's grants.
func (n *network) grantUser(i *ovnv1alpha1.NetworkInterface) *ovnv1alpha1.InterfaceUser {
	if gs := n.grants.using(idKey(i.Status.ID)); len(gs) > 0 {
		user := gs[0].user
		return &user
	}
	return nil
}

// wants says whether a VM may be on the network with an interface, or names it still, by what is
// stored now: one that is switched off keeps it.
func (n *network) wants(ctx context.Context, i *ovnv1alpha1.NetworkInterface, u ovnv1alpha1.InterfaceUser) (bool, error) {
	grants, err := n.grantsOf(ctx, i.Namespace, u)
	if err != nil {
		return true, err
	}
	for _, g := range grants {
		if c, err := ovncontext.Decode(g.Status.Context); err == nil {
			if c.Interface.UID == i.Status.ID {
				return true, nil
			}
		} else if ref := g.Spec.BackendRef; ref != nil && nameOf(ref.Kind, ref.Name, u) == i.Name {
			return true, nil
		}
	}
	if i.Status.ID != "" {
		ep, there, err := get(ctx, n.live, "", string(i.Status.ID), &dataplanev1alpha1.Endpoint{})
		if err != nil || there && ep.Spec.Holder == dataplane.HolderName(string(u.UID), u.Interface) {
			return true, err
		}
	}
	name := u.Name
	if name == "" {
		// It never got as far as usedBy, so only the UID is known. While that VM is there, Prepare
		// comes again. It had a grant before, so central's list has it by now if it is there.
		var known bool
		if name, known = n.machines.name(u.UID); !known {
			return true, errNotYet
		} else if name == "" {
			return false, nil
		}
	}

	m, there, err := get(ctx, n.central, i.Namespace, name, &computev1alpha1.Machine{})
	if err != nil || !there || m.UID != u.UID {
		return err != nil, err
	}
	x := find(m.Spec.Interfaces, func(x computev1alpha1.MachineInterface) bool { return x.Name == u.Interface })
	return x != nil && x.Attachment.Ref != nil && nameOf(x.Attachment.Ref.Kind, x.Attachment.Ref.Name, u) == i.Name, nil
}

// grantsOf are central's grants for an interface of a VM, by what central has now.
func (n *network) grantsOf(ctx context.Context, ns string, u ovnv1alpha1.InterfaceUser) ([]runtimev1alpha1.NetworkAttachment, error) {
	l := &runtimev1alpha1.NetworkAttachmentList{}
	if err := n.central.List(ctx, l, client.InNamespace(ns), client.MatchingLabels{runtimev1alpha1.LabelProvider: n.plugin, runtimev1alpha1.LabelMachineUID: string(u.UID)}); err != nil {
		return nil, err
	}
	var of []runtimev1alpha1.NetworkAttachment
	for _, g := range l.Items {
		if g.Spec.Interface == u.Interface {
			of = append(of, g)
		}
	}
	return of, nil
}

// nameOf is the NetworkInterface that a VM gets with a ref: a Subnet stands for one that is made for
// that VM.
func nameOf(kind, name string, u ovnv1alpha1.InterfaceUser) string {
	if kind == kindSubnet {
		return ovnv1alpha1.NewInterface("", name, u).Name
	}
	return name
}

// interfaceOf gives an interface all that a VM needs of it.
func (n *network) interfaceOf(ctx context.Context, i *ovnv1alpha1.NetworkInterface) error {
	s, there, err := get(ctx, n.c, i.Namespace, i.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{})
	if err != nil {
		return err
	}
	if err := usable(kindSubnet, i.Spec.SubnetRef.Name, there, gone(s) && i.Status.ID == ""); err != nil {
		return err
	}
	if why, ok := isReady(s.Status.Conditions, i.Status.ID != ""); !ok {
		return because(reasonNotReady, "the Subnet %s: %s", s.Name, why)
	}
	if i.Status.ID == "" {
		if gone(i) {
			return because(reasonDeleting, "it is being deleted")
		}
		before := i.DeepCopy()
		i.Status.ID = i.UID
		if err := n.keep(ctx, before, i); err != nil {
			return err
		}
	}
	addresses, err := n.addressesOf(ctx, interfaceAt(i), sets.KeySet(ranges(s)))
	if err != nil {
		return err
	}
	if _, err := n.number(ctx, record.PortScope(s.Status.ID), i.Status.ID, objectKey(kindInterface, client.ObjectKeyFromObject(i)), "", claims.PortNumbers); err != nil {
		return err
	}
	i.Status.Addresses = nil
	for _, a := range addresses {
		i.Status.Addresses = append(i.Status.Addresses, a.Status.Address)
	}
	if gone(i) {
		return nil
	}
	for _, g := range i.Spec.SecurityGroups { // last: a VM that has the interface can go on without
		if missing, err := n.noGroup(ctx, i.Namespace, s.Spec.VPCRef.Name, g); err != nil {
			return err
		} else if missing != "" {
			return because(reasonNoGroup, "%s, so nothing is allowed by it", missing)
		}
	}
	return nil
}

// addressee is who gets addresses of a Subnet: a NetworkInterface or a LoadBalancer. Or it is a LoadBalancer that gets those of an AddressPool.
type addressee struct {
	client.Object
	kind         string
	subnet, pool string // one of the two
	// names are the IPAddresses that it names. onlyNamed: it has no others.
	names     []string
	onlyNamed bool
	// prefix is what the names of those begin with that are made for it.
	prefix string
}

func interfaceAt(i *ovnv1alpha1.NetworkInterface) addressee {
	return addressee{Object: i, kind: kindInterface, subnet: i.Spec.SubnetRef.Name, names: i.Spec.Addresses, prefix: i.Name}
}

// addressesOf are the IPAddresses of an addressee, one of each of these families: those that it
// names, and for the rest those that are made for it. They are its own once they are returned.
func (n *network) addressesOf(ctx context.Context, i addressee, has sets.Set[ovnv1alpha1.IPFamily]) ([]*ovnv1alpha1.IPAddress, error) {
	of := map[ovnv1alpha1.IPFamily]*ovnv1alpha1.IPAddress{}
	for _, name := range i.names {
		a, there, err := get(ctx, n.c, i.GetNamespace(), name, &ovnv1alpha1.IPAddress{})
		switch {
		case err != nil:
			return nil, err
		case !there:
			return nil, because(reasonMissing, "there is no IPAddress %s", name)
		case i.pool != "" && a.Spec.PoolRef.Name != i.pool:
			return nil, because(reasonWrong, "the IPAddress %s is not of the AddressPool %s", name, i.pool)
		case i.pool == "" && a.Spec.PoolRef.Name != "":
			return nil, because(reasonWrong, "the IPAddress %s is of an AddressPool, and only addresses of the Subnet %s can be here", name, i.subnet)
		case a.Spec.SubnetRef.Name != i.subnet:
			return nil, because(reasonWrong, "the IPAddress %s is of the Subnet %s", name, a.Spec.SubnetRef.Name)
		case of[a.Spec.Family] != nil:
			return nil, because(reasonWrong, "the IPAddresses %s and %s are both %s", of[a.Spec.Family].Name, name, a.Spec.Family)
		}
		of[a.Spec.Family] = a
	}
	var all []*ovnv1alpha1.IPAddress
	for _, f := range []ovnv1alpha1.IPFamily{ovnv1alpha1.IPv4, ovnv1alpha1.IPv6} {
		if !has.Has(f) {
			continue // an address of a family that the Subnet has not is not ready, and is found below
		}
		if of[f] == nil && !i.onlyNamed {
			a, err := n.made(ctx, i, f)
			if err != nil {
				return nil, err
			}
			of[f] = a
		}
	}
	for _, f := range []ovnv1alpha1.IPFamily{ovnv1alpha1.IPv4, ovnv1alpha1.IPv6} {
		a := of[f]
		if a == nil {
			continue
		}
		u := a.Status.UsedBy
		if u != nil && u.UID != i.GetUID() {
			return nil, because(reasonTaken, "the %s %s has the IPAddress %s", u.Kind, u.Name, a.Name)
		}
		if why, ok := isReady(a.Status.Conditions, u != nil); !ok {
			return nil, because(reasonNotReady, "the IPAddress %s: %s", a.Name, why)
		}
		all = append(all, a)
	}
	for _, a := range all {
		if a.Status.UsedBy == nil {
			a.Status.UsedBy = &ovnv1alpha1.AddressUser{Kind: i.kind, Name: i.GetName(), UID: i.GetUID()}
			if err := n.c.Status().Update(ctx, a); err != nil { // on the version that was read
				return nil, err
			}
		}
	}
	return all, nil
}

// made is the ephemeral IPAddress of an addressee that names none of a family.
func (n *network) made(ctx context.Context, i addressee, f ovnv1alpha1.IPFamily) (*ovnv1alpha1.IPAddress, error) {
	a, there, err := get(ctx, n.c, i.GetNamespace(), i.prefix+suffix(f), &ovnv1alpha1.IPAddress{})
	if err != nil {
		return nil, err
	}
	if !there {
		if gone(i) {
			return nil, because(reasonDeleting, "it is being deleted")
		}
		a = &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: i.GetNamespace(), Name: i.prefix + suffix(f)},
			Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: i.subnet}, PoolRef: ovnv1alpha1.LocalReference{Name: i.pool}, Family: f, Ephemeral: true}}
		if err := n.c.Create(ctx, a); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	}
	if a.Spec.SubnetRef.Name != i.subnet || a.Spec.PoolRef.Name != i.pool || a.Spec.Family != f || a.Status.UsedBy == nil && !a.Spec.Ephemeral {
		return nil, because(reasonTaken, "the IPAddress %s is somebody else's: delete it, or name the one that you want in spec.addresses", a.Name)
	}
	return a, nil
}

// offNetwork sets the condition OffNetwork: the VM runs with the interface, and its port is closed. So it
// is also if the VM was started with one of the same name that a restore lost.
func (n *network) offNetwork(ctx context.Context, i *ovnv1alpha1.NetworkInterface) error {
	runs := n.grants.using(objectKey(kindInterface, client.ObjectKeyFromObject(i)))
	runs = slices.DeleteFunc(runs, func(g *grant) bool { return !g.runs })
	var off *grant
	if len(runs) > 0 {
		ep, there, err := get(ctx, n.c, "", string(i.Status.ID), &dataplanev1alpha1.Endpoint{})
		if err != nil {
			return err
		}
		for _, g := range runs {
			if !there || g.network.Interface.UID != i.Status.ID || ep.Spec.Place == nil || ep.Spec.Holder != dataplane.HolderName(string(g.user.UID), g.user.Interface) {
				off = g
				break
			}
		}
	}
	if off == nil {
		meta.RemoveStatusCondition(&i.Status.Conditions, ovnv1alpha1.ConditionOffNetwork)
		return nil
	}
	meta.SetStatusCondition(&i.Status.Conditions, metav1.Condition{Type: ovnv1alpha1.ConditionOffNetwork, Status: metav1.ConditionTrue, Reason: "NoPlace", ObservedGeneration: i.Generation,
		Message: fmt.Sprintf("The Machine %s runs on %s, and this interface is not on the network there. It is again after a move of the Machine. To switch it off and on is not enough.", off.user.Name, off.host)})
	return nil
}

// wayOutSays is what a host says of an interface, in words.
var wayOutSays = map[dataplanev1alpha1.WayOutReason]string{
	dataplanev1alpha1.WayOutNoBlock:      "there are no ports left for its %s address. It gets some as soon as those of others are free",
	dataplanev1alpha1.WayOutNoMoreBlocks: "it needs more ports for its %s address than it has, for one destination, and there are none left. It gets some as soon as those of others are free. Until then new connections to that may get no answer",
	dataplanev1alpha1.WayOutNoPort:       "it has as many ports for its %s address as one can get, and nearly all are in use for one destination. New connections to that may get no answer until others end",
	dataplanev1alpha1.WayOutHostAddress:  "its %s address is also one of the host, so it has no way out there",
	dataplanev1alpha1.WayOutNoForwarder:  "there is no forwarder that passes on what comes from its %s address. That is up to the operator",
	dataplanev1alpha1.WayOutNotOffered:   "the host offers no way out for its %s address. That is up to the operator",
}

// noWayOut sets the condition NoWayOut, by what the host of the VM says of the attachment that is on the network.
func (n *network) noWayOut(ctx context.Context, i *ovnv1alpha1.NetworkInterface) error {
	var says []string
	var reason string
	if i.Status.ID != "" {
		ep, there, err := get(ctx, n.c, "", string(i.Status.ID), &dataplanev1alpha1.Endpoint{})
		if err != nil {
			return err
		}
		if there && ep.Spec.Place != nil {
			hs, there, err := get(ctx, n.c, "", ep.Spec.Place.Host, &dataplanev1alpha1.HostState{})
			if err != nil {
				return err
			}
			if there && hs.Status.WayOut != nil {
				for _, w := range hs.Status.WayOut.Without {
					if w.Endpoint == i.Status.ID && w.Attachment == ep.Spec.Place.Attachment && wayOutSays[w.Reason] != "" {
						reason = string(w.Reason)
						says = append(says, fmt.Sprintf(wayOutSays[w.Reason], w.Family))
					}
				}
			}
		}
	}
	if len(says) == 0 {
		meta.RemoveStatusCondition(&i.Status.Conditions, ovnv1alpha1.ConditionNoWayOut)
		return nil
	}
	meta.SetStatusCondition(&i.Status.Conditions, metav1.Condition{Type: ovnv1alpha1.ConditionNoWayOut, Status: metav1.ConditionTrue, Reason: reason, ObservedGeneration: i.Generation,
		Message: "The VM does not get out of its VPC, or not everywhere: " + strings.Join(says, "; ") + "."})
	return nil
}
