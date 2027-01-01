// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// manyFiles lets a test have as many connections as it wants.
func manyFiles(t *testing.T) {
	var limit unix.Rlimit
	must(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &limit))
	limit.Cur = limit.Max
	must(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
}

// opensMany opens so many connections to the outside, a hundred at a time, and keeps them. late is how many took longer than
// a second: their first packet found no port.
func (g *vm) opensMany(to netip.Addr, n int) (all []net.Conn, late int) {
	g.w.t.Helper()
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 100)
	for range n {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			began := time.Now()
			var c net.Conn
			err := in(g.ns, func() (err error) {
				c, err = net.DialTimeout("tcp", netip.AddrPortFrom(to, 7).String(), 20*time.Second)
				return err
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				g.w.t.Errorf("a connection to %s: %v", to, err)
				return
			}
			if time.Since(began) > time.Second {
				late++
			}
			all = append(all, c)
		})
	}
	wg.Wait()
	g.w.t.Cleanup(func() { hangUp(all) })
	return all, late
}

func hangUp(all []net.Conn) {
	for _, c := range all {
		_ = c.(*net.TCPConn).SetLinger(0)
		_ = c.Close()
	}
}

// answer checks that all of these connections still work.
func (w *outside) answer(what string, all []net.Conn) {
	w.t.Helper()
	dead := 0
	for _, c := range all {
		if _, err := says(c); err != nil {
			dead++
		}
	}
	if dead > 0 {
		w.t.Errorf("%s: %d of %d connections do not work any more", what, dead, len(all))
	}
}

// ports are how many a host has to give away, in blocks of 64: free ones by family.
func free(hs v1alpha1.HostState) map[string]int32 {
	all := map[string]int32{}
	if hs.Status.WayOut != nil {
		for _, b := range hs.Status.WayOut.Blocks {
			all[b.Family] = b.Free
		}
	}
	return all
}

// A block that comes, rests and goes, as the kernel does it. No open connection notices, neither the VM's own nor those of others.
func TestBlocksComeAndGo(t *testing.T) {
	manyFiles(t)
	w := newNATWorld(t)
	w.translators["h1"].StartPorts = 64
	a, other := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1") // with the same address
	a.place()
	other.place()
	first := w.give(a, 0)
	w.give(other, 1)
	w.translate("h1")
	tr := w.translators["h1"]
	busy := func() (all []nat.From) {
		t.Helper()
		time.Sleep(time.Second) // Open vSwitch brings its counters up to date about each half a second
		must(t, in("h1", func() (err error) { all, err = tr.Busy(w.ctx()); return err }))
		return all
	}
	use := func(of []nat.From) (u nat.Use) {
		t.Helper()
		must(t, in("h1", func() (err error) { u, err = tr.Use(w.ctx(), of); return err }))
		return u
	}
	theirs, _ := other.opensMany(server4, 5)
	mine, _ := a.opensMany(server4, 15)
	six, _ := a.opensMany(server6, 15)
	if all := busy(); len(all) > 0 {
		t.Errorf("with 15 connections, %v are busy", all)
	}
	more, _ := a.opensMany(server4, 20)
	mine = append(mine, more...)
	from := nat.From{VPC: w.ways["h1"][a.vpc], Inner: a.v4}
	if all := busy(); !slices.Equal(all, []nat.From{from}) {
		t.Errorf("with 35 connections, %v are busy, not %v", all, from)
	}
	for _, of := range [][]nat.From{nil, {from}} {
		if u := use(of); u.Most[from] != 35 || u.Open[first] != 35 {
			t.Errorf("of %v there is %+v, not 35 connections", of, u)
		}
	}
	if u := use([]nat.From{from}); len(u.Most) != 1 {
		t.Errorf("it counts those of others too: %+v", u)
	}

	// Two more, of 128 and 256 ports. Each gets as many connections as it has ports.
	number := w.ways["h1"][a.vpc]
	at := tr.First
	second, third := nat.Block{Address: first.Address, First: at + 128, Last: at + 255}, nat.Block{Address: first.Address, First: at + 256, Last: at + 511}
	has := slices.Clone(w.mappings["h1"])
	for _, b := range []nat.Block{second, third} {
		has = append(has, nat.Mapping{VPC: number, Inner: a.v4, Block: b, Local: w.localOf("h1", nat.From{VPC: number, Inner: a.v4})})
	}
	w.mappings["h1"] = has
	w.translate("h1")
	w.answer("two blocks came", slices.Concat(mine, six, theirs))
	more, _ = a.opensMany(server4, 150)
	mine = append(mine, more...)
	u := use(nil)
	t.Logf("of 150 new connections, the blocks of 64, 128 and 256 ports have %d, %d and %d", u.Open[first]-35, u.Open[second], u.Open[third])
	if u.Most[from] != 185 || u.Open[second] < 15 || u.Open[third] < u.Open[second] {
		t.Errorf("there is %+v", u)
	}

	// The largest one rests: it keeps its connections, and gets no new one.
	had := u.Open[third]
	for i := range has {
		has[i].Rests = has[i].Block == third
	}
	w.translate("h1")
	last, _ := a.opensMany(other4, 60)
	if u = use(nil); u.Open[third] != had {
		t.Errorf("one that rests had %d connections, and has %d", had, u.Open[third])
	}
	w.answer("a block rests", slices.Concat(mine, last, six, theirs))

	// It goes with all that is open by it, and nothing else does.
	w.mappings["h1"] = slices.DeleteFunc(has, func(m nat.Mapping) bool { return m.Block == third })
	w.translate("h1")
	dead := 0
	for _, c := range mine {
		if _, err := says(c); err != nil {
			dead++
		}
	}
	if dead != had {
		t.Errorf("the block had %d connections, and %d ended", had, dead)
	}
	w.answer("a block went", slices.Concat(last, six, theirs))
	w.noLeak()
}

// TCP connections that have ended take no port from new ones to the same destination, also in the time that the kernel remembers them. So
// a VM that opens and closes many needs no more ports for it.
func TestShortConnections(t *testing.T) {
	manyFiles(t)
	w := newNATWorld(t)
	w.translators["h1"].StartPorts = 64
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 0)
	w.translate("h1")
	failed, slow := 0, 0
	for range 400 {
		began := time.Now()
		c, err := a.tcp(server4)
		if err != nil {
			failed++
			continue
		}
		if time.Since(began) > 500*time.Millisecond {
			slow++
		}
		if _, err := says(c); err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	var u nat.Use
	must(t, in("h1", func() (err error) { u, err = w.translators["h1"].Use(w.ctx(), nil); return err }))
	t.Logf("of 400 connections by 64 ports, %d failed and %d were slow. The block has %d in the kernel's table, and needs %v", failed, slow, u.Open[b], slices.Collect(maps.Values(u.Most)))
	if failed+slow > 4 {
		t.Error("those that have ended take the ports of new ones")
	}
	if u.Open[b] < 32 {
		t.Error("the kernel has forgotten them, so this tests nothing")
	}
	for from, most := range u.Most {
		if most > 1 {
			t.Errorf("%v would get more ports for %d connections, and all have ended", from, most)
		}
	}
}

// A VM opens thousands of connections to one destination, and the host gives it the ports for it while it does. The agent is killed
// in between. All find a port, none ends, and at the end the ports go back.
func TestGrowsUnderLoad(t *testing.T) {
	manyFiles(t)
	w := newOutside(t)
	p := newProvider(t, "--nat-interface=wan0", "--nat-ports=40000-48191", "--nat-vms-per-host=1", "--nat-wait=5s", "--nat-idle=5s")
	a := p.agents["h1"]
	other := a.guest(otherNetwork, "y", 5)
	other.getsOut()
	theirs, _ := other.opensMany(server4, 10)
	g := a.guest(theNetwork, "x", 5)
	g.getsOut()
	is := func(four, six int32) func(v1alpha1.HostState) bool {
		return func(hs v1alpha1.HostState) bool { f := free(hs); return f["IPv4"] == four && f["IPv6"] == six }
	}
	a.says("that two have one block each", is(126, 126))
	all, late := g.opensMany(server4, 1500)
	t.Logf("1500 connections are open, %d of them waited for a port", late)
	a.says("that x has 4,096 ports", is(128-1-64, 126))
	time.Sleep(nat.Look + 2*time.Second)
	// Its first blocks have most of these, and are nearly full. The new ones go by the others.
	more, late := g.opensMany(server4, 1000)
	if t.Logf("1000 more are open, %d of them waited for a port", late); late > 20 {
		t.Error("many find no port, and there are more than enough")
	}
	all = append(all, more...)
	a.kill()
	a.start()
	more, late = g.opensMany(server4, 1000)
	t.Logf("1000 more are open, after a restart of the agent, %d of them waited for a port", late)
	all = append(all, more...)
	six, late := g.opensMany(server6, 200)
	t.Logf("and 200 with IPv6, %d waited", late)
	a.says("that x has the most, 4,096 ports, and 512 with IPv6", is(128-1-64, 128-1-8))
	w.answer("x has grown", slices.Concat(all, six, theirs))
	if hs, err := a.state(); err != nil || lacks(hs, "x") != "" || lacks(hs, "y") != "" {
		t.Errorf("the host says %+v, %v", hs.Status.WayOut, err)
	}
	from := map[string]bool{}
	for _, c := range all {
		who, err := says(c)
		must(t, err)
		if from[who] {
			t.Errorf("%s is there twice", who)
		}
		from[who] = true
	}
	hangUp(all)
	ended, seen := time.Now(), ""
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("free at each time after the connections ended:%s\n%s", seen, a.blocks())
		}
	})
	var last int32
	// A block goes back in four looks, 10 s apart (nat.Look): it is not needed, it rests, it is empty, its wait is over. The first one is up to
	// 10 s away, so that is 30 to 42 s. Where the first look still counts connections that are just ending, the block needs one or two more: up to
	// 63 s. It took 35 to 56 s here, the longest with busy CPUs. The kernel keeps an ended connection for 10 s, which adds nothing, as the block
	// rests for that long anyway. So twelve looks are about twice the longest time.
	within(t, 12*nat.Look, "the ports go back", func() error {
		hs, err := a.state()
		if now := free(hs)["IPv4"]; err == nil && now != last {
			last = now
			seen += fmt.Sprintf(" %s: %d", time.Since(ended).Round(100*time.Millisecond), now)
		}
		if f := free(hs); err == nil && f["IPv4"] != 126 {
			err = fmt.Errorf("%v are free", f)
		}
		return err
	})
	t.Logf("free at each time after the connections ended:%s", seen)
	w.answer("the ports went back", slices.Concat(six, theirs))
	if g.asks(server4) == "nobody" {
		t.Error("x does not get out any more")
	}
	w.noLeak()
}

// blocks says of each IPv4 block that is not free what the agent has on record, and which connections of the kernel still use its ports.
func (a *agent) blocks() string {
	var r struct{ NAT nat.Record }
	b, err := os.ReadFile(filepath.Join(filepath.Dir(a.sock), "node.json"))
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil {
		return err.Error()
	}
	cut := regexp.MustCompile(`dst=(\S+) (?:sport=\d+ dport=(\d+)|type)`)
	entries := strings.Split(output("lab", "on", a.host, "conntrack", "-L", "-f", "ipv4"), "\n")
	says := &strings.Builder{}
	fmt.Fprintf(says, "the host is up for %s\n", strings.TrimSpace(output("cut", "-d ", "-f1", "/proc/uptime")))
	for _, l := range r.NAT.Leases {
		if !l.Address.Is4() {
			continue
		}
		var of []string
		for _, e := range entries {
			all := cut.FindAllStringSubmatch(e, -1)
			if len(all) < 2 || all[len(all)-1][1] != l.Address.String() {
				continue
			}
			if port, err := strconv.Atoi(all[len(all)-1][2]); err == nil && port >= int(l.First) && port <= int(l.Last) {
				of = append(of, strings.Join(strings.Fields(e), " "))
			}
		}
		fmt.Fprintf(says, "%s: of %q, rests %v, freed %v, %d connections\n", l.Block, l.Attachment, l.Rests, l.Freed, len(of))
		for _, e := range of[:min(len(of), 5)] {
			fmt.Fprintf(says, "    %s\n", e)
		}
	}
	return says.String()
}

// A late answer, once the block that its question left by is another VM's: one that a running VM gave back, or that a VM had got
// more when it went. The test sees the very same address and port on the wire before and after.
func TestLateAnswerByOtherBlocks(t *testing.T) {
	for _, c := range []struct {
		name  string
		wait  time.Duration
		stays bool // the VM runs on, and gave the block back
	}{
		{"one that had come later, no wait, as a control", 0, false},
		{"one that had come later", 12 * time.Second, false},
		{"one that was given back, no wait, as a control", 0, true},
		{"one that was given back", 12 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newOutside(t)
			run(t, "lab", "on", "h1", "sysctl", "-qw", "net.netfilter.nf_conntrack_udp_timeout=3", "net.netfilter.nf_conntrack_udp_timeout_stream=3")
			t.Cleanup(func() {
				output("lab", "on", "h1", "sysctl", "-qw", "net.netfilter.nf_conntrack_udp_timeout=30", "net.netfilter.nf_conntrack_udp_timeout_stream=120")
			})
			p := newProvider(t, "--nat-interface=wan0", "--nat-ports=40000-40127", "--nat-vms-per-host=1", "--nat-wait="+c.wait.String(), "--nat-idle=1s")
			a := p.agents["h1"]
			s := w.late(server4)
			old := a.guest(theNetwork, "old", 5)
			old.getsOut()
			// It asks until a question leaves by the second block.
			var was netip.AddrPort
			var sockets []*net.UDPConn
			eventually(t, "the second block is in use", func() error {
				for range 10 {
					u := old.socket(":0")
					sockets = append(sockets, u)
					_, err := u.WriteToUDPAddrPort([]byte("question"), s.at)
					must(t, err)
				}
				for {
					_ = s.c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
					_, from, err := s.c.ReadFromUDPAddrPort(make([]byte, 100))
					if err != nil {
						return errors.New("no question comes from it")
					}
					if from.Port() >= 40064 {
						was = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
						return nil
					}
				}
			})
			for _, u := range sockets {
				_ = u.Close()
			}
			if c.stays {
				a.says("that old gave the block back", func(hs v1alpha1.HostState) bool {
					return hs.Status.WayOut != nil && (free(hs)["IPv4"] == 1 || c.wait > 0 && !strings.Contains(on(t, "h1", "nft", "list", "table", "inet", "ectobase-nat"), "40064-40127"))
				})
			} else {
				a.end("old")
			}
			answer := func() {
				_, err := s.c.WriteToUDPAddrPort([]byte("for the old one"), was)
				must(t, err)
			}
			gone := time.Now()
			young := a.guest(otherNetwork, "young", 5) // with the same address
			if c.wait > 0 {
				a.says("that young has no block", func(hs v1alpha1.HostState) bool { return lacks(hs, "young") == string(v1alpha1.WayOutNoBlock) })
				answer()
			}
			young.getsOut()
			if took := time.Since(gone); took < c.wait-2*time.Second {
				t.Errorf("young has a block %s after old gave it back", took)
			}
			// It asks the same until a question leaves from there.
			w.forget()
			same := func() bool { return len(w.seen(func(p packet) bool { return p.to == s.at && p.from == was })) > 0 }
			sockets = nil
			got := 0
			eventually(t, "young has "+was.String(), func() error {
				for range 10 {
					u := young.socket(":0")
					sockets = append(sockets, u)
					_, err := u.WriteToUDPAddrPort([]byte("question"), s.at)
					must(t, err)
				}
				if !same() {
					return errors.New("no question comes from there")
				}
				if c.wait == 0 {
					answer()
				}
				time.Sleep(100 * time.Millisecond)
				for _, u := range sockets {
					b := make([]byte, 100)
					_ = u.SetReadDeadline(time.Now().Add(time.Millisecond))
					if n, _, err := u.ReadFromUDPAddrPort(b); err == nil && string(b[:n]) == "for the old one" {
						got++
					}
				}
				return nil
			})
			t.Logf("on the wire, before and after: %s to %s, %s after it was given back", was, s.at, time.Since(gone).Round(100*time.Millisecond))
			if c.wait == 0 && got != 1 {
				t.Errorf("without the wait the late answer came %d times. So the test does not see it", got)
			} else if c.wait > 0 && got != 0 {
				t.Error("another VM got the late answer")
			}
		})
	}
}

// A VM wants more ports, and the host has none left: its interface says so, its open connections go on, and once another one goes and the
// wait is over, it has them.
func TestCannotGrow(t *testing.T) {
	w := newOutside(t)
	p := newProvider(t, "--nat-interface=wan0", "--nat-ports=40000-40127", "--nat-vms-per-host=1", "--nat-wait=3s")
	a := p.agents["h1"]
	x, y := a.guest(theNetwork, "x", 5), a.guest(theNetwork, "y", 6)
	x.getsOut()
	y.getsOut()
	all, _ := x.opensMany(server4, 40)
	a.says("that x cannot grow", func(hs v1alpha1.HostState) bool {
		return lacks(hs, "x") == string(v1alpha1.WayOutNoMoreBlocks) && lacks(hs, "y") == ""
	})
	a.end("y")
	more, late := x.opensMany(server4, 60) // more than its block has
	t.Logf("%d of 60 waited for a port", late)
	w.answer("x has grown", append(all, more...))
	hangUp(more) // with all of them it wants to grow again
	a.says("that x is well", func(hs v1alpha1.HostState) bool { return lacks(hs, "x") == "" })
}

// A thousand VMs share one address, IPv4 and IPv6. The rules of all are there, those at both ends get out, and one of them gets more.
func TestAThousandVMs(t *testing.T) {
	w := newNATWorld(t)
	tr := w.translators["h1"]
	tr.StartPorts, tr.First = 64, 1024
	first, last := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	first.place()
	last.place()
	x := w.give(first, 0)
	for i := range 998 {
		at := uint16(1024 + 64*(i+1))
		for _, v4 := range []bool{true, false} {
			inner := netip.AddrFrom4([4]byte{10, 7, byte(i / 250), byte(i % 250)})
			if !v4 {
				inner = netip.AddrFrom16([16]byte{0: 0xfd, 13: 7, 14: byte(i / 250), 15: byte(i % 250)})
			}
			w.mappings["h1"] = append(w.mappings["h1"], nat.Mapping{VPC: 1, Inner: inner, Block: nat.Block{Address: publicOf("h1", v4), First: at, Last: at + 63}, Local: i + 2})
		}
	}
	w.numbers["h1"] = 999
	y := w.give(last, 999)
	began := time.Now()
	w.translate("h1")
	t.Logf("the rules of 1,000 VMs are there after %s, with OVN", time.Since(began).Round(time.Millisecond))
	first.goesOut(w, x)
	last.goesOut(w, y)
	open, _ := first.opensMany(server4, 30)
	theirs, _ := last.opensMany(server4, 30)
	more := nat.Block{Address: x.Address, First: 1024 + 64*1000, Last: 1024 + 64*1001 - 1}
	w.mappings["h1"] = append(w.mappings["h1"], nat.Mapping{VPC: w.ways["h1"][first.vpc], Inner: first.v4, Block: more, Local: 1})
	began = time.Now()
	must(t, in("h1", func() error { return tr.Apply(w.ctx(), w.stateOf("h1")) }))
	t.Logf("one more block takes %s", time.Since(began).Round(time.Millisecond))
	got, _ := first.opensMany(server4, 60)
	w.answer("one more block", slices.Concat(open, got, theirs))
	w.noLeak()
}
