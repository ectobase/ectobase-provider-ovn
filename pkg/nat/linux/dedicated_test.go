// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// chainOf is the text of one chain.
func chainOf(t *testing.T, table, name string) []string {
	t.Helper()
	_, rest, ok := strings.Cut(table, "\tchain "+name+" {")
	if !ok {
		t.Fatalf("there is no chain %s in\n%s", name, table)
	}
	text, _, _ := strings.Cut(rest, "\n\t}")
	var lines []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// A VPC of each kind. What is said of the shared one is as without the other.
func TestTableDedicated(t *testing.T) {
	tr := &Translator{Config: nat.Config{Interface: "bond0", MaxPorts: 256}}
	a, b := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6")
	shared := nat.State{VPCs: []int{1}, Mappings: []nat.Mapping{{VPC: 1, Inner: a, Block: nat.Block{Address: netip.MustParseAddr("203.0.113.1"), First: 40000, Last: 40063}}}}
	both := nat.State{VPCs: []int{1, 2}, Dedicated: []int{2}, Public: nat.Public{Device: "pub0"}, Mappings: append(slices.Clone(shared.Mappings),
		nat.Mapping{VPC: 2, Inner: a, Block: nat.Block{Address: netip.MustParseAddr("198.51.100.1"), First: 1024, Last: 2047}},
		nat.Mapping{VPC: 2, Inner: b, Block: nat.Block{Address: netip.MustParseAddr("198.51.100.1"), First: 2048, Last: 2111}, Rests: true})}
	alone, got := tr.table(shared).whole(), tr.table(both).whole()
	for name, lines := range map[string][]string{
		"marks": {
			`iifname "pub0" icmpv6 type { echo-request, echo-reply, nd-neighbor-solicit, nd-neighbor-advert } ip6 saddr fe80::/10 accept`,
			`iifname "pub0" meta mark set 0`,
			`iifname "pub0" ct direction reply ct state established,related meta mark set ct original zone map { 64513 : 0x5ec10002 }`,
			`meta mark set iifname map { "ovnout1" : 0x5ec00001, "ovnout2" : 0x5ec10002 }`,
			`iifname "pub0" meta mark 0 drop`,
			`iifname "pub0" accept`,
			`iifname != "ovnout*" ct direction reply meta mark set ct original zone map { 64512 : 0x5ec00001 }`,
		},
		"forward": {
			`meta mark { 0x5ec10002 } oifname != "pub0" goto refuse`,
			`meta mark != { 0x5ec10002 } oifname != "bond0" goto refuse`,
			`iifname . ip saddr @resting4 goto refuse`,
			"jump middle",
		},
		"outwards":      {`icmp type destination-unreachable icmp code frag-needed ct state related meta mark . ip daddr != @known4 meta mark { 0x5ec10002 } meta mark set 0x5ec003ff accept`},
		"last":          {`oifname "pub0" meta mark set 0`},
		"vpc2-10.0.0.5": {`limit rate over 16/second burst 256 packets update @busy4 { meta mark . ip saddr }`, `meta l4proto @protocols snat ip to 198.51.100.1:1024-2047`},
	} {
		have := chainOf(t, got, name)
		for _, l := range lines {
			if !slices.Contains(have, l) {
				t.Errorf("the chain %s lacks: %s\n%s", name, l, strings.Join(have, "\n"))
			}
		}
		if slices.Contains(have, lines[0]) && strings.Contains(alone, lines[0]) {
			t.Errorf("without a dedicated VPC the chain %s has it too: %s", name, lines[0])
		}
	}
	for _, name := range []string{"errors", "input", "refuse", "destination", "middle", "vpc1-10.0.0.5"} {
		if name != "errors" && !slices.Equal(chainOf(t, alone, name), chainOf(t, got, name)) {
			t.Errorf("the chain %s is another one with a dedicated VPC", name)
		}
	}
	if strings.Contains(alone, "pub0") || strings.Contains(alone, "resting") {
		t.Errorf("a host without a dedicated VPC has rules for one:\n%s", alone)
	}
	// The unknown connection in the middle meets the empty chain before it gets a reset.
	forward := chainOf(t, alone, "forward")
	reset := slices.Index(forward, "tcp flags & (syn | ack | rst) == ack reject with tcp reset")
	if reset < 1 || !slices.Contains(forward[:reset], "jump middle") {
		t.Errorf("no place before the reset:\n%s", strings.Join(forward, "\n"))
	}

	// Without a forwarder nothing of it leaves, and without shared NAT nothing of the other one.
	none := both
	none.Public = nat.Public{}
	if f := chainOf(t, tr.table(none).whole(), "forward"); !slices.Contains(f, `meta mark { 0x5ec10002 } goto refuse`) {
		t.Errorf("without a forwarder a VM is not refused:\n%s", strings.Join(f, "\n"))
	}
	tr.Interface = ""
	if f := chainOf(t, tr.table(both).whole(), "forward"); !slices.Contains(f, `meta mark != { 0x5ec10002 } goto refuse`) {
		t.Errorf("a shared VPC gets out without an interface:\n%s", strings.Join(f, "\n"))
	}
}

// A VM with a whole address in a shared VPC, beside one that leaves by the host, and the same address in another VPC that has no other way out.
func TestTableWhole(t *testing.T) {
	tr := &Translator{Config: nat.Config{Interface: "bond0", MaxPorts: 256}}
	a, b := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6")
	own := func(vpc int, address string, in bool) nat.Mapping {
		return nat.Mapping{VPC: vpc, Inner: a, Block: nat.Block{Address: netip.MustParseAddr(address), Last: 65535}, In: in}
	}
	shared := nat.Block{Address: netip.MustParseAddr("203.0.113.1"), First: 40000, Last: 40063}
	state := nat.State{VPCs: []int{1, 2}, Dedicated: []int{2}, Public: nat.Public{Device: "pub0"}, Mappings: []nat.Mapping{
		{VPC: 1, Inner: a, Block: shared, Rests: true}, {VPC: 1, Inner: b, Block: nat.Block{Address: shared.Address, First: 40064, Last: 40127}},
		own(1, "198.51.100.9", true), own(2, "198.51.100.10", false)}}
	got := tr.table(state).whole()
	for name, lines := range map[string][]string{
		"zones": {
			`ct zone set iifname . ip saddr map { "ovnout1" . 10.0.0.5 : 64512, "ovnout2" . 10.0.0.5 : 64513 }`,
			`iifname "pub0" ct zone set ip daddr map { 198.51.100.9 : 64512, 198.51.100.10 : 64513 }`,
			`ct original zone set iifname map { "ovnout1" : 64512, "ovnout2" : 64513 }`,
		},
		"marks": {
			`meta mark set iifname map { "ovnout1" : 0x5ec00001, "ovnout2" : 0x5ec10002 }`,
			`ct reply zone >= 64512 meta mark set iifname map { "ovnout1" : 0x5ec10001 }`,
			`iifname "pub0" ct direction original meta mark set ip daddr map { 198.51.100.9 : 0x5ec10001 }`,
			`iifname "pub0" ct direction original ct state established,related meta mark set ip daddr map { 198.51.100.10 : 0x5ec10002 }`,
			`iifname "pub0" meta mark 0 drop`,
		},
		"forward":       {`iifname "pub0" oifname . ip daddr @owners4 goto arrives`, `iifname != "ovnout*" oifname "ovnout*" drop`},
		"inwards":       {`iifname "pub0" meta l4proto @protocols dnat ip to ip daddr map { 198.51.100.9 : 10.0.0.5 }`}, // not by the one that rests
		"middle":        {`iifname . ip saddr @owners4 tcp flags & (fin | syn | rst | ack) == ack accept`},
		"vpc1-10.0.0.5": {`meta l4proto @protocols snat ip to 198.51.100.9`},
		"vpc2-10.0.0.5": {`meta l4proto @protocols snat ip to 198.51.100.10`},
	} {
		have, last := chainOf(t, got, name), -1
		for _, l := range lines {
			i := slices.Index(have, l)
			if i <= last { // in this order
				t.Errorf("the chain %s lacks: %s\n%s", name, l, strings.Join(have, "\n"))
			}
			last = i
		}
	}
	if have := chainOf(t, got, "vpc1-10.0.0.5"); len(have) != 1 {
		t.Errorf("a VM with a whole address has other ways out:\n%s", strings.Join(have, "\n"))
	}
	if !strings.Contains(got, `set known4 { type mark . ipv4_addr; elements = { 0x5ec00001 . 10.0.0.5, 0x5ec10001 . 10.0.0.5, 0x5ec00001 . 10.0.0.6, 0x5ec10001 . 10.0.0.6, 0x5ec10002 . 10.0.0.5 }; }`) {
		t.Errorf("it knows others:\n%s", got)
	}

	rules := rulesOf(state, "bond0")
	for _, r := range []struct {
		priority int
		from     string
		mark     uint32
		table    int
	}{
		{toVM, "bond0", markOf(1), int(markOf(1))}, {toVM, "pub0", edgeOf(1), int(markOf(1))}, {toVM, "ovnout1", edgeOf(1), forwarders},
		{toVM, "pub0", edgeOf(2), int(markOf(2))}, {toVM, "ovnout2", edgeOf(2), forwarders}, {refusals, "lo", edgeOf(1), int(markOf(1))}, {refusals, "lo", markOf(1), int(markOf(1))},
	} {
		if !slices.ContainsFunc(slices.Collect(maps.Values(rules)), func(h *netlink.Rule) bool {
			return h.Priority == r.priority && h.IifName == r.from && h.Mark == r.mark && h.Table == r.table
		}) {
			t.Errorf("there is no rule %+v", r)
		}
	}
}

// A VPC that goes over from the address of the host to public ones. The VM a has a public piece, and its block of the host rests. With b it is the other way round, and c has
// only a block. Another VPC leaves by the host as ever.
func TestTableTurned(t *testing.T) {
	tr := &Translator{Config: nat.Config{Interface: "bond0", MaxPorts: 64}}
	a, b, c := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6"), netip.MustParseAddr("10.0.0.7")
	host, public := netip.MustParseAddr("203.0.113.1"), netip.MustParseAddr("198.51.100.1")
	at := func(a netip.Addr, first uint16) nat.Block {
		return nat.Block{Address: a, First: first, Last: first + 63}
	}
	state := nat.State{VPCs: []int{1, 2}, Public: nat.Public{Device: "pub0"}, Mappings: []nat.Mapping{
		{VPC: 1, Inner: a, Block: at(host, 40000), Rests: true}, {VPC: 1, Inner: a, Block: at(public, 1024), Public: true},
		{VPC: 1, Inner: b, Block: at(host, 40064)}, {VPC: 1, Inner: b, Block: at(public, 2048), Public: true, Rests: true},
		{VPC: 1, Inner: c, Block: at(host, 40128)}, {VPC: 2, Inner: a, Block: at(host, 40192)}}}
	got := tr.table(state).whole()
	for name, lines := range map[string][]string{
		"marks": {
			`meta mark set iifname map { "ovnout1" : 0x5ec00001, "ovnout2" : 0x5ec00002 }`,
			`iifname . ip saddr @turned4 meta mark set iifname map { "ovnout1" : 0x5ec10001 }`,
			`ct status confirmed ct reply ip daddr @edges4 meta mark set iifname map { "ovnout1" : 0x5ec10001 }`,
			`ct status confirmed ct reply ip daddr @ours4 meta mark set iifname map { "ovnout1" : 0x5ec00001 }`,
			`iifname "pub0" meta mark set 0`,
			`iifname "pub0" ct direction reply ct state established,related meta mark set ct original zone map { 64512 : 0x5ec10001 }`,
			`iifname "pub0" accept`,
			`iifname != "ovnout*" ct direction reply meta mark set ct original zone map { 64512 : 0x5ec00001, 64513 : 0x5ec00002 }`,
		},
		"forward":       {`meta mark { 0x5ec10001 } oifname != "pub0" goto refuse`, `meta mark != { 0x5ec10001 } oifname != "bond0" goto refuse`},
		"vpc1-10.0.0.5": {`limit rate over 1/second burst 16 packets update @busy4 { meta mark . ip saddr }`, `meta l4proto @protocols snat ip to 198.51.100.1:1024-1087`},
		"vpc1-10.0.0.6": {`meta l4proto @protocols snat ip to 203.0.113.1:40064-40127`},
		"vpc1-10.0.0.7": {`meta l4proto @protocols snat ip to 203.0.113.1:40128-40191`},
		"vpc2-10.0.0.5": {`meta l4proto @protocols snat ip to 203.0.113.1:40192-40255`},
	} {
		have, last := chainOf(t, got, name), -1
		for _, l := range lines {
			i := slices.Index(have, l)
			if i <= last { // in this order
				t.Errorf("the chain %s lacks: %s\n%s", name, l, strings.Join(have, "\n"))
			}
			last = i
		}
		if n := strings.Count(strings.Join(have, "\n"), "snat"); name != "marks" && name != "forward" && n != 1 {
			t.Errorf("the chain %s has %d ways out:\n%s", name, n, strings.Join(have, "\n"))
		}
	}
	for _, l := range []string{
		`set turned4 { type ifname . ipv4_addr; elements = { "ovnout1" . 10.0.0.5 }; }`, `set turned6 { type ifname . ipv6_addr; }`,
		`set edges4 { type ipv4_addr; elements = { 198.51.100.1 }; }`, `set ours4 { type ipv4_addr; elements = { 203.0.113.1 }; }`,
	} {
		if !strings.Contains(got, "\t"+l+"\n") {
			t.Errorf("the table lacks: %s\n%s", l, got)
		}
	}
	alone := state
	alone.Mappings = []nat.Mapping{state.Mappings[4], state.Mappings[5]}
	for _, s := range []string{"turned", "edges", "ours4", "confirmed"} {
		if strings.Contains(tr.table(alone).whole(), s) {
			t.Errorf("a host where no VPC goes over has %s", s)
		}
	}

	rules := rulesOf(state, "bond0")
	for _, r := range []struct {
		from  string
		mark  uint32
		table int
	}{{"bond0", markOf(1), int(markOf(1))}, {"pub0", edgeOf(1), int(markOf(1))}, {"ovnout1", edgeOf(1), forwarders}, {"bond0", markOf(2), int(markOf(2))}} {
		if !slices.ContainsFunc(slices.Collect(maps.Values(rules)), func(h *netlink.Rule) bool {
			return h.Priority == toVM && h.IifName == r.from && h.Mark == r.mark && h.Table == r.table
		}) {
			t.Errorf("there is no rule %+v", r)
		}
	}
}

// The policy routes of both kinds.
func TestRulesDedicated(t *testing.T) {
	shared := rulesOf(nat.State{VPCs: []int{1}}, "bond0")
	if len(shared) != 2*5 {
		t.Errorf("shared NAT has %d rules, not 10: %v", len(shared), shared)
	}
	both := rulesOf(nat.State{VPCs: []int{1, 2}, Dedicated: []int{2}, Public: nat.Public{Device: "pub0"}}, "bond0")
	for k := range shared {
		if both[k] == nil {
			t.Errorf("with a dedicated VPC the rule %s is missing", k)
		}
	}
	for _, r := range both {
		if r.IifName == "" && r.Priority != guard {
			t.Errorf("the rule %s is for what comes from anywhere", ruleKey(r))
		}
		if r.IifName == "bond0" && r.Mark&numbers == 2 {
			t.Errorf("an answer for the dedicated VPC may come by the host's own interface: %s", ruleKey(r))
		}
	}
	for _, r := range rulesOf(nat.State{VPCs: []int{2}, Dedicated: []int{2}}, "") {
		if r.IifName == "" && r.Priority != guard {
			t.Errorf("without a device the rule %s is for what comes from anywhere", ruleKey(r))
		}
	}
}
