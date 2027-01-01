// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// gatewayOf is the NATGateway of a VPC that counts, or nil.
func (n *network) gatewayOf(ctx context.Context, ns, vpc string) (*ovnv1alpha1.NATGateway, error) {
	l := &ovnv1alpha1.NATGatewayList{}
	err := n.c.List(ctx, l, client.InNamespace(ns), client.MatchingFields{byVPC: vpc})
	return oldest(l.Items), err
}

// oldest is the one that counts, or nil. Of the same age it is that with the lowest UID, so everybody who asks finds the same.
func oldest(all []ovnv1alpha1.NATGateway) (first *ovnv1alpha1.NATGateway) {
	for i := range all {
		g := &all[i]
		if !gone(g) && (first == nil || cmp.Or(g.CreationTimestamp.Compare(first.CreationTimestamp.Time), cmp.Compare(g.UID, first.UID)) < 0) {
			first = g
		}
	}
	return first
}

// natOf is what the hosts are told of the way out of a VPC.
func (n *network) natOf(ctx context.Context, v *ovnv1alpha1.VPC) (dataplanev1alpha1.NATType, error) {
	g, err := n.gatewayOf(ctx, v.Namespace, v.Name)
	if err != nil || g == nil {
		return "", err
	}
	return n.wayOf(g), nil
}

// reconcileGateway says of a NATGateway whether it counts. What the hosts get is up to reconcileVPC.
func (n *network) reconcileGateway(ctx context.Context, key client.ObjectKey) (time.Duration, error) {
	g, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.NATGateway{})
	if err != nil {
		return 0, err
	}
	if !there {
		natPorts.DeletePartialMatch(prometheus.Labels{"namespace": key.Namespace, "name": key.Name})
		n.book.lacks(objectKey(kindGateway, key), 0)
		return 0, nil
	}
	before := g.DeepCopy()
	state := n.inEffect(ctx, g)
	if state == nil && g.Spec.Type == ovnv1alpha1.NATGatewayShared && n.shared != "" {
		state = n.sharedState(ctx, g)
	}
	if g.Spec.Type != ovnv1alpha1.NATGatewayDedicated || state != nil && !errors.As(state, new(why)) {
		return 0, n.say(ctx, before, g, &g.Status.Conditions, state)
	}
	wrong, err := n.countPorts(ctx, g)
	if err != nil {
		return 0, err
	}
	if state == nil {
		state = wrong
	}
	// Whether a host has contact is no event.
	return unready, n.say(ctx, before, g, &g.Status.Conditions, state)
}

// countPorts says of each address of a NATGateway where its ports are, and what is wrong.
func (n *network) countPorts(ctx context.Context, g *ovnv1alpha1.NATGateway) (wrong, err error) {
	object := objectKey(kindGateway, client.ObjectKeyFromObject(g))
	all := map[string]ovnv1alpha1.NATGatewayAddress{} // by address
	silent := map[string]bool{}
	for _, e := range n.book.about(object) {
		if e.Spec.Owner != string(g.UID) {
			continue
		}
		c := ovnv1alpha1.NATGatewayAddress{Address: e.Spec.Address, Free: 65536 - firstPiecePort}
		for _, x := range e.Spec.Pieces {
			c.Free -= x.Ports
			if x.Waits {
				c.Waiting += x.Ports
				continue
			}
			c.InUse += x.Ports
			is, known := silent[x.Host]
			if !known {
				hs, there, err := get(ctx, n.c, "", x.Host, &dataplanev1alpha1.HostState{})
				if err != nil {
					return nil, err
				}
				is = !there || !n.backend.Contact(hs)
				silent[x.Host] = is
			}
			if is {
				c.Silent += x.Ports
			}
		}
		all[e.Spec.Address] = c
	}
	var is []ovnv1alpha1.NATGatewayAddress
	for _, name := range g.Spec.Addresses {
		a, err := n.gatewayAddress(ctx, g, name)
		if err != nil {
			if !errors.As(err, new(why)) {
				return nil, err
			}
			if wrong == nil {
				wrong = err
			}
			is = append(is, ovnv1alpha1.NATGatewayAddress{Name: name})
			continue
		}
		c, there := all[a.Status.Address]
		if !there {
			if wrong == nil {
				wrong = because(reasonNotReady, "nobody can get ports of %s yet: some may still be those of somebody who had it before", a.Status.Address)
			}
			is = append(is, ovnv1alpha1.NATGatewayAddress{Name: name})
			continue
		}
		delete(all, a.Status.Address)
		c.Name = name
		is = append(is, c)
	}
	for _, address := range slices.Sorted(maps.Keys(all)) { // those that it does not name any more
		c := all[address]
		c.Draining, c.Free = true, 0
		if c.Name, err = n.nameOf(ctx, address); err != nil {
			return nil, err
		}
		if c.Name != "" {
			is = append(is, c)
		}
	}
	g.Status.Addresses = is
	n.gatewayMetrics(g)
	none := n.noForwarder(ctx, "no VM gets out")
	if none != nil && !errors.As(none, new(why)) {
		return nil, none
	}
	switch short := n.book.lacking(object); {
	case none != nil:
		return none, nil
	case wrong != nil:
		return wrong, nil
	case short > 0:
		return because(reasonFull, "%d times a VM asked for ports, and all are in use or wait after that. They are free again after a while. An address more in spec.addresses helps at once", short), nil
	}
	return nil, nil
}

// noForwarder is a why if there is no forwarder, with what follows from that.
func (n *network) noForwarder(ctx context.Context, so string) error {
	forwarders := &dataplanev1alpha1.TunnelHostList{}
	if err := n.c.List(ctx, forwarders, client.MatchingFields{isA: ""}, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	if len(forwarders.Items) == 0 {
		return because(reasonNoForwarder, "there is no forwarder, so %s. That is up to the operator", so)
	}
	return nil
}

// addressWith is the IPAddress that has a public address.
func (n *network) addressWith(ctx context.Context, address string) []reconcile.Request {
	c, there, err := get(ctx, n.c, "", record.ClaimName(record.ScopePublic, address), &recordv1alpha1.Claim{})
	p := strings.Split(c.Spec.Object, "/")
	if err != nil || !there || len(p) != 3 || p[0] != kindAddress {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: p[1], Name: p[2]}}}
}

// nameOf is the name of the IPAddress that has a public address.
func (n *network) nameOf(ctx context.Context, address string) (string, error) {
	c, there, err := get(ctx, n.c, "", record.ClaimName(record.ScopePublic, address), &recordv1alpha1.Claim{})
	if err != nil || !there {
		return "", err
	}
	return c.Spec.Object[strings.LastIndex(c.Spec.Object, "/")+1:], nil
}

// natPorts are the ports of a NATGateway, for an alert before a VM gets none. Of an address that it does not have any more, nobody gets
// any: those are not among the free ones.
var natPorts = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_nat_gateway_ports", Help: "Ports of the public addresses of a NATGateway, by state: in_use, waiting or free."},
	[]string{"namespace", "name", "family", "state"})

func init() { metrics.Registry.MustRegister(natPorts) }

func (n *network) gatewayMetrics(g *ovnv1alpha1.NATGateway) {
	for _, f := range []ovnv1alpha1.IPFamily{ovnv1alpha1.IPv4, ovnv1alpha1.IPv6} {
		sum, any := ovnv1alpha1.NATGatewayAddress{}, false
		for _, a := range g.Status.Addresses {
			if ip, err := netip.ParseAddr(a.Address); err == nil && ip.Is4() == (f == ovnv1alpha1.IPv4) {
				sum.InUse, sum.Waiting, sum.Free, any = sum.InUse+a.InUse, sum.Waiting+a.Waiting, sum.Free+a.Free, true
			}
		}
		for state, v := range map[string]int32{"in_use": sum.InUse, "waiting": sum.Waiting, "free": sum.Free} {
			if any {
				natPorts.WithLabelValues(g.Namespace, g.Name, string(f), state).Set(float64(v))
			} else {
				natPorts.DeleteLabelValues(g.Namespace, g.Name, string(f), state)
			}
		}
	}
}

func (n *network) inEffect(ctx context.Context, g *ovnv1alpha1.NATGateway) error {
	name := g.Spec.VPCRef.Name
	v, there, err := get(ctx, n.c, g.Namespace, name, &ovnv1alpha1.VPC{})
	if err != nil {
		return err
	}
	if err := usable(kindVPC, name, there, gone(v) && v.Status.ID == ""); err != nil {
		return err
	}
	counts, err := n.gatewayOf(ctx, g.Namespace, name)
	if err != nil {
		return err
	}
	if counts != nil && counts.UID != g.UID {
		return because(reasonTaken, "the VPC %s has the NATGateway %s, and only the oldest one counts", name, counts.Name)
	}
	state, _, err := get(ctx, n.c, "", string(v.Status.ID), &dataplanev1alpha1.VPCState{})
	if err != nil {
		return err
	}
	if state.Spec.NAT != n.wayOf(g) {
		return because(reasonNotReady, "the hosts are not told of it yet")
	}
	return nil
}
