// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

func tcp(port, end int32) v1alpha1.PortRange {
	return v1alpha1.PortRange{Protocol: "TCP", Port: port, EndPort: end}
}

func from(group string, ports ...v1alpha1.PortRange) v1alpha1.GroupRule {
	return v1alpha1.GroupRule{Group: group, Ports: ports}
}

func prefix(p string, ports ...v1alpha1.PortRange) v1alpha1.GroupRule {
	return v1alpha1.GroupRule{Prefix: p, Ports: ports}
}

// member is an interface at a host, with these groups.
func member(host string, n int32, groups ...string) v1alpha1.EndpointSpec {
	return v1alpha1.EndpointSpec{Subnet: "web", Number: n, Addresses: []string{fmt.Sprintf("10.0.1.%d", n), fmt.Sprintf("fd00:0:0:1::%d", n)}, Groups: groups, Place: at(host, "x")}
}

// said is what the groups of a VPC come to on h1, to be read.
func said(v VPC, most int) (rules, sets []string, left []v1alpha1.LeftOut) {
	rows, left, _ := groupsOf("h1", "v", v, most)
	names := []string{groupName("open", "v", ""), "OPEN", groupName("limited", "v", ""), "LIMITED"}
	for g := range v.Groups {
		names = append(names, groupName("g", "v", g), g, groupName("a4", "v", g), g+"4", groupName("a6", "v", g), g+"6")
	}
	read := strings.NewReplacer(names...)
	for _, g := range rows.ports {
		rules = append(rules, read.Replace(g.row.Name)+": "+strings.Join(g.members, " "))
		for _, a := range g.acls {
			rules = append(rules, read.Replace(fmt.Sprintf("%s %d %s", a.Direction, a.Priority, a.Match))+" "+a.Action)
		}
	}
	for _, s := range rows.sets {
		sets = append(sets, read.Replace(s.Name)+": "+strings.Join(s.Addresses, " "))
	}
	slices.Sort(rules)
	slices.Sort(sets)
	return rules, sets, left
}

func TestGroups(t *testing.T) {
	const open4 = "to-lport 1200 outport == @OPEN && ip4.src == {10.0.1.0/24} allow-related"
	const open6 = "to-lport 1200 outport == @OPEN && ip6.src == {fd00:0:0:1::/64, fe80::/10} allow-related"
	limit := "from-lport 1010 inport == @LIMITED && ip drop"
	groups := map[string]v1alpha1.GroupStateSpec{
		"db": {Ingress: []v1alpha1.GroupRule{
			from("web", tcp(5432, 0), tcp(6000, 6010)), from("web", tcp(80, 0), v1alpha1.PortRange{Protocol: "ICMP"}),
			prefix("192.0.2.0/24", v1alpha1.PortRange{Protocol: "UDP"}), prefix("::/0")}},
		"web":    {},
		"closed": {LimitsEgress: true},
		"out":    {LimitsEgress: true, Egress: []v1alpha1.GroupRule{from("web", tcp(443, 0)), prefix("0.0.0.0/0", v1alpha1.PortRange{Protocol: "UDP", Port: 53})}},
	}
	for _, c := range []struct {
		name        string
		endpoints   map[string]v1alpha1.EndpointSpec
		rules, sets []string
	}{
		{"without a group", map[string]v1alpha1.EndpointSpec{"a": member("h1", 2), "b": member("h2", 3), "c": {Subnet: "web", Number: 4}}, []string{"OPEN: a", open4, open6}, nil},
		{"a group that is not there", map[string]v1alpha1.EndpointSpec{"a": member("h1", 2, "gone")}, nil, nil},
		{"a group without rules", map[string]v1alpha1.EndpointSpec{"a": member("h1", 2, "web")}, []string{"web: a"}, nil},
		{"only elsewhere", map[string]v1alpha1.EndpointSpec{"a": member("h2", 2, "db")}, nil, nil},
		{"rules", map[string]v1alpha1.EndpointSpec{"a": member("h1", 2, "db"), "b": member("h2", 3, "web", "db"), "c": member("h1", 4, "web"), "d": {Subnet: "web", Addresses: []string{"10.0.1.9"}, Groups: []string{"web"}}},
			[]string{
				"db: a", "web: c",
				"to-lport 1200 outport == @db && ip4.src == $web4 && icmp4 allow-related",
				"to-lport 1200 outport == @db && ip6.src == $web6 && icmp6 allow-related",
				"to-lport 1200 outport == @db && ip4.src == $web4 && (tcp.dst == {80, 5432} || 6000 <= tcp.dst <= 6010) allow-related",
				"to-lport 1200 outport == @db && ip6.src == $web6 && (tcp.dst == {80, 5432} || 6000 <= tcp.dst <= 6010) allow-related",
				"to-lport 1200 outport == @db && ip4.src == 192.0.2.0/24 && udp allow-related",
				"to-lport 1200 outport == @db && ip6 allow-related",
			}, []string{"web4: 10.0.1.3 10.0.1.4 10.0.1.9", "web6: fd00:0:0:1::3 fd00:0:0:1::4"}},
		{"it may not send", map[string]v1alpha1.EndpointSpec{"a": member("h1", 2, "closed", "web")}, []string{"LIMITED: a", limit, "closed: a", "web: a"}, nil},
		{"it may send some", map[string]v1alpha1.EndpointSpec{"a": member("h1", 2, "out"), "b": member("h1", 3, "closed", "out"), "c": member("h1", 4)},
			[]string{
				"LIMITED: a b", limit, "OPEN: c", open4, open6, "closed: b", "out: a b",
				"from-lport 1200 inport == @out && ip4.dst == $web4 && tcp.dst == {443} allow-related",
				"from-lport 1200 inport == @out && ip6.dst == $web6 && tcp.dst == {443} allow-related",
				"from-lport 1200 inport == @out && ip4 && udp.dst == {53} allow-related",
			}, []string{"web4: ", "web6: "}},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := vpc([]subnet{web}, c.endpoints)
			v.Groups = groups
			rules, sets, left := said(v, 0)
			slices.Sort(c.rules)
			if !slices.Equal(rules, c.rules) {
				t.Errorf("the rules are\n%s\nnot\n%s", strings.Join(rules, "\n"), strings.Join(c.rules, "\n"))
			}
			if !slices.Equal(sets, c.sets) || left != nil {
				t.Errorf("the address sets are %q, not %q, and %v is left out", sets, c.sets, left)
			}
		})
	}
	// Two VPCs may have a group of the same name.
	if a, b := groupName("g", "v", "web"), groupName("g", "w", "web"); a == b || strings.Trim(a, "abcdefg_0123456789") != "" {
		t.Errorf("%s, %s", a, b)
	}
}

func TestPortsInARule(t *testing.T) {
	for _, c := range []struct {
		ports []v1alpha1.PortRange
		want  string
		masks int
	}{
		{[]v1alpha1.PortRange{tcp(80, 0), tcp(80, 80), tcp(80, 0)}, "tcp.dst == {80}", 1},
		{[]v1alpha1.PortRange{tcp(82, 0), tcp(80, 0), tcp(81, 0)}, "80 <= tcp.dst <= 82", 2},
		{[]v1alpha1.PortRange{tcp(10, 20), tcp(15, 30), tcp(12, 0)}, "10 <= tcp.dst <= 30", 6},
		{[]v1alpha1.PortRange{tcp(1, 65535)}, "1 <= tcp.dst <= 65535", 16},
		{[]v1alpha1.PortRange{tcp(80, 0), tcp(0, 0)}, "tcp", 1},
		{[]v1alpha1.PortRange{tcp(8, 15), tcp(32, 63), tcp(1, 0)}, "(tcp.dst == {1} || 8 <= tcp.dst <= 15 || 32 <= tcp.dst <= 63)", 3},
	} {
		if got, masks := portMatch("tcp", c.ports); got != c.want || masks != c.masks {
			t.Errorf("%v: %s with %d, not %s with %d", c.ports, got, masks, c.want, c.masks)
		}
	}
}

// What does not fit stays out, the largest first, and is reported.
func TestTooLarge(t *testing.T) {
	v := vpc([]subnet{web}, map[string]v1alpha1.EndpointSpec{"a": member("h1", 2, "db", "web"), "b": member("h2", 3, "small")})
	for i := range int32(100) {
		v.Endpoints[fmt.Sprint("x", i)] = member("h2", 10+i, "big")
	}
	v.Groups = map[string]v1alpha1.GroupStateSpec{
		"big": {}, "small": {},
		"db":  {Ingress: []v1alpha1.GroupRule{from("big", tcp(1, 0)), from("small"), prefix("10.0.0.0/8")}},
		"web": {LimitsEgress: true, Egress: []v1alpha1.GroupRule{from("big")}},
	}
	all := []v1alpha1.LeftOut{{Group: "v.db", Peers: []string{"big"}}, {Group: "v.web", Peers: []string{"big"}}}
	for most, want := range map[int][]v1alpha1.LeftOut{0: nil, 1000: nil, 600: all[:1], 100: all} {
		rules, sets, left := said(v, most)
		if !reflect.DeepEqual(left, want) {
			t.Errorf("of %d flows: %v is left out, not %v", most, left, want)
		}
		if n := strings.Count(strings.Join(rules, "\n"), "$big"); n != 4-2*len(want) {
			t.Errorf("of %d flows: %d rules name the large group", most, n)
		}
		if there := slices.ContainsFunc(sets, func(s string) bool { return strings.HasPrefix(s, "big") }); there != (len(want) < 2) {
			t.Errorf("of %d flows: the address sets are %q", most, sets)
		}
		// Who may not send all, still may not.
		if !slices.Contains(rules, "from-lport 1010 inport == @LIMITED && ip drop") {
			t.Errorf("of %d flows: it may send everything", most)
		}
	}
}

// Everything is closed that no rule opens: it is written on the switch, so a port that is in no port
// group is closed too.
func TestClosed(t *testing.T) {
	rows, err := rowsOf("h1", "v", vpc([]subnet{web}, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []acl{
		{Direction: "to-lport", Priority: 1000, Match: "1", Action: "drop"},
		{Direction: "to-lport", Priority: 1100, Match: `arp || outport == "switch-web"`, Action: "allow"},
		{Direction: "from-lport", Priority: 1000, Match: "ip", Action: "allow-related", Options: afterBalancer},
	} {
		if rows.switches["web"].acls[want.key()] == nil {
			t.Errorf("there is no rule %s", want.key())
		}
	}
}
