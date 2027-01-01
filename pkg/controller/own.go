// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// What follows gives public addresses to those that have one alone: single interfaces (NetworkInterface.spec.publicAddresses) and load balancers
// (outside.go). That of an interface is one piece with all ports, and its
// AddressPorts is of the VPC. What is different from the ports of a NATGateway, as in models/tla/Translate.tla with the kind "whole":
//
//   - It follows its interface at once, also away from a host that says nothing. The target of a live move has it before the switch, as Resting.
//   - Another interface of the same VPC gets it at once too, when each host that had it closed it, is cut off by all others, or was deleted.
//   - Everybody else waits as for ports, until the AddressPorts is gone.
//
// A load balancer owns the AddressPorts itself. It has one such piece on each host with a target, and all are open.

// own is who has a public address alone, and where.
type own struct {
	endpoint types.UID // or the UID of the load balancer
	// owner and object are those of its AddressPorts: the VPC, or the load balancer. They are empty while an interface is on no host.
	owner  types.UID
	object string
	// place is the host where the interface is on the network, or empty. hosts are those where it has the address: the target of a live move too.
	place string
	hosts sets.Set[string]
}

// has says whether a piece is where its interface is.
func (o *own) has(x recordv1alpha1.AddressPiece) bool {
	return o != nil && x.Endpoint == o.endpoint && o.hosts.Has(x.Host)
}

// ownerOf is the interface or the load balancer that has a public address, by what r reads, or nil. IPAddress.status.usedBy says who that is.
func (n *network) ownerOf(ctx context.Context, r client.Reader, address string) (*own, error) {
	c, there, err := get(ctx, r, "", record.ClaimName(record.ScopePublic, address), &recordv1alpha1.Claim{})
	p := strings.Split(c.Spec.Object, "/")
	if err != nil || !there || len(p) != 3 || p[0] != kindAddress {
		return nil, err
	}
	ns := p[1]
	a, there, err := get(ctx, r, ns, p[2], &ovnv1alpha1.IPAddress{})
	u := a.Status.UsedBy
	if err != nil || !there || string(a.UID) != c.Spec.Owner || a.Status.Address != address || u == nil || u.Kind != kindInterface && u.Kind != kindBalancer {
		return nil, err
	}
	if u.Kind == kindBalancer {
		return n.balancerAt(ctx, r, ns, u)
	}
	i, there, err := get(ctx, r, ns, u.Name, &ovnv1alpha1.NetworkInterface{})
	if err != nil || !there || i.UID != u.UID || i.Status.ID == "" {
		return nil, err
	}
	o := &own{endpoint: i.Status.ID, hosts: sets.New[string]()}
	e, there, err := get(ctx, r, "", string(o.endpoint), &dataplanev1alpha1.Endpoint{})
	if err != nil || !there {
		return o, err
	}
	s, there, err := get(ctx, r, ns, i.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{})
	if err != nil || !there {
		return o, err
	}
	o.owner, o.object = e.Spec.VPC, objectKey(kindVPC, client.ObjectKey{Namespace: ns, Name: s.Spec.VPCRef.Name})
	if e.Spec.Place != nil {
		o.place = e.Spec.Place.Host
	}
	return o, n.hostsOf(ctx, r, e, o.hosts)
}

// hostsOf adds the hosts where an interface is or is coming to. The record is read after the Endpoint: after a switch it has both hosts for a
// moment longer.
func (n *network) hostsOf(ctx context.Context, r client.Reader, e *dataplanev1alpha1.Endpoint, hosts sets.Set[string]) error {
	if e.Spec.Place != nil {
		hosts.Insert(e.Spec.Place.Host)
	}
	runs, _, err := get(ctx, r, "", e.Spec.Holder, &recordv1alpha1.InterfaceRecord{})
	for _, x := range runs.Spec.Runs {
		if x.NetworkInterface == types.UID(e.Name) && x.State != recordv1alpha1.RunClosing {
			hosts.Insert(x.Host)
		}
	}
	return err
}

// reconcileOwn sees to one public address that an interface or a load balancer has, or had. It is also for one whose IPAddress, user or VPC is
// gone, as long as a host has or had it. It returns when to come again.
func (n *network) reconcileOwn(ctx context.Context, address string) (time.Duration, error) {
	if !n.served.Load() {
		return 0, errNotYet
	}
	if err := n.leads(ctx); err != nil {
		return 0, err
	}
	o, err := n.ownerOf(ctx, n.c, address)
	if err != nil {
		return 0, err
	}
	p := &pass{n: n, whole: address, user: o, gone: map[string]bool{}, now: time.Now()}
	switch all := p.entries(); {
	case len(all) > 0 && !isWhole(all[0].AddressPorts):
		n.book.place(address, o)
		return 0, nil // a NATGateway had it. The end of that is news
	case len(all) == 0 && o == nil:
		n.book.place(address, nil)
		return 0, nil
	}
	open, err := p.readHosts(ctx)
	if err != nil {
		return 0, err
	}
	n.book.place(address, o, open...)
	if err := p.takeBack(ctx); err != nil {
		return 0, err
	}
	if err := p.giveOwn(ctx); err != nil {
		return 0, err
	}
	return p.next, p.end(ctx)
}

// readHosts reads what the hosts say that have the address or get it, and returns the pieces that are open there.
func (p *pass) readHosts(ctx context.Context) (open []int64, err error) {
	p.hosts, p.says = sets.New[string](), map[string]dataplanev1alpha1.HostPortsStatus{}
	hosts, pieces := sets.New[string](), []recordv1alpha1.AddressPiece(nil)
	for _, e := range p.entries() {
		for _, x := range e.Spec.Pieces {
			if pieces = append(pieces, x); !x.Waits {
				hosts.Insert(x.Host)
			}
		}
	}
	if p.user != nil {
		hosts = hosts.Union(p.user.hosts)
	}
	for host := range hosts {
		hs, ports := &dataplanev1alpha1.HostState{}, &dataplanev1alpha1.HostPorts{}
		if err := p.n.c.Get(ctx, client.ObjectKey{Name: host}, hs, client.UnsafeDisableDeepCopy); client.IgnoreNotFound(err) != nil {
			return nil, err
		} else if err == nil {
			p.hosts.Insert(host)
		}
		if err := p.n.c.Get(ctx, client.ObjectKey{Name: host}, ports, client.UnsafeDisableDeepCopy); client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		p.says[host] = ports.Status
		// Without a word of this life of the store, it is what the host had in the one before.
		if a := hs.Status.Applied; ports.Name == "" || ports.Spec.Restored || a == nil || a.History != p.n.tables.life || hs.Status.Ports != ports.Generation {
			continue
		}
		for _, x := range pieces {
			if x.Host == host && !x.Waits && slices.ContainsFunc(ports.Spec.Pieces, func(h dataplanev1alpha1.HostPiece) bool {
				return h.Address == p.whole && h.Giving == x.Giving && h.State == dataplanev1alpha1.PieceOpen
			}) && !slices.ContainsFunc(ports.Status.Closed, func(c dataplanev1alpha1.ClosedPiece) bool { return c.Address == p.whole && c.Giving == x.Giving }) {
				open = append(open, x.Giving)
			}
		}
	}
	return open, nil
}

// giveOwn gives the address to each host of its user that does not have it.
func (p *pass) giveOwn(ctx context.Context) error {
	if p.user == nil || p.user.owner == "" || p.n.tables.wait() {
		return nil
	}
	o := newRecord(p.whole, p.user.owner, p.user.object)
	for _, e := range p.entries() {
		if e.Spec.Owner != string(p.user.owner) {
			return nil // somebody else had it. The end of that is news
		}
		o = e.DeepCopy()
	}
	has := map[string]recordv1alpha1.AddressPiece{} // by host, those that did not close it
	last := recordv1alpha1.AddressPiece{Endpoint: p.user.endpoint}
	for _, x := range o.Spec.Pieces {
		if !x.Waits {
			has[x.Host] = x
		}
		if x.Giving > last.Giving {
			last = x
		}
	}
	if last.Endpoint != p.user.endpoint {
		for host := range has {
			if off, err := p.cutOff(ctx, host); err != nil || !off {
				return err // that it closes it, is cut off or goes is an event
			}
		}
	}
	gives := false
	for _, host := range sets.List(p.user.hosts) {
		if _, still := has[host]; still {
			continue // also one that has to close what it has first
		}
		if !p.hosts.Has(host) { // as after a restore
			p.soon(again)
			continue
		}
		gives = true
		o.Spec.Given++
		o.Spec.Pieces = append(o.Spec.Pieces, recordv1alpha1.AddressPiece{Ports: dataplane.AllPorts, Giving: o.Spec.Given, Host: host, Endpoint: p.user.endpoint})
	}
	if !gives {
		return nil
	}
	return p.n.book.put(ctx, o)
}

// cutOff says whether all others drop a host, or it has no TunnelHost: then nobody talks to it. It is by what is stored now.
func (p *pass) cutOff(ctx context.Context, host string) (bool, error) {
	th, there, err := get(ctx, p.n.live, "", host, &dataplanev1alpha1.TunnelHost{})
	return err == nil && (!there || len(th.Spec.DroppedFor) > 0), err
}

// verdict is what is to say of one name in publicAddresses. Without a reason, the address is open. state is for the metric, or empty.
type verdict struct{ name, reason, message, state string }

// The reasons of PublicAddresses=False that Ready does not have.
const (
	reasonNotPublic  = "NotPublic"
	reasonInUse      = "InUse"
	reasonSameFamily = "SameFamily"
	reasonWaiting    = "Waiting"
	reasonNotOpen    = "NotOpen"
)

// publicAddresses makes an interface the user of the addresses that it names, lets go of the others, and says in its conditions how they are. Nothing
// of that keeps its VM from its network.
func (n *network) publicAddresses(ctx context.Context, i *ovnv1alpha1.NetworkInterface) error {
	had := &ovnv1alpha1.IPAddressList{}
	if err := n.c.List(ctx, had, client.InNamespace(i.Namespace), client.MatchingFields{byUser: string(i.UID)}); err != nil {
		return err
	}
	var all []verdict
	var errs []error
	later, of := false, map[ovnv1alpha1.IPFamily]string{}
	for _, name := range i.Spec.PublicAddresses {
		a, there, err := get(ctx, n.c, i.Namespace, name, &ovnv1alpha1.IPAddress{})
		if err != nil {
			return err
		}
		v := verdict{}
		switch other := of[a.Spec.Family]; {
		case !there:
			v = verdict{reason: reasonMissing, message: "there is no such IPAddress"}
		case a.Spec.PoolRef.Name == "":
			v = verdict{reason: reasonNotPublic, message: "it is of a Subnet, and only addresses of an AddressPool can be here"}
		case other != "": // the API server refuses that, if both are there
			v = verdict{reason: reasonSameFamily, message: fmt.Sprintf("it is %s as %s, which comes first, and an interface has at most one of each family", a.Spec.Family, other)}
		default:
			of[a.Spec.Family] = name
			if v, err = n.publicAddress(ctx, i, a); errors.Is(err, errNotYet) {
				later = true
			} else if err != nil {
				errs = append(errs, err)
			}
		}
		v.name = name
		all = append(all, v)
	}
	for k := range had.Items {
		if a := &had.Items[k]; a.Spec.PoolRef.Name != "" && of[a.Spec.Family] != a.Name {
			if err := n.leads(ctx); err != nil {
				return err
			}
			a.Status.UsedBy = nil
			errs = append(errs, n.c.Status().Update(ctx, a)) // on the version that was read
		}
	}
	if err := errors.Join(errs...); err != nil || later { // the next look is news, and until then what is there says it better than a guess
		return err
	}
	return n.sayPublic(ctx, i, all)
}

// publicAddress makes an interface the user of an address, if nobody is, and says how that is. errNotYet: nobody can say that in this moment.
func (n *network) publicAddress(ctx context.Context, i *ovnv1alpha1.NetworkInterface, a *ovnv1alpha1.IPAddress) (verdict, error) {
	switch u := a.Status.UsedBy; {
	case u != nil && u.UID != i.UID:
		return verdict{reason: reasonInUse, message: fmt.Sprintf("the %s %s has it", u.Kind, u.Name)}, nil
	case u == nil:
		if gone(i) {
			return verdict{reason: reasonNotReady, message: "the interface is being deleted"}, nil
		}
		if why, ok := isReady(a.Status.Conditions, false); !ok {
			return verdict{reason: reasonNotReady, message: why}, nil
		}
		if err := n.leads(ctx); err != nil {
			return verdict{}, err
		}
		a.Status.UsedBy = &ovnv1alpha1.AddressUser{Kind: kindInterface, Name: i.Name, UID: i.UID}
		if err := n.c.Status().Update(ctx, a); err != nil { // on the version that was read
			return verdict{}, err
		}
	}
	o, err := n.ownerOf(ctx, n.c, a.Status.Address)
	switch {
	case err != nil:
		return verdict{}, err
	case i.Status.ID == "" || o != nil && o.place == "":
		return verdict{reason: reasonNotOpen, message: "no VM is on the network with this interface, which keeps the address"}, nil
	case o == nil || !n.book.looked(a.Status.Address):
		return verdict{}, errNotYet
	}
	waits := func(format string, args ...any) (verdict, error) {
		return verdict{reason: reasonWaiting, message: fmt.Sprintf(format, args...), state: "waiting"}, nil
	}
	if n.tables.wait() {
		if all := n.book.one(a.Status.Address); len(all) == 0 || !slices.ContainsFunc(all[0].Spec.Pieces, func(x recordv1alpha1.AddressPiece) bool {
			return x.Endpoint == o.endpoint && x.Host == o.place && !x.Waits
		}) {
			return waits("the provider was restored just now, and nobody gets an address before the forwarders know that: %v at most", tablesWait)
		}
	}
	for _, e := range n.book.one(a.Status.Address) {
		var hosts []string // that did not close it
		last := recordv1alpha1.AddressPiece{Endpoint: o.endpoint}
		for _, x := range e.Spec.Pieces {
			switch {
			case x.Waits:
			case x.Endpoint == o.endpoint && x.Host == o.place && !e.closing.Has(x.Giving):
				if since := e.opens[x.Giving]; !since.IsZero() {
					return verdict{reason: reasonNotOpen, message: fmt.Sprintf("the host %s has not taken it yet, since %s", x.Host, moment(since)), state: "not_open"}, nil
				}
				return verdict{state: "open"}, nil
			default:
				hosts = append(hosts, x.Host)
			}
			if x.Giving > last.Giving {
				last = x
			}
		}
		slices.Sort(hosts)
		switch {
		case e.Spec.Owner != string(o.owner):
			return waits("%s", n.had(e, "a VM of another VPC"))
		case last.Endpoint != o.endpoint && len(hosts) > 0:
			return waits("another VM had it, and %s did not close it yet", some(hosts))
		case slices.Contains(hosts, o.place):
			return waits("%s has to close it first for the run of before", o.place)
		}
	}
	if _, there, err := get(ctx, n.c, "", o.place, &dataplanev1alpha1.HostState{}); err != nil {
		return verdict{}, err
	} else if !there { // nobody knows for how long
		return verdict{reason: reasonNotOpen, message: fmt.Sprintf("the VM is on the host %s, which the provider does not know", o.place), state: "not_open"}, nil
	}
	return verdict{}, errNotYet // it gets it now
}

// had says of an address that somebody else had when it is free. vm are the words for one.
func (n *network) had(e entry, vm string) string {
	hosts, until := sets.New[string](), time.Time{}
	for _, x := range e.Spec.Pieces {
		if at := e.since[x.Giving].Add(n.ports.Wait); !x.Waits {
			hosts.Insert(x.Host)
		} else if at.After(until) {
			until = at
		}
	}
	who := "a NATGateway"
	switch {
	case isBalancers(e.AddressPorts):
		who = "a LoadBalancer"
	case isOwn(e.AddressPorts):
		who = vm
	}
	if len(hosts) > 0 {
		return fmt.Sprintf("%s had it, and %s did not close it yet. It is free %v after that", who, some(sets.List(hosts)), n.ports.Wait)
	}
	return fmt.Sprintf("%s had it. It is free at %s", who, moment(until))
}

func moment(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// sayPublic sets the condition PublicAddresses, and counts for the metric.
func (n *network) sayPublic(ctx context.Context, i *ovnv1alpha1.NetworkInterface, all []verdict) error {
	if len(all) == 0 {
		meta.RemoveStatusCondition(&i.Status.Conditions, ovnv1alpha1.ConditionPublicAddresses)
		n.public.count(client.ObjectKeyFromObject(i), nil)
		return nil
	}
	c := metav1.Condition{Type: ovnv1alpha1.ConditionPublicAddresses, Status: metav1.ConditionTrue, Reason: reasonAvailable, ObservedGeneration: i.Generation}
	var says, states []string
	up := true // all that is up to the provider
	for _, v := range all {
		if v.reason != "" {
			if c.Status == metav1.ConditionTrue {
				c.Status, c.Reason = metav1.ConditionFalse, v.reason
			}
			says = append(says, v.name+": "+v.message)
		}
		if up = up && (v.reason == "" || v.reason == reasonNotOpen); v.state != "" {
			states = append(states, v.state)
		}
	}
	if up {
		forwarders := &dataplanev1alpha1.TunnelHostList{}
		if err := n.c.List(ctx, forwarders, client.MatchingFields{isA: ""}, client.UnsafeDisableDeepCopy); err != nil {
			return err
		}
		if len(forwarders.Items) == 0 {
			c.Status, c.Reason, says = metav1.ConditionFalse, reasonNoForwarder, []string{"there is no forwarder, so nothing reaches the VM or gets out. That is up to the operator"}
			for k := range states {
				states[k] = "not_open"
			}
		}
	}
	c.Message = strings.Join(says, "; ")
	meta.SetStatusCondition(&i.Status.Conditions, c)
	n.public.count(client.ObjectKeyFromObject(i), states)
	return nil
}

// publicGauge is for an alert: what the host of a VM does not take for minutes does not work.
var publicGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_public_addresses",
	Help: "Public addresses of single interfaces whose VM is on the network, by state: open, waiting (somebody else had it) or not_open (the host did not take it yet, or there is no forwarder)."}, []string{"state"})

func init() {
	metrics.Registry.MustRegister(publicGauge)
	for _, s := range []string{"open", "waiting", "not_open"} {
		publicGauge.WithLabelValues(s)
	}
}

// publicCount has the states of the addresses of each interface.
type publicCount struct {
	mu sync.Mutex
	of map[client.ObjectKey][]string
}

func (c *publicCount) count(i client.ObjectKey, states []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.of[i] {
		publicGauge.WithLabelValues(s).Dec()
	}
	for _, s := range states {
		publicGauge.WithLabelValues(s).Inc()
	}
	if c.of == nil {
		c.of = map[client.ObjectKey][]string{}
	}
	if c.of[i] = states; len(states) == 0 {
		delete(c.of, i)
	}
}
