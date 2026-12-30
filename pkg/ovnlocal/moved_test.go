// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"fmt"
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
	rows.groups, _, _ = groupsOf("h1", "v", v, 0)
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
	for _, kind := range []string{helped, helpedFree, marked, markedOut, unasked} {
		if r.groups.has(groupName(kind, "v", ""), "vm") {
			in = append(in, kind)
		}
	}
	for _, g := range []string{"db", "web", "more", "out"} {
		if r.groups.has(groupName("answers", "v", g), "vm") {
			in = append(in, g)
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
	const in, out, over = "helped helpedfree marked unasked db", "helped marked markedout out", "marked unasked"
	const open = "helped helpedfree marked"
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
		{"the time is over", []string{"db"}, func(*VPC) {}, HelpOver, in, over},
		{"without a group", nil, func(*VPC) {}, HelpGoesOn, open, open},
		{"it may not send all", []string{"db", "out"}, func(*VPC) {}, HelpGoesOn, "helped marked markedout db out", "helped marked markedout db out"},
		{"it may not send all, and the time is over", []string{"db", "out"}, func(*VPC) {}, HelpOver, "helped marked markedout db out", "marked markedout"},
		{"it gets a right", []string{"db"}, func(v *VPC) {
			g := v.Groups["db"]
			g.Ingress = append(g.Ingress, prefix("::/0"))
			v.Groups["db"] = g
		}, HelpGoesOn, in, in},
		{"a peer comes", []string{"db"}, func(v *VPC) { v.Endpoints["new"] = member("h2", 9, "web") }, HelpGoesOn, in, in},
		{"it gets a group", []string{"db"}, func(v *VPC) { *v = network("db", "more") }, HelpGoesOn, in, "helped helpedfree marked unasked db more"},
		{"somebody else is at the peer's host", []string{"db"}, func(v *VPC) { v.Endpoints["other"] = member("h1", 9, "more") }, HelpGoesOn, in, in},

		{"a rule goes", []string{"db"}, func(v *VPC) { v.Groups["db"] = v1alpha1.GroupStateSpec{Ingress: rules()["db"].Ingress[1:]} }, HelpGoesOn, in, over},
		{"a rule gets narrower", []string{"db"}, func(v *VPC) {
			v.Groups["db"] = v1alpha1.GroupStateSpec{Ingress: []v1alpha1.GroupRule{from("web", tcp(81, 0)), prefix("192.0.2.0/24")}}
		}, HelpGoesOn, in, over},
		{"a peer leaves the group", []string{"db"}, func(v *VPC) { v.Endpoints["third"] = member("h2", 4) }, HelpGoesOn, in, over},
		{"the last peer leaves", []string{"db"}, func(v *VPC) { delete(v.Endpoints, "peer"); delete(v.Endpoints, "third") }, HelpGoesOn, in, over},
		{"the group is gone", []string{"db"}, func(v *VPC) { delete(v.Groups, "db") }, HelpGoesOn, in, over},
		{"it leaves a group", []string{"db", "more"}, func(v *VPC) { *v = network("db") }, HelpGoesOn, in + " more", over},
		{"it gets its first group", nil, func(v *VPC) { *v = network("web") }, HelpGoesOn, open, over},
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
	if got := written(t, network("db"), HelpGoesOn, &vpcRows{}).helped(); got != over {
		t.Errorf("after the loss of the database it is in %q", got)
	}
}

// The help comes after every rule, and before every drop. A VM that may send everything gets all answers. Any other
// one gets and gives those of its rules, if they fit.
func TestHelpRules(t *testing.T) {
	v := vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{"vm": member("h1", 2, "db", "out"), "stays": member("h1", 5, "db", "out"), "peer": member("h2", 3, "web")})
	v.Endpoints["free"] = member("h1", 4, "db")
	for name, e := range v.Endpoints {
		if e.Place = at(e.Place.Host, name); name == "vm" || name == "free" {
			e.Place.Attachment = "moved " + name
		}
		v.Endpoints[name] = e
	}
	v.Groups = map[string]v1alpha1.GroupStateSpec{
		"db":  {Ingress: []v1alpha1.GroupRule{from("web", tcp(80, 0), tcp(6000, 6010), v1alpha1.PortRange{Protocol: "UDP"}), prefix("::/0")}},
		"out": {LimitsEgress: true, Egress: []v1alpha1.GroupRule{from("web", tcp(443, 0)), prefix("192.0.2.0/24", v1alpha1.PortRange{Protocol: "ICMP"})}},
	}
	names := []string{groupName("a4", "v", "web"), "web4", groupName("a6", "v", "web"), "web6"}
	for _, g := range []string{"db", "out"} {
		names = append(names, groupName("answers", "v", g), g)
	}
	for _, kind := range []string{helped, helpedFree, marked, markedOut, unasked} {
		names = append(names, groupName(kind, "v", ""), kind)
	}
	read := strings.NewReplacer(names...)
	const answer = " && tcp.dst >= 32768 && tcp.flags[1] == 0\" allow-related "
	is := []string{
		"helped: free vm", "helpedfree: free", "marked: free vm", "markedout: vm", "unasked: free", "db: free vm", "out: vm",
		`from-lport 1005 "inport == @unasked && ct.new && tcp.src < 32768 && tcp.dst >= 32768 && tcp.flags[1] == 0" drop 0`,
		`to-lport 1020 "outport == @helpedfree` + answer + "77",
		`to-lport 1010 "outport == @marked && tcp.flags[1] == 0 && ct.est && ct_label.label == 77" allow-related 0`,
		`from-lport 1020 "inport == @markedout && tcp.flags[1] == 0 && ct.est && ct_label.label == 78" allow-related 0`,
	}
	small := []string{`from-lport 1030 "inport == @db && ip6` + answer + "78"}
	middle := []string{`to-lport 1020 "outport == @out && ip4.src == $web4 && tcp.src == {443}` + answer + "77", `to-lport 1020 "outport == @out && ip6.src == $web6 && tcp.src == {443}` + answer + "77"}
	large := []string{
		`from-lport 1030 "inport == @db && ip4.dst == $web4 && (tcp.src == {80} || 6000 <= tcp.src <= 6010)` + answer + "78",
		`from-lport 1030 "inport == @db && ip6.dst == $web6 && (tcp.src == {80} || 6000 <= tcp.src <= 6010)` + answer + "78",
	}
	_, room, _, _ := fit(rulesOfAll(v), "v", 100_000)
	all := 100_000 - room
	for most, want := range map[int][]string{
		0: slices.Concat(is, small, middle, large), 2 * all: slices.Concat(is, small, middle, large), all + 25: slices.Concat(is, small, middle), all + 10: slices.Concat(is, small), all: is,
	} {
		rows, left, _ := groupsOf("h1", "v", v, most)
		rows.help("h1", "v", v, map[string]Help{"moved vm": HelpBegins, "moved free": HelpBegins}, &vpcRows{})
		if left != nil {
			t.Errorf("of %d flows, %v is left out", most, left)
		}
		var got []string
		for name, g := range rows.ports {
			if name = read.Replace(name); strings.Contains(name, "_") {
				continue // not of the help
			}
			got = append(got, name+": "+strings.Join(g.members, " "))
			for _, a := range g.acls {
				if after := a.Options["apply-after-lb"] == "true"; after != (a.Direction == "from-lport") {
					t.Errorf("OVN goes through this rule before or after the load balancers, and not with the others: %s", a.key())
				}
				got = append(got, read.Replace(strings.TrimSuffix(a.key(), fmt.Sprintf(" %q", a.Options))))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("of %d flows, where the rules take %d: the help is\n%s\nnot\n%s", most, all, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	if inDrop >= inMarked || inMiddle >= inRule || inMarked >= inMiddle || outDrop >= outMarked || outMarked >= outMiddle || outMiddle >= outRule || outAll >= outAnswer || outAnswer >= outDrop || outRule >= noMcast {
		t.Error("the priorities are in the wrong order")
	}
}

// rulesOfAll are the rules of a VPC with their flows.
func rulesOfAll(v VPC) []*peerRules {
	rows, _, _ := groupsOf("h1", "v", v, 0)
	return rows.rules
}
