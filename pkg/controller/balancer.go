// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// reconcileBalancer passes a LoadBalancer on to the hosts, with the places of its targets and what is known
// of their health, and says whether it takes connections. reconcileBalancerState takes it from the hosts when
// it is deleted. It returns when to come again.
func (n *network) reconcileBalancer(ctx context.Context, key client.ObjectKey) (time.Duration, error) {
	b, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.LoadBalancer{})
	if err != nil {
		return 0, err
	}
	if !there || gone(b) {
		balancerTargets.DeletePartialMatch(prometheus.Labels{"namespace": key.Namespace, "name": key.Name})
		return 0, nil
	}
	before := b.DeepCopy()
	next, state := n.balancerOf(ctx, b)
	return next, n.say(ctx, before, b, &b.Status.Conditions, state)
}

func (n *network) balancerOf(ctx context.Context, b *ovnv1alpha1.LoadBalancer) (next time.Duration, err error) {
	state, has, err := get(ctx, n.live, "", string(b.UID), &dataplanev1alpha1.BalancerState{})
	if err != nil {
		return 0, err
	}
	v, there, err := get(ctx, n.c, b.Namespace, b.Spec.VPCRef.Name, &ovnv1alpha1.VPC{})
	if err != nil {
		return 0, err
	}
	if err := usable(kindVPC, b.Spec.VPCRef.Name, there, gone(v) && !has); err != nil {
		return 0, err
	}
	if v.Status.ID == "" {
		return 0, because(reasonNotReady, "the VPC %s: it was not looked at yet", v.Name)
	}
	want := dataplanev1alpha1.BalancerStateSpec{VPC: v.Status.ID, ClientIP: b.Spec.SessionAffinity == ovnv1alpha1.SessionAffinityClientIP}
	var families sets.Set[ovnv1alpha1.IPFamily]
	from := "the Subnet " + b.Spec.SubnetRef.Name
	if want.Public = b.Spec.PoolRef.Name != ""; want.Public {
		from = "the AddressPool " + b.Spec.PoolRef.Name
		families, err = n.publicFamilies(ctx, b, state.Spec.Addresses)
	} else {
		want.Subnet, families, err = n.balancerSubnet(ctx, b, has)
	}
	if err != nil {
		return 0, err
	}
	addresses, err := n.addressesOf(ctx, addressee{Object: b, kind: kindBalancer, subnet: b.Spec.SubnetRef.Name, pool: b.Spec.PoolRef.Name, names: b.Spec.Addresses,
		onlyNamed: len(b.Spec.Addresses) > 0, prefix: b.Name + ofBalancer}, families)
	if err != nil {
		return 0, err
	}
	b.Status.Addresses = nil
	for _, a := range addresses {
		b.Status.Addresses = append(b.Status.Addresses, a.Status.Address)
	}
	if len(b.Status.Addresses) == 0 {
		return 0, because(reasonWrong, "%s has no range for it", from)
	}

	want.Addresses = b.Status.Addresses
	for _, p := range b.Spec.Ports {
		want.Ports = append(want.Ports, dataplanev1alpha1.BalancerPort{Protocol: string(p.Protocol), Port: p.Port, TargetPort: cmp.Or(p.TargetPort, p.Port)})
	}
	if c := b.Spec.HealthCheck; c != nil {
		want.CheckPort = c.Port
	}
	nics, subnets, err := n.targetsOf(ctx, b, v)
	if err != nil {
		return 0, err
	}
	names, ids := map[types.UID]string{}, make([]types.UID, 0, len(nics))
	for _, i := range nics {
		names[i.Status.ID], ids = i.Name, append(ids, i.Status.ID)
	}
	if want.Public {
		want.Targets, next = n.withLeaving(b, state.Spec.Targets, ids, time.Now())
	} else {
		want.Targets = places(state.Spec.Targets, ids)
	}
	healthy, err := n.healthOf(ctx, &want)
	if err != nil {
		return 0, err
	}
	// One that left and is nowhere has no connections any more.
	want.Targets = slices.DeleteFunc(want.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return t.Leaving && t.Host == "" })
	problem := ""
	if want.Sources, problem, err = n.checkSources(ctx, subnets, want.Addresses); err != nil {
		return 0, err
	}
	switch {
	case !has:
		err = n.c.Create(ctx, &dataplanev1alpha1.BalancerState{ObjectMeta: metav1.ObjectMeta{Name: string(b.UID)}, Spec: want})
	case !equality.Semantic.DeepEqual(state.Spec, want):
		state.Spec = want
		err = n.c.Update(ctx, state)
	}
	if err != nil {
		return 0, err
	}

	b.Status.Targets, b.Status.Unhealthy = 0, nil
	leaving := 0
	for _, t := range want.Targets {
		if t.Endpoint == "" {
			continue
		}
		if t.Leaving {
			leaving++
			continue
		}
		b.Status.Targets++
		if !healthy.Has(t.Endpoint) {
			b.Status.Unhealthy = append(b.Status.Unhealthy, names[t.Endpoint])
		}
	}
	slices.Sort(b.Status.Unhealthy)
	for state, all := range map[string]int{"healthy": int(b.Status.Targets) - len(b.Status.Unhealthy), "ill": len(b.Status.Unhealthy), "leaving": leaving} {
		balancerTargets.WithLabelValues(b.Namespace, b.Name, state).Set(float64(all))
	}
	return next, n.takes(ctx, b, &want, nics, problem)
}

// balancerTargets is for an alert: a load balancer without a healthy target serves nobody.
var balancerTargets = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_load_balancer_targets",
	Help: "Targets of a LoadBalancer, by state: healthy, ill or leaving (not a target any more, but its open connections go on)."}, []string{"namespace", "name", "state"})

func init() { metrics.Registry.MustRegister(balancerTargets) }

// balancerSubnet is the ID of the Subnet that the addresses of a load balancer inside the VPC are from, and the families of that.
func (n *network) balancerSubnet(ctx context.Context, b *ovnv1alpha1.LoadBalancer, has bool) (types.UID, sets.Set[ovnv1alpha1.IPFamily], error) {
	s, there, err := get(ctx, n.c, b.Namespace, b.Spec.SubnetRef.Name, &ovnv1alpha1.Subnet{})
	if err != nil {
		return "", nil, err
	}
	if err := usable(kindSubnet, b.Spec.SubnetRef.Name, there, gone(s) && !has); err != nil {
		return "", nil, err
	}
	if s.Spec.VPCRef.Name != b.Spec.VPCRef.Name {
		return "", nil, because(reasonWrong, "the Subnet %s is of the VPC %s", s.Name, s.Spec.VPCRef.Name)
	}
	if why, ok := isReady(s.Status.Conditions, has); !ok {
		return "", nil, because(reasonNotReady, "the Subnet %s: %s", s.Name, why)
	}
	return s.Status.ID, sets.KeySet(ranges(s)), nil
}

// takes says whether the load balancer takes connections, or why not.
func (n *network) takes(ctx context.Context, b *ovnv1alpha1.LoadBalancer, s *dataplanev1alpha1.BalancerStateSpec, nics []ovnv1alpha1.NetworkInterface, problem string) error {
	selected := len(nics)
	if selected == 0 {
		return because(reasonNoTarget, "no NetworkInterface of the VPC %s has the labels of spec.targets, so new connections are refused", b.Spec.VPCRef.Name)
	}
	if problem != "" {
		return because(reasonNotReady, "%s", problem)
	}
	if s.Public {
		if err := n.mayServe(ctx, b, s); err != nil {
			return err
		}
	}
	var closed []string
	for _, a := range s.Addresses {
		for _, p := range s.Ports {
			c := s.CheckOf(a, p)
			if !slices.ContainsFunc(s.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return slices.Contains(t.Healthy, c) }) {
				closed = append(closed, fmt.Sprintf("%s %s", p.Protocol, netip.AddrPortFrom(netip.MustParseAddr(a), uint16(p.Port))))
			}
		}
	}
	if len(closed) > 0 {
		return because(reasonUnhealthy, "new connections are refused at %s, as no target passes the health check there. Open ones go on", some(closed))
	}
	if s.Public {
		if err := n.letsIn(ctx, b, s, nics); err != nil {
			return err
		}
	}
	hosts := &dataplanev1alpha1.HostStateList{}
	if err := n.c.List(ctx, hosts, client.MatchingFields{refuses: string(b.UID)}, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	switch {
	case len(hosts.Items) > 0:
		return because(reasonTooLarge, "the load balancers and groups of the VPC are too large for %d hosts, whose VMs are refused here", len(hosts.Items))
	case selected > ovn.MaxTargets:
		return because(reasonTooLarge, "%d NetworkInterfaces have the labels, and only %d of them are targets", selected, ovn.MaxTargets)
	}
	return nil
}

// targetsOf are the interfaces of the VPC that a LoadBalancer selects, the oldest first, and their Subnets.
func (n *network) targetsOf(ctx context.Context, b *ovnv1alpha1.LoadBalancer, v *ovnv1alpha1.VPC) ([]ovnv1alpha1.NetworkInterface, []ovnv1alpha1.Subnet, error) {
	selector, err := metav1.LabelSelectorAsSelector(&b.Spec.Targets)
	if err != nil {
		return nil, nil, because(reasonWrong, "spec.targets: %v", err)
	}
	subnets := &ovnv1alpha1.SubnetList{}
	if err := n.c.List(ctx, subnets, client.InNamespace(b.Namespace), client.MatchingFields{byVPC: v.Name}); err != nil {
		return nil, nil, err
	}
	of := map[string]ovnv1alpha1.Subnet{}
	for _, s := range subnets.Items {
		of[s.Name] = s
	}
	l := &ovnv1alpha1.NetworkInterfaceList{}
	if err := n.c.List(ctx, l, client.InNamespace(b.Namespace), client.MatchingLabelsSelector{Selector: selector}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, nil, err
	}
	var in []ovnv1alpha1.Subnet
	nics := slices.DeleteFunc(slices.Clone(l.Items), func(i ovnv1alpha1.NetworkInterface) bool {
		_, is := of[i.Spec.SubnetRef.Name]
		// What a public one does with a target that leaves is for its clients. Inside a VPC it goes with its interface.
		return !is || i.Status.ID == "" || b.Spec.PoolRef.Name != "" && gone(&i)
	})
	for _, i := range nics {
		if s := of[i.Spec.SubnetRef.Name]; find(in, func(o ovnv1alpha1.Subnet) bool { return o.Name == s.Name }) == nil {
			in = append(in, s)
		}
	}
	slices.SortFunc(in, func(a, b ovnv1alpha1.Subnet) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(nics, func(a, b ovnv1alpha1.NetworkInterface) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Name, b.Name))
	})
	return nics, in, nil
}

// places gives each target its place in the list. One that has a place keeps it, whatever happens to the others:
// which target a connection gets depends on the place, and a VM that moves with an open connection chooses
// again. A new one takes the first that is free, else one at the end.
//
// The list gets shorter at its end only, which moves nothing: a host gives each place its own weight for a
// connection, and takes the one with the highest. While more places are free than taken, the last
// target gives up its place for the first free one. So the list is at most twice as long as it has to be.
func places(was []dataplanev1alpha1.BalancerTarget, ids []types.UID) []dataplanev1alpha1.BalancerTarget {
	all, wanted, placed := slices.Clone(was), sets.New(ids...), sets.New[types.UID]()
	for i, t := range all {
		if !wanted.Has(t.Endpoint) {
			all[i] = dataplanev1alpha1.BalancerTarget{}
		} else {
			placed.Insert(t.Endpoint)
		}
	}
	free := func() int {
		return slices.IndexFunc(all, func(t dataplanev1alpha1.BalancerTarget) bool { return t.Endpoint == "" })
	}
	for _, id := range ids {
		if placed.Has(id) || len(placed) == ovn.MaxTargets {
			continue
		}
		placed.Insert(id)
		if i := free(); i >= 0 {
			all[i].Endpoint = id
		} else {
			all = append(all, dataplanev1alpha1.BalancerTarget{Endpoint: id})
		}
	}
	for {
		for len(all) > 0 && all[len(all)-1].Endpoint == "" {
			all = all[:len(all)-1]
		}
		if len(all) <= 2*len(placed) {
			break
		}
		all[free()], all = all[len(all)-1], all[:len(all)-1]
	}
	if len(all) == 0 {
		return nil
	}
	return all
}

// healthOf sets what is known of the health of each target, and returns those that passed all of their
// checks. Only the host at which a target is says so, and only for the attachment that it has there.
//
//   - A target without a place, or at a host that is dropped, is not healthy.
//   - Until its host has a verdict, what was said before counts, if the interface goes straight
//     from one place to another (a live move). A new target is not healthy until then.
//   - A host that does not say anything new changes nothing.
//   - One that is leaving is not healthy.
//
// In a public load balancer it also sets where each target is.
func (n *network) healthOf(ctx context.Context, s *dataplanev1alpha1.BalancerStateSpec) (sets.Set[types.UID], error) {
	type host struct {
		dropped bool
		checked map[types.UID]dataplanev1alpha1.Checked
	}
	hosts := map[string]host{}
	at := func(name string) (host, error) {
		h, known := hosts[name]
		if known {
			return h, nil
		}
		th, there, err := get(ctx, n.c, "", name, &dataplanev1alpha1.TunnelHost{})
		if err != nil {
			return h, err
		}
		hs := &dataplanev1alpha1.HostState{}
		if err := n.c.Get(ctx, client.ObjectKey{Name: name}, hs, client.UnsafeDisableDeepCopy); client.IgnoreNotFound(err) != nil {
			return h, err
		}
		h = host{dropped: !there || len(th.Spec.DroppedFor) > 0, checked: map[types.UID]dataplanev1alpha1.Checked{}}
		for _, c := range hs.Status.Checked {
			h.checked[c.Endpoint] = c
		}
		hosts[name] = h
		return h, nil
	}
	numbers := map[types.UID]int32{} // of the Subnets
	if s.Public {
		v, _, err := get(ctx, n.c, "", string(s.VPC), &dataplanev1alpha1.VPCState{})
		if err != nil {
			return nil, err
		}
		for _, x := range v.Spec.Subnets {
			numbers[x.UID] = x.Number
		}
	}
	healthy := sets.New[types.UID]()
	for i := range s.Targets {
		t := &s.Targets[i]
		if t.Endpoint == "" {
			continue
		}
		ep, there, err := get(ctx, n.c, "", string(t.Endpoint), &dataplanev1alpha1.Endpoint{})
		if err != nil {
			return nil, err
		}
		if !there || ep.Spec.Place == nil {
			*t = dataplanev1alpha1.BalancerTarget{Endpoint: t.Endpoint, Leaving: t.Leaving}
			continue
		}
		if s.Public {
			number, known := numbers[ep.Spec.Subnet]
			if !known {
				return nil, errNotYet // the cache is behind: the Subnet goes after all that is in it
			}
			t.Host, t.MAC = ep.Spec.Place.Host, dataplane.MAC(number, ep.Spec.Number)
			if t.Leaving {
				t.Healthy = nil
				continue
			}
		}
		h, err := at(ep.Spec.Place.Host)
		if err != nil {
			return nil, err
		}
		if h.dropped {
			t.Attachment, t.Healthy = "", nil
			continue
		}
		passed := t.Healthy
		if c, ok := h.checked[t.Endpoint]; ok && c.Attachment == ep.Spec.Place.Attachment {
			t.Attachment, passed = c.Attachment, c.Healthy
		}
		t.Healthy = nil
		checks := s.ChecksOf(ep.Spec.Addresses)
		for _, c := range checks {
			if slices.Contains(passed, c) {
				t.Healthy = append(t.Healthy, c)
			}
		}
		if len(t.Healthy) == len(checks) && len(checks) > 0 {
			healthy.Insert(t.Endpoint)
		}
	}
	return healthy, nil
}

// checkSources are the addresses that the health checks in these Subnets come from, one of each family. OVN
// sends them from outside the VM and catches the answers, so the address must be nobody else's, and also
// not the gateway's: a guest looks for that one, and gets the router's answer. All load balancers use the same, and
// it stays with the Subnet, like the gateway's.
func (n *network) checkSources(ctx context.Context, subnets []ovnv1alpha1.Subnet, addresses []string) (all []dataplanev1alpha1.CheckSource, problem string, err error) {
	for i := range subnets {
		s := &subnets[i]
		from := dataplanev1alpha1.CheckSource{Subnet: s.Status.ID}
		has := ranges(s)
		for _, own := range addresses {
			f := ovnv1alpha1.IPFamily(dataplanev1alpha1.FamilyOf(own))
			if _, ok := has[f]; !ok {
				continue
			}
			name := s.Name + ofChecks + suffix(f)
			a, there, err := get(ctx, n.c, s.Namespace, name, &ovnv1alpha1.IPAddress{})
			if err != nil {
				return nil, "", err
			}
			if !there && !gone(s) {
				a = &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: name},
					Spec: ovnv1alpha1.IPAddressSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: s.Name}, Family: f, Ephemeral: true}}
				if err := n.c.Create(ctx, a); err != nil && !apierrors.IsAlreadyExists(err) {
					return nil, "", err
				}
			}
			if u := a.Status.UsedBy; u == nil || u.UID != s.UID || a.Status.Address == "" {
				if problem == "" {
					problem = fmt.Sprintf("the health checks in the Subnet %s have no address yet (IPAddress %s), so its targets get no connections", s.Name, name)
				}
				continue
			}
			from.Addresses = append(from.Addresses, a.Status.Address)
		}
		if len(from.Addresses) > 0 {
			all = append(all, from)
		}
	}
	return all, problem, nil
}

// reconcileBalancerState takes a load balancer from the hosts that is not there any more. Its addresses wait
// for that.
func (n *network) reconcileBalancerState(ctx context.Context, name string) error {
	state, there, err := get(ctx, n.c, "", name, &dataplanev1alpha1.BalancerState{})
	if err != nil {
		return err
	}
	if !there {
		n.drains.Delete(types.UID(name))
		return nil
	}
	// It was made for one that the cache had.
	of := &ovnv1alpha1.LoadBalancerList{}
	if err := n.c.List(ctx, of, client.MatchingFields{byID: name}, client.UnsafeDisableDeepCopy); err != nil || len(of.Items) > 0 {
		return err
	}
	return client.IgnoreNotFound(n.c.Delete(ctx, state, client.Preconditions{UID: &state.UID, ResourceVersion: &state.ResourceVersion}))
}
