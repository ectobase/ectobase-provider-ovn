// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch/vswitchtest"
)

// What Open vSwitch does with the flows is tested in test/ovn.

func grain(a string, first uint16) Grain { return Grain{netip.MustParseAddr(a), first} }

// Many small changes lead to the same flows as all of it at once: after a restart of Open vSwitch the bridge gets that, and it must be no other one.
func TestChangesAddUp(t *testing.T) {
	s := vswitchtest.New(t, ovnlocal.ForwarderBridge)
	b := vswitch.Open(s.Dir, ovnlocal.ForwarderBridge, nil, logr.Discard())
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	table := &Table{History: "one"}
	r := rulesFor(table, DefaultLimits, nil)
	if err := b.Write(ctx, r.all, nil); err != nil {
		t.Fatal(err)
	}
	var addresses []netip.Addr
	for i := range 6 {
		addresses = append(addresses, netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), netip.AddrFrom16([16]byte{0: 0x20, 15: byte(i)}))
	}
	for i := range 300 {
		n := &Table{History: table.History, Grains: map[Grain]int32{}, Whole: map[netip.Addr]Whole{}}
		if rand.N(20) == 0 {
			n.History += "'"
		}
		for _, a := range addresses {
			switch rand.N(3) {
			case 0:
				for g := range 4 {
					if h := rand.N(int32(4)); h > 0 {
						n.Grains[Grain{a, uint16(1024 + 64*g)}] = h
					}
				}
			case 1:
				w := Whole{To: rand.N(int32(4))}
				for h := range int32(4) {
					if h > 0 && (h == w.To || rand.N(2) == 0) {
						w.From = append(w.From, h)
					}
				}
				n.Whole[a] = w
			}
		}
		next := rulesFor(n, DefaultLimits, r)
		c := next.since(r)
		if err := b.Write(ctx, next.all, &c); err != nil {
			t.Fatal(err)
		}
		table, r = n, next
		if i%10 > 0 {
			continue
		}
		changed := s.Flows()
		if err := b.Write(ctx, r.all, nil); err != nil {
			t.Fatal(err)
		}
		if whole := s.Flows(); !slices.Equal(changed, whole) {
			for _, f := range changed {
				if !slices.Contains(whole, f) {
					t.Error("only after the changes: ", f)
				}
			}
			t.Fatalf("change %d: after the changes there are %d flows, and %d if all is written at once", i, len(changed), len(whole))
		}
	}
}

// An agent that starts finds in the flows all that the last one wrote. Otherwise it would take some away, if Open vSwitch starts again and nobody else knows.
func TestAdopt(t *testing.T) {
	s := vswitchtest.New(t, ovnlocal.ForwarderBridge)
	b := vswitch.Open(s.Dir, ovnlocal.ForwarderBridge, nil, logr.Discard())
	defer b.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	table := &Table{History: "one", Grains: map[Grain]int32{}, Whole: map[netip.Addr]Whole{netip.MustParseAddr("192.0.2.1"): {To: 7, From: []int32{7, 9}}, netip.MustParseAddr("2001:db8::1"): {From: []int32{8}}}}
	for i := range 10 {
		for g := range 500 {
			table.Grains[Grain{netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), uint16(1024 + 64*g)}] = 1 + rand.N(int32(65000))
			table.Grains[Grain{netip.AddrFrom16([16]byte{0: 0x20, 15: byte(i)}), uint16(1024 + 64*g)}] = 1 + rand.N(int32(65000))
		}
	}
	if err := b.Write(ctx, rulesFor(table, DefaultLimits, nil).all, nil); err != nil {
		t.Fatal(err)
	}
	wrote := s.Flows()
	r, err := (&Linux{Limits: DefaultLimits}).adopt(ctx, b)
	if err != nil || r == nil {
		t.Fatalf("it found %v: %v", r, err)
	}
	if len(r.table.Grains) != len(table.Grains) {
		t.Errorf("it found %d pieces of %d", len(r.table.Grains), len(table.Grains))
	}
	if err := b.Write(ctx, r.all, nil); err != nil {
		t.Fatal(err)
	}
	if now := s.Flows(); !slices.Equal(wrote, now) {
		t.Errorf("there were %d flows, and it would write %d, or others", len(wrote), len(now))
	}
}

// Only what changed is written.
func TestSince(t *testing.T) {
	old := rulesFor(&Table{History: "one", Grains: map[Grain]int32{grain("198.51.100.1", 1024): 2, grain("198.51.100.1", 1088): 3}}, DefaultLimits, nil)
	count := func(r *rules) (gone, added int) {
		c := r.since(old)
		for range c.Gone {
			gone++
		}
		for range c.Added {
			added++
		}
		return gone, added
	}
	for name, c := range map[string]struct {
		now         map[Grain]int32
		gone, added int
	}{
		"nothing":                      {old.table.Grains, 0, 0},
		"a piece more, of a new host":  {map[Grain]int32{grain("198.51.100.1", 1024): 2, grain("198.51.100.1", 1088): 3, grain("198.51.100.1", 1152): 4}, 0, 3},
		"a piece goes to another host": {map[Grain]int32{grain("198.51.100.1", 1024): 3, grain("198.51.100.1", 1088): 3}, 3, 1},
	} {
		if gone, added := count(rulesFor(&Table{History: "one", Grains: c.now}, DefaultLimits, old)); gone != c.gone || added != c.added {
			t.Errorf("%s: %d flows go and %d come, not %d and %d", name, gone, added, c.gone, c.added)
		}
	}
}

// Where the agent sends pings and errors of shared addresses.
func TestICMP(t *testing.T) {
	a4, a6, far4, far6 := netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.9"), netip.MustParseAddr("2001:db8:9::9")
	table := &Table{Grains: map[Grain]int32{{a4, 1024}: 2, {a6, 1024}: 2, {a4, 1088}: 3, {a6, 1088}: 3}}
	// packet is one from a host, or from Linux (0).
	packet := func(host int32, from, to netip.Addr, body ...byte) []byte {
		b := append(make([]byte, 6), macOf(host)...)
		return append(b, packetOf(from, to, icmpOf[vswitch.Family(from)], body)...)
	}
	id := func(kind uint8, id uint16) []byte { return []byte{kind, 0, 0, 0, byte(id >> 8), byte(id), 0, 1} }
	about := func(kind uint8, from, to netip.Addr, protocol uint8, body ...byte) []byte {
		return append([]byte{kind, 0, 0, 0, 0, 0, 0, 0}, packetOf(from, to, protocol, body)[2:]...)
	}
	ports := func(from, to uint16) []byte {
		return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, from), to)
	}
	udp := func(from, to uint16) []byte { return append(ports(from, to), 0, 8, 0, 0) }
	for _, c := range []struct{ mine, far netip.Addr }{{a4, far4}, {a6, far6}} {
		ask, answer, large := uint8(8), uint8(0), uint8(3)
		if c.mine.Is6() {
			ask, answer, large = 128, 129, 2
		}
		own := icmpOf[vswitch.Family(c.mine)]
		for name, x := range map[string]struct {
			in      uint32
			packet  []byte
			to      int32 // the host. 0: Linux, and -1: nobody
			counter string
		}{
			"a ping goes out":                          {1, packet(2, c.mine, c.far, id(ask, 1030)...), 0, ""},
			"its answer comes":                         {2, packet(0, c.far, c.mine, id(answer, 1030)...), 2, ""},
			"the last ID of a piece":                   {2, packet(0, c.far, c.mine, id(answer, 1151)...), 3, ""},
			"an ID of nobody":                          {2, packet(0, c.far, c.mine, id(ask, 1152)...), -1, NoPiece},
			"a ping with the ID of another host":       {1, packet(2, c.mine, c.far, id(ask, 1100)...), -1, WrongSender},
			"a ping from an address that is not ours":  {1, packet(2, c.far, c.mine, id(ask, 1030)...), -1, WrongSender},
			"somebody says a packet is too large":      {2, packet(0, c.far, c.mine, about(large, c.mine, c.far, vswitch.UDP, udp(1025, 53)...)...), 2, ""},
			"the same about a ping":                    {2, packet(0, c.far, c.mine, about(large, c.mine, c.far, own, id(ask, 1100)...)...), 3, ""},
			"a host says it about what came to it":     {1, packet(3, c.mine, c.far, about(large, c.far, c.mine, vswitch.TCP, udp(443, 1100)...)...), 0, ""},
			"another host says it":                     {1, packet(2, c.mine, c.far, about(large, c.far, c.mine, vswitch.TCP, udp(443, 1100)...)...), -1, WrongSender},
			"an error about an error":                  {2, packet(0, c.far, c.mine, about(large, c.mine, c.far, own, id(large, 1100)...)...), -1, NoPiece},
			"an error without the ports of the packet": {2, packet(0, c.far, c.mine, about(large, c.mine, c.far, vswitch.UDP)...), -1, NoPiece},
			"half a header":                            {2, packet(0, c.far, c.mine, id(answer, 1030)...)[:30], -1, NoPiece},
			"nothing":                                  {1, nil, -1, WrongSender},
		} {
			i := &icmp{}
			i.table.Store(table)
			sent := int32(-1)
			i.pass(vswitch.Packet{In: x.in, Data: slices.Clone(x.packet)}, func(b []byte, port uint32) error {
				if sent = 0; port == ovnlocal.ForwarderToOVN {
					sent = int32(b[4])<<8 | int32(b[5])
				}
				if !slices.Equal(b[6:], x.packet[6:]) {
					t.Errorf("%s: the packet changed", name)
				}
				return nil
			})
			counted := map[string]uint64{WrongSender: i.wrong.Load(), NoPiece: i.nobody.Load()}
			if sent != x.to || x.counter != "" && counted[x.counter] != 1 || x.counter == "" && counted[WrongSender]+counted[NoPiece] != 0 {
				t.Errorf("%s, %s: it goes to %d and not to %d, and is counted as %v", name, c.mine, sent, x.to, counted)
			}
		}
	}
	// Without a table nothing gets on.
	(&icmp{}).pass(vswitch.Packet{In: 2, Data: packet(0, far4, a4, id(0, 1030)...)}, func([]byte, uint32) error { t.Error("there is no table, and a packet gets on"); return nil })
}

// packetOf is a packet of IP, after the type of Ethernet.
func packetOf(from, to netip.Addr, protocol uint8, body []byte) []byte {
	var b []byte
	if from.Is4() {
		b = append([]byte{8, 0, 0x45, 0, 0, 0, 0, 0, 0, 0, 64, protocol, 0, 0}, slices.Concat(from.AsSlice(), to.AsSlice())...)
	} else {
		b = append([]byte{0x86, 0xdd, 0x60, 0, 0, 0, 0, 0, protocol, 64}, slices.Concat(from.AsSlice(), to.AsSlice())...)
	}
	return append(b, body...)
}
