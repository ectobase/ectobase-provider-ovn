// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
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
	return dataplanev1alpha1.NATType(g.Spec.Type), nil
}

// reconcileGateway says of a NATGateway whether it counts. What the hosts get is up to reconcileVPC.
func (n *network) reconcileGateway(ctx context.Context, key client.ObjectKey) error {
	g, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.NATGateway{})
	if err != nil || !there {
		return err
	}
	return n.say(ctx, g.DeepCopy(), g, &g.Status.Conditions, n.inEffect(ctx, g))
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
	if string(state.Spec.NAT) != string(g.Spec.Type) {
		return because(reasonNotReady, "the hosts are not told of it yet")
	}
	return nil
}
