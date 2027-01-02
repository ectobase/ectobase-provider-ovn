// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"context"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch/vswitchtest"
)

// What Open vSwitch does with the flows is tested in test/ovn.

// Many small changes lead to the same flows as all of it at once: after a restart of Open vSwitch the bridge gets that, and it must be no other one.
func TestChangesAddUp(t *testing.T) {
	s := vswitchtest.New(t, ovnlocal.NATBridge)
	b := vswitch.Open(s.Dir, ovnlocal.NATBridge, nil, logr.Discard())
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	tr := &Translator{Config: nat.Config{Locals: nat.DefaultLocals}, Limits: DefaultLimits}
	r := tr.rulesFor(nat.State{}, nil)
	if err := b.Write(ctx, r.all, nil); err != nil {
		t.Fatal(err)
	}
	for i := range 300 {
		n := nat.State{Public: nat.Public{MAC: nat.RouterMAC}}
		for f := range rand.N(3) {
			n.Public.Forwarders = append(n.Public.Forwarders, nat.Forwarder{MAC: []string{"02:ff:00:00:00:08", "02:ff:00:00:00:09"}[f]})
		}
		for vpc := 1; vpc < 4; vpc++ {
			if rand.N(4) == 0 {
				continue
			}
			n.VPCs = append(n.VPCs, vpc)
			for v := range 3 {
				for family, inner := range []netip.Addr{netip.AddrFrom4([4]byte{10, 0, 0, byte(v)}), netip.AddrFrom16([16]byte{0: 0xfd, 15: byte(v)})} {
					who := 3*vpc + v
					address := func(public bool) netip.Addr {
						a := []netip.Addr{netip.MustParseAddr("203.0.113.1"), netip.MustParseAddr("2001:db8::1")}[family]
						if public {
							a = []netip.Addr{netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("2001:db8:1::1")}[family]
						}
						return a
					}
					m := nat.Mapping{VPC: vpc, Inner: inner}
					if rand.N(4) == 0 {
						own := m
						own.Block, own.Public, own.In = nat.Block{Address: address(true).Next().Next(), Last: 65535}, true, rand.N(2) == 0
						for range who {
							own.Address = own.Address.Next()
						}
						n.Mappings = append(n.Mappings, own)
					}
					for k := range rand.N(4) {
						one := m
						one.Public, one.Rests, one.Share = rand.N(2) == 0, rand.N(3) == 0, 8*rand.N(3)
						first := uint16(1024 + 1024*who + 128*k)
						one.Block = nat.Block{Address: address(one.Public), First: first, Last: first + 63<<rand.N(2)}
						if !one.Public {
							one.Local = who
						}
						n.Mappings = append(n.Mappings, one)
					}
				}
			}
		}
		next := tr.rulesFor(n, r)
		if c := next.since(r); next.same(r) != (len(slices.Collect(c.Gone))+len(slices.Collect(c.Added)) == 0 && len(slices.Collect(c.NewGroups))+len(slices.Collect(c.GoneGroups)) == 0) {
			t.Fatalf("change %d: it does not know whether anything changed", i)
		}
		change := next.since(r)
		if err := b.Write(ctx, next.all, &change); err != nil {
			t.Fatal(err)
		}
		r = next
		if i%10 != 0 {
			continue
		}
		was := s.Flows()
		if err := b.Write(ctx, r.all, nil); err != nil {
			t.Fatal(err)
		}
		if got := s.Flows(); !slices.Equal(got, was) {
			t.Fatalf("after change %d there are %d flows, and all at once are %d", i, len(was), len(got))
		}
	}
}

// Each port of a block has one of its flows, and no other port has.
func TestPorts(t *testing.T) {
	for _, c := range []struct {
		first, last uint16
		most        int
	}{{1024, 1087, 1}, {40192, 40319, 2}, {1088, 2047, 4}, {0, 65535, 1}, {32768, 65535, 1}, {7, 7, 1}, {1, 65535, 16}} {
		all := ports(c.first, c.last)
		if len(all) > c.most {
			t.Errorf("%d-%d has %d parts: %v", c.first, c.last, len(all), all)
		}
		for p := range 65536 {
			n := 0
			for _, s := range all {
				if uint16(p)&s.mask == s.first {
					n++
				}
			}
			if in := int(c.first) <= p && p <= int(c.last); in && n != 1 || !in && n != 0 {
				t.Fatalf("%d-%d: the port %d is in %d parts of %v", c.first, c.last, p, n, all)
			}
		}
	}
}

// No two VPCs share a zone, and none has one that somebody else uses.
func TestZones(t *testing.T) {
	seen := map[uint16]bool{0: true, sentByVMs: true, fragments: true, 65534: true} // of Linux, of this bridge, and of a forwarder
	for v := 1; v <= nat.MaxVPCs; v++ {
		for _, z := range []uint16{zoneOf(v), quick(v)} {
			if seen[z] || z < ovnlocal.FirstDNSZone {
				t.Fatalf("the VPC %d has the zone %d", v, z)
			}
			seen[z] = true
		}
	}
}

// A ping or an error goes to the VM that has the port, and to nobody if none has it.
func TestICMPFindsTheVPC(t *testing.T) {
	a, b := netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("198.51.100.2")
	i := &icmp{}
	if _, ok := i.of(a, 1024); ok {
		t.Error("it knows a block before anybody told it one")
	}
	i.know([]nat.Mapping{
		{VPC: 2, Block: nat.Block{Address: a, First: 2048, Last: 2111}, Public: true}, {VPC: 1, Block: nat.Block{Address: a, First: 1024, Last: 1151}, Public: true},
		{VPC: 3, Block: nat.Block{Address: b, Last: 65535}, Public: true}, {VPC: 4, Block: nat.Block{Address: b, First: 1024, Last: 2047}},
	}, nil)
	for port, vpc := range map[uint16]int{0: 0, 1023: 0, 1024: 1, 1151: 1, 1152: 0, 2048: 2, 2111: 2, 2112: 0, 65535: 0} {
		if m, _ := i.of(a, port); m.VPC != vpc {
			t.Errorf("the port %d is of VPC %d, not %d", port, m.VPC, vpc)
		}
	}
	if m, ok := i.of(b, 1024); ok {
		t.Errorf("a whole address, or one of the host, is one of a block: %+v", m)
	}
}

// What goes by an address leaves only by a block that the VM has now. So a connection that the agent missed sends nothing from a closed port.
func TestLeavesOnlyByAnOpenBlock(t *testing.T) {
	a, shared := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("198.51.100.1")
	tr := &Translator{Config: nat.Config{Locals: nat.DefaultLocals}, Limits: DefaultLimits}
	public := nat.Public{MAC: "02:00:00:00:00:0a", Forwarders: []nat.Forwarder{{MAC: "02:00:00:00:00:0b"}}}
	one := func(vpc int, inner netip.Addr, first uint16) nat.Mapping {
		return nat.Mapping{VPC: vpc, Inner: inner, Block: nat.Block{Address: shared, First: first, Last: first + 63}, Public: true}
	}
	// The second one has the shared address inside too.
	all := []nat.Mapping{one(1, a, 1024), one(1, a, 2048), one(1, shared, 3072), one(2, a, 4096)}
	out := func(of []nat.Mapping) (flows int) {
		r := tr.rulesFor(nat.State{VPCs: []int{1, 2}, Mappings: of, Public: public}, nil)
		for _, m := range all {
			for is, more := range map[vswitch.State]fields{0: {vswitch.Began(m.Inner)}, vswitch.Related: nil} {
				f := vswitch.NewFlow(leaves, 10, plain, 0, append(fields{vswitch.Register(inVPC, uint32(m.VPC)), vswitch.IPv4, vswitch.Source(single(m.Address)), vswitch.Is(is|vswitch.Tracked, vswitch.Invalid), //nolint:gosec // 1 or 2
					vswitch.Mark(byVM|blockOf(m.Block), byVM|blockMask)}, more...),
					vswitch.Set(vswitch.EthSrc(mac(public.MAC))), vswitch.ToGroup(forwarders))
				if r.flows[f] != slices.Contains(of, m) {
					t.Errorf("with %v, there is a flow for %d of VPC %d: %t", of, m.First, m.VPC, r.flows[f])
				}
				if r.flows[f] {
					flows++
				}
			}
		}
		return flows
	}
	for i := range all {
		if got := out(all[:i]); got != 2*i {
			t.Errorf("%d blocks have %d flows", i, got)
		}
	}
	seen := map[uint32]bool{}
	for first := 0; first < 65536; first += 64 {
		for size := 64; first+size <= 65536 && size <= 4096; size += 64 {
			m := blockOf(nat.Block{First: uint16(first), Last: uint16(first + size - 1)}) //nolint:gosec // below 65536
			if seen[m] || m > blockMask {
				t.Fatalf("the block of %d ports from %d has the mark %x", size, first, m)
			}
			seen[m] = true
		}
	}
}

// The kernel chooses between blocks only if none has less than a 64th of all. A full one gets nothing, unless all are full.
func TestWeights(t *testing.T) {
	for _, c := range []struct {
		shares []int
		left   int
	}{{[]int{1, 64}, 1}, {[]int{1, 256, 256}, 2}, {[]int{1, 1, 1, 1, 1, 4096}, 1}, {[]int{8, 64, 1, 4096}, 3}, {[]int{8, 8, 8, 1024}, 4}, {[]int{64, 64}, 2}, {[]int{0, 1}, 1}, {[]int{1, 1}, 2}, {[]int{1}, 1}, {nil, 0}} {
		var open []nat.Mapping
		for _, s := range c.shares {
			open = append(open, nat.Mapping{Block: nat.Block{Last: 63}, Share: s})
		}
		left := withRoom(open)
		if len(left) != c.left || len(open) != len(c.shares) {
			t.Errorf("%v: %d are left: %v", c.shares, len(left), left)
		}
		w, total := weights(left), 0
		for _, x := range w {
			total += int(x)
		}
		for i, x := range w {
			if int(x)*64 < total || int(x) < left[i].Share {
				t.Errorf("%v become %v", c.shares, w)
			}
		}
	}
}

// What may be somebody else's next needs a look at what the datapath remembers. A VPC that goes leaves its number.
func TestReused(t *testing.T) {
	a := netip.MustParseAddr("10.0.0.5")
	host := nat.Mapping{VPC: 1, Inner: a, Block: block("203.0.113.1", 40000), Local: 1}
	shared := nat.Mapping{VPC: 1, Inner: a, Block: block("198.51.100.1", 1024), Public: true}
	for what, c := range map[string]struct {
		had  []nat.Mapping
		want nat.State
		is   bool
	}{
		"nothing changes":                {[]nat.Mapping{host, shared}, nat.State{VPCs: []int{1}, Mappings: []nat.Mapping{host, shared}}, false},
		"a block of the host goes":       {[]nat.Mapping{host}, nat.State{VPCs: []int{1}}, false},
		"and its VPC":                    {[]nat.Mapping{host}, nat.State{VPCs: []int{2}}, true},
		"a block of public address goes": {[]nat.Mapping{host, shared}, nat.State{VPCs: []int{1}, Mappings: []nat.Mapping{host}}, true},
	} {
		if got := reused(c.had, c.want); got != c.is {
			t.Errorf("%s: %t", what, got)
		}
	}
}
