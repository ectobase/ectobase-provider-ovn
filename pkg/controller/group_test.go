// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// group lets in who is in one of the peers, which are names of groups.
func group(name, vpc string, peers ...string) *ovnv1alpha1.SecurityGroup {
	g := &ovnv1alpha1.SecurityGroup{ObjectMeta: at("tenant", name), Spec: ovnv1alpha1.SecurityGroupSpec{VPCRef: ovnv1alpha1.LocalReference{Name: vpc}}}
	for _, p := range peers {
		g.Spec.Ingress = append(g.Spec.Ingress, ovnv1alpha1.IngressRule{From: ovnv1alpha1.Peer{Group: &ovnv1alpha1.LocalReference{Name: p}}, Ports: []ovnv1alpha1.PortRange{{Protocol: "TCP", Port: 5432}}})
	}
	return g
}

func grouped(name, subnet string, groups ...string) *ovnv1alpha1.NetworkInterface {
	i := nic("tenant", name, subnet)
	i.Spec.SecurityGroups = groups
	return i
}

// edit changes an object of the user.
func edit[T client.Object](w *world, o T, f func(T)) {
	w.Helper()
	eventually(w, "a change of "+o.GetName(), func() error {
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(o), o); err != nil {
			return err
		}
		f(o)
		return w.own.Update(w.Context(), o)
	})
}

// hostsHave waits until the hosts are told this of a group; nil: that there is none.
func (w *world) hostsHave(v *ovnv1alpha1.VPC, name string, want *dataplanev1alpha1.GroupStateSpec) {
	w.Helper()
	g := &dataplanev1alpha1.GroupState{}
	g.Name = dataplane.GroupStateName(v.Status.ID, name)
	eventually(w, "the hosts know the group "+name, func() error {
		if want == nil {
			return isGone(w.Context(), w.own, g)
		}
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(g), g); err != nil {
			return err
		}
		want.VPC, want.Group = v.Status.ID, name
		if !equality.Semantic.DeepEqual(g.Spec, *want) {
			return fmt.Errorf("they have %+v, not %+v", g.Spec, *want)
		}
		return nil
	})
}

// isIn waits until the hosts have an interface in these groups.
func (w *world) isIn(i *ovnv1alpha1.NetworkInterface, groups ...string) {
	w.Helper()
	eventually(w, fmt.Sprintf("the hosts have %s in %v", i.Name, groups), func() error {
		e := &dataplanev1alpha1.Endpoint{}
		if err := w.own.Get(w.Context(), client.ObjectKey{Name: string(i.Status.ID)}, e); err != nil {
			return err
		}
		if !slices.Equal(e.Spec.Groups, groups) {
			return fmt.Errorf("it is in %v", e.Spec.Groups)
		}
		return nil
	})
}

func from(groups ...string) *dataplanev1alpha1.GroupStateSpec {
	s := &dataplanev1alpha1.GroupStateSpec{}
	for _, g := range groups {
		s.Ingress = append(s.Ingress, dataplanev1alpha1.GroupRule{Group: g, Ports: []dataplanev1alpha1.PortRange{{Protocol: "TCP", Port: 5432}}})
	}
	return s
}

// The hosts get the groups of a VPC, and which interface is in which. Both can change while VMs run. What
// cannot be in effect is closed, and the user reads why.
func TestGroups(t *testing.T) {
	w, v, s := tenant(t)
	web, db, i := group("web", "main"), group("db", "main", "web", "db"), grouped("nic", "web", "db")
	w.create(web, db, i)
	w.ready(reasonAvailable, web, db, i)
	w.hostsHave(v, "web", from())
	w.hostsHave(v, "db", from("web", "db"))
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	end := m.stays(2)
	w.isIn(i, "db")

	edit(w, i, func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = []string{"db", "web"} })
	w.isIn(i, "db", "web")
	edit(w, web, func(g *ovnv1alpha1.SecurityGroup) {
		g.Spec.Ingress = []ovnv1alpha1.IngressRule{{From: ovnv1alpha1.Peer{Prefix: "192.0.2.0/24"}}}
		g.Spec.Egress = &[]ovnv1alpha1.EgressRule{}
	})
	w.hostsHave(v, "web", &dataplanev1alpha1.GroupStateSpec{Ingress: []dataplanev1alpha1.GroupRule{{Prefix: "192.0.2.0/24"}}, LimitsEgress: true})
	edit(w, web, func(g *ovnv1alpha1.SecurityGroup) {
		g.Spec.Ingress, g.Spec.Egress = nil, &[]ovnv1alpha1.EgressRule{{To: ovnv1alpha1.Peer{Group: &ovnv1alpha1.LocalReference{Name: "db"}}}}
	})
	w.hostsHave(v, "web", &dataplanev1alpha1.GroupStateSpec{LimitsEgress: true, Egress: []dataplanev1alpha1.GroupRule{{Group: "db"}}})

	// It is deleted while an interface and a rule name it.
	must(t, w.own.Delete(t.Context(), web))
	w.hostsHave(v, "web", nil)
	w.hostsHave(v, "db", from("db"))
	w.ready(reasonMissing, db)
	w.says(db, "SecurityGroup web")
	w.ready("GroupNotFound", i)
	w.says(i, "SecurityGroup web")
	w.isIn(i, "db", "web") // it may come back
	end()
	m.off() // and the VM can start again, also with a new grant
	m.give("b", 2000, nil)
	eventually(t, "it is delegated again", m.delegated)
	m.start(2001, "h2", active)
	eventually(t, "it is on the network", func() error { return m.on(2001) })
	w.isIn(i, "db", "web")
	w.create(group("web", "main"))
	w.ready(reasonAvailable, db, i)
	w.hostsHave(v, "db", from("web", "db"))

	// A new VM is told of a name that is wrong.
	wrong := grouped("wrong", "web", "wbe")
	w.create(wrong)
	w.ready("GroupNotFound", wrong)
	x := w.machine("tenant", "new", kindInterface, "wrong")
	x.give("a", 1, nil)
	x.waits("SecurityGroup wbe")
	edit(w, wrong, func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = []string{"web"} })
	eventually(t, "it is given", x.delegated)

	// Neither an interface nor a rule gets anything of a group of another VPC.
	w.create(vpc("tenant", "second"), group("far", "second", "web"), group("near", "main", "far"))
	far, near := group("far", ""), group("near", "")
	w.ready(reasonMissing, far, near)
	w.says(near, "of the VPC second")
	w.hostsHave(v, "near", from())
	w.hostsHave(v, "far", nil)
	edit(w, wrong, func(i *ovnv1alpha1.NetworkInterface) { i.Spec.SecurityGroups = []string{"far"} })
	w.ready("GroupNotFound", wrong)
	w.says(wrong, "of the VPC second")

	w.create(group("lost", "nowhere"))
	w.ready(reasonMissing, group("lost", ""))

	x.down()
	m.down()
	for _, name := range []string{"web", "db", "far", "near", "lost"} {
		must(t, w.own.Delete(t.Context(), group(name, "")))
	}
	for _, o := range []client.Object{i, wrong, s, v, vpc("tenant", "second")} {
		must(t, w.own.Delete(t.Context(), o))
	}
	w.nothing()
}

// The user reads what of a group hosts leave out, and for how long.
func TestGroupTooLarge(t *testing.T) {
	w, v, _ := tenant(t)
	web, db := group("web", "main"), group("db", "main", "web")
	w.create(web, db)
	w.ready(reasonAvailable, web, db)
	leave := func(peers ...string) {
		var left []dataplanev1alpha1.LeftOut
		if len(peers) > 0 {
			left = []dataplanev1alpha1.LeftOut{{Group: dataplane.GroupStateName(v.Status.ID, "db"), Peers: peers}}
		}
		for _, h := range []string{"h1", "h2"} {
			w.cells["a"].hosts[h].leftOut.Store(&left)
		}
	}
	leave("web", "10.0.0.0/8")
	w.ready("TooLarge", db)
	w.says(db, "2 hosts")
	w.says(db, "10.0.0.0/8, web")
	w.ready(reasonAvailable, web)
	leave()
	w.ready(reasonAvailable, db)
}

// A backup lacks an interface that a VM uses, or its groups, or all of it. It is never open to more than the
// user said: it is made again with its groups, and one that is not there allows nothing.
func TestGroupsRestored(t *testing.T) {
	for name, c := range map[string]struct{ lost []string }{
		"the interface": {[]string{"networkinterfaces"}},
		"its groups":    {[]string{"securitygroups", "groupstates"}},
		"all of it":     {[]string{"networkinterfaces", "securitygroups", "groupstates", "endpoints", "interfacerecords", "vpcs", "subnets", "ipaddresses", "vpcstates", "claims"}},
	} {
		t.Run(name, func(t *testing.T) {
			w, v, _ := tenant(t)
			i := grouped("nic", "web", "db")
			w.create(group("db", "main", "db"), i)
			w.ready(reasonAvailable, i)
			m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
			w.isIn(i, "db")
			end := m.stays(2)
			w.restore(w.backup().without(c.lost...))
			w.lead()
			w.served()
			w.isIn(i, "db")
			lost := slices.Contains(c.lost, "securitygroups")
			if lost {
				w.ready("GroupNotFound", i)
				w.create(group("db", "main", "db"))
			}
			w.ready(reasonAvailable, i, group("db", ""))
			if !slices.Equal(i.Spec.SecurityGroups, []string{"db"}) {
				t.Errorf("it is in %v", i.Spec.SecurityGroups)
			}
			w.hostsHave(v, "db", from("db"))
			end()
		})
	}
}

// A GroupState of a backup, whose group was deleted meanwhile or is of a VPC that is gone, goes.
func TestGroupStateGoes(t *testing.T) {
	w, v, _ := tenant(t)
	db := group("db", "main")
	w.create(db)
	w.hostsHave(v, "db", from())
	w.restore(w.backup().without("securitygroups"))
	w.lead()
	w.served()
	w.hostsHave(v, "db", nil)
}
