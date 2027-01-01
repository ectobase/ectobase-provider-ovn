// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// natFlags are those of an agent with some blocks of 64 ports, from 40000 on.
func natFlags(blocks int, wait time.Duration) []string {
	return []string{"--nat-interface=wan0", fmt.Sprintf("--nat-ports=40000-%d", 40000+64*blocks-1), "--nat-start-ports=64", "--nat-max-ports=64", "--nat-vms-per-host=1", "--nat-wait=" + wait.String()}
}

// guest starts a VM in a VPC, with the interface and the attachment id. It does not wait for a way out.
func (a *agent) guest(in network, id string, number int32) *vm {
	a.p.t.Helper()
	a.p.of[id] = in
	g := a.run(strings.ReplaceAll(id, "-", ""), number, a.attach(id, number))
	g.attached = id
	a.p.create(a.p.endpoint(id, number, a, id))
	return g
}

// end takes a VM off the network, as the provider and core do.
func (a *agent) end(id string) {
	a.p.t.Helper()
	a.order(id)
	a.says("that "+id+" is closed", closed(id))
	must(a.p.t, a.p.client.Delete(a.p.t.Context(), &v1alpha1.Endpoint{ObjectMeta: a.p.endpoint(id, 1, a, id).ObjectMeta}))
	a.order()
	a.detach(id)
}

// again starts the VM of an interface again: run is the new attachment, of the same interface.
func (a *agent) again(id, was, run string, number int32) *vm {
	a.p.t.Helper()
	a.p.of[run] = a.p.of[id]
	a.order(was)
	a.says("that "+was+" is closed", closed(was))
	e := &v1alpha1.Endpoint{}
	must(a.p.t, a.p.client.Get(a.p.t.Context(), client.ObjectKey{Name: id}, e))
	e.Spec.Place = &v1alpha1.Place{Host: a.name, Attachment: run}
	must(a.p.t, a.p.client.Update(a.p.t.Context(), e))
	a.order()
	a.detach(was)
	g := a.run(run, number, a.attach(run, number))
	g.attached = run
	return g
}

// blockOf is the block that a VM leaves with, as the wire says, for IPv4 and IPv6.
func (w *outside) blockOf(g *vm) (of [2]string) {
	w.t.Helper()
	for i, to := range []netip.Addr{server4, server6} {
		w.forget()
		_, err := g.socket(":0").WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, 1003))
		must(w.t, err)
		eventually(w.t, g.ns+" sends something", func() error {
			seen := w.seen(func(p packet) bool { return p.to == netip.AddrPortFrom(to, 1003) })
			if len(seen) == 0 {
				return errors.New("nothing came")
			}
			of[i] = fmt.Sprintf("%s/%d", seen[0].from.Addr(), (seen[0].from.Port()-40000)/64)
			return nil
		})
	}
	return of
}

// lacks says why an interface has no way out, or "".
func lacks(hs v1alpha1.HostState, id string) string {
	if hs.Status.WayOut == nil {
		return "nobody has one"
	}
	for _, o := range hs.Status.WayOut.Without {
		if string(o.Endpoint) == id && o.Attachment == id {
			return string(o.Reason)
		}
	}
	return ""
}

// getsOut waits until a VM reaches the outside with both families.
func (g *vm) getsOut() {
	g.w.t.Helper()
	eventually(g.w.t, g.ns+" gets out", func() error {
		for _, to := range []netip.Addr{server4, server6} {
			if got := g.asks(to); got == "nobody" {
				return fmt.Errorf("%s does not answer", to)
			}
		}
		return nil
	})
}

// late is a service outside whose answers come when the test wants.
type late struct {
	c  *net.UDPConn
	at netip.AddrPort
}

func (w *outside) late(at netip.Addr) *late {
	l := &late{at: netip.AddrPortFrom(at, 5000)}
	must(w.t, in(outNS, func() (err error) {
		l.c, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(l.at))
		return err
	}))
	w.t.Cleanup(func() { _ = l.c.Close() })
	return l
}

// hearsOfNobody asks a service, and closes the port. The service has to hear of that for each answer that it sends then, and not only for the first.
func (w *outside) hearsOfNobody(t *testing.T, g *vm, at netip.Addr) {
	t.Helper()
	l, c := w.late(at), g.socket(":0")
	defer func() { _ = l.c.Close() }()
	_, err := c.WriteToUDPAddrPort([]byte("?"), l.at)
	must(t, err)
	_ = l.c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, from, err := l.c.ReadFromUDPAddrPort(make([]byte, 100))
	must(t, err)
	_ = c.Close()
	w.forget()
	const answers = 3
	for range answers {
		_, _ = l.c.WriteToUDPAddrPort([]byte("late"), from)
		time.Sleep(200 * time.Millisecond)
	}
	icmp := map[bool]byte{true: unix.IPPROTO_ICMP, false: unix.IPPROTO_ICMPV6}[at.Is4()]
	if got := w.seen(func(p packet) bool { return p.protocol == icmp && p.answer && p.to.Addr() == at }); len(got) != answers {
		t.Errorf("%s answers %s %d times, where nobody is any more, and hears %d errors", at, from, answers, len(got))
	}
}

// A VM asks something outside, and goes. Another VM gets its ports, of another VPC and with its address, or of the same VPC. It asks the
// same service from the same port. Then the answer to the first one comes. The new VM fills its whole block with questions, so one of
// them has exactly the port of the old one: the test looks for that on the wire before it judges.
func TestLateAnswer(t *testing.T) {
	for _, c := range []struct {
		name    string
		wait    time.Duration
		restart bool
		in      network
		number  int32
	}{
		{"no wait, as a control", 0, false, otherNetwork, 5},
		{"no wait, same VPC, as a control", 0, false, theNetwork, 6},
		{"with the wait", 12 * time.Second, false, otherNetwork, 5},
		{"with the wait, same VPC", 12 * time.Second, false, theNetwork, 6},
		{"with the wait, and a restart of the agent", 12 * time.Second, true, otherNetwork, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newOutside(t)
			p := newProvider(t, natFlags(1, c.wait)...)
			a := p.agents["h1"]
			services := []*late{w.late(server4), w.late(server6)}

			old := a.guest(theNetwork, "old", 5)
			old.getsOut()
			was := map[*late]netip.AddrPort{}
			for _, s := range services {
				_, err := old.socket(":0").WriteToUDPAddrPort([]byte("question"), s.at)
				must(t, err)
				_ = s.c.SetReadDeadline(time.Now().Add(5 * time.Second))
				_, from, err := s.c.ReadFromUDPAddrPort(make([]byte, 100))
				must(t, err)
				was[s] = from
			}
			answer := func(s *late) {
				_, err := s.c.WriteToUDPAddrPort([]byte("for the old one"), was[s])
				must(t, err)
			}
			a.end("old")
			gone := time.Now()
			if c.restart {
				a.kill()
				a.start()
			}
			young := a.guest(c.in, "young", c.number)
			if c.wait > 0 {
				a.says("that young has no block", func(hs v1alpha1.HostState) bool { return lacks(hs, "young") == string(v1alpha1.WayOutNoBlock) })
				for _, s := range services {
					answer(s)
				}
			}
			young.getsOut()
			took := time.Since(gone)
			t.Logf("young gets out %s after old went", took.Round(100*time.Millisecond))
			if took < c.wait {
				t.Errorf("that is before the wait is over")
			}
			w.forget()
			sockets := map[*late][]*net.UDPConn{}
			for _, s := range services {
				for range 64 {
					u := young.socket(":0")
					_, err := u.WriteToUDPAddrPort([]byte("question"), s.at)
					must(t, err)
					sockets[s] = append(sockets[s], u)
				}
				same := w.seen(func(p packet) bool {
					return p.to == s.at && p.from == netip.AddrPortFrom(was[s].Addr().Unmap(), was[s].Port())
				})
				if len(same) != 1 {
					t.Fatalf("%s: %d questions came from %s, so this tests nothing", s.at, len(same), was[s])
				}
				t.Logf("on the wire, before and after: %s to %s", was[s], s.at)
				if c.wait == 0 {
					answer(s)
				}
				time.Sleep(200 * time.Millisecond)
				got := 0
				for _, u := range sockets[s] {
					b := make([]byte, 100)
					_ = u.SetReadDeadline(time.Now().Add(time.Millisecond))
					if n, _, err := u.ReadFromUDPAddrPort(b); err == nil && string(b[:n]) == "for the old one" {
						got++
					}
				}
				switch {
				case c.wait == 0 && got != 1:
					t.Errorf("%s: without the wait the late answer came %d times. So the test does not see it", s.at, got)
				case c.wait > 0 && got != 0:
					t.Errorf("%s: another VM got the late answer", s.at)
				}
			}
		})
	}
}

// More VMs than blocks. The one without runs, reaches its VPC, and gets a block without anybody doing something, after
// the wait, whosever VM went. Only a VM that starts again has its own one at once.
func TestMoreVMsThanBlocks(t *testing.T) {
	const wait = 10 * time.Second
	w := newOutside(t)
	p := newProvider(t, natFlags(2, wait)...)
	a := p.agents["h1"]
	x1, y1 := a.guest(theNetwork, "x1", 5), a.guest(otherNetwork, "y1", 5)
	x1.getsOut()
	y1.getsOut()
	a.says("that all blocks are in use", func(hs v1alpha1.HostState) bool {
		s := hs.Status.WayOut
		return s != nil && len(s.Without) == 0 && len(s.Blocks) == 2 && s.Blocks[0] == v1alpha1.WayOutBlocks{Family: "IPv4", Total: 2} && s.Blocks[1] == v1alpha1.WayOutBlocks{Family: "IPv6", Total: 2}
	})
	x2 := a.guest(theNetwork, "x2", 6)
	noBlock := func(id string) func(v1alpha1.HostState) bool {
		return func(hs v1alpha1.HostState) bool {
			return lacks(hs, id) == string(v1alpha1.WayOutNoBlock) && hs.Status.Ready
		}
	}
	a.says("that x2 has no block", noBlock("x2"))
	if got := x2.ask(x1.v4); got != x1.ns {
		t.Errorf("x2 does not reach its VPC: %s", got)
	}
	for _, to := range []netip.Addr{server4, server6} {
		if got := x2.asks(to); got != "nobody" {
			t.Errorf("x2 has no block, and %s answers %s", to, got)
		}
		if err := x2.refusal(netip.AddrPortFrom(to, 7)); !errors.Is(err, unix.ECONNREFUSED) {
			t.Errorf("x2 calls %s, and hears: %v", to, err)
		}
	}
	// One of its own VPC goes. The wait is for everybody.
	a.end("x1")
	gone := time.Now()
	x2.getsOut()
	if took := time.Since(gone); took < wait || took > 3*wait {
		t.Errorf("x2 got the block of another VM of its VPC after %s, and the wait is %s", took, wait)
	}
	a.says("that all have a block", func(hs v1alpha1.HostState) bool { return lacks(hs, "x2") == "" })
	// y1 starts again and again. It has its block at once each time, and none is there for others meanwhile.
	y, had := "y1", w.blockOf(y1)
	x3 := a.guest(theNetwork, "x3", 7)
	a.says("that x3 has no block", noBlock("x3"))
	for i := range 3 {
		next := fmt.Sprint("y1r", i+1)
		g := a.again("y1", y, next, 5)
		began := time.Now()
		g.getsOut()
		if took := time.Since(began); took > wait/2 {
			t.Errorf("%s got out after %s", next, took)
		}
		if has := w.blockOf(g); has != had {
			t.Errorf("%s has the blocks %s, and not those of before, %s", next, has, had)
		}
		y = next
		if hs, err := a.state(); err != nil || !noBlock("x3")(hs) {
			t.Errorf("x3 got a block: %+v, %v", hs.Status.WayOut, err)
		}
	}
	// Now it goes for good. A block that waits counts as in use, and then x3 has it.
	a.order(y)
	a.says("that "+y+" is closed", closed(y))
	must(t, a.p.client.Delete(t.Context(), &v1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: "y1"}}))
	a.order()
	a.detach(y)
	gone = time.Now()
	x3.getsOut()
	if took := time.Since(gone); took < wait || took > 3*wait {
		t.Errorf("x3 got the block of another VPC after %s, and the wait is %s", took, wait)
	}
	a.says("that all have a block", func(hs v1alpha1.HostState) bool { return lacks(hs, "x3") == "" })
	w.noLeak()
}

// The values do not fit the host: nobody gets a way out, the host says what would fit, and it is ready all the same.
func TestTooFewBlocks(t *testing.T) {
	newOutside(t)
	p := newProvider(t, "--nat-interface=wan0", "--nat-ports=32768-65535", "--nat-start-ports=1024", "--nat-vms-per-host=60")
	a := p.agents["h1"]
	a.guest(theNetwork, "x", 5)
	a.says("which values would fit", func(hs v1alpha1.HostState) bool {
		s := hs.Status.WayOut
		return hs.Status.Ready && s != nil && strings.Contains(s.Message, "vmsPerHost 32, 2 addresses in addressRanges, startPorts 512") && lacks(hs, "x") == string(v1alpha1.WayOutNoBlock)
	})
}

// All ports of a VM are in use for one destination. The interface says so, others are reached, and it ends by itself.
func TestNoPortFree(t *testing.T) {
	newOutside(t)
	p := newProvider(t, natFlags(2, 0)...)
	a := p.agents["h1"]
	g := a.guest(theNetwork, "x", 5)
	g.getsOut()
	var open []*net.UDPConn
	for range 80 {
		c := g.socket(":0")
		_, _ = c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server4, 9))
		open = append(open, c)
	}
	a.says("that x has no port free", func(hs v1alpha1.HostState) bool { return lacks(hs, "x") == string(v1alpha1.WayOutNoPort) })
	if got := g.asks(other4); got == "nobody" {
		t.Error("another destination does not answer")
	}
	a.says("that all is well again", func(hs v1alpha1.HostState) bool { return lacks(hs, "x") == "" })
	for _, c := range open {
		_ = c.Close()
	}
}

// It is switched off again: nothing is left, and nobody gets out.
func TestSwitchedOff(t *testing.T) {
	newOutside(t)
	p := newProvider(t, natFlags(2, 0)...)
	a := p.agents["h1"]
	g := a.guest(theNetwork, "x", 5)
	g.getsOut()
	a.kill()
	a.flags = slices.DeleteFunc(a.flags, func(f string) bool { return strings.HasPrefix(f, "--nat-") })
	a.start()
	a.says("that x has none here", func(hs v1alpha1.HostState) bool {
		return hs.Status.Ready && lacks(hs, "x") == string(v1alpha1.WayOutNotOffered)
	})
	eventually(t, "nothing is left", func() error {
		left := output("lab", "on", "h1", "nft", "list", "tables")
		if slices.ContainsFunc(a.ports(), func(p string) bool { return strings.HasPrefix(p, nat.PortPrefix) }) {
			left += " a port"
		}
		if left = strings.TrimSpace(left); left != "table inet ectobase-tunnels" { // that one is for every host
			return errors.New(left)
		}
		return nil
	})
	if got := g.asks(server4); got != "nobody" {
		t.Errorf("%s answers", got)
	}
	p.way(theNetwork, "") // who has no NATGateway hears nothing of it
	a.says("nothing of a way out", func(hs v1alpha1.HostState) bool { return hs.Status.Ready && hs.Status.WayOut == nil })
}

// The agent is killed again and again, while VMs of two VPCs come and go. On the wire: no port goes from one VM to
// another before the wait is over, also not in one VPC, and nothing leaves with an inner address.
func TestWayOutKilled(t *testing.T) {
	const wait = 5 * time.Second
	w := newOutside(t)
	p := newProvider(t, natFlags(3, wait)...)
	a := p.agents["h1"]
	stop, stopped := make(chan struct{}), make(chan int)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				stopped <- n
				return
			case <-time.After(time.Duration(10+rand.IntN(5000)) * time.Millisecond):
				a.kill()
				a.start()
			}
		}
	}()
	// Each VM asks another port of the service, so the wire says whose a packet is.
	type vmOf struct {
		id  string
		end chan struct{}
	}
	var there []vmOf
	number := map[types.UID]int32{}
	begin := func(i int) {
		in, port := theNetwork, uint16(2000+i)
		if i%2 == 1 {
			in = otherNetwork
		}
		number[in.vpc]++ // both VPCs have the same addresses
		id := fmt.Sprint("k", i)
		g := a.guest(in, id, 5+number[in.vpc])
		v := vmOf{id, make(chan struct{})}
		c := []*net.UDPConn{g.socket(":0"), g.socket(":0")}
		go func() {
			for {
				select {
				case <-v.end:
					return
				case <-time.After(10 * time.Millisecond):
					_, _ = c[0].WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server4, port))
					_, _ = c[1].WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server6, port))
				}
			}
		}()
		there = append(there, v)
	}
	for i := range 40 {
		begin(i)
		if len(there) > 3 { // one more than there are blocks
			j := rand.IntN(len(there))
			a.end(there[j].id) // it sends until its port is closed
			close(there[j].end)
			there = slices.Delete(there, j, j+1)
		}
		time.Sleep(time.Duration(rand.IntN(1500)) * time.Millisecond)
	}
	close(stop)
	t.Logf("killed %d times", <-stopped)
	a.says("that it is ready", ready)
	type last struct {
		who uint16
		at  time.Time
	}
	had, changes := map[netip.AddrPort]last{}, [2]int{} // in one VPC, and between two
	soonest := time.Hour
	blocks := map[string]bool{}
	for _, p := range w.seen(func(p packet) bool { return p.to.Port() >= 2000 && p.to.Port() < 2040 }) {
		block := netip.AddrPortFrom(p.from.Addr(), 40000+(p.from.Port()-40000)/64*64)
		blocks[block.String()] = true
		if l, seen := had[block]; seen && l.who != p.to.Port() {
			changes[(l.who+p.to.Port())%2]++
			soonest = min(soonest, p.at.Sub(l.at))
			if d := p.at.Sub(l.at); d < wait {
				t.Errorf("%s went from VM %d to %d after %s", block, l.who, p.to.Port(), d)
			}
		}
		had[block] = last{p.to.Port(), p.at}
	}
	t.Logf("%d blocks were used, and went to another VM of the VPC %d times and of the other one %d times, the soonest after %s", len(blocks), changes[0], changes[1], soonest.Round(100*time.Millisecond))
	if changes[0] == 0 || changes[1] == 0 {
		t.Error("no block went on, so this tests nothing")
	}
	w.noLeak()
	for _, v := range there {
		close(v.end)
	}
}
