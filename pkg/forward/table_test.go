// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// What the kernel does with the rules is tested in test/ovn.

func grain(a string, first uint16) Grain { return Grain{netip.MustParseAddr(a), first} }

func TestSince(t *testing.T) {
	old := &Table{History: "one", Public: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")},
		Grains: map[Grain]int32{grain("198.51.100.1", 1024): 2, grain("198.51.100.1", 1088): 3, grain("2001:db8::1", 1024): 2}}
	at := func(a string) netip.Addr { return netip.MustParseAddr(a) }
	old.Whole = map[netip.Addr]Whole{at("198.51.100.9"): {To: 2, From: []int32{2}}}
	with := func(f func(*Table)) *Table {
		n := &Table{History: old.History, Public: old.Public, Grains: maps.Clone(old.Grains), Whole: maps.Clone(old.Whole)}
		f(n)
		return n
	}
	for name, c := range map[string]struct {
		now  *Table
		want []string // each line, without the name of the table
	}{
		"nothing": {with(func(*Table) {}), nil},
		"a piece for a new host": {with(func(n *Table) { n.Grains[grain("198.51.100.1", 1152)] = 4 }), []string{
			"add element netdev T mac { 0x5f000004 : 02:ff:00:00:00:04 }", "add element inet T senders { 02:ff:00:00:00:04 . 0x5f000004 }",
			"add element inet T pieces4 { 198.51.100.1 . 1152 : 0x5f000004 }"}},
		"a piece goes to another host, and its host has nothing left": {with(func(n *Table) { n.Grains[grain("198.51.100.1", 1088)] = 2 }), []string{
			"delete element netdev T mac { 0x5f000003 }", "delete element inet T senders { 02:ff:00:00:00:03 . 0x5f000003 }",
			"delete element inet T pieces4 { 198.51.100.1 . 1088 }", "add element inet T pieces4 { 198.51.100.1 . 1088 : 0x5f000002 }"}},
		"IPv6": {with(func(n *Table) { delete(n.Grains, grain("2001:db8::1", 1024)) }), []string{
			"delete element inet T pieces6 { 2001:db8::1 . 1024 }"}},
		"a whole address is about to move": {with(func(n *Table) { n.Whole[at("198.51.100.9")] = Whole{To: 2, From: []int32{2, 3}} }), []string{
			"add element inet T owners4 { 198.51.100.9 . 02:ff:00:00:00:03 }"}},
		"and moves, and the old host has closed it": {with(func(n *Table) { n.Whole[at("198.51.100.9")] = Whole{To: 3, From: []int32{3}} }), []string{
			"delete element inet T whole4 { 198.51.100.9 }", "delete element inet T owners4 { 198.51.100.9 . 02:ff:00:00:00:02 }",
			"add element inet T whole4 { 198.51.100.9 : 0x5f000003 }", "add element inet T owners4 { 198.51.100.9 . 02:ff:00:00:00:03 }"}},
		"nobody gets what comes for it": {with(func(n *Table) { n.Whole[at("198.51.100.9")] = Whole{From: []int32{2}} }), []string{
			"delete element inet T whole4 { 198.51.100.9 }"}},
		"one of IPv6 for a new host": {with(func(n *Table) { n.Whole[at("2001:db8::9")] = Whole{To: 5, From: []int32{5}} }), []string{
			"add element netdev T mac { 0x5f000005 : 02:ff:00:00:00:05 }", "add element inet T senders { 02:ff:00:00:00:05 . 0x5f000005 }",
			"add element inet T whole6 { 2001:db8::9 : 0x5f000005 }", "add element inet T owners6 { 2001:db8::9 . 02:ff:00:00:00:05 }"}},
		"another range": {with(func(n *Table) { n.Public = append(n.Public[:1:1], netip.MustParsePrefix("2001:db8::/64")) }), []string{
			"flush set inet T public4", "flush set inet T public6",
			"add element inet T public4 { 198.51.100.0/24 }", "add element inet T public6 { 2001:db8::/64 }"}},
	} {
		got := strings.TrimSpace(strings.ReplaceAll(c.now.since(old, false), " "+tableName+" ", " T "))
		if got != strings.Join(c.want, "\n") {
			t.Errorf("%s:\n%s\nnot\n%s", name, got, strings.Join(c.want, "\n"))
		}
	}
	// Another life of the store, or no table that we know: all of it at once.
	for name, s := range map[string]string{"another life": with(func(n *Table) { n.History = "two" }).since(old, true), "the first": old.since(nil, true)} {
		for _, part := range []string{"delete table inet " + tableName, "delete table netdev " + tableName, "198.51.100.1 . 1088 : 0x5f000003", `elements = { "edge0" }`} {
			if !strings.Contains(s, part) {
				t.Errorf("%s has no %q", name, part)
			}
		}
	}
	if s := old.since(nil, true); !strings.Contains(s, "whole4 { 198.51.100.9 : 0x5f000002 }") || !strings.Contains(s, "owners4 { 198.51.100.9 . 02:ff:00:00:00:02 }") {
		t.Error("the whole address is missing")
	}
	if s := old.since(nil, false); strings.Contains(s, `elements = { "edge0" }`) {
		t.Error("it answers the hosts though it is not ready")
	}
}

// Who gets what comes for a whole address, and who may send as it.
func TestWholeAddresses(t *testing.T) {
	a := netip.MustParseAddr("198.51.100.9")
	has := func(giving int64, open bool) []Piece {
		return []Piece{{Address: a, Ports: 65536, Giving: giving, Open: open}}
	}
	ports := []Piece{{Address: a, First: 1024, Ports: 64, Open: true}}
	for name, c := range map[string]struct {
		pieces map[int32][]Piece
		want   Whole
		wrong  int
	}{
		"one host":                         {map[int32][]Piece{2: has(7, true)}, Whole{2, []int32{2}}, 0},
		"it rests, or has to close":        {map[int32][]Piece{2: has(7, false)}, Whole{0, []int32{2}}, 0},
		"a VM is about to come":            {map[int32][]Piece{2: has(7, true), 3: has(8, false)}, Whole{2, []int32{2, 3}}, 0},
		"it came, and the old one is open": {map[int32][]Piece{2: has(7, true), 3: has(8, true)}, Whole{3, []int32{2, 3}}, 0},
		"the same the other way round":     {map[int32][]Piece{3: has(7, true), 2: has(8, true)}, Whole{2, []int32{2, 3}}, 0},
		"it came back to the first":        {map[int32][]Piece{2: has(9, true), 3: has(8, true), 4: has(7, true)}, Whole{2, []int32{2, 3, 4}}, 0},
		"the same giving at two":           {map[int32][]Piece{2: has(7, true), 3: has(7, true)}, Whole{0, []int32{2, 3}}, 1},
		"and a later one at a third":       {map[int32][]Piece{2: has(7, true), 3: has(7, true), 4: has(8, true)}, Whole{4, []int32{2, 3, 4}}, 0},
		"ports of it at another one":       {map[int32][]Piece{2: has(7, true), 3: ports}, Whole{2, []int32{2}}, 1},
	} {
		for range 20 { // a map has no order
			table, wrong := TableOf("one", c.pieces, nil)
			got := table.Whole[a]
			if got.To != c.want.To || !slices.Equal(got.From, c.want.From) || len(table.Grains) != 0 || len(wrong) != c.wrong {
				t.Errorf("%s: %+v, with the ports %v, and wrong is %v", name, got, table.Grains, wrong)
			}
			if len(table.Public) != 1 || table.Public[0] != netip.PrefixFrom(a, 32) {
				t.Errorf("%s: it passes on %v", name, table.Public)
			}
			if t.Failed() {
				break
			}
		}
	}
}
