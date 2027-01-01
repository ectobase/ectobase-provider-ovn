// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/fabric"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

const (
	kindVPC       = "VPC"
	kindSubnet    = ovnv1alpha1.KindSubnet
	kindInterface = ovnv1alpha1.KindNetworkInterface
	kindAddress   = "IPAddress"
	kindBalancer  = "LoadBalancer"
	kindGateway   = "NATGateway"
	kindPool      = "AddressPool"
	kindForwarder = "Forwarder"
	kindHost      = "TunnelHost"
)

// again is how soon something is looked at again whose end no event tells, and unready how soon what
// is not Ready is, if its event was missed.
const (
	again   = 10 * time.Second
	unready = 30 * time.Second
)

// The indexes of our own cache.
const (
	byVPC     = "spec.vpcRef.name"
	bySubnet  = "spec.subnetRef.name"
	byPool    = "spec.poolRef.name"
	waiting   = "waiting" // the IPAddresses that have no address of their pool yet
	byID      = "id"      // the UID and status.id
	byUser    = "user"    // the UID of who uses it
	bySubnets = "subnets" // the subnets of a VPCState
	inVPC     = "spec.vpc"
	byName    = "names" // of its IPAddresses
	about     = "about" // whose claim it is: as the keys of the grants
	byValue   = "value" // the addresses of an Endpoint, with its subnet
	inGroup   = "spec.securityGroups"
	byPeer    = "peers" // the groups that the rules of a SecurityGroup name
	byGroup   = "spec.group"
	leavesOut = "status.leftOut" // the GroupStates that a host leaves something out of
	refuses   = "status.refused" // the BalancerStates whose connections a host refuses
	byTarget  = "spec.targets"   // the Endpoints that a BalancerState has
	onHost    = "spec.place.host"
	isA       = "spec.forwarder" // the TunnelHosts of a Forwarder, and with "" all that are one
	atHost    = "spec.host"      // the Forwarders of a host
	byType    = "spec.type"
	publicly  = "spec.publicAddresses" // the interfaces that name an IPAddress there, and with "" all that name any
)

// network has what the controllers of the users' objects share.
type network struct {
	// c writes, and reads from the cache of our own API. live reads what is stored there now, and
	// central what central has now.
	c          client.Client
	live       client.Reader
	central    client.Reader
	grants     *grants
	claims     *claims.Claims
	machines   *machines
	namespaces *namespaces
	plugin     string
	shared     string // the AddressPool for shared NAT, or "": then it is by the addresses of the hosts
	mtu        int32
	dns        []string // of the VPCs that name none
	log        *slog.Logger

	// Of dedicated NAT. ports says how many a VM gets, and how long they wait. served: the VMs have their places (restore).
	backend *fabric.Backend
	book    *book
	tables  *tables
	ports   nat.Config
	served  atomic.Bool
	leaving sync.Map // since when a Forwarder is gone, by its name
	drains  sync.Map // since when a target is leaving, by the UIDs of the load balancer and the target
	public  publicCount
	// identity has the Lease while this process leads. No name: there is no election.
	lease    client.ObjectKey
	identity string
}

// index adds the indexes that c needs.
func index(ctx context.Context, i client.FieldIndexer) error {
	id := func(o client.Object, status types.UID) []string {
		return sets.List(sets.New(string(o.GetUID()), string(status)).Delete(""))
	}
	of := []struct {
		kind  client.Object
		field string
		by    client.IndexerFunc
	}{
		{&ovnv1alpha1.VPC{}, byID, func(o client.Object) []string { return id(o, o.(*ovnv1alpha1.VPC).Status.ID) }},
		{&ovnv1alpha1.Subnet{}, byID, func(o client.Object) []string { return id(o, o.(*ovnv1alpha1.Subnet).Status.ID) }},
		{&ovnv1alpha1.Subnet{}, byVPC, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.Subnet).Spec.VPCRef.Name} }},
		{&ovnv1alpha1.IPAddress{}, bySubnet, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.IPAddress).Spec.SubnetRef.Name} }},
		{&ovnv1alpha1.IPAddress{}, byPool, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.IPAddress).Spec.PoolRef.Name} }},
		{&ovnv1alpha1.IPAddress{}, waiting, func(o client.Object) []string {
			a := o.(*ovnv1alpha1.IPAddress)
			return []string{strconv.FormatBool(a.Spec.PoolRef.Name != "" && a.Status.Address == "")}
		}},
		{&ovnv1alpha1.IPAddress{}, byUser, func(o client.Object) []string {
			if u := o.(*ovnv1alpha1.IPAddress).Status.UsedBy; u != nil {
				return []string{string(u.UID)}
			}
			return nil
		}},
		{&ovnv1alpha1.NetworkInterface{}, byID, func(o client.Object) []string { return id(o, o.(*ovnv1alpha1.NetworkInterface).Status.ID) }},
		{&ovnv1alpha1.NetworkInterface{}, bySubnet, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.NetworkInterface).Spec.SubnetRef.Name} }},
		{&ovnv1alpha1.NetworkInterface{}, byUser, func(o client.Object) []string {
			n := o.(*ovnv1alpha1.NetworkInterface)
			if u := n.Status.UsedBy; u != nil {
				return []string{string(u.UID)}
			}
			if uid, _, ok := madeFor(n); ok {
				return []string{string(uid)}
			}
			return nil
		}},
		{&ovnv1alpha1.NetworkInterface{}, byName, func(o client.Object) []string {
			return append([]string{o.GetName() + ipv4, o.GetName() + ipv6}, o.(*ovnv1alpha1.NetworkInterface).Spec.Addresses...)
		}},
		{&ovnv1alpha1.NetworkInterface{}, inGroup, func(o client.Object) []string { return o.(*ovnv1alpha1.NetworkInterface).Spec.SecurityGroups }},
		{&ovnv1alpha1.NetworkInterface{}, publicly, func(o client.Object) []string {
			if names := o.(*ovnv1alpha1.NetworkInterface).Spec.PublicAddresses; len(names) > 0 {
				return append([]string{""}, names...)
			}
			return nil
		}},
		{&ovnv1alpha1.SecurityGroup{}, byVPC, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.SecurityGroup).Spec.VPCRef.Name} }},
		{&ovnv1alpha1.NATGateway{}, byVPC, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.NATGateway).Spec.VPCRef.Name} }},
		{&ovnv1alpha1.NATGateway{}, byType, func(o client.Object) []string { return []string{string(o.(*ovnv1alpha1.NATGateway).Spec.Type)} }},
		{&ovnv1alpha1.NATGateway{}, byName, func(o client.Object) []string { return o.(*ovnv1alpha1.NATGateway).Spec.Addresses }},
		{&ovnv1alpha1.Forwarder{}, atHost, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.Forwarder).Spec.Host} }},
		{&dataplanev1alpha1.TunnelHost{}, isA, func(o client.Object) []string {
			if f := o.(*dataplanev1alpha1.TunnelHost).Spec.Forwarder; f != "" {
				return []string{f, ""}
			}
			return nil
		}},
		{&ovnv1alpha1.SecurityGroup{}, byPeer, func(o client.Object) []string {
			g, names := o.(*ovnv1alpha1.SecurityGroup).Spec, sets.New[string]()
			add := func(p ovnv1alpha1.Peer) {
				if p.Group != nil {
					names.Insert(p.Group.Name)
				}
			}
			for _, r := range g.Ingress {
				add(r.From)
			}
			for _, r := range ptr.Deref(g.Egress, nil) {
				add(r.To)
			}
			return sets.List(names)
		}},
		{&dataplanev1alpha1.GroupState{}, inVPC, func(o client.Object) []string { return []string{string(o.(*dataplanev1alpha1.GroupState).Spec.VPC)} }},
		{&dataplanev1alpha1.GroupState{}, byGroup, func(o client.Object) []string { return []string{o.(*dataplanev1alpha1.GroupState).Spec.Group} }},
		{&dataplanev1alpha1.HostState{}, leavesOut, func(o client.Object) (names []string) {
			for _, l := range o.(*dataplanev1alpha1.HostState).Status.LeftOut {
				names = append(names, l.Group)
			}
			return names
		}},
		{&ovnv1alpha1.LoadBalancer{}, byID, func(o client.Object) []string { return []string{string(o.GetUID())} }},
		{&ovnv1alpha1.LoadBalancer{}, byVPC, func(o client.Object) []string { return []string{o.(*ovnv1alpha1.LoadBalancer).Spec.VPCRef.Name} }},
		{&ovnv1alpha1.LoadBalancer{}, byName, func(o client.Object) []string {
			return append([]string{o.GetName() + ofBalancer + ipv4, o.GetName() + ofBalancer + ipv6}, o.(*ovnv1alpha1.LoadBalancer).Spec.Addresses...)
		}},
		{&ovnv1alpha1.LoadBalancer{}, byPool, func(o client.Object) []string {
			if p := o.(*ovnv1alpha1.LoadBalancer).Spec.PoolRef.Name; p != "" {
				return []string{p, ""} // with "" all that are public
			}
			return nil
		}},
		{&dataplanev1alpha1.BalancerState{}, byTarget, func(o client.Object) (ids []string) {
			for _, t := range o.(*dataplanev1alpha1.BalancerState).Spec.Targets {
				if t.Endpoint != "" {
					ids = append(ids, string(t.Endpoint))
				}
			}
			return ids
		}},
		{&dataplanev1alpha1.HostState{}, refuses, func(o client.Object) (names []string) {
			for _, id := range o.(*dataplanev1alpha1.HostState).Status.Refused {
				names = append(names, string(id))
			}
			return names
		}},
		{&dataplanev1alpha1.Endpoint{}, onHost, func(o client.Object) []string {
			if p := o.(*dataplanev1alpha1.Endpoint).Spec.Place; p != nil {
				return []string{p.Host}
			}
			return nil
		}},
		{&recordv1alpha1.Claim{}, about, func(o client.Object) []string {
			c := o.(*recordv1alpha1.Claim).Spec
			return []string{c.Object, idKey(types.UID(c.Owner))}
		}},
		{&dataplanev1alpha1.HostState{}, byCell, cellOf},
		{&dataplanev1alpha1.VPCState{}, bySubnets, func(o client.Object) (ids []string) {
			for _, s := range o.(*dataplanev1alpha1.VPCState).Spec.Subnets {
				ids = append(ids, string(s.UID))
			}
			return ids
		}},
		{&dataplanev1alpha1.Endpoint{}, inVPC, func(o client.Object) []string { return []string{string(o.(*dataplanev1alpha1.Endpoint).Spec.VPC)} }},
		{&dataplanev1alpha1.Endpoint{}, byValue, func(o client.Object) (vs []string) {
			e := o.(*dataplanev1alpha1.Endpoint).Spec
			for _, a := range e.Addresses {
				vs = append(vs, string(e.Subnet)+"/"+a)
			}
			return vs
		}},
	}
	var errs []error
	for _, x := range of {
		errs = append(errs, i.IndexField(ctx, x.kind, x.field, x.by))
	}
	return errors.Join(errs...)
}

// whose says in words who an interface or a load balancer is: also after its VM left the network, but not once it is gone itself.
func (n *network) whose(ctx context.Context, endpoint types.UID) (w whose) {
	l := &ovnv1alpha1.NetworkInterfaceList{}
	if err := n.c.List(ctx, l, client.MatchingFields{byID: string(endpoint)}, client.UnsafeDisableDeepCopy); err != nil {
		return w
	}
	if len(l.Items) == 0 {
		bs := &ovnv1alpha1.LoadBalancerList{}
		if err := n.c.List(ctx, bs, client.MatchingFields{byID: string(endpoint)}, client.UnsafeDisableDeepCopy); err == nil && len(bs.Items) > 0 {
			b := &bs.Items[0]
			w.vpc, w.balancer = b.Namespace+"/"+b.Spec.VPCRef.Name, b.Namespace+"/"+b.Name
		}
		return w
	}
	i := &l.Items[0]
	w.iface = i.Namespace + "/" + i.Name
	if s, there, err := get(ctx, n.c, i.Namespace, i.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{}); err == nil && there {
		w.vpc = i.Namespace + "/" + s.Spec.VPCRef.Name
	}
	return w
}

// madeFor is the VM that an ephemeral NetworkInterface was made for, by its name
// (ovnv1alpha1.NewInterface).
func madeFor(n *ovnv1alpha1.NetworkInterface) (uid types.UID, iface string, ok bool) {
	id, iface, ok := strings.Cut(n.Name, ".")
	return types.UID(id), iface, ok && n.Spec.Ephemeral && len(id) == 36
}

// errNotYet: something has to happen first, and is looked for again soon. errUnready: Ready is false,
// and says why.
var (
	errNotYet  = errors.New("not yet")
	errUnready = errors.New("not ready")
)

// why is a reason for Ready=False, as an error: the object stays as it is until that changes.
type why struct{ reason, message string }

func (w why) Error() string { return w.message }

func because(reason, format string, args ...any) error {
	return why{reason, fmt.Sprintf(format, args...)}
}

// busy is for what is being deleted while something uses it.
func busy(format string, args ...any) error {
	return because(reasonDeleting, "it is being deleted, but "+format, args...)
}

// The reasons of Ready=False.
const (
	reasonDeleting  = "Deleting"
	reasonMissing   = "NotFound"
	reasonNotReady  = "NotReady"
	reasonOverlaps  = "Overlaps"
	reasonTaken     = "Taken"
	reasonFull      = "Full"
	reasonWrong     = "Invalid"
	reasonTooLarge  = "TooLarge"
	reasonNoGroup   = "GroupNotFound" // all the rest is as it should be
	reasonNoTarget  = "NoTarget"
	reasonUnhealthy = "NoHealthyTarget"
	reasonAvailable = "Available"
	// reasonNoForwarder: nothing passes on what goes to the outside or comes from there.
	reasonNoForwarder = string(dataplanev1alpha1.WayOutNoForwarder)
)

// ready sets the condition Ready by err: nil, or a why. It returns any other error.
func ready(conditions *[]metav1.Condition, generation int64, err error) error {
	c := metav1.Condition{Type: ovnv1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: reasonAvailable, ObservedGeneration: generation}
	var w why
	switch {
	case errors.As(err, &w):
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, w.reason, w.message
	case errors.Is(err, claims.ErrTaken):
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, reasonTaken, err.Error()
	case errors.Is(err, claims.ErrFull):
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, reasonFull, err.Error()
	case err != nil:
		return err
	}
	meta.SetStatusCondition(conditions, c)
	return nil
}

// isReady says whether an object can be used, and why not. One that is being deleted, or that names
// a group that is not there, can be used on by who has it already.
func isReady(conditions []metav1.Condition, has bool) (string, bool) {
	c := meta.FindStatusCondition(conditions, ovnv1alpha1.ConditionReady)
	switch {
	case c == nil:
		return "it was not looked at yet", false
	case c.Status == metav1.ConditionTrue, has && (c.Reason == reasonDeleting || c.Reason == reasonNoGroup):
		return "", true
	}
	return c.Message, false
}

// say sets Ready by err, and writes the status of o if it is not that of before.
func (n *network) say(ctx context.Context, before, o client.Object, conditions *[]metav1.Condition, err error) error {
	err = errors.Join(ready(conditions, o.GetGeneration(), err), n.keep(ctx, before, o))
	if err == nil && !meta.IsStatusConditionTrue(*conditions, ovnv1alpha1.ConditionReady) {
		return errUnready
	}
	return err
}

// keep writes the status of o if it is not that of before.
func (n *network) keep(ctx context.Context, before, o client.Object) error {
	if equality.Semantic.DeepEqual(before, o) {
		return nil
	}
	return n.c.Status().Update(ctx, o)
}

// letGo ends the wait of an object that is being deleted.
func (n *network) letGo(ctx context.Context, o client.Object) error {
	if !controllerutil.RemoveFinalizer(o, ovnv1alpha1.Finalizer) {
		return nil
	}
	return client.IgnoreNotFound(n.c.Update(ctx, o))
}

func gone(o client.Object) bool { return !o.GetDeletionTimestamp().IsZero() }

// some names a few of many.
func some(names []string) string {
	if len(names) > 5 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:5], ", "), len(names)-5)
	}
	return strings.Join(names, ", ")
}

func find[T any](s []T, is func(T) bool) *T {
	if i := slices.IndexFunc(s, is); i >= 0 {
		return &s[i]
	}
	return nil
}

func get[T client.Object](ctx context.Context, r client.Reader, ns, name string, o T) (T, bool, error) {
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, o)
	if apierrors.IsNotFound(err) {
		return o, false, nil
	}
	return o, err == nil, err
}
