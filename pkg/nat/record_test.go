// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package nat

import (
	"encoding/json"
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

func config(vms int) Config {
	c := DefaultConfig
	c.Interface, c.VMsPerHost = "wan", vms
	return c
}

// small has a few blocks: n of 1024 ports.
func small(n int) []Block { return config(1).Blocks(one, true)[:n] }

const wait = 10 * time.Minute

// run is one run of an interface. After a # is the number of the run.
func run(vpc types.UID, attachment string) Owner {
	i, _, _ := strings.Cut(attachment, "#")
	return Owner{VPC: vpc, Interface: types.UID(i), Attachment: attachment}
}

func (r *Record) leave(now time.Duration, attachments ...string) {
	r.Release(now, func(l Lease) bool {
		for _, a := range attachments {
			if l.Attachment == a {
				return false
			}
		}
		return true
	})
}

// A late answer to a VM that is gone must reach nobody, also not another VM of the same VPC.
func TestNobodyElseGetsABlockBeforeTheWait(t *testing.T) {
	all, r, now := small(1), &Record{}, 5*time.Hour
	if !r.Give(all, run("a", "x#1")) {
		t.Fatal("the only block is not given out")
	}
	if r.Give(all, run("a", "y#1")) {
		t.Fatal("one block has two VMs")
	}
	r.leave(now, "x#1")
	for _, at := range []time.Duration{0, time.Second, wait - time.Millisecond, wait} {
		r.Expire(now+at, wait)
		for _, other := range []Owner{run("b", "z#1"), run("a", "y#1"), run("b", "x#1"), {VPC: "a", Attachment: "nameless"}} {
			if r.Give(all, other) {
				t.Fatalf("%+v has it after %s", other, at)
			}
		}
		if own := r.Clone(); !own.Give(all, run("a", "x#2")) {
			t.Errorf("the same interface does not get it after %s", at)
		}
	}
	r.Expire(now+wait+2*time.Second, wait)
	if !r.Give(all, run("a", "y#1")) {
		t.Error("after the wait nobody gets it")
	}
}

// Its own block, else the one that is free for the longest time, and never one that waits for another interface.
func TestWhoIsNext(t *testing.T) {
	all, r := small(5), &Record{}
	for i, vpc := range []types.UID{"a", "a", "a", "b"} {
		r.Give(all, run(vpc, fmt.Sprint(i, "#1")))
	}
	r.leave(1*time.Hour, "3#1")
	r.Expire(2*time.Hour, wait) // anybody's
	r.leave(2*time.Hour, "0#1", "1#1")
	if r.Free(all) != 2 {
		t.Errorf("%d are free, not 2", r.Free(all))
	}
	for _, c := range []struct {
		vm   string
		want Block
	}{{"1#2", all[1]}, {"new#1", all[4]}, {"3#2", all[3]}} { // the wait of 3 is over, so it is like a new one
		if !r.Give(all, run("a", c.vm)) {
			t.Fatalf("%s: no block", c.vm)
		}
		if b, _ := r.Of(c.vm, true); b != c.want {
			t.Errorf("%s: %s, not %s", c.vm, b, c.want)
		}
	}
	if r.Give(all, run("a", "late#1")) {
		t.Error("a VM gets the block that waits for another one of its VPC")
	}
	if !r.Give(all, run("a", "0#2")) {
		t.Error("its own block waits, and it does not get it")
	}
}

func TestLongestFreeFirst(t *testing.T) {
	all, r := small(3), &Record{}
	for i := range all {
		r.Give(all, run("a", fmt.Sprint(i)))
	}
	for i, vm := range []string{"2", "0", "1"} {
		r.leave(time.Duration(i+1)*time.Hour, vm)
	}
	r.Expire(24*time.Hour, wait)
	for i, want := range []Block{all[2], all[0], all[1]} {
		vm := fmt.Sprint("new-", i)
		r.Give(all, run("b", vm))
		if b, _ := r.Of(vm, true); b != want {
			t.Errorf("number %d is %s, not %s", i, b, want)
		}
	}
}

// VMs that start again and again take nothing from others. New ones in their place do, until the waits are over.
func TestRestartsTakeNothingFromOthers(t *testing.T) {
	all, r, now := small(8), &Record{}, time.Hour
	for i := range 7 {
		r.Give(all, run("a", fmt.Sprintf("vm-%d#0", i)))
	}
	for n := range 100 {
		now += time.Second
		vm := n % 7
		r.leave(now, fmt.Sprintf("vm-%d#%d", vm, n/7))
		r.Expire(now, wait)
		if !r.Give(all, run("a", fmt.Sprintf("vm-%d#%d", vm, n/7+1))) {
			t.Fatalf("restart %d: no block", n)
		}
		if free := r.Free(all); free != 1 {
			t.Fatalf("restart %d: %d blocks are free, not the one that a never had", n, free)
		}
	}
	for n, want := range []bool{true, false} {
		r.leave(now, r.Taken()[0].Attachment)
		if r.Give(all, run("a", fmt.Sprint("other-", n))) != want {
			t.Errorf("new VM %d has a block: %v", n, !want)
		}
	}
	if r.Give(all, run("b", "vm")) {
		t.Error("b gets a block that waits")
	}
	r.Expire(now+wait+2*time.Second, wait)
	if !r.Give(all, run("b", "vm")) {
		t.Error("b gets none after the wait")
	}
}

func TestAWaitBeginsAnewWithTheHost(t *testing.T) {
	all, r := small(3), &Record{}
	for i := range all {
		r.Give(all, run("a", fmt.Sprint(i)))
	}
	r.leave(time.Hour, "0")
	r.Expire(2*time.Hour, wait) // nobody waits for this one any more
	r.leave(2*time.Hour, "1")
	r.Restarted(20 * time.Second)
	if n := r.Free(all); n != 1 {
		t.Errorf("%d are free after a restart, not only the one whose wait was over", n)
	}
	r.Expire(20*time.Second+wait, wait)
	if n := r.Free(all); n != 1 {
		t.Errorf("%d are free before the wait is over", n)
	}
	r.Expire(22*time.Second+wait, wait)
	if n := r.Free(all); n != 3 {
		t.Errorf("%d are free after it", n)
	}
}

func TestALostRecordWaits(t *testing.T) {
	all, r := small(2), Lost(time.Hour)
	if r.Give(all, run("a", "vm")) || r.Free(all) != 0 {
		t.Error("nobody knows who had a block, and it is given out")
	}
	r.Restarted(time.Minute)
	r.Expire(time.Minute+wait, wait)
	if r.Give(all, run("a", "vm")) {
		t.Error("the restart of the host ended the wait")
	}
	r.Expire(time.Minute+wait+2*time.Second, wait)
	if !r.Give(all, run("a", "vm")) {
		t.Error("it waits forever")
	}
}

func TestWhatIsFoundWaits(t *testing.T) {
	all, r := small(2), &Record{}
	r.Give(all, run("a", "vm"))
	r.Found([]Block{all[0], {one[0], all[1].First + 7, all[1].First + 7}}, time.Hour)
	if len(r.Leases) != 2 {
		t.Errorf("a block that is known is noted once more: %v", r.Leases)
	}
	if r.Give(all, run("a", "other")) {
		t.Error("the block of a connection that nobody knows is given out")
	}
	r.Expire(2*time.Hour, wait)
	if !r.Give(all, run("a", "other")) {
		t.Error("it waits forever")
	}
	// The wait of a block was over, and something uses it all the same.
	r.leave(3*time.Hour, "vm", "other")
	r.Expire(4*time.Hour, wait)
	r.Found(all[:1], 4*time.Hour)
	if r.Free(all) != 1 {
		t.Errorf("%d are free, though one is in use", r.Free(all))
	}
}

// A block of another size counts by its ports, and waits for all, also for its own interface.
func TestAnotherSize(t *testing.T) {
	r := &Record{}
	r.Give(small(1), run("a", "old"))
	c := config(1)
	c.Last, c.PortsPerVM = c.First+2047, 256
	all := c.Blocks(one, true)
	if n := r.Free(all); n != 4 {
		t.Errorf("%d of 8 are free, not the 4 beside the old one", n)
	}
	r.leave(time.Hour, "old")
	r.Give(all, run("a", "old#2"))
	if b, _ := r.Of("old#2", true); b != all[4] {
		t.Errorf("it gets %s, and not a free one: its own does not fit exactly", b)
	}
	if n := r.Free(all); n != 3 {
		t.Errorf("%d are free, not the other 3", n)
	}
	for i := range 4 {
		if r.Give(all, run("b", fmt.Sprint(i))) != (i < 3) {
			t.Errorf("b gets ports of the old block, or not all others: %d", i)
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

// Whatever happens in whatever order: no port has two VMs, none goes to another interface before its wait is over, an
// interface that comes back gets the block that waits for it, and none goes without as long as one is free. The test keeps a book of
// its own.
func TestBlocksAtRandom(t *testing.T) {
	for _, sizes := range [][]int{{1024}, {256, 512, 1024}} {
		came, none := 0, 0
		for seed := range uint64(200) {
			c, n := blocksAtRandom(t, seed, sizes)
			came, none = came+c, none+n
		}
		if t.Logf("sizes %v: %d came back in time, %d got no block", sizes, came, none); came == 0 || none == 0 {
			t.Error("this tests nothing")
		}
	}
}

func blocksAtRandom(t *testing.T, seed uint64, sizes []int) (came, none int) {
	type past struct {
		vm    string
		end   time.Duration // on a clock that goes on over restarts of the host
		since time.Duration // when its wait began, which a restart of the host puts off
	}
	const (
		first, ports = 32768, 8192
		rounded      = 3 * time.Second
	)
	rnd := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test
	r, boot, now := &Record{}, time.Duration(0), time.Hour
	up := func() time.Duration { return now - boot }
	has := map[string]Block{} // of each VM that is there
	runs := map[string]int{}
	last := map[int]past{} // by port
	waiting := map[string]map[Block]time.Duration{}
	c := config(1)
	c.Last = first + ports - 1
	id := func(vm string) string { return fmt.Sprint(vm, "#", runs[vm]) }
	ends := func(vm string) {
		b := has[vm]
		for p := int(b.First); p <= int(b.Last); p++ {
			last[p] = past{vm, now, now}
		}
		if waiting[vm] == nil {
			waiting[vm] = map[Block]time.Duration{}
		}
		waiting[vm][b] = now
		delete(has, vm)
	}
	fail := func(step int, format string, args ...any) {
		t.Helper()
		t.Fatalf("sizes %v, seed %d, step %d: %s", sizes, seed, step, fmt.Sprintf(format, args...))
	}
	for step := range 500 {
		now += time.Duration(rnd.IntN(int(2 * time.Minute)))
		r.Expire(up(), wait)
		c.PortsPerVM = sizes[step/100%len(sizes)]
		all := c.Blocks(one, true)
		switch n := rnd.IntN(40); {
		case n < 20:
			k := rnd.IntN(14)
			vm, vpc := fmt.Sprint("vm-", k), types.UID(fmt.Sprint(k%3))
			if _, there := has[vm]; there {
				break
			}
			runs[vm]++
			given := r.Give(all, run(vpc, id(vm)))
			b, _ := r.Of(id(vm), true)
			for own, since := range waiting[vm] {
				if own.Size() == c.PortsPerVM && now-since < wait {
					came++
					if b != own {
						fail(step, "%s comes back after %s, and gets %s and not its own %s", vm, now-since, b, own)
					}
				}
			}
			if !given {
				none++
				for _, b := range all {
					free := !slices.ContainsFunc(slices.Collect(maps.Values(has)), b.overlaps)
					for p := int(b.First); p <= int(b.Last) && free; p++ {
						was, there := last[p]
						free = !there || now-was.since > wait+rounded
					}
					if free {
						fail(step, "%s gets no block, and %s is free", vm, b)
					}
				}
				break
			}
			for other, o := range has {
				if o.overlaps(b) {
					fail(step, "%s and %s have %s", vm, other, b)
				}
			}
			for p := int(b.First); p <= int(b.Last); p++ {
				if was, there := last[p]; there && was.vm != vm && now-was.end < wait {
					fail(step, "%s gets port %d %s after %s", vm, p, now-was.end, was.vm)
				}
			}
			has[vm] = b
			delete(waiting[vm], b)
		case n < 39:
			if there := slices.Sorted(maps.Keys(has)); len(there) > 0 {
				vm := there[rnd.IntN(len(there))]
				r.leave(up(), id(vm))
				ends(vm)
			}
		default: // The host starts again, and each wait begins anew.
			for _, vm := range slices.Sorted(maps.Keys(has)) {
				ends(vm)
			}
			for p, l := range last {
				if now-l.since < wait+rounded {
					l.since = now
					last[p] = l
				}
			}
			boot = now
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			r = &Record{}
			if err := json.Unmarshal(b, r); err != nil {
				t.Fatal(err)
			}
			r.Restarted(up())
		}
	}
	for _, vm := range slices.Sorted(maps.Keys(has)) {
		r.leave(up(), id(vm))
	}
	now += wait + rounded
	r.Expire(up(), wait)
	if all := c.Blocks(one, true); r.Free(all) != len(all) {
		fail(500, "all VMs are gone, and only %d of %d blocks are free", r.Free(all), len(all))
	}
	if len(r.Leases) > ports/sizes[0] {
		fail(500, "the record grows: %d", len(r.Leases))
	}
	return came, none
}

func TestConfig(t *testing.T) {
	addrs := func(n int) (all []netip.Addr) {
		for i := range n {
			all = append(all, netip.AddrFrom4([4]byte{192, 0, 2, byte(i)}))
		}
		return all
	}
	// The table of the documentation.
	for size, want := range map[int][3]int{1024: {32, 64, 128}, 512: {64, 128, 256}, 256: {128, 256, 512}} {
		for i, n := range []int{1, 2, 4} {
			c := config(24)
			c.PortsPerVM = size
			if got := len(c.Blocks(addrs(n), true)); got != want[i] {
				t.Errorf("%d ports, %d addresses: %d blocks, not %d", size, n, got, want[i])
			}
		}
	}
	if err := config(32).Fits(addrs(1)); err != nil {
		t.Error(err)
	}
	err := config(100).Fits(addrs(1))
	for _, want := range []string{"vmsPerHost 32", "portsPerVM 256", "4 addresses"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("100 VMs on one address: %v, without %q", err, want)
		}
	}
	if err := config(100).Fits([]netip.Addr{netip.MustParseAddr("2001:db8::1")}); err == nil || !strings.Contains(err.Error(), "IPv6") {
		t.Errorf("IPv6 has blocks of its own: %v", err)
	}
	if n := len(config(1).Blocks(addrs(1), false)); n != 0 {
		t.Errorf("an IPv4 address has %d IPv6 blocks", n)
	}
	prefixes := func(s string) []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix(s)} }
	for what, f := range map[string]func(*Config){
		"no power of two":             func(c *Config) { c.PortsPerVM = 1000 },
		"too few ports":               func(c *Config) { c.PortsPerVM = 32 },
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
