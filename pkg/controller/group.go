// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// reconcileGroup passes a SecurityGroup on to the hosts, and says which of its rules are not in effect.
// reconcileGroupState takes it from the hosts when it is deleted.
func (n *network) reconcileGroup(ctx context.Context, key client.ObjectKey) error {
	g, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.SecurityGroup{})
	if err != nil || !there {
		return err
	}
	return n.say(ctx, g.DeepCopy(), g, &g.Status.Conditions, n.groupOf(ctx, g))
}

func (n *network) groupOf(ctx context.Context, g *ovnv1alpha1.SecurityGroup) error {
	v, there, err := get(ctx, n.c, g.Namespace, g.Spec.VPCRef.Name, &ovnv1alpha1.VPC{})
	if err != nil {
		return err
	}
	if err := usable(kindVPC, g.Spec.VPCRef.Name, there, gone(v) && v.Status.ID == ""); err != nil {
		return err
	}
	if v.Status.ID == "" {
		return because(reasonNotReady, "the VPC %s: it was not looked at yet", v.Name)
	}
	want := dataplanev1alpha1.GroupStateSpec{VPC: v.Status.ID, Group: g.Name, LimitsEgress: g.Spec.Egress != nil}
	problems := sets.New[string]()
	var errs error
	add := func(to *[]dataplanev1alpha1.GroupRule, p ovnv1alpha1.Peer, ports []ovnv1alpha1.PortRange) {
		r := dataplanev1alpha1.GroupRule{Prefix: p.Prefix}
		if p.Group != nil {
			r.Group = p.Group.Name
			if missing, err := n.noGroup(ctx, g.Namespace, v.Name, r.Group); err != nil {
				errs = err
				return
			} else if missing != "" {
				problems.Insert(missing)
				return
			}
		}
		for _, x := range ports {
			r.Ports = append(r.Ports, dataplanev1alpha1.PortRange{Protocol: string(x.Protocol), Port: x.Port, EndPort: x.EndPort})
		}
		*to = append(*to, r)
	}
	for _, r := range g.Spec.Ingress {
		add(&want.Ingress, r.From, r.Ports)
	}
	for _, r := range ptr.Deref(g.Spec.Egress, nil) {
		add(&want.Egress, r.To, r.Ports)
	}
	if errs != nil {
		return errs
	}
	name := dataplane.GroupStateName(v.Status.ID, g.Name)
	state, there, err := get(ctx, n.live, "", name, &dataplanev1alpha1.GroupState{})
	switch {
	case err != nil:
	case !there:
		err = n.c.Create(ctx, &dataplanev1alpha1.GroupState{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: want})
	case !equality.Semantic.DeepEqual(state.Spec, want):
		state.Spec = want
		err = n.c.Update(ctx, state)
	}
	if err != nil {
		return err
	}
	large, err := n.tooLarge(ctx, name)
	if err != nil {
		return err
	}
	switch why := sets.List(problems); {
	case len(why) > 0:
		return because(reasonMissing, "Rules that are not in effect: %s", strings.Join(append(why, large...), "; "))
	case len(large) > 0:
		return because(reasonTooLarge, "Rules that are not in effect: %s", large[0])
	}
	return nil
}

// tooLarge says what hosts leave out of a group.
func (n *network) tooLarge(ctx context.Context, state string) ([]string, error) {
	hosts, peers := &dataplanev1alpha1.HostStateList{}, sets.New[string]()
	if err := n.c.List(ctx, hosts, client.MatchingFields{leavesOut: state}); err != nil || len(hosts.Items) == 0 {
		return nil, err
	}
	for _, h := range hosts.Items {
		for _, l := range h.Status.LeftOut {
			if l.Group == state {
				peers.Insert(l.Peers...)
			}
		}
	}
	return []string{fmt.Sprintf("the groups of the VPC are too large for %d hosts, which leave out the rules for %s. A prefix takes much less than a group", len(hosts.Items), some(sets.List(peers)))}, nil
}

// noGroup says why a group cannot be named in a VPC, or "".
func (n *network) noGroup(ctx context.Context, ns, vpc, name string) (string, error) {
	g, there, err := get(ctx, n.c, ns, name, &ovnv1alpha1.SecurityGroup{})
	switch {
	case err != nil:
		return "", err
	case !there:
		return "there is no SecurityGroup " + name, nil
	case g.Spec.VPCRef.Name != vpc:
		return fmt.Sprintf("the SecurityGroup %s is of the VPC %s", name, g.Spec.VPCRef.Name), nil
	}
	return "", nil
}

// reconcileGroupState takes a group from the hosts that is not there any more. It allows nothing then,
// to whoever still names it.
func (n *network) reconcileGroupState(ctx context.Context, name string) error {
	state, there, err := get(ctx, n.c, "", name, &dataplanev1alpha1.GroupState{})
	if err != nil || !there {
		return err
	}
	vpcs := &ovnv1alpha1.VPCList{}
	if err := n.c.List(ctx, vpcs, client.MatchingFields{byID: string(state.Spec.VPC)}); err != nil {
		return err
	}
	for _, v := range vpcs.Items {
		g, there, err := get(ctx, n.live, v.Namespace, state.Spec.Group, &ovnv1alpha1.SecurityGroup{})
		if err != nil || there && g.Spec.VPCRef.Name == v.Name && v.Status.ID == state.Spec.VPC {
			return err
		}
	}
	return client.IgnoreNotFound(n.c.Delete(ctx, state, client.Preconditions{UID: &state.UID, ResourceVersion: &state.ResourceVersion}))
}

// intoGroups tells the hosts the groups of an interface that is on the network, or will be.
func (n *network) intoGroups(ctx context.Context, i *ovnv1alpha1.NetworkInterface) error {
	if i.Status.ID == "" {
		return nil
	}
	ep, there, err := get(ctx, n.c, "", string(i.Status.ID), &dataplanev1alpha1.Endpoint{})
	if err != nil || !there || slices.Equal(ep.Spec.Groups, i.Spec.SecurityGroups) {
		return err
	}
	ep.Spec.Groups = i.Spec.SecurityGroups
	return client.IgnoreNotFound(n.c.Update(ctx, ep))
}

// groupsOf are the groups that an interface has now, for its new Endpoint. Those of the context are from when
// the VM got the interface: they only count if a restore lost it.
func (n *network) groupsOf(ctx context.Context, c ovncontext.Context) ([]string, error) {
	i, there, err := get(ctx, n.live, c.Namespace, c.Interface.Name, &ovnv1alpha1.NetworkInterface{})
	if err != nil {
		return nil, err
	}
	if !there || i.Status.ID != c.Interface.UID {
		return c.Groups, nil
	}
	return i.Spec.SecurityGroups, nil
}
