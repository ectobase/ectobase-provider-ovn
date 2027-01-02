// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

const tableName = "ectobase-nat"

// vm is an address in a VPC, with all its blocks.
type vm struct {
	nat.From
	blocks []nat.Mapping
}

func vmsOf(all []nat.Mapping) (vms []vm) {
	all = slices.Clone(all)
	slices.SortFunc(all, func(a, b nat.Mapping) int {
		return cmp.Or(cmp.Compare(a.VPC, b.VPC), a.Inner.Compare(b.Inner), a.Address.Compare(b.Address), cmp.Compare(a.First, b.First))
	})
	for _, m := range all {
		if len(vms) == 0 || vms[len(vms)-1].From != m.From() {
			vms = append(vms, vm{From: m.From()})
		}
		last := &vms[len(vms)-1]
		last.blocks = append(last.blocks, m)
	}
	return vms
}

// own is its whole address, or nil.
func (m vm) own() *nat.Mapping {
	for i := range m.blocks {
		if m.blocks[i].Whole() {
			return &m.blocks[i]
		}
	}
	return nil
}

// opens are the blocks for what it begins: those behind the forwarders, or those of the host if it has none there.
func (m vm) opens() (all []nat.Mapping) {
	for _, public := range []bool{true, false} {
		for _, b := range m.blocks {
			if !b.Rests && !b.Whole() && b.Public == public {
				all = append(all, b)
			}
		}
		if len(all) > 0 {
			return all
		}
	}
	return nil
}

// local is the number of its address on the host (nat.Local), or 0 if it has no block of the host.
func (m vm) local() int {
	for _, b := range m.blocks {
		if !b.Public && b.Local != 0 {
			return b.Local
		}
	}
	return 0
}

// chain is the name of the one that translates for it.
func (m vm) chain() string {
	return fmt.Sprintf("vpc%d-%s", m.VPC, strings.ReplaceAll(m.Inner.String(), ":", "_"))
}

// byChance are the rules that take one of its blocks of the host, each as often as its share. The largest is first, so most connections
// meet one or two of them. One rule with a map would do, but nft has none for IPv6 with an address and ports.
func (m vm) byChance(l3 string) (rules []string) {
	open := slices.DeleteFunc(slices.Clone(m.blocks), func(b nat.Mapping) bool { return b.Rests || b.Public })
	left := 0
	for i, b := range open {
		if b.Share == 0 {
			open[i].Share = b.Size()
		}
		left += open[i].Share
	}
	slices.SortStableFunc(open, func(a, b nat.Mapping) int { return cmp.Compare(b.Share, a.Share) })
	for i, b := range open {
		chance, to := "", b.Address.String()
		if i < len(open)-1 {
			chance = fmt.Sprintf("numgen random mod %d < %d ", left, b.Share)
		}
		if b.Address.Is6() {
			to = "[" + to + "]"
		}
		rules = append(rules, fmt.Sprintf("%ssnat %s to %s:%d-%d", chance, l3, to, b.First, b.Last))
		left -= b.Share
	}
	return rules
}

// table is our table as nft reads it. Each VM with a block of the host has a chain, and all else is before those or after them.
type table struct {
	refuses       string // the table of the device of refusals, if that is there
	before, after string
	chains        []chain
}

type chain struct{ name, rules string }

const headline = "table inet " + tableName

// whole is the script that replaces our tables, in one transaction. No packet meets a part of it, and open connections go on: what they
// are translated to is with the kernel's connections.
func (t *table) whole() string {
	s := &strings.Builder{}
	fmt.Fprintf(s, "table netdev %[1]s\ndelete table netdev %[1]s\n%[2]s", tableName, t.refuses)
	fmt.Fprintf(s, "%s\ndelete %s\n%s {\n%s", headline, headline, headline, t.before)
	for _, c := range t.chains {
		fmt.Fprintf(s, "\tchain %s {\n%s\t}\n", c.name, c.rules)
	}
	s.WriteString(t.after + "}\n")
	return s.String()
}

// since is the script for a table that is as old says. If only blocks of VMs differ, it changes only their chains: with 1,000 VMs
// the whole takes the kernel a third of a second.
func (t *table) since(old *table) string {
	if old == nil || t.refuses != old.refuses || t.before != old.before || t.after != old.after || !slices.EqualFunc(t.chains, old.chains, func(a, b chain) bool { return a.name == b.name }) {
		return t.whole()
	}
	flush, fill := &strings.Builder{}, &strings.Builder{}
	for i, c := range t.chains {
		if c.rules != old.chains[i].rules {
			fmt.Fprintf(flush, "flush chain inet %s %s\n", tableName, c.name)
			fmt.Fprintf(fill, "\tchain %s {\n%s\t}\n", c.name, c.rules)
		}
	}
	if fill.Len() == 0 {
		return ""
	}
	return fmt.Sprintf("%s%s {\n%s}\n", flush, headline, fill)
}

// refuser answers what the flows refuse, out of the device that it came from, and nothing else gets into the host there. With TCP it is a reset, as Linux sends few ICMP errors to one address.
var refuser = fmt.Sprintf(`table netdev %[1]s {
	chain refuse {
		type filter hook ingress device %[2]q priority 0; policy drop;
		meta l4proto tcp reject with tcp reset
		reject with icmpx admin-prohibited
	}
}
`, tableName, ovnlocal.NATRefuser)

// table says how it has to be. "accept" ends only our own chain: whatever another table drops is dropped. And "drop" here is final.
//
// Open vSwitch let through only what a VM may send (rulesFor). Here is what Linux alone can see: what other tables did to a packet, which way it goes, and which of its blocks it gets.
func (t *Translator) table(want nat.State) *table {
	r, s := &table{}, &strings.Builder{}
	if t.devices[refuserAt] > 0 {
		r.refuses = refuser
	}
	p := func(format string, args ...any) { fmt.Fprintf(s, format+"\n", args...) }
	nat0 := fmt.Sprintf("%q", ovnlocal.NATDevice)
	// One set for all: with one in each rule, the time to write them would grow with the square of their number.
	p("\tset protocols { type inet_proto; elements = { tcp, udp, icmp, icmpv6 }; }")
	// What a DNS server is asked holds a port of a small block, and so it ends soon.
	p("\tct timeout dns4 { protocol udp; l3proto ip; policy = { unreplied : 5s, replied : 5s }; }")
	p("\tct timeout dns6 { protocol udp; l3proto ip6; policy = { unreplied : 5s, replied : 5s }; }")
	// Nobody else has these addresses. An answer to one of somebody else would get to a VM.
	p("\tchain from { type filter hook prerouting priority -450; policy accept;")
	p("\t\tiifname != { %s, \"lo\" } ip saddr %s drop", nat0, t.Locals.V4)
	p("\t\tiifname != { %s, \"lo\" } ip6 saddr %s drop", nat0, t.Locals.V6)
	// Linux keeps a UDP packet from outside for 30 seconds, also one that is for nobody. In the same zone the kernel would then drop what a VM sends by that port to the same place, so anybody could keep VMs from a service.
	p("\t\tiifname %s ct original zone set %d", nat0, sentByVMs)
	p("\t}")

	// With TCP a reset, as Linux sends few ICMP errors to one address.
	p("\tchain refuse {\n\t\tmeta l4proto tcp reject with tcp reset\n\t\treject with icmpx admin-prohibited\n\t}")
	// Nothing of a VM is for the host itself, on whatever address of it.
	p("\tchain input { type filter hook input priority filter; policy accept;")
	p("\t\tiifname %s goto refuse", nat0)
	p("\t}")
	p("\tchain forward { type filter hook forward priority filter; policy accept;")
	p("\t\tiifname != %s oifname != %s accept", nat0, nat0)
	p("\t\tiifname != %s ct direction reply ct state established,related accept", nat0)
	p("\t\tiifname != %s drop", nat0)
	if t.Interface != "" {
		p("\t\toifname != { %q, %q } goto refuse", t.Interface, ovnlocal.PublicForwarder) // on a forwarder, public addresses are behind that one
	} else {
		p("\t\tgoto refuse")
	}
	// Another table changed where it goes, for example to a Service of Kubernetes or a published port of Docker.
	p("\t\tct direction original ct status dnat goto refuse")
	p("\t\tct state established,related accept")
	p("\t\tct state invalid drop")
	// Open vSwitch knows the connection and Linux does not: its block is another one now, or somebody emptied the kernel's table.
	p("\t\ttcp flags & (syn | ack | rst) == ack reject with tcp reset")
	p("\t\ttcp flags & (fin | syn | rst | ack) != syn drop")
	p("\t\tmeta nfproto ipv4 udp dport 53 ct timeout set \"dns4\"")
	p("\t\tmeta nfproto ipv6 udp dport 53 ct timeout set \"dns6\"")
	p("\t\tmeta l4proto { tcp, udp } accept")
	p("\t\ticmp type echo-request accept")
	p("\t\ticmpv6 type echo-request accept")
	p("\t\tdrop")
	p("\t}")
	r.before = s.String()
	s.Reset()

	ways := map[bool][]string{}
	for _, m := range vmsOf(want.Mappings) {
		l3, v4 := "ip", m.Inner.Is4()
		if !v4 {
			l3 = "ip6"
		}
		rules := m.byChance(l3)
		if len(rules) == 0 {
			continue
		}
		for _, rule := range rules {
			p("\t\tmeta l4proto @protocols %s", rule)
		}
		r.chains = append(r.chains, chain{m.chain(), s.String()})
		ways[v4] = append(ways[v4], fmt.Sprintf("%s : goto %s", t.Locals.Address(m.local(), v4), m.chain()))
		s.Reset()
	}
	// Before the chains of others, such as the masquerade of Docker or Kubernetes: the first one that translates counts,
	// and theirs would take a port of somebody else's block.
	p("\tchain translate { type nat hook postrouting priority srcnat - 1; policy accept;")
	for _, v4 := range []bool{true, false} {
		if all := ways[v4]; len(all) > 0 {
			p("\t\t%s saddr vmap { %s }", map[bool]string{true: "ip", false: "ip6"}[v4], strings.Join(all, ", "))
		}
	}
	p("\t}")
	// Whatever went wrong above: nothing leaves with such an address.
	p("\tchain last { type filter hook postrouting priority srcnat + 50; policy accept;")
	p("\t\toifname { %s, \"lo\" } accept", nat0)
	p("\t\tip saddr %s drop", t.Locals.V4)
	p("\t\tip6 saddr %s drop", t.Locals.V6)
	p("\t}")
	r.after = s.String()
	return r
}
