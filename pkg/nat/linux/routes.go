// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"errors"
	"fmt"
	"net"
	"slices"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The preferences of our rules. guard drops what comes from a VPC if our table of nftables is not there, for example as
// somebody flushed all of them: tc marks all that comes from a VPC with Mark, and only our table changes that into the mark
// of the VPC. A rule that drops what has no mark would drop answers too: to check the way back (rp_filter) Linux asks for
// the way of a packet of the VM without its mark. toVM sends answers into the VPC, and refusals those of the host itself.
// Without the port of the VPC their table is empty, and Linux goes on to the next rule: lost drops them, before they take the
// way of the host to the network of the operator.
const guard, toVM, refusals, lost = 90, 91, 92, 93

var families = []int{netlink.FAMILY_V4, netlink.FAMILY_V6}

func ruleKey(r *netlink.Rule) string {
	return fmt.Sprint(r.Family, " ", r.Priority, " ", r.IifName, " ", r.Mark, " ", max(r.Table, 0))
}

// rulesOf are the rules for these VPCs. out is the way out of those with shared NAT, and their answers come from there.
func rulesOf(want nat.State, out string) map[string]*netlink.Rule {
	all, rules := map[string]*netlink.Rule{}, []netlink.Rule{}
	to := func(priority int, from string, mark uint32, table int) {
		if from != "" { // without a name it would be for all that comes from anywhere
			rules = append(rules, netlink.Rule{Priority: priority, IifName: from, Mark: mark, Table: table})
		}
	}
	shared, _ := kinds(want)
	edged := byForwarders(want)
	if len(want.VPCs) > 0 {
		rules = append(rules, netlink.Rule{Priority: guard, Mark: Mark, Type: unix.RTN_BLACKHOLE})
		for _, from := range []string{out, want.Public.Device, "lo"} {
			if from != "" {
				rules = append(rules, netlink.Rule{Priority: lost, IifName: from, Mark: Mark, Type: unix.RTN_BLACKHOLE})
			}
		}
	}
	for _, v := range shared {
		to(toVM, out, markOf(v), int(markOf(v)))
		to(refusals, "lo", markOf(v), int(markOf(v)))
	}
	for _, v := range edged {
		to(toVM, want.Public.Device, edgeOf(v), int(markOf(v)))
		to(toVM, nat.Port(v), edgeOf(v), forwarders)
		to(refusals, "lo", edgeOf(v), int(markOf(v)))
	}
	if len(edged) > 0 { // an error of the host itself about an answer
		to(refusals, "lo", forwarders, forwarders)
	}
	for _, f := range families {
		for _, r := range rules {
			mask := ^uint32(0)
			if r.Priority == lost { // of any VPC
				mask = markMask
			}
			n := netlink.NewRule()
			n.Family, n.Priority, n.IifName, n.Mark, n.Mask, n.Type = f, r.Priority, r.IifName, r.Mark, &mask, r.Type
			if r.Table != 0 {
				n.Table = r.Table
			}
			all[ruleKey(n)] = n
		}
	}
	return all
}

// ourRules are those that are there.
func ourRules() ([]netlink.Rule, error) {
	var ours []netlink.Rule
	for _, f := range families {
		all, err := netlink.RuleListFiltered(f, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range all {
			r.Family = f
			if r.Mark&markMask == Mark && guard <= r.Priority && r.Priority <= lost {
				ours = append(ours, r)
			}
		}
	}
	return ours, nil
}

func addRules(of nat.State, out string) error {
	want := rulesOf(of, out)
	have, err := ourRules()
	if err != nil {
		return err
	}
	for i := range have {
		delete(want, ruleKey(&have[i]))
	}
	var errs []error
	for _, r := range want {
		if err := netlink.RuleAdd(r); err != nil {
			errs = append(errs, fmt.Errorf("the rule %s: %w", ruleKey(r), err))
		}
	}
	return errors.Join(errs...)
}

// removeRules removes those of other VPCs, and those for an interface that is not the way out any more.
func removeRules(of nat.State, out string) error {
	want := rulesOf(of, out)
	have, err := ourRules()
	if err != nil {
		return err
	}
	var errs []error
	for i := range have {
		if want[ruleKey(&have[i])] == nil {
			errs = append(errs, netlink.RuleDel(&have[i]))
		}
	}
	return errors.Join(errs...)
}

// marked lets tc give each packet from a VPC the mark that guard drops.
func marked(link netlink.Link) error {
	have, err := netlink.FilterList(link, netlink.HANDLE_MIN_INGRESS)
	if err == nil && slices.ContainsFunc(have, func(f netlink.Filter) bool { return f.Attrs().Priority == guard }) {
		return nil
	}
	at := link.Attrs().Index
	if err := netlink.QdiscReplace(&netlink.GenericQdisc{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: at, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT}, QdiscType: "clsact"}); err != nil {
		return fmt.Errorf("tc: %w", err)
	}
	mark, set := uint32(Mark), netlink.NewSkbEditAction()
	set.Mark = &mark
	if err := netlink.FilterReplace(&netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{LinkIndex: at, Parent: netlink.HANDLE_MIN_INGRESS, Handle: 1, Priority: guard, Protocol: unix.ETH_P_ALL},
		Actions:     []netlink.Action{set},
	}); err != nil {
		return fmt.Errorf("tc: %w", err)
	}
	return nil
}

// routes sets the way into a VPC: all that has its mark goes to its router. Nobody has to ask for its MAC.
func routes(link netlink.Link, vpc int) error {
	router, err := net.ParseMAC(nat.RouterMAC)
	if err != nil {
		return err
	}
	at, table := link.Attrs().Index, int(markOf(vpc))
	for i, f := range families {
		gateway := net.ParseIP([]string{nat.Router4, nat.Router6}[i])
		known, err := netlink.NeighList(at, f)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(known, func(n netlink.Neigh) bool {
			return n.IP.Equal(gateway) && n.State == netlink.NUD_PERMANENT && n.HardwareAddr.String() == router.String()
		}) {
			if err := netlink.NeighSet(&netlink.Neigh{LinkIndex: at, Family: f, State: netlink.NUD_PERMANENT, IP: gateway, HardwareAddr: router}); err != nil {
				return fmt.Errorf("the router: %w", err)
			}
		}
		have, err := netlink.RouteListFiltered(f, &netlink.Route{Table: table, LinkIndex: at}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_OIF)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(have, func(r netlink.Route) bool { return r.Gw.Equal(gateway) }) {
			continue
		}
		if err := netlink.RouteReplace(&netlink.Route{LinkIndex: at, Family: f, Dst: everything(f), Gw: gateway, Table: table, Flags: int(netlink.FLAG_ONLINK)}); err != nil {
			return fmt.Errorf("the route: %w", err)
		}
	}
	return nil
}
