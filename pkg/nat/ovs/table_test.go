// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

func within(all []netip.Prefix, s string) bool {
	return slices.ContainsFunc(all, func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(s)) })
}

// What a VM reaches, by the ranges alone. test/ovn has the packets.
func TestRanges(t *testing.T) {
	for s, open := range map[string]bool{
		"1.1.1.1": true, "8.8.8.8": true, "172.32.0.1": true, "100.128.0.1": true, "223.255.255.255": true,
		"10.1.2.3": false, "172.16.0.1": false, "172.31.255.255": false, "192.168.1.1": false, "100.64.0.1": false, "100.127.255.255": false,
		"127.0.0.1": false, "169.254.169.254": false, "224.0.0.1": false, "255.255.255.255": false, "0.0.0.0": false,
	} {
		if within(closed4, s) == open {
			t.Errorf("%s: open is not %v", s, open)
		}
	}
	for s, open := range map[string]bool{
		"2606:4700::1": true, "64:ff9b::808:808": true, "2002:808:808::1": true,
		"::1": false, "::": false, "fe80::1": false, "fc00::1": false, "fd00::1": false, "ff02::1": false,
		"::ffff:8.8.8.8": false, "::ffff:10.0.0.1": false, "::10.0.0.1": false, // mapped, and the old form of that
		"64:ff9b::a00:1": false, "64:ff9b::7f00:1": false, "64:ff9b::a9fe:a9fe": false, "64:ff9b::6440:1": false, "64:ff9b::ffff:ffff": false, // NAT64 to closed ones
		"64:ff9b:1::a00:1": false,                                                     // the NAT64 of a site
		"2002:a00:1::1":    false, "2002:c0a8:101::1": false, "2002:7f00:1::1": false, // 6to4 to closed ones
	} {
		if got := within(world6, s) && !within(closed6, s); got != open {
			t.Errorf("%s: open is %v", s, got)
		}
	}
}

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

func block(a string, first uint16) nat.Block {
	return nat.Block{Address: netip.MustParseAddr(a), First: first, Last: first + 63}
}

// Linux has one rule for each block of the host, by the address that only this VM has here. The same state gives the same text, whatever its order, so the agent writes the table only after a change.
func TestTable(t *testing.T) {
	four, six := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("fd00::5")
	of := nat.State{VPCs: []int{2, 1}, Mappings: []nat.Mapping{
		{VPC: 2, Inner: four, Block: block("203.0.113.1", 40064), Local: 9},
		{VPC: 1, Inner: four, Block: block("203.0.113.1", 40000), Local: 8},
		{VPC: 1, Inner: six, Block: block("2001:db8::1", 40000), Local: 8},
		{VPC: 1, Inner: six, Block: nat.Block{Address: netip.MustParseAddr("2001:db8::1"), First: 40192, Last: 40319}, Local: 8, Share: 16},
		{VPC: 1, Inner: six, Block: block("2001:db8::1", 40064), Local: 8, Rests: true},
		// This one went over to a public address, and what it still has open is in the kernel's table.
		{VPC: 3, Inner: four, Block: block("203.0.113.1", 40128), Local: 10, Rests: true},
		{VPC: 3, Inner: four, Block: block("198.51.100.1", 1024), Public: true},
		{VPC: 4, Inner: four, Block: nat.Block{Address: netip.MustParseAddr("198.51.100.2"), Last: 65535}, Public: true, In: true},
	}}
	tr := &Translator{Config: nat.Config{Interface: "bond0", Locals: nat.DefaultLocals}}
	got := tr.table(of).whole()
	slices.Reverse(of.VPCs)
	slices.Reverse(of.Mappings)
	if tr.table(of).whole() != got {
		t.Error("another order gives another table")
	}
	for name, want := range map[string][]string{
		"vpc1-10.0.0.5": {"meta l4proto @protocols snat ip to 203.0.113.1:40000-40063"},
		"vpc2-10.0.0.5": {"meta l4proto @protocols snat ip to 203.0.113.1:40064-40127"},
		"vpc1-fd00__5": {
			"meta l4proto @protocols numgen random mod 80 < 64 snat ip6 to [2001:db8::1]:40000-40063",
			"meta l4proto @protocols snat ip6 to [2001:db8::1]:40192-40319",
		},
		"translate": {
			"type nat hook postrouting priority srcnat - 1; policy accept;",
			"ip saddr vmap { 169.254.128.9 : goto vpc1-10.0.0.5, 169.254.128.10 : goto vpc2-10.0.0.5 }",
			"ip6 saddr vmap { fdc8:6bbb:4fad::9 : goto vpc1-fd00__5 }",
		},
	} {
		if have := chainOf(t, got, name); !slices.Equal(have, want) {
			t.Errorf("the chain %s has\n%s", name, strings.Join(have, "\n"))
		}
	}
	for _, s := range []string{"vpc3", "vpc4", "198.51.100", "mark", "flush"} {
		if strings.Contains(got, s) {
			t.Errorf("there is %q in the table:\n%s", s, got)
		}
	}
}

// If only blocks of VMs change, only their chains are written. All else is a new table.
func TestTableSince(t *testing.T) {
	tr := &Translator{Config: nat.Config{Interface: "bond0", Locals: nat.DefaultLocals}}
	a, b := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("10.0.0.6")
	had := nat.State{VPCs: []int{1}, Mappings: []nat.Mapping{{VPC: 1, Inner: a, Block: block("203.0.113.1", 40000), Local: 1}, {VPC: 1, Inner: b, Block: block("203.0.113.1", 40064), Local: 2}}}
	more := had
	more.Mappings = append(slices.Clone(had.Mappings), nat.Mapping{VPC: 1, Inner: b, Block: block("203.0.113.1", 40128), Local: 2})
	was, is := tr.table(had), tr.table(more)
	if got := was.since(tr.table(had)); got != "" {
		t.Errorf("nothing changed, and this is written:\n%s", got)
	}
	want := `flush chain inet ectobase-nat vpc1-10.0.0.6
table inet ectobase-nat {
	chain vpc1-10.0.0.6 {
		meta l4proto @protocols numgen random mod 128 < 64 snat ip to 203.0.113.1:40064-40127
		meta l4proto @protocols snat ip to 203.0.113.1:40128-40191
	}
}
`
	if got := is.since(was); got != want {
		t.Errorf("this is written:\n%s", got)
	}
	fewer, other := had, had
	fewer.Mappings = had.Mappings[:1]
	other.Mappings = []nat.Mapping{had.Mappings[0], {VPC: 1, Inner: b, Block: block("203.0.113.1", 40064), Local: 3}}
	for what, w := range map[string]*table{"no table": nil, "a VM less": tr.table(fewer), "another number": tr.table(other)} {
		if got := was.since(w); got != was.whole() {
			t.Errorf("%s: this is written:\n%s", what, got)
		}
	}
}

// Nobody can use up its ports between two looks at all connections without being busy: with half of them in use it would get more.
func TestBusyBeforeTheHalf(t *testing.T) {
	for ports := 64; ports <= 32768; ports *= 2 {
		if !busy(ports, uint64(ports/2-1)) || busy(ports, uint64(ports/8)) {
			t.Errorf("who has %d ports is busy too late or too soon", ports)
		}
	}
}
