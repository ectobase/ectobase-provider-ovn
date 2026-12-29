// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"slices"
	"strings"
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// written is the database after a State for a VPC, that had have before.
func written(t *testing.T, v VPC, help Help, have *vpcRows) *vpcRows {
	t.Helper()
	rows, err := rowsOf("h1", "v", v, nil)
	if err != nil {
		t.Fatal(err)
	}
	rows.groups, _ = groupsOf("h1", "v", v, 0)
	moved := map[string]Help{}
	if help != 0 {
		moved["x"] = help
	}
	rows.groups.help("h1", "v", v, moved, have)
	for _, s := range rows.switches {
		for name, p := range s.ports {
			p.UUID = "uuid of " + name
		}
	}
	for _, g := range rows.groups.ports {
		for _, m := range g.members {
			g.row.Ports = append(g.row.Ports, "uuid of "+m)
		}
	}
	return rows
}

// helped says in which groups of the help the VM is.
func (r *vpcRows) helped() string {
	var in []string
	for _, h := range helpGroups {
		for _, kind := range []string{h.during, h.after} {
			if r.groups.has(groupName(kind, "v", ""), "vm") {
				in = append(in, kind)
			}
		}
	}
	return strings.Join(in, " ")
}

func TestHelpAfterMove(t *testing.T) {
	type groups = map[string]v1alpha1.GroupStateSpec
	rules := func() groups {
		return groups{
			"db":  {Ingress: []v1alpha1.GroupRule{from("web", tcp(80, 0)), prefix("192.0.2.0/24")}},
			"web": {}, "more": {Ingress: []v1alpha1.GroupRule{from("db")}},
			"out": {LimitsEgress: true, Egress: []v1alpha1.GroupRule{from("web")}},
		}
	}
	network := func(groups ...string) VPC {
		v := vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{"vm": member("h1", 2, groups...), "peer": member("h2", 3, "web"), "third": member("h2", 4, "web")})
		v.Groups = rules()
		return v
	}
	const in, out = "middle marked", "middle marked middleout markedout"
	for _, c := range []struct {
		name   string
		groups []string
		then   func(v *VPC)
		help   Help // then
		first  string
		want   string
	}{
		{"nothing changes", []string{"db"}, func(*VPC) {}, HelpGoesOn, in, in},
		{"it could not write down that it began", []string{"db"}, func(*VPC) {}, HelpBegins, in, in},
		{"the time is over", []string{"db"}, func(*VPC) {}, HelpOver, in, "marked"},
		{"without a group", nil, func(*VPC) {}, HelpGoesOn, in, in},
		{"it may not send all", []string{"db", "out"}, func(*VPC) {}, HelpGoesOn, out, out},
		{"it may not send all, and the time is over", []string{"db", "out"}, func(*VPC) {}, HelpOver, out, "marked markedout"},
		{"it gets a right", []string{"db"}, func(v *VPC) {
			g := v.Groups["db"]
			g.Ingress = append(g.Ingress, prefix("::/0"))
			v.Groups["db"] = g
		}, HelpGoesOn, in, in},
		{"a peer comes", []string{"db"}, func(v *VPC) { v.Endpoints["new"] = member("h2", 9, "web") }, HelpGoesOn, in, in},
		{"it gets a group", []string{"db"}, func(v *VPC) { *v = network("db", "more") }, HelpGoesOn, in, in},
		{"somebody else is at the peer's host", []string{"db"}, func(v *VPC) { v.Endpoints["other"] = member("h1", 9, "more") }, HelpGoesOn, in, in},

		{"a rule goes", []string{"db"}, func(v *VPC) { v.Groups["db"] = v1alpha1.GroupStateSpec{Ingress: rules()["db"].Ingress[1:]} }, HelpGoesOn, in, "marked"},
		{"a rule gets narrower", []string{"db"}, func(v *VPC) {
			v.Groups["db"] = v1alpha1.GroupStateSpec{Ingress: []v1alpha1.GroupRule{from("web", tcp(81, 0)), prefix("192.0.2.0/24")}}
		}, HelpGoesOn, in, "marked"},
		{"a peer leaves the group", []string{"db"}, func(v *VPC) { v.Endpoints["third"] = member("h2", 4) }, HelpGoesOn, in, "marked"},
		{"the last peer leaves", []string{"db"}, func(v *VPC) { delete(v.Endpoints, "peer"); delete(v.Endpoints, "third") }, HelpGoesOn, in, "marked"},
		{"the group is gone", []string{"db"}, func(v *VPC) { delete(v.Groups, "db") }, HelpGoesOn, in, "marked"},
		{"it leaves a group", []string{"db", "more"}, func(v *VPC) { *v = network("db") }, HelpGoesOn, in, "marked"},
		{"it gets its first group", nil, func(v *VPC) { *v = network("web") }, HelpGoesOn, in, "marked"},
		{"it may not send all any more", []string{"db"}, func(v *VPC) { *v = network("db", "out") }, HelpGoesOn, in, "marked markedout"},
		{"it may send less", []string{"out"}, func(v *VPC) { v.Groups["out"] = v1alpha1.GroupStateSpec{LimitsEgress: true} }, HelpBegins, out, "marked markedout"},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := network(c.groups...)
			// Before, it is on the host that it comes from.
			there := network(c.groups...)
			there.Endpoints["vm"] = member("h2", 2, c.groups...)
			first := written(t, v, HelpBegins, written(t, there, 0, &vpcRows{}))
			if got := first.helped(); got != c.first {
				t.Fatalf("at first it is in %q, not %q", got, c.first)
			}
			if again := written(t, v, HelpGoesOn, first); again.helped() != c.first {
				t.Fatalf("the next time it is in %q", again.helped())
			}
			c.then(&v)
			second := written(t, v, c.help, first)
			if got := second.helped(); got != c.want {
				t.Errorf("then it is in %q, not %q", got, c.want)
			}
			// What ended does not come back.
			if third := written(t, v, c.help, second); third.helped() != c.want {
				t.Errorf("after that it is in %q", third.helped())
			}
		})
	}
	// Who did not come with a live move gets no help, and none begins later, for example as a database began empty.
	if got := written(t, network("db"), 0, &vpcRows{}).helped(); got != "" {
		t.Errorf("a VM that just starts is in %q", got)
	}
	if got := written(t, network("db"), HelpGoesOn, &vpcRows{}).helped(); got != "marked" {
		t.Errorf("after the loss of the database it is in %q", got)
	}
}

// The help comes after every rule, and before every drop.
func TestHelpRules(t *testing.T) {
	v := vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{"vm": member("h1", 2, "out")})
	v.Groups = map[string]v1alpha1.GroupStateSpec{"out": {LimitsEgress: true}}
	rows := written(t, v, HelpBegins, &vpcRows{})
	read := strings.NewReplacer(groupName("middle", "v", ""), "during", groupName("marked", "v", ""), "after", groupName("middleout", "v", ""), "during", groupName("markedout", "v", ""), "after")
	var got []string
	for _, h := range helpGroups {
		for _, kind := range []string{h.during, h.after} {
			for _, a := range rows.groups.ports[groupName(kind, "v", "")].acls {
				got = append(got, read.Replace(a.key()))
			}
		}
	}
	want := []string{
		`to-lport 1020 "outport == @during && tcp.flags[1] == 0" allow-related 77`,
		`to-lport 1010 "outport == @after && tcp.flags[1] == 0 && ct.est && ct_label.label == 77" allow-related 0`,
		`from-lport 1030 "inport == @during && tcp.flags[1] == 0" allow-related 78`,
		`from-lport 1020 "inport == @after && tcp.flags[1] == 0 && ct.est && ct_label.label == 78" allow-related 0`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("the rules are\n%s\nnot\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if inDrop >= inMarked || inMiddle >= inRule || inMarked >= inMiddle || outDrop >= outMarked || outMarked >= outMiddle || outMiddle >= outRule || outAll >= outDrop || outRule >= noMcast {
		t.Error("the priorities are in the wrong order")
	}
}
