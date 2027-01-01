// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// after says what comes after a pass: what only has to wait is no error, and is looked at again.
func after(at time.Duration, err error) (reconcile.Result, error) {
	soon := func(d time.Duration) {
		if at == 0 || d < at {
			at = d
		}
	}
	var failed []error
	var sort func(error)
	sort = func(err error) {
		//nolint:errorlint // the joined ones, one by one
		if all, joined := err.(interface{ Unwrap() []error }); joined {
			for _, e := range all.Unwrap() {
				sort(e)
			}
			return
		}
		switch {
		case err == nil:
		case errors.Is(err, errUnready):
			soon(unready)
		case errors.Is(err, errNotYet):
			soon(time.Second)
		case apierrors.IsConflict(err):
			soon(look)
		default:
			failed = append(failed, err)
		}
	}
	sort(err)
	if err := errors.Join(failed...); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: at}, nil
}

func options(workers int) controller.Options {
	return controller.Options{MaxConcurrentReconciles: workers,
		RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](50*time.Millisecond, 30*time.Second)}
}

// shows are the changes of a user's object that others look at. A message is not one.
func shows() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		a, b := shown(e.ObjectOld), shown(e.ObjectNew)
		return a != b
	}}
}

type what struct {
	id, user  types.UID
	reason    string
	addresses string
	public    string
	gone      bool
}

func shown(o client.Object) (w what) {
	w.gone = gone(o)
	c := func(all []metav1.Condition) {
		if c := meta.FindStatusCondition(all, ovnv1alpha1.ConditionReady); c != nil {
			w.reason = c.Reason
		}
	}
	switch o := o.(type) {
	case *ovnv1alpha1.VPC:
		w.id = o.Status.ID
		c(o.Status.Conditions)
	case *ovnv1alpha1.Subnet:
		w.id = o.Status.ID
		c(o.Status.Conditions)
	case *ovnv1alpha1.AddressPool:
		c(o.Status.Conditions)
	case *ovnv1alpha1.IPAddress:
		w.addresses = o.Status.Address
		if o.Status.UsedBy != nil {
			w.user = o.Status.UsedBy.UID
		}
		c(o.Status.Conditions)
	case *ovnv1alpha1.SecurityGroup:
		c(o.Status.Conditions)
	case *ovnv1alpha1.NATGateway:
		c(o.Status.Conditions)
	case *ovnv1alpha1.LoadBalancer:
		w.addresses = strings.Join(o.Status.Addresses, ",")
		c(o.Status.Conditions)
	case *ovnv1alpha1.NetworkInterface:
		w.public = strings.Join(o.Spec.PublicAddresses, ",")
		w.id, w.addresses = o.Status.ID, strings.Join(o.Status.Addresses, ",")
		if o.Status.UsedBy != nil {
			w.user = o.Status.UsedBy.UID
		}
		c(o.Status.Conditions)
	}
	return w
}

// controllers adds those that work once the state is served.
func (n *network) controllers(m manager.Manager, h *hosts, cells *centralCells) error {
	c := m.GetClient()
	list := func(ctx context.Context, l client.ObjectList, opts ...client.ListOption) (rs []reconcile.Request) {
		if err := c.List(ctx, l, append(opts, client.UnsafeDisableDeepCopy)...); err != nil {
			n.log.Error("reading the cache", "error", err)
			return nil
		}
		_ = meta.EachListItem(l, func(o runtime.Object) error {
			rs = append(rs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(o.(client.Object))})
			return nil
		})
		return rs
	}
	of := func(f func(ctx context.Context, o client.Object) []reconcile.Request) handler.EventHandler {
		return handler.EnqueueRequestsFromMapFunc(f)
	}
	named := func(ns string, names ...string) (rs []reconcile.Request) {
		for _, name := range names {
			rs = append(rs, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: name}})
		}
		return rs
	}
	run := func(b *builder.Builder, workers int, f func(context.Context, client.ObjectKey) (time.Duration, error)) error {
		return b.WithOptions(options(workers)).Complete(reconcile.Func(func(ctx context.Context, r reconcile.Request) (reconcile.Result, error) {
			return after(f(ctx, r.NamespacedName))
		}))
	}
	plain := func(f func(context.Context, client.ObjectKey) error) func(context.Context, client.ObjectKey) (time.Duration, error) {
		return func(ctx context.Context, k client.ObjectKey) (time.Duration, error) { return 0, f(ctx, k) }
	}
	add := func(name string) *builder.Builder { return ctrl.NewControllerManagedBy(m).Named(name) }

	// vpcOf is the VPC of what is in a Subnet. What is in one matters to the VPC only for the
	// gateways, and once the Subnet has to go.
	vpcOf := func(ctx context.Context, ns, subnet string, gateway bool) []reconcile.Request {
		s := &ovnv1alpha1.Subnet{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: subnet}, s); err != nil || !gateway && !gone(s) {
			return nil
		}
		return named(ns, s.Spec.VPCRef.Name)
	}
	// groupNamed is the SecurityGroup of a GroupState.
	groupNamed := func(ctx context.Context, state string) (rs []reconcile.Request) {
		id, name, _ := strings.Cut(state, ".")
		for _, v := range list(ctx, &ovnv1alpha1.VPCList{}, client.MatchingFields{byID: id}) {
			rs = append(rs, named(v.Namespace, name)...)
		}
		return rs
	}
	// gatewaysOf are the NATGateways of a VPC.
	gatewaysOf := func(ctx context.Context, ns, vpc string) []reconcile.Request {
		return list(ctx, &ovnv1alpha1.NATGatewayList{}, client.InNamespace(ns), client.MatchingFields{byVPC: vpc})
	}
	// gatewaysIn are the NATGateways that some keys are about (objectKey).
	gatewaysIn := func(keys ...string) (rs []reconcile.Request) {
		for _, key := range keys {
			if p := strings.Split(key, "/"); len(p) == 3 && p[0] == kindGateway {
				rs = append(rs, named(p[1], p[2])...)
			}
		}
		return rs
	}
	// gatewaysWith are those of the VPC with an ID.
	gatewaysWith := func(ctx context.Context, id types.UID) (rs []reconcile.Request) {
		for _, v := range list(ctx, &ovnv1alpha1.VPCList{}, client.MatchingFields{byID: string(id)}) {
			rs = append(rs, gatewaysOf(ctx, v.Namespace, v.Name)...)
		}
		return rs
	}
	// withPools are these NATGateways, and if one of them has shared NAT, also the pools that its VMs get ports of or have some of.
	withPools := func(ctx context.Context, rs []reconcile.Request) []reconcile.Request {
		if slices.ContainsFunc(rs, func(r reconcile.Request) bool {
			g := &ovnv1alpha1.NATGateway{}
			return c.Get(ctx, r.NamespacedName, g) == nil && g.Spec.Type == ovnv1alpha1.NATGatewayShared
		}) {
			rs = append(rs, named("", n.pools()...)...)
		}
		return rs
	}
	// poolIn is the pool that some key is about, or nobody.
	poolIn := func(key string) []reconcile.Request {
		if name, ok := strings.CutPrefix(key, poolKey("")); ok {
			return named("", name)
		}
		return nil
	}
	// balancerWith is the LoadBalancer of a BalancerState, and balancersOf those that have an Endpoint as a target.
	balancerWith := func(ctx context.Context, state string) []reconcile.Request {
		return list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.MatchingFields{byID: state})
	}
	balancersOf := func(ctx context.Context, endpoint string) (rs []reconcile.Request) {
		for _, s := range list(ctx, &dataplanev1alpha1.BalancerStateList{}, client.MatchingFields{byTarget: endpoint}) {
			rs = append(rs, balancerWith(ctx, s.Name)...)
		}
		return rs
	}
	// hostSays has the load balancers looked at about which a host says something else than before.
	hostSays := func(ctx context.Context, was, now dataplanev1alpha1.HostStateStatus, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		add := func(rs []reconcile.Request) {
			for _, r := range rs {
				q.Add(r)
			}
		}
		for id := range sets.New(was.Refused...).SymmetricDifference(sets.New(now.Refused...)) {
			add(balancerWith(ctx, string(id)))
		}
		if equality.Semantic.DeepEqual(was.Checked, now.Checked) {
			return
		}
		before := map[types.UID]dataplanev1alpha1.Checked{}
		for _, c := range was.Checked {
			before[c.Endpoint] = c
		}
		for _, c := range now.Checked { // of one that is no target any more nobody asks
			if !equality.Semantic.DeepEqual(before[c.Endpoint], c) {
				add(balancersOf(ctx, string(c.Endpoint)))
			}
		}
	}
	// wayOutNews are the interfaces about whose way out a host says something else than before.
	wayOutNews := func(ctx context.Context, was, now client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		of := func(o client.Object) sets.Set[dataplanev1alpha1.WithoutWayOut] {
			if hs, ok := o.(*dataplanev1alpha1.HostState); ok && hs.Status.WayOut != nil {
				return sets.New(hs.Status.WayOut.Without...)
			}
			return nil
		}
		for w := range of(was).SymmetricDifference(of(now)) {
			for _, r := range list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, client.MatchingFields{byID: string(w.Endpoint)}) {
				q.Add(r)
			}
		}
	}
	// userOf is the interface or the load balancer that has a public address, and ownWith are the public addresses of the interface with an ID,
	// and of the load balancers of which it is a target.
	userOf := func(ctx context.Context, kind, address string) []reconcile.Request {
		for _, r := range n.addressWith(ctx, address) {
			a := &ovnv1alpha1.IPAddress{}
			if err := c.Get(ctx, r.NamespacedName, a); err == nil && a.Status.UsedBy != nil && a.Status.UsedBy.Kind == kind {
				return named(r.Namespace, a.Status.UsedBy.Name)
			}
		}
		return nil
	}
	ownWith := func(ctx context.Context, id string) (rs []reconcile.Request) {
		l := &ovnv1alpha1.NetworkInterfaceList{}
		_ = list(ctx, l, client.MatchingFields{byID: id})
		for _, i := range l.Items {
			rs = append(rs, ownOf(ctx, c, client.InNamespace(i.Namespace), client.MatchingFields{byUser: string(i.UID)})...)
		}
		states := &dataplanev1alpha1.BalancerStateList{}
		_ = list(ctx, states, client.MatchingFields{byTarget: id})
		return append(rs, named("", balancersIn(states.Items)...)...)
	}
	// count has the pools with an address counted again. A second later: many that come at once are one write.
	count := func(ctx context.Context, o client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		spec, l := o.(*recordv1alpha1.Claim).Spec, &ovnv1alpha1.AddressPoolList{}
		if spec.Scope != record.ScopePublic {
			return
		}
		_ = list(ctx, l)
		for i := range l.Items {
			if p := &l.Items[i]; inRanges(append(rangesOf(p, ovnv1alpha1.IPv4), rangesOf(p, ovnv1alpha1.IPv6)...), spec.Value) {
				q.AddAfter(named("", p.Name)[0], time.Second)
			}
		}
	}
	return errors.Join(
		run(add("vpcs").For(&ovnv1alpha1.VPC{}).
			Watches(&ovnv1alpha1.Subnet{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				return named(o.GetNamespace(), o.(*ovnv1alpha1.Subnet).Spec.VPCRef.Name)
			})).
			Watches(&ovnv1alpha1.IPAddress{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return vpcOf(ctx, o.GetNamespace(), o.(*ovnv1alpha1.IPAddress).Spec.SubnetRef.Name, strings.Contains(o.GetName(), ofGateway))
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.NetworkInterface{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return vpcOf(ctx, o.GetNamespace(), o.(*ovnv1alpha1.NetworkInterface).Spec.SubnetRef.Name, false)
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.NATGateway{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				return named(o.GetNamespace(), o.(*ovnv1alpha1.NATGateway).Spec.VPCRef.Name)
			}), builder.WithPredicates(shows())).
			Watches(&dataplanev1alpha1.VPCState{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.VPCList{}, client.MatchingFields{byID: o.GetName()})
			})), 4, plain(n.reconcileVPC)),

		run(add("addresses").For(&ovnv1alpha1.IPAddress{}).
			Watches(&ovnv1alpha1.Subnet{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.IPAddressList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{bySubnet: o.GetName()})
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.NetworkInterface{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				i := o.(*ovnv1alpha1.NetworkInterface)
				return append(list(ctx, &ovnv1alpha1.IPAddressList{}, client.InNamespace(i.Namespace), client.MatchingFields{byUser: string(i.UID)}), named(i.Namespace, i.Name+ipv4, i.Name+ipv6)...)
			}), builder.WithPredicates(shows())).
			// A load balancer keeps its addresses until the hosts are told that it is gone.
			Watches(&dataplanev1alpha1.BalancerState{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.IPAddressList{}, client.MatchingFields{byUser: o.GetName()})
			}), builder.WithPredicates(deletions())).
			Watches(&ovnv1alpha1.LoadBalancer{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return append(list(ctx, &ovnv1alpha1.IPAddressList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byUser: string(o.GetUID())}),
					named(o.GetNamespace(), o.GetName()+ofBalancer+ipv4, o.GetName()+ofBalancer+ipv6)...)
			}), builder.WithPredicates(deletions())).
			// So does a NATGateway, until nobody has ports of them any more.
			Watches(&ovnv1alpha1.NATGateway{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.IPAddressList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byUser: string(o.GetUID())})
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			WatchesRawSource(n.book.news.events(func() []string { return nil }, func(key string) []reconcile.Request {
				if a, ok := strings.CutPrefix(key, addressKey("")); ok {
					return n.addressWith(context.Background(), a)
				}
				return nil
			})).
			// Somebody waits for an address that is free now.
			Watches(&recordv1alpha1.Claim{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				wait := func(in ...client.ListOption) {
					l := &ovnv1alpha1.IPAddressList{}
					_ = list(ctx, l, in...)
					for i := range l.Items {
						if r := shown(&l.Items[i]).reason; r == reasonTaken || r == reasonFull {
							rs = append(rs, named(l.Items[i].Namespace, l.Items[i].Name)...)
						}
					}
				}
				scope := o.(*recordv1alpha1.Claim).Spec.Scope
				if scope == record.ScopePublic {
					wait(client.MatchingFields{waiting: "true"})
				} else if subnet, ok := strings.CutPrefix(scope, record.AddressScope("")); ok {
					for _, s := range list(ctx, &ovnv1alpha1.SubnetList{}, client.MatchingFields{byID: subnet}) {
						wait(client.InNamespace(s.Namespace), client.MatchingFields{bySubnet: s.Name})
					}
				}
				return rs
			}), builder.WithPredicates(deletions())).
			Watches(&ovnv1alpha1.AddressPool{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.IPAddressList{}, client.MatchingFields{byPool: o.GetName()})
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			WatchesRawSource(n.namespaces.events(n.namespaces.names, func(name string) []reconcile.Request {
				return list(context.Background(), &ovnv1alpha1.IPAddressList{}, client.InNamespace(name), client.MatchingFields{waiting: "true"})
			})), 8, plain(n.reconcileAddress)),

		run(add("addresspools").For(&ovnv1alpha1.AddressPool{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			// The oldest one with a range has no Overlaps.
			Watches(&ovnv1alpha1.AddressPool{}, of(func(ctx context.Context, _ client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.AddressPoolList{})
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&ovnv1alpha1.IPAddress{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				p := &ovnv1alpha1.AddressPool{}
				if name := o.(*ovnv1alpha1.IPAddress).Spec.PoolRef.Name; name == "" || c.Get(ctx, client.ObjectKey{Name: name}, p) != nil || !gone(p) {
					return nil // the claims say how full it is
				}
				return named("", p.Name)
			}), builder.WithPredicates(shows())).
			Watches(&recordv1alpha1.Claim{}, handler.Funcs{
				CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					count(ctx, e.Object, q)
				},
				DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					count(ctx, e.Object, q)
				},
			}), 1, plain(func(ctx context.Context, k client.ObjectKey) error { return n.reconcilePool(ctx, k.Name) })),

		run(add("interfaces").For(&ovnv1alpha1.NetworkInterface{}).
			Watches(&ovnv1alpha1.Subnet{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{bySubnet: o.GetName()})
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.IPAddress{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				in := client.InNamespace(o.GetNamespace())
				return append(list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, in, client.MatchingFields{byName: o.GetName()}), list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, in, client.MatchingFields{publicly: o.GetName()})...)
			}), builder.WithPredicates(shows())).
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(ctx context.Context, _ client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, client.MatchingFields{publicly: ""})
			}), builder.WithPredicates(onlyForwarders())).
			WatchesRawSource(n.book.news.events(func() []string { return nil }, func(key string) []reconcile.Request {
				if a, ok := strings.CutPrefix(key, publicKey("")); ok {
					return userOf(context.Background(), kindInterface, a)
				}
				return nil
			})).
			Watches(&dataplanev1alpha1.Endpoint{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, client.MatchingFields{byID: o.GetName()})
			})).
			Watches(&dataplanev1alpha1.HostState{}, handler.Funcs{
				CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					wayOutNews(ctx, nil, e.Object, q)
				},
				UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					wayOutNews(ctx, e.ObjectOld, e.ObjectNew, q)
				},
			}).
			Watches(&ovnv1alpha1.SecurityGroup{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.NetworkInterfaceList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{inGroup: o.GetName()})
			}), builder.WithPredicates(comesOrGoes())).
			WatchesRawSource(n.machines.events(func() []string { return nil }, func(uid string) []reconcile.Request {
				return list(context.Background(), &ovnv1alpha1.NetworkInterfaceList{}, client.MatchingFields{byUser: uid})
			})).
			WatchesRawSource(n.grants.events(n.grants.all, ofKind(kindInterface))), 8, plain(n.reconcileInterface)),

		run(add("groups").For(&ovnv1alpha1.SecurityGroup{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			// Rules name others.
			Watches(&ovnv1alpha1.SecurityGroup{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.SecurityGroupList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byPeer: o.GetName()})
			}), builder.WithPredicates(comesOrGoes())).
			Watches(&ovnv1alpha1.VPC{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.SecurityGroupList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byVPC: o.GetName()})
			}), builder.WithPredicates(shows())).
			Watches(&dataplanev1alpha1.GroupState{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return groupNamed(ctx, o.GetName())
			})).
			Watches(&dataplanev1alpha1.HostState{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				for _, l := range o.(*dataplanev1alpha1.HostState).Status.LeftOut {
					rs = append(rs, groupNamed(ctx, l.Group)...)
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool { // it says something every few seconds
				return !equality.Semantic.DeepEqual(e.ObjectOld.(*dataplanev1alpha1.HostState).Status.LeftOut, e.ObjectNew.(*dataplanev1alpha1.HostState).Status.LeftOut)
			}})), 4, plain(n.reconcileGroup)),

		run(add("groupstates").For(&dataplanev1alpha1.GroupState{}).
			Watches(&ovnv1alpha1.SecurityGroup{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &dataplanev1alpha1.GroupStateList{}, client.MatchingFields{byGroup: o.GetName()})
			}), builder.WithPredicates(deletions())).
			Watches(&ovnv1alpha1.VPC{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &dataplanev1alpha1.GroupStateList{}, client.MatchingFields{inVPC: string(o.(*ovnv1alpha1.VPC).Status.ID)})
			}), builder.WithPredicates(deletions())),
			1, plain(func(ctx context.Context, k client.ObjectKey) error { return n.reconcileGroupState(ctx, k.Name) })),

		run(add("natgateways").For(&ovnv1alpha1.NATGateway{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			// The oldest one of a VPC counts.
			Watches(&ovnv1alpha1.NATGateway{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return gatewaysOf(ctx, o.GetNamespace(), o.(*ovnv1alpha1.NATGateway).Spec.VPCRef.Name)
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.VPC{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return gatewaysOf(ctx, o.GetNamespace(), o.GetName())
			}), builder.WithPredicates(shows())).
			Watches(&dataplanev1alpha1.VPCState{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				for _, v := range list(ctx, &ovnv1alpha1.VPCList{}, client.MatchingFields{byID: o.GetName()}) {
					rs = append(rs, gatewaysOf(ctx, v.Namespace, v.Name)...)
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectOld.(*dataplanev1alpha1.VPCState).Spec.NAT != e.ObjectNew.(*dataplanev1alpha1.VPCState).Spec.NAT
			}})).
			// A second later: many ports that are given out at once are one write.
			WatchesRawSource(n.book.news.events(func() []string { return nil }, func(key string) []reconcile.Request { return gatewaysIn(key) }, time.Second)).
			Watches(&ovnv1alpha1.IPAddress{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.NATGatewayList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byName: o.GetName()})
			}), builder.WithPredicates(shows())).
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(ctx context.Context, _ client.Object) []reconcile.Request {
				rs := list(ctx, &ovnv1alpha1.NATGatewayList{}, client.MatchingFields{byType: string(ovnv1alpha1.NATGatewayDedicated)})
				if n.shared != "" {
					rs = append(rs, list(ctx, &ovnv1alpha1.NATGatewayList{}, client.MatchingFields{byType: string(ovnv1alpha1.NATGatewayShared)})...)
				}
				return rs
			}), builder.WithPredicates(forwarders())).
			Watches(&ovnv1alpha1.AddressPool{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				if o.GetName() != n.shared {
					return nil
				}
				return list(ctx, &ovnv1alpha1.NATGatewayList{}, client.MatchingFields{byType: string(ovnv1alpha1.NATGatewayShared)})
			}), builder.WithPredicates(comesOrGoes())), 2, n.reconcileGateway),

		// The ports of public addresses: those of a NATGateway, or of a pool, which has no namespace.
		run(add("ports").For(&ovnv1alpha1.NATGateway{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			// The oldest one of a VPC counts.
			Watches(&ovnv1alpha1.NATGateway{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return gatewaysOf(ctx, o.GetNamespace(), o.(*ovnv1alpha1.NATGateway).Spec.VPCRef.Name)
			}), builder.WithPredicates(comesOrGoes())).
			Watches(&ovnv1alpha1.NATGateway{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				if o.(*ovnv1alpha1.NATGateway).Spec.Type != ovnv1alpha1.NATGatewayShared {
					return nil
				}
				return named("", n.pools()...)
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&ovnv1alpha1.AddressPool{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				if o.GetName() != n.shared {
					return nil
				}
				return named("", n.shared)
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			// Another leader may have taken one or given one back. And if the pool has none left, one that somebody else gave back helps.
			Watches(&recordv1alpha1.Claim{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				spec := o.(*recordv1alpha1.Claim).Spec
				if spec.Scope == record.ScopePublic && n.shared != "" && n.book.lacking(poolKey(n.shared)) > 0 {
					return named("", n.shared)
				}
				return poolIn(spec.Object)
			})).
			Watches(&ovnv1alpha1.VPC{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return withPools(ctx, gatewaysOf(ctx, o.GetNamespace(), o.GetName()))
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.IPAddress{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.NATGatewayList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byName: o.GetName()})
			}), builder.WithPredicates(shows())).
			Watches(&dataplanev1alpha1.Endpoint{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return withPools(ctx, gatewaysWith(ctx, o.(*dataplanev1alpha1.Endpoint).Spec.VPC))
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				a, b := e.ObjectOld.(*dataplanev1alpha1.Endpoint).Spec.Place, e.ObjectNew.(*dataplanev1alpha1.Endpoint).Spec.Place
				return (a == nil) != (b == nil) || a != nil && a.Host != b.Host
			}})).
			Watches(&dataplanev1alpha1.HostState{}, of(func(_ context.Context, o client.Object) (rs []reconcile.Request) {
				for _, object := range n.book.on(o.GetName()) {
					rs = append(append(rs, gatewaysIn(object)...), poolIn(object)...)
				}
				return rs
			}), builder.WithPredicates(comesOrGoes())).
			Watches(&dataplanev1alpha1.HostPorts{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				s := o.(*dataplanev1alpha1.HostPorts)
				for _, object := range n.book.closed(s.Status.Closed) {
					rs = append(append(rs, gatewaysIn(object)...), poolIn(object)...)
				}
				for _, need := range s.Status.Needs {
					e := &dataplanev1alpha1.Endpoint{}
					if err := c.Get(ctx, client.ObjectKey{Name: string(need.Endpoint)}, e, client.UnsafeDisableDeepCopy); err == nil {
						rs = append(rs, withPools(ctx, gatewaysWith(ctx, e.Spec.VPC))...)
					}
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return !equality.Semantic.DeepEqual(e.ObjectOld.(*dataplanev1alpha1.HostPorts).Status, e.ObjectNew.(*dataplanev1alpha1.HostPorts).Status)
			}})).
			WatchesRawSource(n.book.news.events(n.book.objects, func(key string) (rs []reconcile.Request) {
				if key == everything {
					return slices.Concat(list(context.Background(), &ovnv1alpha1.NATGatewayList{}), gatewaysIn(n.book.objects()...), named("", n.pools()...))
				}
				if a, ok := strings.CutPrefix(key, addressKey("")); ok { // an interface had it, and a NATGateway waits for it
					for _, r := range n.addressWith(context.Background(), a) {
						rs = append(rs, list(context.Background(), &ovnv1alpha1.NATGatewayList{}, client.InNamespace(r.Namespace), client.MatchingFields{byName: r.Name})...)
					}
					claim := &recordv1alpha1.Claim{}
					if err := c.Get(context.Background(), client.ObjectKey{Name: record.ClaimName(record.ScopePublic, a)}, claim); err == nil {
						rs = append(rs, poolIn(claim.Spec.Object)...)
					}
					return rs
				}
				if object, ok := strings.CutPrefix(key, lookAt); ok {
					if p := strings.Split(object, "/"); len(p) == 3 && p[0] == kindVPC {
						return withPools(context.Background(), gatewaysOf(context.Background(), p[1], p[2]))
					}
					return append(gatewaysIn(object), poolIn(object)...)
				}
				return nil
			})), 4, n.reconcilePorts),

		// The public addresses of single interfaces and of load balancers. The name of a request is the address.
		run(add("ownaddresses").
			// Who uses it.
			Watches(&ovnv1alpha1.IPAddress{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				if a := o.(*ovnv1alpha1.IPAddress); a.Spec.PoolRef.Name != "" && a.Status.Address != "" {
					return named("", a.Status.Address)
				}
				return nil
			}), builder.WithPredicates(shows())).
			// Where that is.
			Watches(&dataplanev1alpha1.Endpoint{}, of(func(ctx context.Context, o client.Object) []reconcile.Request { return ownWith(ctx, o.GetName()) }),
				builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
					a, b := e.ObjectOld.(*dataplanev1alpha1.Endpoint).Spec, e.ObjectNew.(*dataplanev1alpha1.Endpoint).Spec
					return a.Holder != b.Holder || !equality.Semantic.DeepEqual(a.Place, b.Place)
				}})).
			Watches(&recordv1alpha1.InterfaceRecord{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				ids := sets.New[types.UID]()
				for _, r := range o.(*recordv1alpha1.InterfaceRecord).Spec.Runs {
					ids.Insert(r.NetworkInterface)
				}
				for id := range ids {
					rs = append(rs, ownWith(ctx, string(id))...)
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return !equality.Semantic.DeepEqual(e.ObjectOld.(*recordv1alpha1.InterfaceRecord).Spec.Runs, e.ObjectNew.(*recordv1alpha1.InterfaceRecord).Spec.Runs)
			}})).
			// Which targets a load balancer has.
			Watches(&dataplanev1alpha1.BalancerState{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				return named("", balancersIn([]dataplanev1alpha1.BalancerState{*o.(*dataplanev1alpha1.BalancerState)})...)
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return !slices.EqualFunc(e.ObjectOld.(*dataplanev1alpha1.BalancerState).Spec.Targets, e.ObjectNew.(*dataplanev1alpha1.BalancerState).Spec.Targets,
					func(a, b dataplanev1alpha1.BalancerTarget) bool { return a.Endpoint == b.Endpoint })
			}})).
			// What the hosts that have it say. They give a sign of life every few seconds, and each asks only for what is not open yet.
			Watches(&dataplanev1alpha1.HostPorts{}, of(func(_ context.Context, o client.Object) (rs []reconcile.Request) {
				for _, x := range o.(*dataplanev1alpha1.HostPorts).Status.Closed {
					if x.First == 0 {
						rs = append(rs, named("", x.Address)...)
					}
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return !equality.Semantic.DeepEqual(e.ObjectOld.(*dataplanev1alpha1.HostPorts).Status.Closed, e.ObjectNew.(*dataplanev1alpha1.HostPorts).Status.Closed)
			}})).
			Watches(&dataplanev1alpha1.HostState{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				return named("", n.book.ownAt(o.GetName())...)
			}),
				builder.WithPredicates(comesOrGoes())).
			Watches(&dataplanev1alpha1.HostState{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				return named("", n.book.unopened(o.GetName())...)
			}),
				builder.WithPredicates(predicate.Funcs{CreateFunc: func(event.CreateEvent) bool { return false }, DeleteFunc: func(event.DeleteEvent) bool { return false }})).
			// Another VM of the VPC gets it once its host is cut off.
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				return named("", n.book.ownAt(o.GetName())...)
			}),
				builder.WithPredicates(predicate.Funcs{CreateFunc: func(event.CreateEvent) bool { return false }, UpdateFunc: func(e event.UpdateEvent) bool {
					return (len(e.ObjectOld.(*dataplanev1alpha1.TunnelHost).Spec.DroppedFor) == 0) != (len(e.ObjectNew.(*dataplanev1alpha1.TunnelHost).Spec.DroppedFor) == 0)
				}})).
			WatchesRawSource(n.book.news.events(func() []string { return []string{everything} }, func(key string) []reconcile.Request {
				if key == everything { // also those on record of whom the user is gone
					return append(ownOf(context.Background(), c), named("", n.book.own()...)...)
				}
				if a, ok := strings.CutPrefix(key, lookAt+publicKey("")); ok {
					return named("", a)
				}
				if a, ok := strings.CutPrefix(key, addressKey("")); ok {
					return named("", a)
				}
				return nil
			})), 8, func(ctx context.Context, k client.ObjectKey) (time.Duration, error) {
			return n.reconcileOwn(ctx, k.Name)
		}),

		run(add("hostports").For(&dataplanev1alpha1.HostPorts{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&dataplanev1alpha1.HostState{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(comesOrGoes())).
			WatchesRawSource(n.book.news.events(func() []string { return nil }, func(key string) []reconcile.Request {
				if key == everything {
					return list(context.Background(), &dataplanev1alpha1.HostPortsList{})
				}
				if host, ok := strings.CutPrefix(key, hostKey("")); ok {
					return named("", host)
				}
				return nil
			})), 8, plain(func(ctx context.Context, k client.ObjectKey) error { return n.reconcileHostPorts(ctx, k.Name) })),

		run(add("forwarders").For(&ovnv1alpha1.Forwarder{}).
			// One that is gone may have left its TunnelHost. That of a host comes and goes with the host.
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				rs := list(ctx, &ovnv1alpha1.ForwarderList{}, client.MatchingFields{atHost: o.GetName()})
				if f := o.(*dataplanev1alpha1.TunnelHost).Spec.Forwarder; f != "" {
					rs = append(rs, named("", f)...)
				}
				return rs
			}), builder.WithPredicates(forwarders())), 1, func(ctx context.Context, k client.ObjectKey) (time.Duration, error) {
			return n.reconcileForwarder(ctx, k.Name)
		}),

		run(add("balancers").For(&ovnv1alpha1.LoadBalancer{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&ovnv1alpha1.VPC{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byVPC: o.GetName()})
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.Subnet{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byVPC: o.(*ovnv1alpha1.Subnet).Spec.VPCRef.Name})
			}), builder.WithPredicates(shows())).
			Watches(&ovnv1alpha1.IPAddress{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				rs := list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byName: o.GetName()})
				s := &ovnv1alpha1.Subnet{}
				if name := o.(*ovnv1alpha1.IPAddress).Spec.SubnetRef.Name; strings.HasPrefix(o.GetName(), name+ofChecks) && c.Get(ctx, client.ObjectKey{Namespace: o.GetNamespace(), Name: name}, s) == nil {
					rs = append(rs, list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.InNamespace(o.GetNamespace()), client.MatchingFields{byVPC: s.Spec.VPCRef.Name})...)
				}
				return rs
			}), builder.WithPredicates(shows())).
			// The labels say whose target it is. An update asks for the old ones too.
			Watches(&ovnv1alpha1.NetworkInterface{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				l := &ovnv1alpha1.LoadBalancerList{}
				_ = list(ctx, l, client.InNamespace(o.GetNamespace()))
				for _, b := range l.Items {
					if s, err := metav1.LabelSelectorAsSelector(&b.Spec.Targets); err == nil && s.Matches(labels.Set(o.GetLabels())) {
						rs = append(rs, named(b.Namespace, b.Name)...)
					}
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) || shown(e.ObjectOld).id != shown(e.ObjectNew).id || gone(e.ObjectOld) != gone(e.ObjectNew) ||
					!slices.Equal(e.ObjectOld.(*ovnv1alpha1.NetworkInterface).Spec.SecurityGroups, e.ObjectNew.(*ovnv1alpha1.NetworkInterface).Spec.SecurityGroups)
			}})).
			// What follows is for public ones: where the addresses are from, who had them, who passes packets on, and who is let in.
			Watches(&ovnv1alpha1.AddressPool{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.MatchingFields{byPool: o.GetName()})
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			WatchesRawSource(n.namespaces.events(func() []string { return nil }, func(name string) []reconcile.Request {
				return list(context.Background(), &ovnv1alpha1.LoadBalancerList{}, client.InNamespace(name), client.MatchingFields{byPool: ""})
			})).
			WatchesRawSource(n.book.news.events(func() []string { return nil }, func(key string) []reconcile.Request {
				if a, ok := strings.CutPrefix(key, publicKey("")); ok {
					return userOf(context.Background(), kindBalancer, a)
				}
				return nil
			})).
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(ctx context.Context, _ client.Object) []reconcile.Request {
				return list(ctx, &ovnv1alpha1.LoadBalancerList{}, client.MatchingFields{byPool: ""})
			}), builder.WithPredicates(onlyForwarders())).
			Watches(&ovnv1alpha1.SecurityGroup{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				l := &ovnv1alpha1.LoadBalancerList{}
				_ = list(ctx, l, client.InNamespace(o.GetNamespace()), client.MatchingFields{byVPC: o.(*ovnv1alpha1.SecurityGroup).Spec.VPCRef.Name})
				for _, b := range l.Items {
					if b.Spec.PoolRef.Name != "" {
						rs = append(rs, named(b.Namespace, b.Name)...)
					}
				}
				return rs
			}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&dataplanev1alpha1.Endpoint{}, of(func(ctx context.Context, o client.Object) []reconcile.Request { return balancersOf(ctx, o.GetName()) }),
				builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
					return !equality.Semantic.DeepEqual(e.ObjectOld.(*dataplanev1alpha1.Endpoint).Spec.Place, e.ObjectNew.(*dataplanev1alpha1.Endpoint).Spec.Place)
				}})).
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(ctx context.Context, o client.Object) (rs []reconcile.Request) {
				for _, e := range list(ctx, &dataplanev1alpha1.EndpointList{}, client.MatchingFields{onHost: o.GetName()}) {
					rs = append(rs, balancersOf(ctx, e.Name)...)
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				return (len(e.ObjectOld.(*dataplanev1alpha1.TunnelHost).Spec.DroppedFor) == 0) != (len(e.ObjectNew.(*dataplanev1alpha1.TunnelHost).Spec.DroppedFor) == 0)
			}})).
			// A host says something every few seconds: only what is new about a target counts.
			Watches(&dataplanev1alpha1.HostState{}, handler.Funcs{
				CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					hostSays(ctx, dataplanev1alpha1.HostStateStatus{}, e.Object.(*dataplanev1alpha1.HostState).Status, q)
				},
				UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					hostSays(ctx, e.ObjectOld.(*dataplanev1alpha1.HostState).Status, e.ObjectNew.(*dataplanev1alpha1.HostState).Status, q)
				},
				DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
					hostSays(ctx, e.Object.(*dataplanev1alpha1.HostState).Status, dataplanev1alpha1.HostStateStatus{}, q)
				},
			}).
			Watches(&dataplanev1alpha1.BalancerState{}, of(func(ctx context.Context, o client.Object) []reconcile.Request { return balancerWith(ctx, o.GetName()) })), 4, n.reconcileBalancer),

		run(add("balancerstates").For(&dataplanev1alpha1.BalancerState{}).
			Watches(&ovnv1alpha1.LoadBalancer{}, of(func(_ context.Context, o client.Object) []reconcile.Request { return named("", string(o.GetUID())) }), builder.WithPredicates(deletions())),
			1, plain(func(ctx context.Context, k client.ObjectKey) error { return n.reconcileBalancerState(ctx, k.Name) })),

		run(add("claims").For(&recordv1alpha1.Claim{}).
			Watches(&ovnv1alpha1.VPC{}, of(claimsOf(list, kindVPC)), builder.WithPredicates(deletions())).
			Watches(&ovnv1alpha1.Subnet{}, of(claimsOf(list, kindSubnet)), builder.WithPredicates(deletions())).
			// Also one that got its address: of two leaders each may have claimed one for it.
			Watches(&ovnv1alpha1.IPAddress{}, of(claimsOf(list, kindAddress)), builder.WithPredicates(predicate.Funcs{CreateFunc: func(event.CreateEvent) bool { return false }, UpdateFunc: func(e event.UpdateEvent) bool {
				return shown(e.ObjectOld).addresses != shown(e.ObjectNew).addresses
			}})).
			Watches(&ovnv1alpha1.NetworkInterface{}, of(claimsOf(list, kindInterface)), builder.WithPredicates(deletions())).
			Watches(&ovnv1alpha1.Forwarder{}, of(claimsOf(list, kindForwarder)), builder.WithPredicates(deletions())).
			Watches(&dataplanev1alpha1.HostState{}, of(claimsOf(list, kindHost)), builder.WithPredicates(deletions())).
			// A forwarder's number goes back alone too, if its machine stays a host.
			Watches(&dataplanev1alpha1.TunnelHost{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				rs := claimsOf(list, kindHost)(ctx, o)
				if f := o.(*dataplanev1alpha1.TunnelHost).Spec.Forwarder; f != "" {
					rs = append(rs, list(ctx, &recordv1alpha1.ClaimList{}, client.MatchingFields{about: objectKey(kindForwarder, client.ObjectKey{Name: f})})...)
				}
				return rs
			}), builder.WithPredicates(predicate.And(forwarders(), predicate.Funcs{CreateFunc: func(event.CreateEvent) bool { return false }}))).
			WatchesRawSource(n.book.news.events(func() []string { return nil }, func(key string) []reconcile.Request {
				if a, ok := strings.CutPrefix(key, addressKey("")); ok {
					return named("", record.ClaimName(record.ScopePublic, a))
				}
				return nil
			})).
			// Also one that lost a Subnet: the Subnet may be gone before that is seen here. An update asks for the old one too.
			Watches(&dataplanev1alpha1.VPCState{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				rs := list(ctx, &recordv1alpha1.ClaimList{}, client.MatchingFields{about: idKey(types.UID(o.GetName()))})
				for _, s := range o.(*dataplanev1alpha1.VPCState).Spec.Subnets {
					rs = append(rs, list(ctx, &recordv1alpha1.ClaimList{}, client.MatchingFields{about: idKey(s.UID)})...)
				}
				return rs
			}), builder.WithPredicates(predicate.Funcs{CreateFunc: func(event.CreateEvent) bool { return false }, UpdateFunc: func(e event.UpdateEvent) bool {
				return !equality.Semantic.DeepEqual(e.ObjectOld.(*dataplanev1alpha1.VPCState).Spec.Subnets, e.ObjectNew.(*dataplanev1alpha1.VPCState).Spec.Subnets)
			}})).
			Watches(&dataplanev1alpha1.Endpoint{}, of(func(ctx context.Context, o client.Object) []reconcile.Request {
				e := o.(*dataplanev1alpha1.Endpoint)
				rs := list(ctx, &recordv1alpha1.ClaimList{}, client.MatchingFields{about: idKey(types.UID(e.Name))})
				for _, a := range e.Spec.Addresses {
					rs = append(rs, named("", record.ClaimName(record.AddressScope(e.Spec.Subnet), a))...)
				}
				return rs
			}), builder.WithPredicates(deletions())), 4, plain(func(ctx context.Context, k client.ObjectKey) error { return n.claims.Look(ctx, k.Name) })),

		run(add("host-vpcs").For(&dataplanev1alpha1.HostState{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			WatchesRawSource(h.grants.events(n.grants.all, func(key string) []reconcile.Request {
				if host, ok := strings.CutPrefix(key, "host/"); ok {
					return named("", host)
				}
				uid, ok := strings.CutPrefix(key, "source/")
				if !ok || uid == central {
					return nil
				}
				return list(context.Background(), &dataplanev1alpha1.HostStateList{}, client.MatchingFields{byCell: h.cellName(types.UID(uid))})
			})), 4, plain(func(ctx context.Context, k client.ObjectKey) error { return h.reconcileVPCs(ctx, k.Name) })),

		run(add("cells").
			Watches(&dataplanev1alpha1.HostState{}, of(func(_ context.Context, o client.Object) []reconcile.Request { return named("", cellOf(o)...) }),
				builder.WithPredicates(predicate.GenerationChangedPredicate{})).
			Watches(&recordv1alpha1.ClientCA{}, of(func(_ context.Context, o client.Object) []reconcile.Request {
				if cell := o.(*recordv1alpha1.ClientCA).Spec.Cell; cell != "" {
					return named("", cell)
				}
				return nil
			})).
			WatchesRawSource(cells.events(cells.names, func(name string) []reconcile.Request { return named("", name) })), 1,
			func(ctx context.Context, k client.ObjectKey) (time.Duration, error) {
				return h.reconcileCell(ctx, k.Name)
			}),
	)
}

// ownOf are the public addresses that an interface or a load balancer has alone.
func ownOf(ctx context.Context, c client.Reader, of ...client.ListOption) (rs []reconcile.Request) {
	l := &ovnv1alpha1.IPAddressList{}
	if err := c.List(ctx, l, append(of, client.UnsafeDisableDeepCopy)...); err != nil {
		return nil
	}
	for i := range l.Items {
		if a := &l.Items[i]; a.Spec.PoolRef.Name != "" && a.Status.Address != "" && a.Status.UsedBy != nil && a.Status.UsedBy.Kind != kindGateway {
			rs = append(rs, reconcile.Request{NamespacedName: client.ObjectKey{Name: a.Status.Address}})
		}
	}
	return rs
}

// forwarders are the TunnelHosts that come or go, or are a forwarder and were none before, or the other way round.
func forwarders() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.(*dataplanev1alpha1.TunnelHost).Spec.Forwarder != e.ObjectNew.(*dataplanev1alpha1.TunnelHost).Spec.Forwarder
	}}
}

// onlyForwarders are those without the hosts that are none. At the start each host comes, and there are many.
func onlyForwarders() predicate.Predicate {
	is := func(o client.Object) bool { return o.(*dataplanev1alpha1.TunnelHost).Spec.Forwarder != "" }
	return predicate.And(forwarders(), predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return is(e.Object) },
		DeleteFunc: func(e event.DeleteEvent) bool { return is(e.Object) },
	})
}

func deletions() predicate.Predicate {
	return predicate.Funcs{CreateFunc: func(event.CreateEvent) bool { return false }, UpdateFunc: func(event.UpdateEvent) bool { return false }}
}

func comesOrGoes() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}
}

func claimsOf(list func(context.Context, client.ObjectList, ...client.ListOption) []reconcile.Request, kind string) func(context.Context, client.Object) []reconcile.Request {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		return list(ctx, &recordv1alpha1.ClaimList{}, client.MatchingFields{about: objectKey(kind, client.ObjectKeyFromObject(o))})
	}
}
