// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"math/bits"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// The priorities of the rules. What no rule allows is dropped by one that is written on the switch, not by
// OVN's default: only so does an open connection end when the rule for it goes. A drop on the
// switch also closes a port that is in no port group.
const (
	inDrop   = 1000 // to a VM: nothing ...
	inMarked = 1010 // ... but after a live move the connections with a mark ...
	inMiddle = 1020 // ... and those that get one ...
	inAlways = 1100 // ... and ARP, and what goes to the router ...
	inRule   = 1200 // ... and what a rule allows: before the help, as a connection with a right gets no mark

	outAll    = 1000 // from a VM: everything ...
	outAnswer = 1005 // ... but after a live move no answer that no rule allows ...
	outDrop   = 1010 // ... but if one of its groups limits it nothing ...
	outMarked = 1020 // ... but, as above, those with a mark ...
	outMiddle = 1030 // ... and those that get one ...
	outRule   = 1200 // ... and what a rule allows
	noMcast   = 3000 // never
	outAlways = 3001 // always
)

// afterBalancer lets a rule for what comes from a VM see where it goes in the end, and not the address of a load
// balancer. All of them have it, as OVN goes through the others before.
var afterBalancer = map[string]string{"apply-after-lb": "true"}

// groupRows are the port groups and the address sets of a VPC, by name. OVN has one name space for all VPCs.
type groupRows struct {
	ports map[string]*portGroupRows
	sets  map[string]*addressSet
	rules []*peerRules // those that are in the port groups, the largest first
	room  int          // how many more flows the VPC may take, -1: any number
}

type portGroupRows struct {
	row     *portGroup
	members []string        // the names of the ports, which are all on this host
	acls    map[string]*acl // by themselves
}

// groupName is the name of a port group or an address set. OVN takes only letters, digits and _ in a rule.
func groupName(kind string, vpc types.UID, group string) string {
	return fmt.Sprintf("%s_%x", kind, sha256.Sum256([]byte(string(vpc)+"/"+group)))[:len(kind)+33]
}

func (r *portGroup) columns() []any  { return []any{&r.ExternalIDs} }
func (r *portGroup) key() string     { return fmt.Sprintf("%q", r.ExternalIDs) }
func (r *addressSet) columns() []any { return []any{&r.ExternalIDs} }
func (r *addressSet) key() string    { return fmt.Sprintf("%q", r.ExternalIDs) }

// peerRules are all rules of a group for one direction that name the same group or prefix.
type peerRules struct {
	group string // the one that has the rules
	peer  string
	acls  []*acl
	set   bool // it names a group
	flows int
	// answers are for what goes the other way in a TCP connection that the rules allow, for the help after a live
	// move.
	answers     []*acl
	answerFlows int
	// balancer: it is none of all that, but a load balancer, which takes its flows from the same bound.
	balancer types.UID
}

// groupsOf turns the groups of a VPC into rows: those that have a VM on this host, and the addresses of
// those that their rules name. The addresses cost flows, two for each in every subnet in which the
// rule applies. If all that takes more than most (0: no bound), with the load balancers of the VPC, the largest stay
// out: the rules that are left out, and the load balancers that are.
func groupsOf(host string, uid types.UID, v VPC, most int) (groupRows, []v1alpha1.LeftOut, []types.UID) {
	rows := groupRows{ports: map[string]*portGroupRows{}, sets: map[string]*addressSet{}}
	add := func(kind, group, port string, acls ...*acl) { rows.add(uid, kind, group, port, acls...) }
	here, subnets := map[string]int{}, map[string]map[types.UID]bool{}
	for _, name := range slices.Sorted(maps.Keys(v.Endpoints)) {
		e := v.Endpoints[name]
		if e.Place == nil || e.Place.Host != host {
			continue
		}
		if len(e.Groups) == 0 {
			add("open", "", name, openRules(groupName("open", uid, ""), v.Subnets)...)
			continue
		}
		if len(v.Balancers) > 0 {
			add("self", "", name, self(groupName("self", uid, ""), v)...)
		}
		limited := false
		for _, g := range e.Groups {
			state, there := v.Groups[g]
			if !there {
				continue // it allows nothing
			}
			add("g", g, name)
			if limited = limited || state.LimitsEgress; subnets[g] == nil {
				subnets[g] = map[types.UID]bool{}
			}
			subnets[g][e.Subnet] = true
			here[g]++
		}
		if limited {
			add("limited", "", name, &acl{Direction: "from-lport", Priority: outDrop, Match: "inport == @" + groupName("limited", uid, "") + " && ip", Action: "drop", Options: afterBalancer})
		}
	}

	members := map[string][2][]string{} // the addresses of a group, by family
	for _, name := range slices.Sorted(maps.Keys(v.Endpoints)) {
		for _, g := range v.Endpoints[name].Groups {
			m := members[g]
			for _, a := range v.Endpoints[name].Addresses {
				if ip, err := netip.ParseAddr(a); err == nil {
					m[family(ip)] = append(m[family(ip)], a)
				}
			}
			members[g] = m
		}
	}
	var all []*peerRules
	for _, g := range slices.Sorted(maps.Keys(here)) {
		// A flow for each port of the rule and for each VM here, beside those for the addresses.
		cost := func(addresses, ports int) int { return 2 * len(subnets[g]) * (addresses + ports + here[g]) }
		all = append(all, rulesOf(uid, g, "to-lport", v.Groups[g].Ingress, members, cost)...)
		if v.Groups[g].LimitsEgress {
			all = append(all, rulesOf(uid, g, "from-lport", v.Groups[g].Egress, members, cost)...)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(v.Balancers)) {
		all = append(all, &peerRules{balancer: id, flows: balancerFlows(v.Balancers[id], len(v.Subnets))})
	}
	var left []v1alpha1.LeftOut
	var refused []types.UID
	rows.rules, rows.room, left, refused = fit(all, uid, most)
	for _, r := range rows.rules {
		g := rows.ports[groupName("g", uid, r.group)]
		for _, a := range r.acls {
			g.acls[a.key()] = a
		}
		if !r.set {
			continue
		}
		for f, kind := range []string{"a4", "a6"} {
			name := groupName(kind, uid, r.peer)
			rows.sets[name] = &addressSet{Name: name, Addresses: members[r.peer][f], ExternalIDs: map[string]string{vpcID: string(uid), groupID: r.peer}}
		}
	}
	return rows, left, refused
}

// add puts a port into a port group. The rules are those of a new one.
func (want *groupRows) add(uid types.UID, kind, group, port string, acls ...*acl) {
	name := groupName(kind, uid, group)
	g := want.ports[name]
	if g == nil {
		ids := map[string]string{vpcID: string(uid)}
		if group != "" {
			ids[groupID] = group
		}
		g = &portGroupRows{row: &portGroup{Name: name, ExternalIDs: ids}, acls: map[string]*acl{}}
		for _, a := range acls {
			g.acls[a.key()] = a
		}
		want.ports[name] = g
	}
	g.members = append(g.members, port)
}

func family(a netip.Addr) int {
	if a.Is4() {
		return 0
	}
	return 1
}

// openRules are those of the interfaces without a group: the whole VPC gets in. The link-local
// addresses are those of the same subnet, as a router does not pass them on. A subnet that makes no sense breaks
// its VPC (cut), but not the rules for what stays of it.
func openRules(group string, subnets []subnet) []*acl {
	var ranges [2][]string
	for _, s := range subnets {
		for f, r := range []string{s.IPv4, s.IPv6} {
			if p, err := netip.ParsePrefix(r); err == nil && family(p.Addr()) == f {
				ranges[f] = append(ranges[f], p.Masked().String())
			}
		}
	}
	if len(ranges[1]) > 0 {
		ranges[1] = append(ranges[1], "fe80::/10")
	}
	var acls []*acl
	for f, r := range ranges {
		if len(r) > 0 {
			slices.Sort(r[:len(r)-f]) // in one order, whatever comes first
			acls = append(acls, &acl{Direction: "to-lport", Priority: inRule, Match: fmt.Sprintf("outport == @%s && ip%d.src == {%s}", group, 4+2*f, strings.Join(r, ", ")), Action: "allow-related"})
		}
	}
	return acls
}

// rulesOf turns the rules of a group for one direction into those of OVN: one for each group or
// prefix that they name, with each protocol and family. OVN shares nothing between rules, so
// the same addresses in a second one would cost all their flows again.
func rulesOf(vpc types.UID, group, direction string, rules []v1alpha1.GroupRule, members map[string][2][]string, cost func(addresses, ports int) int) []*peerRules {
	port, side, priority := "outport", "src", inRule
	var options map[string]string
	back := acl{Direction: "from-lport", Priority: outMiddle, Action: "allow-related", Label: markOut, Options: afterBalancer}
	backPort, backSide := "inport", "dst"
	if direction == "from-lport" {
		port, side, priority, backPort, backSide = backPort, backSide, outRule, port, side
		options = afterBalancer
		back.Direction, back.Priority, back.Label, back.Options = "to-lport", inMiddle, markIn, nil
	}
	type peer struct{ group, prefix string }
	by := map[peer][]v1alpha1.PortRange{}
	for _, r := range rules {
		ports := r.Ports
		if len(ports) == 0 {
			ports = []v1alpha1.PortRange{{}} // everything
		}
		by[peer{r.Group, r.Prefix}] = append(by[peer{r.Group, r.Prefix}], ports...)
	}
	var out []*peerRules
	for _, p := range slices.SortedFunc(maps.Keys(by), func(a, b peer) int { return cmp.Or(cmp.Compare(a.group, b.group), cmp.Compare(a.prefix, b.prefix)) }) {
		rule := &peerRules{group: group, peer: cmp.Or(p.group, p.prefix), set: p.group != ""}
		for f, kind := range []string{"a4", "a6"} {
			address, count := "$"+groupName(kind, vpc, p.group), len(members[p.group][f])
			if p.group == "" {
				r, err := netip.ParsePrefix(p.prefix)
				if err != nil || family(r.Addr()) != f {
					continue
				}
				if address, count = r.Masked().String(), 1; r.Bits() == 0 {
					address = ""
				}
			}
			from := func(side string) string {
				if address == "" {
					return fmt.Sprintf("ip%d", 4+2*f)
				}
				return fmt.Sprintf("ip%d.%s == %s", 4+2*f, side, address)
			}
			for _, m := range protocols(by[p], f) {
				match := fmt.Sprintf("%s == @%s && %s", port, groupName("g", vpc, group), from(side))
				if m.match != "" {
					match += " && " + m.match
				}
				rule.acls = append(rule.acls, &acl{Direction: direction, Priority: priority, Match: match, Action: "allow-related", Options: options})
				rule.flows += cost(count, m.flows)
				if m.match != "" && !strings.Contains(m.match, "tcp") {
					continue
				}
				answer := back
				if answer.Match = fmt.Sprintf("%s == @%s && %s", backPort, groupName("answers", vpc, group), from(backSide)); m.match != "" {
					answer.Match += " && " + strings.ReplaceAll(m.match, "tcp.dst", "tcp.src")
				}
				answer.Match += " && " + anAnswer
				rule.answers = append(rule.answers, &answer)
				rule.answerFlows += cost(count, m.flows)
			}
		}
		out = append(out, rule)
	}
	return out
}

type protocolMatch struct {
	match string // "": all
	flows int
}

// protocols are the matches for ports in one family.
func protocols(ports []v1alpha1.PortRange, family int) []protocolMatch {
	if slices.ContainsFunc(ports, func(p v1alpha1.PortRange) bool { return p.Protocol == "" }) {
		return []protocolMatch{{}}
	}
	var out []protocolMatch
	for _, name := range []string{"ICMP", "TCP", "UDP"} {
		of := slices.DeleteFunc(slices.Clone(ports), func(p v1alpha1.PortRange) bool { return p.Protocol != name })
		switch {
		case len(of) == 0:
		case name == "ICMP":
			out = append(out, protocolMatch{fmt.Sprintf("icmp%d", 4+2*family), 0})
		default:
			match, flows := portMatch(strings.ToLower(name), of)
			out = append(out, protocolMatch{match, flows})
		}
	}
	return out
}

// portMatch is the match for ports of a protocol, and how many flows OVN needs for them.
func portMatch(protocol string, ports []v1alpha1.PortRange) (string, int) {
	type span struct{ first, last int32 }
	var spans []span
	for _, p := range slices.SortedFunc(slices.Values(ports), func(a, b v1alpha1.PortRange) int { return cmp.Compare(a.Port, b.Port) }) {
		if p.Port == 0 {
			return protocol, 1
		}
		s := span{p.Port, max(p.Port, p.EndPort)}
		if n := len(spans); n > 0 && s.first <= spans[n-1].last+1 {
			spans[n-1].last = max(spans[n-1].last, s.last)
			continue
		}
		spans = append(spans, s)
	}
	var single, all []string
	flows := 0
	for _, s := range spans {
		if s.first == s.last {
			single = append(single, strconv.Itoa(int(s.first)))
		} else {
			all = append(all, fmt.Sprintf("%d <= %s.dst <= %d", s.first, protocol, s.last))
		}
		for first := uint(s.first); first <= uint(s.last); flows++ { // the largest block that begins there
			size := uint(1) << min(bits.TrailingZeros(first), bits.Len(uint(s.last)-first+1)-1)
			first += size
		}
	}
	if len(single) > 0 {
		all = append([]string{fmt.Sprintf("%s.dst == {%s}", protocol, strings.Join(single, ", "))}, all...)
	}
	if len(all) > 1 {
		return "(" + strings.Join(all, " || ") + ")", flows
	}
	return all[0], flows
}

// fit leaves out the largest until the rest needs no more than most flows. All customers of a host share
// its OVN, so none of them may fill it. What stays out stays closed.
func fit(all []*peerRules, vpc types.UID, most int) (kept []*peerRules, room int, left []v1alpha1.LeftOut, refused []types.UID) {
	sum := 0
	for _, r := range all {
		sum += r.flows
	}
	slices.SortStableFunc(all, func(a, b *peerRules) int { return cmp.Compare(b.flows, a.flows) })
	out := map[string][]string{}
	for len(all) > 0 && most > 0 && sum > most {
		if id := all[0].balancer; id != "" {
			refused = append(refused, id)
		} else {
			name := dataplane.GroupStateName(vpc, all[0].group)
			out[name] = append(out[name], all[0].peer)
		}
		sum, all = sum-all[0].flows, all[1:]
	}
	for _, name := range slices.Sorted(maps.Keys(out)) {
		slices.Sort(out[name])
		left = append(left, v1alpha1.LeftOut{Group: name, Peers: slices.Compact(out[name])})
	}
	slices.Sort(refused)
	all = slices.DeleteFunc(all, func(r *peerRules) bool { return r.balancer != "" })
	if most == 0 {
		return all, -1, left, refused
	}
	return all, most - sum, left, refused
}

// groups turns the port groups and address sets that are there into want. ports are the UUIDs of the ports
// that are there after it, by name.
func (t *changes) groups(have, want groupRows, ports map[string]string) {
	for _, name := range slices.Sorted(maps.Keys(want.sets)) {
		s, old := want.sets[name], have.sets[name]
		if old == nil {
			s.UUID = t.name()
			t.create(s)
			continue
		}
		if s.UUID = old.UUID; s.key() != old.key() {
			t.update(s, s.columns()...)
		}
		// Only what changed: OVN then works out only the flows of these.
		added, gone := differ(old.Addresses, s.Addresses)
		t.refer(s, &s.Addresses, ovsdb.MutateOperationDelete, gone)
		t.refer(s, &s.Addresses, ovsdb.MutateOperationInsert, added)
	}
	for _, name := range slices.Sorted(maps.Keys(want.ports)) {
		g, old := want.ports[name], have.ports[name]
		var members []string
		for _, m := range g.members {
			if id := ports[m]; id != "" {
				members = append(members, id)
			}
		}
		if old == nil {
			old = &portGroupRows{row: &portGroup{}}
			g.row.UUID = t.name()
			t.create(g.row)
		} else if g.row.UUID = old.row.UUID; g.row.key() != old.row.key() {
			t.update(g.row, g.row.columns()...)
		}
		added, gone := differ(old.row.Ports, members)
		t.refer(g.row, &g.row.Ports, ovsdb.MutateOperationDelete, gone)
		t.refer(g.row, &g.row.Ports, ovsdb.MutateOperationInsert, added)
		diff(t, g.row, &g.row.ACLs, old.acls, g.acls, func(a *acl) *string { return &a.UUID })
	}
	for _, name := range slices.Sorted(maps.Keys(have.ports)) {
		if want.ports[name] == nil {
			t.remove(have.ports[name].row)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(have.sets)) {
		if want.sets[name] == nil {
			t.remove(have.sets[name])
		}
	}
}

// differ says what of want is not in have, and the other way round.
func differ(have, want []string) (added, gone []string) {
	had := make(map[string]bool, len(have))
	for _, s := range have {
		had[s] = true
	}
	for _, s := range want {
		if !had[s] {
			added = append(added, s)
		}
		delete(had, s)
	}
	return added, slices.Sorted(maps.Keys(had))
}
