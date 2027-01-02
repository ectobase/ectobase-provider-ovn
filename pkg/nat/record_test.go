// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package nat

import (
	"encoding/json"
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
)

var one = []netip.Addr{netip.MustParseAddr("192.0.2.1")}

const from = 32768

func config(vms int) Config {
	c := DefaultConfig
	c.Interface, c.VMsPerHost = "wan", vms
	return c
}

// room has so many of the smallest blocks.
func room(n int) []Block { return []Block{part(0, n*smallest)} }

// part is a block that begins so many of the smallest ones from the first port on.
func part(at, size int) Block {
	return Block{one[0], uint16(from + at*smallest), uint16(from + at*smallest + size - 1)}
}

const wait = 10 * time.Minute

// run is one run of an interface. After a # is the number of the run.
func run(vpc types.UID, attachment string) Owner {
	i, _, _ := strings.Cut(attachment, "#")
	return Owner{VPC: vpc, Interface: types.UID(i), Attachment: attachment}
}

// give gives one of the smallest.
func (r *Record) give(all []Block, who Owner) bool {
	_, ok := r.Give(all, smallest, who)
	return ok
}

func (r *Record) free(all []Block) int { return r.Count(all, smallest).Fits }

func (r *Record) leave(now time.Duration, attachments ...string) {
	r.Release(now, func(l Lease) bool { return !slices.Contains(attachments, l.Attachment) })
}

// A late answer to a VM that is gone must reach nobody, also not another VM of the same VPC.
func TestNobodyElseGetsABlockBeforeTheWait(t *testing.T) {
	all, r, now := room(1), &Record{}, 5*time.Hour
	if !r.give(all, run("a", "x#1")) {
		t.Fatal("the only block is not given out")
	}
	if r.give(all, run("a", "y#1")) || r.give(all, run("a", "x#1")) {
		t.Fatal("one block is given out twice")
	}
	r.leave(now, "x#1")
	for _, at := range []time.Duration{0, time.Second, wait - time.Millisecond, wait} {
		r.Expire(now+at, wait)
		for _, other := range []Owner{run("b", "z#1"), run("a", "y#1"), run("b", "x#1"), {VPC: "a", Attachment: "nameless"}} {
			if r.give(all, other) {
				t.Fatalf("%+v has it after %s", other, at)
			}
		}
		if own := r.Clone(); !own.give(all, run("a", "x#2")) {
			t.Errorf("the same interface does not get it after %s", at)
		}
	}
	r.Expire(now+wait+2*time.Second, wait)
	if !r.give(all, run("a", "y#1")) {
		t.Error("after the wait nobody gets it")
	}
}

// Its own block, else the lowest one that is free, whoever had it before and since when, and never one that waits for another interface.
func TestWhoIsNext(t *testing.T) {
	all, r := room(5), &Record{}
	for i, vpc := range []types.UID{"a", "a", "a", "b"} {
		r.give(all, run(vpc, fmt.Sprint(i, "#1")))
	}
	r.leave(1*time.Hour, "3#1")
	r.Expire(2*time.Hour, wait) // anybody's
	r.leave(2*time.Hour, "0#1", "1#1")
	if n := r.Count(all, smallest); n != (Ports{Used: 64, Waiting: 128, Free: 128, Fits: 2}) {
		t.Errorf("there is %+v", n)
	}
	for _, c := range []struct {
		vm   string
		want int
	}{{"1#2", 1}, {"new#1", 3}, {"3#2", 4}} { // the wait of 3 is over, so it is like a new one
		if b, ok := r.Give(all, smallest, run("a", c.vm)); !ok || b != part(c.want, 64) {
			t.Errorf("%s: %s, %v, not number %d", c.vm, b, ok, c.want)
		}
	}
	if r.give(all, run("a", "late#1")) {
		t.Error("a VM gets the block that waits for another one of its VPC")
	}
	if !r.give(all, run("a", "0#2")) {
		t.Error("its own block waits, and it does not get it")
	}
}

// Blocks of other sizes: each lies at a multiple of its own, the largest that there is comes if the wanted one is not there, and
// of one that waits the rest goes on waiting.
func TestSizes(t *testing.T) {
	all, r := room(16), &Record{}
	next := func(vm string, size int, want Block) {
		t.Helper()
		if b, ok := r.Give(all, size, run("a", vm)); !ok || b != want {
			t.Errorf("%s gets %s, not %s", vm, b, want)
		}
	}
	next("x#1", 64, part(0, 64))
	next("x#1", 256, part(4, 256)) // 1 to 3 do not do
	next("y#1", 128, part(2, 128))
	next("y#1", 1024, part(8, 512))
	if len(r.Of("x#1", true)) != 2 || len(r.Of("y#1", true)) != 2 || len(r.Of("y#1", false)) != 0 {
		t.Errorf("%+v", r.Leases)
	}
	if n := r.Count(all, 128); n != (Ports{Used: 960, Free: 64}) {
		t.Errorf("there is %+v", n)
	}
	r.leave(time.Hour, "y#1")
	next("z#1", 512, part(1, 64)) // all else waits
	if b, ok := r.Give(all, smallest, run("a", "w#1")); ok {
		t.Errorf("%s waits for y, and w has it", b)
	}
	// y begins with less than what waits for it. Nobody else gets the rest, and y does.
	next("y#2", 64, part(2, 64))
	next("y#2", 256, part(8, 256))
	if r.give(all, run("a", "w#1")) {
		t.Error("what waits for y is given out")
	}
	next("y#2", 256, part(12, 256))
	next("y#2", 256, part(3, 64))
	if r.give(all, run("a", "y#2")) {
		t.Error("there was one more")
	}
	// Twice the ports from two that wait side by side.
	r.leave(2*time.Hour, "y#2")
	next("y#3", 512, part(8, 512))
	r.leave(3*time.Hour, "x#1", "y#3", "z#1")
	r.Expire(4*time.Hour, wait)
	if n := r.Count(all, 1024); n != (Ports{Free: 1024, Fits: 1}) || len(r.Leases) > 0 {
		t.Errorf("all are gone, and there is %+v: %+v", n, r.Leases)
	}
}

// The second address comes once the first one has nothing of that size.
func TestTwoAddresses(t *testing.T) {
	all, r := append(room(2), Block{netip.MustParseAddr("192.0.2.2"), from, from + 127}), &Record{}
	r.give(all, run("a", "x"))
	for i, want := range []Block{all[1], part(1, 64)} {
		if b, _ := r.Give(all, 128, run("a", "x")); b != want {
			t.Errorf("number %d is %s, not %s", i, b, want)
		}
	}
}

// The ports of a VM wait for it on the host where it had them, not on another one.
func TestAnotherHost(t *testing.T) {
	all, r := room(2), &Record{}
	at := func(host string) Owner { o := run("a", "x"); o.Host = host; return o }
	r.Give(all, 64, at("h1"))
	r.Release(time.Hour, func(Lease) bool { return false })
	if b, _ := r.Give(all, 64, at("h2")); b != part(1, 64) {
		t.Errorf("on another host it has %s", b)
	}
	if b, _ := r.Give(all, 64, at("h1")); b != part(0, 64) {
		t.Errorf("on the same host it has %s", b)
	}
}

// A block that rests is still the VM's, until it is released. Then it waits like all others.
func TestRest(t *testing.T) {
	all, r := room(3), &Record{}
	for range 2 {
		r.give(all, run("a", "x#1"))
	}
	r.give(all, run("a", "y#1"))
	r.Rest(func(l Lease) bool { return l.Attachment == "x#1" && l.First > from })
	if x := r.Of("x#1", true); len(x) != 2 || x[0].Rests || !x[1].Rests || r.Of("y#1", true)[0].Rests {
		t.Errorf("%+v", r.Leases)
	}
	if r.give(all, run("a", "z#1")) || r.give(all, run("a", "x#1")) {
		t.Error("one that rests is given out")
	}
	r.Release(time.Hour, func(l Lease) bool { return !l.Rests })
	if x := r.Of("x#1", true); len(x) != 1 || r.give(all, run("a", "z#1")) {
		t.Errorf("x has %+v", x)
	}
	if !r.give(all, run("a", "x#1")) || r.Of("x#1", true)[1].Rests {
		t.Error("x does not get it back, or it rests")
	}
}

// VMs that start again and again take nothing from others. New ones in their place do, until the waits are over.
func TestRestartsTakeNothingFromOthers(t *testing.T) {
	all, r, now := room(8), &Record{}, time.Hour
	for i := range 7 {
		r.give(all, run("a", fmt.Sprintf("vm-%d#0", i)))
	}
	for n := range 100 {
		now += time.Second
		vm := n % 7
		r.leave(now, fmt.Sprintf("vm-%d#%d", vm, n/7))
		r.Expire(now, wait)
		if !r.give(all, run("a", fmt.Sprintf("vm-%d#%d", vm, n/7+1))) {
			t.Fatalf("restart %d: no block", n)
		}
		if free := r.free(all); free != 1 {
			t.Fatalf("restart %d: %d blocks are free, not the one that a never had", n, free)
		}
	}
	for n, want := range []bool{true, false} {
		r.leave(now, r.Taken()[0].Attachment)
		if r.give(all, run("a", fmt.Sprint("other-", n))) != want {
			t.Errorf("new VM %d has a block: %v", n, !want)
		}
	}
	if r.give(all, run("b", "vm")) {
		t.Error("b gets a block that waits")
	}
	r.Expire(now+wait+2*time.Second, wait)
	if !r.give(all, run("b", "vm")) {
		t.Error("b gets none after the wait")
	}
}

func TestAWaitBeginsAnewWithTheHost(t *testing.T) {
	all, r := room(3), &Record{}
	for i := range 3 {
		r.give(all, run("a", fmt.Sprint(i)))
	}
	r.Rest(func(l Lease) bool { return l.Attachment == "2" })
	r.leave(time.Hour, "0")
	r.Expire(2*time.Hour, wait) // nobody waits for this one any more
	r.leave(2*time.Hour, "1")
	r.Restarted(20 * time.Second)
	if n := r.free(all); n != 1 {
		t.Errorf("%d are free after a restart, not only the one whose wait was over", n)
	}
	r.Expire(20*time.Second+wait, wait)
	if n := r.free(all); n != 1 {
		t.Errorf("%d are free before the wait is over", n)
	}
	if r.Clone().give(all[:1], run("a", "2#2")); slices.ContainsFunc(r.Leases, func(l Lease) bool { return l.Rests }) {
		t.Error("one rests, and no VM has it")
	}
	r.Expire(22*time.Second+wait, wait)
	if n := r.free(all); n != 3 {
		t.Errorf("%d are free after it", n)
	}
}

func TestALostRecordWaits(t *testing.T) {
	all, r := room(2), Lost(time.Hour)
	if n := r.Count(all, smallest); r.give(all, run("a", "vm")) || n != (Ports{Waiting: 128}) {
		t.Errorf("nobody knows who had a block, and there is %+v", n)
	}
	r.Restarted(time.Minute)
	r.Expire(time.Minute+wait, wait)
	if r.give(all, run("a", "vm")) {
		t.Error("the restart of the host ended the wait")
	}
	r.Expire(time.Minute+wait+2*time.Second, wait)
	if !r.give(all, run("a", "vm")) {
		t.Error("it waits forever")
	}
}

func TestWhatIsFoundWaits(t *testing.T) {
	all, r := room(2), &Record{}
	r.give(all, run("a", "vm"))
	r.Found([]Block{part(0, 64), part(0, 1), {one[0], from + 71, from + 71}}, time.Hour)
	if len(r.Leases) != 2 {
		t.Errorf("a block that is known is noted once more: %v", r.Leases)
	}
	if r.give(all, run("a", "other")) {
		t.Error("the block of a connection that nobody knows is given out")
	}
	r.Expire(2*time.Hour, wait)
	if !r.give(all, run("a", "other")) {
		t.Error("it waits forever")
	}
	// The wait of a block was over, and something uses it all the same.
	r.leave(3*time.Hour, "vm", "other")
	r.Expire(4*time.Hour, wait)
	r.Found([]Block{part(0, 64)}, 4*time.Hour)
	if r.free(all) != 1 {
		t.Errorf("%d are free, though one is in use", r.free(all))
	}
}

// From 64 ports to the most, and back.
func TestMoreAndSpare(t *testing.T) {
	c := config(1)
	has := []Lease{}
	at := 0
	add := func(size int) { has = append(has, Lease{Block: part(at, size)}); at += size / smallest }
	add(c.StartPorts)
	var sizes []int
	for ports := 64; ; {
		if c.More(ports, ports/2-1) != 0 || c.More(ports, 0) != 0 {
			t.Errorf("with %d ports it gets more below the half", ports)
		}
		size := c.More(ports, ports/2)
		if size == 0 {
			break
		}
		sizes = append(sizes, size)
		add(size)
		ports += size
	}
	if want := []int{64, 128, 256, 512, 1024, 2048}; !slices.Equal(sizes, want) {
		t.Errorf("it gets %v, not %v", sizes, want)
	}
	for _, x := range []struct{ has, want int }{{4095, 0}, {4096, 0}, {5000, 0}, {3072, 1024}, {3136, 512}, {192, 128}, {4032, 64}, {32, 0}} {
		if got := c.More(x.has, x.has); got != x.want {
			t.Errorf("who has %d gets %d, not %d", x.has, got, x.want)
		}
	}
	for _, x := range []struct{ most, left int }{{0, 64}, {16, 64}, {17, 128}, {64, 256}, {65, 512}, {512, 2048}, {513, 4096}, {4096, 4096}} {
		left, spare := 0, c.Spare(has, x.most)
		for _, l := range has {
			if !spare[l.Block] {
				left += l.Size()
			}
		}
		if left != x.left {
			t.Errorf("who needs %d keeps %d, not %d", x.most, left, x.left)
		}
		if c.More(left, x.most) > 0 && len(spare) > 0 {
			t.Errorf("who needs %d gives something back, and gets more at once", x.most)
		}
	}
	// A larger start keeps more, and the most of today takes nothing.
	c.StartPorts, c.MaxPorts = 256, 1024
	if n := len(c.Spare(has, 2000)); n != 0 {
		t.Errorf("it uses 2000 ports, and %d blocks are spare", n)
	}
	if n := len(c.Spare(has, 0)); n != 4 { // 64+64+128 stay
		t.Errorf("%d are spare", n)
	}
}

func TestShare(t *testing.T) {
	b := Block{First: 40000, Last: 40063}
	for used, want := range map[int]int{0: 64, 1: 64, 8: 56, 32: 32, 33: 32, 60: 8, 63: 8, 64: 1, 70: 1} {
		if got := b.Share(used); got != want {
			t.Errorf("with %d of 64 ports in use its share is %d, not %d", used, got, want)
		}
	}
}

func TestNumbers(t *testing.T) {
	r := &Record{}
	for _, vpc := range []types.UID{"a", "b", "a", "c"} {
		if !r.Number(vpc) {
			t.Fatal("no number")
		}
	}
	r.Forget(func(u types.UID) bool { return u != "b" })
	r.Number("d")
	if r.Numbers["a"] != 1 || r.Numbers["d"] != 2 || r.Numbers["c"] != 3 || len(r.Numbers) != 3 {
		t.Errorf("%v", r.Numbers)
	}
	for i := range MaxVPCs + 5 {
		if had := len(r.Numbers); r.Number(types.UID(fmt.Sprint(i))) != (had < MaxVPCs) {
			t.Fatalf("with %d of them", had)
		}
	}
}

// Whatever happens in whatever order: no port has two VMs, none goes to another interface before its wait is over, an interface gets
// what waits for it, then the lowest, and never less than there is, and nothing is lost. The test keeps a book of its own.
func TestBlocksAtRandom(t *testing.T) {
	total := map[string]int{}
	for seed := range uint64(300) {
		blocksAtRandom(t, seed, total)
	}
	t.Log(total)
	for _, what := range []string{"own", "less", "none", "more", "back", "boot", "agent"} {
		if total[what] < 100 {
			t.Errorf("%q happened %d times, so this tests little", what, total[what])
		}
	}
}

func blocksAtRandom(t *testing.T, seed uint64, total map[string]int) {
	type past struct {
		vm    string
		end   time.Duration // on a clock that goes on over restarts of the host
		since time.Duration // when its wait began at the latest, which a restart of the host puts off
		own   time.Duration // when it began at the earliest: a wait that is just over may have been put off too
	}
	const (
		cells   = 64
		rounded = 3 * time.Second
	)
	rnd := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test
	r, boot, now := &Record{}, time.Duration(0), time.Hour
	up := func() time.Duration { return now - boot }
	has := map[string][]Block{} // of each VM that is there
	runs := map[string]int{}
	holds := map[int]string{} // by cell
	last := map[int]past{}
	all := room(cells)
	id := func(vm string) string { return fmt.Sprint(vm, "#", runs[vm]) }
	each := func(b Block, f func(cell int)) {
		for c := int(b.First-from) / smallest; c <= int(b.Last-from)/smallest; c++ {
			f(c)
		}
	}
	step := 0
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("seed %d, step %d: %s", seed, step, fmt.Sprintf(format, args...))
	}
	ends := func(vm string, goes func(Block) bool) {
		r.Release(up(), func(l Lease) bool { return l.Attachment != id(vm) || !goes(l.Block) })
		has[vm] = slices.DeleteFunc(has[vm], func(b Block) bool {
			if goes(b) {
				each(b, func(c int) { delete(holds, c); last[c] = past{vm, now, now, now} })
			}
			return goes(b)
		})
		if len(has[vm]) == 0 {
			delete(has, vm)
		}
	}
	// what a block is for a VM: surely its own, and surely one that it may have. maybe: it may be its own still, as waits are rounded.
	own := func(b Block, vm string) (own, may, maybe bool) {
		own, may, maybe = true, true, true
		each(b, func(c int) {
			was, there := last[c]
			mine := there && holds[c] == "" && was.vm == vm
			own = own && mine && now-was.own < wait
			maybe = maybe && mine && now-was.since <= wait+rounded
			may = may && holds[c] == "" && (!there || was.vm == vm || now-was.since > wait+rounded)
		})
		return own, may, maybe
	}
	windows := func(size int) (of []Block) {
		for at := 0; at < cells; at += size / smallest {
			of = append(of, part(at, size))
		}
		return of
	}
	gives := func(vm string, size int) {
		vpc := types.UID(vm[len(vm)-1:])
		vpc = types.UID(fmt.Sprint(int(vpc[0]) % 3))
		b, ok := r.Give(all, size, run(vpc, id(vm)))
		for s := size; s >= smallest; s /= 2 {
			if ok && s < b.Size() {
				break
			}
			of := windows(s)
			i := slices.IndexFunc(of, func(b Block) bool { own, _, _ := own(b, vm); return own })
			if i >= 0 {
				total["own"]++
				if _, _, mine := own(b, vm); b.Size() != s || !mine {
					fail("%s wants %d and gets %s, and %s waits for it", vm, size, b, of[i])
				}
				break
			}
			i = slices.IndexFunc(of, func(b Block) bool { _, may, _ := own(b, vm); return may })
			if _, _, mine := own(b, vm); i >= 0 && (b.Size() != s || b.First > of[i].First && !mine) {
				fail("%s wants %d and gets %s, and not %s", vm, size, b, of[i])
			}
		}
		if !ok {
			total["none"]++
			return
		}
		if b.Size() < size {
			total["less"]++
		}
		if b.Size() > size || !slices.Contains(windows(b.Size()), b) {
			fail("%s wants %d and gets %s", vm, size, b)
		}
		each(b, func(c int) {
			if holds[c] != "" {
				fail("%s gets %s, and %s has a part of it", vm, b, holds[c])
			}
			if was, there := last[c]; there && was.vm != vm && now-was.end < wait {
				fail("%s gets %s %s after %s had a part of it", vm, b, now-was.end, was.vm)
			}
			holds[c] = vm
			delete(last, c)
		})
		has[vm] = append(has[vm], b)
	}
	saved := func() {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		r = &Record{}
		if err := json.Unmarshal(b, r); err != nil {
			t.Fatal(err)
		}
	}
	start, most := 64<<rnd.IntN(3), 1024
	for ; step < 500; step++ {
		now += time.Duration(rnd.IntN(int(time.Minute)))
		r.Expire(up(), wait)
		there := slices.Sorted(maps.Keys(has))
		switch n := rnd.IntN(50); {
		case n < 18:
			vm := fmt.Sprint("vm-", string(rune('a'+rnd.IntN(14))))
			if len(has[vm]) == 0 {
				runs[vm]++
				gives(vm, start)
			}
		case len(there) == 0:
		case n < 32: // it needs more
			vm, ports := there[rnd.IntN(len(there))], 0
			for _, b := range has[vm] {
				ports += b.Size()
			}
			if ports < most {
				total["more"]++
				gives(vm, power(ports))
			}
		case n < 38: // it gives some back
			vm := there[rnd.IntN(len(there))]
			if keep := has[vm][rnd.IntN(len(has[vm]))]; len(has[vm]) > 1 {
				total["back"]++
				odd := rnd.IntN(2) == 0
				ends(vm, func(b Block) bool { return b != keep && (odd || b.First > keep.First) })
			}
		case n < 47:
			ends(there[rnd.IntN(len(there))], func(Block) bool { return true })
		case n < 49 || rnd.IntN(4) > 0: // The agent starts again, and finds what is in use. The operator changed the first size.
			total["agent"]++
			saved()
			var found []Block
			for _, vm := range there {
				found = append(append(found, has[vm]...), Block{one[0], has[vm][0].First + 5, has[vm][0].First + 5})
			}
			r.Found(found, up())
			start = 64 << rnd.IntN(3)
		default: // The host starts again, and each wait begins anew.
			total["boot"]++
			for _, vm := range there {
				for _, b := range has[vm] {
					each(b, func(c int) { delete(holds, c); last[c] = past{vm, now, now, now} })
				}
				delete(has, vm)
			}
			for c, l := range last {
				if now-l.own < wait {
					l.own = now
				}
				if now-l.since < wait+rounded {
					l.since = now
				}
				last[c] = l
			}
			boot = now
			saved()
			r.Restarted(up())
		}
		used := 0
		for vm, blocks := range has {
			of := r.Of(id(vm), true)
			for _, b := range blocks {
				used += b.Size()
				if !slices.ContainsFunc(of, func(l Lease) bool { return l.Block == b }) {
					fail("%s has %s, and the record says %+v", vm, b, of)
				}
			}
			if len(of) != len(blocks) {
				fail("%s has %v, and the record says %+v", vm, blocks, of)
			}
		}
		for i, l := range r.Leases {
			if slices.ContainsFunc(r.Leases[:i], func(o Lease) bool { return o.overlaps(l.Block) }) {
				fail("%s is there twice", l)
			}
		}
		if n := r.Count(all, smallest); n.Used != used || n.Used+n.Waiting+n.Free != cells*smallest || n.Fits*smallest != n.Free {
			fail("%d ports are in use, and the record counts %+v", used, n)
		}
	}
	for _, vm := range slices.Sorted(maps.Keys(has)) {
		ends(vm, func(Block) bool { return true })
	}
	now += wait + rounded
	r.Expire(up(), wait)
	if n := r.Count(all, cells*smallest); n.Fits != 1 || len(r.Leases) > 0 {
		fail("all VMs are gone, and there is %+v: %+v", n, r.Leases)
	}
}

func TestConfig(t *testing.T) {
	addrs := func(n int) (all []netip.Addr) {
		for i := range n {
			all = append(all, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
		}
		return all
	}
	// The table of the documentation.
	for size, want := range map[int][3]int{64: {512, 1024, 2048}, 128: {256, 512, 1024}, 256: {128, 256, 512}, 1024: {32, 64, 128}} {
		for i, n := range []int{1, 2, 4} {
			c := config(24)
			c.StartPorts = size
			if got := (&Record{}).Count(c.Room(addrs(n), true), size).Fits; got != want[i] {
				t.Errorf("%d ports, %d addresses: %d blocks, not %d", size, n, got, want[i])
			}
		}
	}
	if err := config(512).Fits(addrs(1)); err != nil {
		t.Error(err)
	}
	large := config(100)
	large.StartPorts = 1024
	err := large.Fits(addrs(1))
	for _, want := range []string{"vmsPerHost 32", "startPorts 256", "4 addresses"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("100 VMs on one address: %v, without %q", err, want)
		}
	}
	if err := large.Fits([]netip.Addr{netip.MustParseAddr("2001:db8::1")}); err == nil || !strings.Contains(err.Error(), "IPv6") {
		t.Errorf("IPv6 has blocks of its own: %v", err)
	}
	if n := len(config(1).Room(addrs(1), false)); n != 0 {
		t.Errorf("an IPv4 address has %d IPv6 rooms", n)
	}
	prefixes := func(s string) []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix(s)} }
	for what, f := range map[string]func(*Config){
		"no power of two":             func(c *Config) { c.StartPorts = 100 },
		"too few ports":               func(c *Config) { c.StartPorts = 32 },
		"too many at first":           func(c *Config) { c.StartPorts, c.MaxPorts = 8192, 8192 },
		"no ports":                    func(c *Config) { c.StartPorts = 0 },
		"the most is no power of two": func(c *Config) { c.MaxPorts = 5000 },
		"the most is too many":        func(c *Config) { c.MaxPorts = 65536 },
		"the most is below the first": func(c *Config) { c.StartPorts, c.MaxPorts = 256, 128 },
		"a time below 0":              func(c *Config) { c.Idle = -1 },
		"ports of services":           func(c *Config) { c.First = 1 },
		"the wrong way round":         func(c *Config) { c.First, c.Last = 50000, 40000 },
		"no VMs":                      func(c *Config) { c.VMsPerHost = 0 },
		"a range with a host":         func(c *Config) { c.Ranges = prefixes("192.0.2.1/24") },
		"a public range as private":   func(c *Config) { c.AllowPrivate = prefixes("8.8.8.0/24") },
		"link-local as private":       func(c *Config) { c.AllowPrivate = prefixes("169.254.0.0/16") },
		"everything as private":       func(c *Config) { c.AllowPrivate = prefixes("0.0.0.0/0") },
		"an IPv4 address inside IPv6": func(c *Config) { c.AllowPrivate = prefixes("::ffff:10.0.0.0/104") },
	} {
		c := config(1)
		if f(&c); c.Check() == nil {
			t.Errorf("%s is taken", what)
		}
	}
	good := config(1)
	good.AllowPrivate = append(prefixes("10.1.0.0/16"), prefixes("fd00:1::/32")...)
	if err := good.Check(); err != nil {
		t.Error(err)
	}
}

// Each interface has one number on the host, for all its blocks of both families. Nobody else gets it while a block of it waits, and then the others come first.
func TestLocal(t *testing.T) {
	r := &Record{}
	four, six := []Block{{netip.MustParseAddr("203.0.113.1"), 32768, 65535}}, []Block{{netip.MustParseAddr("2001:db8::1"), 32768, 65535}}
	a, b := Owner{VPC: "v", Interface: "a", Attachment: "a1"}, Owner{VPC: "v", Interface: "b", Attachment: "b1"}
	numbers := func(attachment string) (all []int) {
		for _, l := range r.Leases {
			if l.Attachment == attachment {
				all = append(all, l.Local)
			}
		}
		return all
	}
	for _, who := range []Owner{a, b, a} {
		if _, ok := r.Give(four, 64, who); !ok {
			t.Fatal("there is no block")
		}
	}
	r.Give(six, 64, a)
	if x, y := numbers("a1"), numbers("b1"); !slices.Equal(x, []int{1, 1, 1}) || !slices.Equal(y, []int{2}) {
		t.Errorf("the numbers of a are %v, and those of b %v", x, y)
	}
	r.Release(time.Minute, func(l Lease) bool { return l.Attachment != "a1" })
	c := Owner{VPC: "v", Interface: "c", Attachment: "c1"}
	r.Give(four, 64, c)
	again := a
	again.Attachment = "a2"
	r.Give(four, 64, again)
	if x, y := numbers("c1"), numbers("a2"); !slices.Equal(x, []int{3}) || !slices.Equal(y, []int{1}) {
		t.Errorf("a waits, and c has %v. a starts again and has %v", x, y)
	}
	r.Release(time.Minute, func(Lease) bool { return false })
	r.Expire(time.Hour, time.Minute)
	r.Give(four, 64, c)
	if x := numbers("c1"); !slices.Equal(x, []int{4}) {
		t.Errorf("a number that somebody just had is given out again: %v", x)
	}
	r.LastLocal = lastLocal
	r.Give(four, 64, a)
	if x := numbers("a1"); !slices.Equal(x, []int{1}) {
		t.Errorf("after the last number comes %v", x)
	}
}

func TestLocals(t *testing.T) {
	for _, s := range []string{"169.254.128.0/20,fdc8:6bbb:4fad::/64", "fd00:1::ab:0/112,100.64.0.0/16"} {
		l, err := ParseLocals(s)
		if err := errors.Join(err, l.check()); err != nil {
			t.Error(err)
		}
		for _, n := range []int{1, 255, 256, lastLocal} {
			for _, v4 := range []bool{true, false} {
				if a := l.Address(n, v4); l.Number(a) != n || !l.Has(a) {
					t.Errorf("%s: %d is %s, and that is %d", s, n, a, l.Number(a))
				}
			}
		}
	}
	for _, s := range []string{"", "x", "169.254.128.0/20", "169.254.128.0/20,169.254.0.0/20", "169.254.128.0/20,fd00::/64,fd01::/64", "169.254.128.0/21,fd00::/64", "169.254.128.1/20,fd00::/64",
		"169.254.128.0/20,fd00::/117", "127.0.0.0/8,fd00::/64", "169.254.128.0/20,fe80::/64", "169.254.128.0/20,::ffff:10.0.0.0/112"} {
		if l, err := ParseLocals(s); err == nil && l.check() == nil {
			t.Errorf("%q is taken as %v", s, l)
		}
	}
	for _, s := range []string{"169.254.128.0", "169.254.128.1", "169.254.144.3", "169.254.1.1", "fdc8:6bbb:4fad::1", "fdc8:6bbb:4fad::1:3", "10.0.0.5"} {
		if n := DefaultLocals.Number(netip.MustParseAddr(s)); n != 0 {
			t.Errorf("%s has the number %d", s, n)
		}
	}
}
