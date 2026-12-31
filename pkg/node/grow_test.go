// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// growHost is one with room for so many of the smallest blocks.
func growHost(t *testing.T, room int) *waysHost {
	h := newWaysHost(t)
	h.cfg.NAT.Last = h.cfg.NAT.First + uint16(room*64-1)
	h.restart()
	return h
}

func (h *waysHost) from(id string) nat.From {
	return nat.From{VPC: h.rec.NAT.Numbers[h.vms[id].vpc], Inner: netip.MustParseAddr(h.vms[id].address)}
}

// opens has a VM open some connections to a destination, and says how many found a port.
func (h *waysHost) opens(id string, to, n int) (open int) {
	h.t.Helper()
	for range n {
		if h.kernel.connect(h.from(id), to) {
			open++
		}
	}
	return open
}

// ends has some connections of a VM end, the oldest first.
func (h *waysHost) ends(id string, n int) {
	from := h.from(id)
	h.open = slices.DeleteFunc(h.open, func(c conn) bool {
		n--
		return c.from == from && n >= 0
	})
}

// ports are those that a VM has for new connections, and those that rest.
func (h *waysHost) ports(id string) (open, rest int) {
	for _, m := range h.rules {
		switch {
		case m.From() != h.from(id):
		case m.Rests:
			rest += m.Size()
		default:
			open += m.Size()
		}
	}
	return open, rest
}

func (h *waysHost) isPorts(id string, open, rest int) {
	h.t.Helper()
	if o, r := h.ports(id); o != open || r != rest {
		h.t.Errorf("%s has %d ports, and %d that rest, not %d and %d", id, o, r, open, rest)
	}
}

func (h *waysHost) lacks(id string) v1alpha1.WayOutReason {
	if h.wayOut != nil {
		for _, w := range h.wayOut.Without {
			if w.Attachment == id {
				return w.Reason
			}
		}
	}
	return ""
}

// look is one at the connections, of those that are busy or of all.
func (h *waysHost) look(all bool, now time.Time) { h.growWays(h.t.Context(), all, now) }

// A VM needs more and more, and has it after each look, up to the most. All its connections go on, and those of its neighbour.
func TestGrows(t *testing.T) {
	h, now := growHost(t, 64), time.Now()
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	h.opens("2", 7, 10)
	h.isPorts("1", 64, 0)
	open := 0
	for has := 64; has <= 1024; has *= 2 {
		h.isPorts("1", has, 0)
		// Nearly the half for each of many destinations is not enough.
		for to := range 3 {
			h.opens("1", 100+to, has/2-1-count(h, "1", 100+to))
		}
		h.look(false, now)
		h.isPorts("1", has, 0)
		n := has/2 - open
		if got := h.opens("1", 1, n); got != n {
			t.Fatalf("%d of %d connections found a port", got, n)
		}
		open += n
		h.look(false, now)
	}
	h.isPorts("1", 1024, 0)
	h.isPorts("2", 64, 0)
	if h.whole > 0 {
		t.Errorf("it counted all %d times", h.whole)
	}
	// It has the most. When that is full, the host says so, and only then.
	if h.pass(); h.lacks("1") != "" {
		t.Errorf("it lacks %s", h.lacks("1"))
	}
	h.opens("1", 1, 1024-open-64)
	if h.look(true, now); h.lacks("1") != v1alpha1.WayOutNoPort {
		t.Errorf("it lacks %q", h.lacks("1"))
	}
	if h.pass(); h.lacks("1") != v1alpha1.WayOutNoPort {
		t.Errorf("after a pass it lacks %q", h.lacks("1"))
	}
	h.ends("1", 1<<20)
	if h.look(true, now); h.lacks("1") != "" {
		t.Errorf("it lacks %q", h.lacks("1"))
	}
	// Also with a lower most, nothing is taken from it. And it starts again with 64.
	h.cfg.NAT.MaxPorts = 128
	h.restart()
	h.has("1", "2")
	h.opens("1", 1, 600)
	h.look(true, now)
	h.isPorts("1", 1024, 0)
	delete(h.vms, "1")
	h.starts("1#2", "v")
	h.has("1#2", "2")
	h.isPorts("1#2", 64, 0)
}

func count(h *waysHost, id string, to int) (n int) {
	for _, c := range h.open {
		if c.from == h.from(id) && c.to == to {
			n++
		}
	}
	return n
}

// First come, first served. Who has something and cannot grow is told so, and grows once there is something. Who has nothing is before
// those.
func TestNothingLeft(t *testing.T) {
	h, now := growHost(t, 4), time.Now()
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	h.opens("1", 1, 40)
	h.look(false, now)
	h.isPorts("1", 128, 0)
	h.opens("1", 1, 40) // 80 of 128, and one block is left
	h.look(false, now)
	h.isPorts("1", 192, 0)
	h.opens("1", 1, 40)
	for range 2 {
		if h.look(false, now); h.lacks("1") != v1alpha1.WayOutNoMoreBlocks {
			t.Errorf("1 lacks %q", h.lacks("1"))
		}
		h.pass()
	}
	h.look(true, now)
	if says := h.wayOut; h.lacks("1") != v1alpha1.WayOutNoMoreBlocks || says.Blocks[0] != (v1alpha1.WayOutBlocks{Family: "IPv4", Total: 4}) {
		t.Errorf("the host says %+v", says)
	}
	h.starts("3", "w")
	h.pass()
	if h.lacks("3") != v1alpha1.WayOutNoBlock {
		t.Errorf("3 lacks %q", h.lacks("3"))
	}
	// Another one goes. Its block is for nobody until the wait is over, and then for 3.
	delete(h.vms, "2")
	h.pass()
	h.look(true, now)
	h.isPorts("1", 192, 0)
	h.over()
	h.look(true, now)
	h.isPorts("1", 192, 0)
	h.isPorts("3", 64, 0)
	if h.lacks("3") != "" || h.lacks("1") != v1alpha1.WayOutNoMoreBlocks {
		t.Errorf("the host says %+v", h.wayOut)
	}
	// OVN hears of the VPC of 3 with the next pass, which comes at once.
	select {
	case <-h.work:
	default:
		t.Error("nobody asks for a pass")
	}
	// 1 needs no more.
	h.ends("1", 100)
	if h.look(true, now); h.lacks("1") != "" {
		t.Errorf("1 lacks %q", h.lacks("1"))
	}
}

// What a VM does not need for a while goes back: it rests, it gets empty, it waits, and then others may have it.
func TestGivesBack(t *testing.T) {
	h, now := growHost(t, 16), time.Now()
	h.starts("1", "v")
	h.has("1")
	h.opens("1", 1, 32)
	h.look(false, now)
	h.opens("1", 1, 32)
	h.look(false, now)
	h.opens("1", 1, 64)
	h.look(false, now)
	h.isPorts("1", 512, 0) // 64, 64, 128 and 256
	all := h.open

	// Not at once, and not if it needs them in between.
	h.open = all[:20] // of the first one
	h.look(true, now)
	h.look(true, now.Add(4*time.Minute))
	h.open = all[:33]
	h.look(true, now.Add(5*time.Minute)) // enough for a quarter of 256
	h.isPorts("1", 256, 256)
	h.look(true, now.Add(5*time.Minute+10*time.Second)) // it is empty
	h.isPorts("1", 256, 0)
	if n := h.rec.NAT.Count(h.cfg.NAT.Room(h.out, true), 64); n != (nat.Ports{Used: 256, Waiting: 256, Free: 512, Fits: 8}) {
		t.Errorf("there is %+v", n)
	}
	h.open = all[:128] // so much that it would not go back
	h.look(true, now.Add(6*time.Minute))
	h.isPorts("1", 512, 0) // its own one
	h.open = all[:20]
	now = now.Add(time.Hour)
	h.look(true, now)
	h.look(true, now.Add(5*time.Minute-time.Second))
	h.isPorts("1", 512, 0)

	// It rests, and is not empty: the connection goes on.
	h.open = append(slices.Clone(all[:20]), conn{h.from("1"), h.rules[len(h.rules)-1].Block, 5})
	now = now.Add(5 * time.Minute)
	h.look(true, now)
	h.isPorts("1", 128, 384)
	h.look(true, now.Add(10*time.Second)) // two are empty
	h.isPorts("1", 128, 256)
	for i := range 100 {
		h.look(true, now.Add(time.Duration(i)*time.Minute))
	}
	h.isPorts("1", 128, 256)
	h.restart()
	h.has("1")
	h.isPorts("1", 128, 256)
	// It needs more: it has it back at once.
	h.opens("1", 1, 60)
	h.look(false, now.Add(2*time.Hour))
	h.isPorts("1", 384, 0)

	// The VM goes while a block of it rests. When it comes back, that takes connections again.
	h.open = nil
	now = now.Add(3 * time.Hour)
	h.look(true, now)
	h.look(true, now.Add(5*time.Minute))
	h.isPorts("1", 64, 320)
	delete(h.vms, "1")
	h.starts("1#2", "v")
	h.has("1#2")
	h.isPorts("1#2", 64, 0)
	h.opens("1#2", 1, 64)
	h.look(false, now)
	h.isPorts("1#2", 128, 0)
}

// The new connections of a VM go by the blocks that have ports free, also when the first ones are full. One block has no share, and a
// host where nothing changes writes nothing.
func TestShares(t *testing.T) {
	h, now := growHost(t, 16), time.Now()
	h.starts("1", "v")
	h.has("1")
	is := func(want ...int) {
		t.Helper()
		var got []int
		for _, m := range h.rules {
			got = append(got, m.Share)
		}
		if !slices.Equal(got, want) {
			t.Errorf("the shares are %v, not %v", got, want)
		}
	}
	is(0)
	h.opens("1", 1, 32)
	h.look(false, now)
	is(32, 64)
	h.opens("1", 1, 32) // the test kernel fills the first one
	h.look(false, now)
	is(1, 64, 128)
	h.pass() // it changes nothing
	is(1, 64, 128)
	h.ends("1", 40)
	h.look(true, now)
	is(40, 64, 128)
	h.restart() // it does not know until it looks
	h.pass()
	is(0, 0, 0)
	h.look(true, now)
	is(40, 64, 128)
}

// Something fails while a VM grows or gives back. Then a pass comes first, and nothing is lost.
func TestGrowsAndFails(t *testing.T) {
	h, now := growHost(t, 16), time.Now()
	h.starts("1", "v")
	h.has("1")
	h.opens("1", 1, 40)
	h.fails = errors.New("nft does not work")
	h.look(false, now)
	h.isPorts("1", 64, 0)
	if !strings.Contains(h.wayOut.Message, "nft does not work") {
		t.Errorf("the host says %q", h.wayOut.Message)
	}
	h.fails = nil
	h.look(false, now) // not before a pass
	h.isPorts("1", 64, 0)
	h.has("1")
	h.look(false, now)
	h.isPorts("1", 128, 0)
	if h.wayOut.Message != "" {
		t.Errorf("the host says %q", h.wayOut.Message)
	}
	h.open = nil
	h.look(true, now)
	h.look(true, now.Add(5*time.Minute))
	h.isPorts("1", 64, 64)
	h.stays = errors.New("the connections do not end")
	h.look(true, now.Add(6*time.Minute))
	if n := len(h.rec.NAT.Taken()); n != 2 {
		t.Errorf("%d blocks are taken", n)
	}
	h.stays = nil
	h.has("1")
	h.isPorts("1", 64, 64)
	h.takes = 3 * time.Second // longer than what is rounded up
	h.look(true, now.Add(7*time.Minute))
	h.isPorts("1", 64, 0)
	for _, l := range h.rec.NAT.Leases {
		if l.Attachment == "" && time.Duration(l.Freed)*time.Second < h.ended {
			t.Errorf("the wait of %s began before the kernel had forgotten it", l.Block)
		}
	}
}

// VMs come, go, need more and less, and the agent and the kernel fail in between. kernel checks each step: whatever happens, no block
// has connections of two VMs, and no connection of a VM that is there ends.
func TestGrowsAtRandom(t *testing.T) {
	grew, back, none := 0, 0, 0
	for seed := range uint64(25) {
		rnd := rand.New(rand.NewPCG(seed, 2)) //nolint:gosec // a test
		h, now, runs := growHost(t, 32), time.Now(), 0
		h.cfg.NAT.MaxPorts = 512
		h.restart()
		for range 400 {
			now = now.Add(time.Duration(rnd.IntN(300)) * time.Second)
			ids := slices.Sorted(maps.Keys(h.vms))
			switch n := rnd.IntN(20); {
			case n < 2 && len(ids) < 12:
				runs++
				i := rnd.IntN(16)
				if !slices.ContainsFunc(ids, func(id string) bool { return strings.HasPrefix(id, fmt.Sprint(i, "#")) }) {
					h.starts(fmt.Sprint(i, "#", runs), []types.UID{"v", "w"}[i%2])
				}
				h.pass()
			case len(ids) == 0:
			case n < 3:
				delete(h.vms, ids[rnd.IntN(len(ids))])
				h.pass()
			case n < 8:
				h.opens(ids[rnd.IntN(len(ids))], rnd.IntN(2), rnd.IntN(150))
			case n < 13:
				h.ends(ids[rnd.IntN(len(ids))], rnd.IntN(300))
			case n < 17:
				before := len(h.rec.NAT.Taken())
				h.look(n < 15, now)
				for range rnd.IntN(4) { // it is quiet for a while
					now = now.Add(3 * time.Minute)
					h.look(true, now)
				}
				grew, back = grew+max(0, len(h.rec.NAT.Taken())-before), back+max(0, before-len(h.rec.NAT.Taken()))
				if h.wayOut != nil && slices.ContainsFunc(h.wayOut.Without, func(w v1alpha1.WithoutWayOut) bool { return w.Reason == v1alpha1.WayOutNoMoreBlocks }) {
					none++
				}
			case n < 18:
				h.over()
			case n < 19:
				h.restart()
				h.pass()
			default:
				if rnd.IntN(2) == 0 {
					h.fails = errors.New("something fails")
				} else {
					h.stays = errors.New("the connections do not end")
				}
				h.look(true, now)
				h.pass()
				h.fails, h.stays = nil, nil
				h.pass()
			}
		}
		h.vms, h.open = map[string]vmOfWays{}, nil
		h.pass()
		h.over()
		if n := h.rec.NAT.Count(h.cfg.NAT.Room(h.out, true), 64); n.Fits != 32 {
			t.Errorf("seed %d: all VMs are gone, and there is %+v", seed, n)
		}
	}
	t.Logf("%d blocks came, %d went back, and %d times there was none", grew, back, none)
	if grew < 100 || back < 100 || none < 100 {
		t.Error("this tests little")
	}
}

// The store is restored. The record of the host is its own, so whoever is still there keeps all its blocks and connections. One that the
// backup does not have gives all back, and they wait. One that only the backup has begins as a new one does.
func TestBlocksAfterARestore(t *testing.T) {
	h, now := growHost(t, 16), time.Now()
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	for _, id := range []string{"1", "2"} {
		h.opens(id, 1, 32)
		h.look(false, now)
		h.opens(id, 1, 64)
		h.look(false, now)
		h.isPorts(id, 256, 0)
	}
	mine, theirs, open := h.rec.NAT.Of("1", true), h.rec.NAT.Of("2", true), count(h, "1", 1)

	late := h.vms["2"]
	delete(h.vms, "2")
	h.starts("3", "v")
	h.has("1", "3")
	h.isPorts("1", 256, 0)
	h.isPorts("3", 64, 0)
	if n := count(h, "1", 1); n != open {
		t.Errorf("1 had %d connections, and has %d", open, n)
	}
	if got := h.rec.NAT.Of("1", true); !slices.Equal(got, mine) {
		t.Errorf("1 had %v, and has %v", mine, got)
	}
	if n := h.rec.NAT.Count(h.cfg.NAT.Room(h.out, true), 64); n.Waiting != 256 {
		t.Errorf("2 had 256 ports, and %d wait", n.Waiting)
	}
	// It grows as before, by what is free, and not by what waits.
	h.opens("3", 1, 32)
	h.look(false, now)
	h.isPorts("3", 128, 0)

	// The user makes it again. Its interface is the same here, so it gets back what waits for it.
	h.vms["2"] = late
	h.has("1", "2", "3")
	if got := h.rec.NAT.Of("2", true); !slices.ContainsFunc(theirs, func(l nat.Lease) bool {
		return l.Address == got[0].Address && l.First <= got[0].First && got[0].Last <= l.Last
	}) {
		t.Errorf("2 had %v, and has %v", theirs, got)
	}
}

// A thousand VMs share one address. Each has its ports, some have many, all have what they had after a restart of the agent, and
// what they begin with after one of the host. A VM that is new gets the lowest that is free.
func TestAThousandVMs(t *testing.T) {
	h, now := growHost(t, 1000), time.Now()
	h.cfg.NAT.First, h.cfg.NAT.Last = 1024, 1024+64*1008-1
	h.restart()
	id := func(i int) string { return fmt.Sprintf("%d#1", i) }
	is := func(what string, n int) {
		t.Helper()
		owner := map[nat.Block]nat.From{}
		for _, m := range h.rules {
			for b, from := range owner {
				if m.From() != from && b.Address == m.Address && b.First <= m.Last && m.First <= b.Last {
					t.Fatalf("%s: %s and %s have two owners", what, b, m.Block)
				}
			}
			owner[m.Block] = m.From()
		}
		if s := h.wayOut; len(owner) != n || len(s.Without) > 0 {
			t.Errorf("%s: there are %d blocks and not %d, and %d VMs have none", what, len(owner), n, len(s.Without))
		}
	}
	for i := range 1000 {
		h.vms[id(i)] = vmOfWays{"v", fmt.Sprintf("10.0.%d.%d", i/250, i%250+1)}
	}
	began := time.Now()
	h.pass()
	t.Logf("the first pass takes %s", time.Since(began).Round(time.Millisecond))
	is("they start", 1000)
	h.opens(id(500), 1, 40)
	began = time.Now()
	h.look(false, now)
	t.Logf("one that grows takes %s", time.Since(began).Round(time.Millisecond))
	is("one grows", 1001)
	h.isPorts(id(500), 128, 0)
	h.restart()
	h.pass()
	is("the agent starts again", 1001)

	h.boot, h.rules, h.open, h.before = "two", nil, nil, false
	first := id(7)
	at := h.rec.NAT.Of(first, true)[0].Block
	h.restart()
	h.pass()
	is("the host starts again", 1000) // what one had more waits for it
	delete(h.vms, first)
	h.pass()
	h.over()
	h.vms[id(1000)] = vmOfWays{"v", "10.0.200.1"}
	h.pass()
	if got := h.rec.NAT.Of(id(1000), true); len(got) != 1 || got[0].Block != at {
		t.Errorf("one that is new has %v, not %s", got, at)
	}
	is("one goes, and one comes", 1000)
}
