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

func addresses(all ...string) (out []netip.Addr) {
	for _, s := range all {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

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

// The same state gives the same text, whatever its order, so the agent writes the table only after a change.
func TestTable(t *testing.T) {
	block := func(a string, first uint16) nat.Block {
		return nat.Block{Address: netip.MustParseAddr(a), First: first, Last: first + 63}
	}
	of := nat.State{VPCs: []int{2, 1}, Never: addresses("192.0.2.2", "192.0.2.1", "192.0.2.2"), Mappings: []nat.Mapping{
		{VPC: 2, Inner: netip.MustParseAddr("10.0.0.5"), Block: block("203.0.113.1", 40064)},
		{VPC: 1, Inner: netip.MustParseAddr("10.0.0.5"), Block: block("203.0.113.1", 40000)},
		{VPC: 1, Inner: netip.MustParseAddr("fd00::5"), Block: block("2001:db8::1", 40000)},
	}}
	tr := &Translator{Config: nat.Config{Interface: "bond0"}}
	got := tr.table(of)
	slices.Reverse(of.VPCs)
	slices.Reverse(of.Never)
	slices.Reverse(of.Mappings)
	if tr.table(of) != got {
		t.Error("another order gives another table")
	}
	for _, line := range []string{
		`iifname "ovnout1" ip saddr 10.0.0.5 meta l4proto { tcp, udp, icmp } snat ip to 203.0.113.1:40000-40063`,
		`iifname "ovnout2" ip saddr 10.0.0.5 meta l4proto { tcp, udp, icmp } snat ip to 203.0.113.1:40064-40127`,
		`iifname "ovnout1" ip6 saddr fd00::5 meta l4proto { tcp, udp, icmpv6 } snat ip6 to [2001:db8::1]:40000-40063`,
		`ct original zone set iifname map { "ovnout1" : 64512, "ovnout2" : 64513 }`,
		`set never4 { type ipv4_addr; elements = { 192.0.2.1, 192.0.2.2 }; }`,
		`oifname != "bond0" goto refuse`,
	} {
		if !strings.Contains(got, "\t\t"+line+"\n") && !strings.Contains(got, "\t"+line+"\n") {
			t.Errorf("the table lacks: %s\n%s", line, got)
		}
	}
	// It replaces our table, and names no other one.
	if n := strings.Count(got, "table "); n != 3 || strings.Count(got, "table inet ectobase-nat") != 3 || strings.Contains(got, "flush") {
		t.Errorf("it touches what is not ours:\n%s", got)
	}
}
