// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"net/netip"
	"strings"
	"testing"
)

// What the kernel does with the rules is tested in test/ovn.

func grain(a string, first uint16) Grain { return Grain{netip.MustParseAddr(a), first} }

func TestSince(t *testing.T) {
	old := &Table{History: "one", Public: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")},
		Grains: map[Grain]int32{grain("198.51.100.1", 1024): 2, grain("198.51.100.1", 1088): 3, grain("2001:db8::1", 1024): 2}}
	with := func(f func(*Table)) *Table {
		n := &Table{History: old.History, Public: old.Public, Grains: map[Grain]int32{}}
		for g, h := range old.Grains {
			n.Grains[g] = h
		}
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
	if s := old.since(nil, false); strings.Contains(s, `elements = { "edge0" }`) {
		t.Error("it answers the hosts though it is not ready")
	}
}
