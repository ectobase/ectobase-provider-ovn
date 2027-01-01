// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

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
			`iifname "pub0" ct direction reply ct state established,related meta mark set ct original zone map { 64513 : 0x5ec00002 }`,
			`iifname "pub0" meta mark 0 drop`,
			`iifname "pub0" accept`,
			`iifname != "ovnout*" ct direction reply meta mark set ct original zone map { 64512 : 0x5ec00001 }`,
		},
		"forward": {
			`iifname { "ovnout2" } oifname != "pub0" goto refuse`,
			`iifname != { "ovnout2" } oifname != "bond0" goto refuse`,
			`iifname . ip saddr @resting4 goto refuse`,
			"jump middle",
		},
		"outwards":      {`icmp type destination-unreachable icmp code frag-needed ct state related meta mark . ip daddr != @known4 meta mark { 0x5ec00002 } meta mark set 0x5ec003ff accept`},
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
	if f := chainOf(t, tr.table(none).whole(), "forward"); !slices.Contains(f, `iifname { "ovnout2" } goto refuse`) {
		t.Errorf("without a forwarder a VM is not refused:\n%s", strings.Join(f, "\n"))
	}
	tr.Interface = ""
	if f := chainOf(t, tr.table(both).whole(), "forward"); !slices.Contains(f, `iifname != { "ovnout2" } goto refuse`) {
		t.Errorf("a shared VPC gets out without an interface:\n%s", strings.Join(f, "\n"))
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
		if r.IifName == "bond0" && r.Mark == markOf(2) {
			t.Errorf("an answer for the dedicated VPC may come by the host's own interface: %s", ruleKey(r))
		}
	}
	for _, r := range rulesOf(nat.State{VPCs: []int{2}, Dedicated: []int{2}}, "") {
		if r.IifName == "" && r.Priority != guard {
			t.Errorf("without a device the rule %s is for what comes from anywhere", ruleKey(r))
		}
	}
}
