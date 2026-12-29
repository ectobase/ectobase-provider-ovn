// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// moveTo takes a guest with its open connections to another host, as a live move does: the far end of its
// device goes there.
func (g *vm) moveTo(h string) {
	w, t := g.w, g.w.t
	old := g.host
	delete(w.taps[old], g.attached)
	output("lab", "on", old, "ovs-vsctl", "--if-exists", "del-port", g.tap)
	run(t, "ip", "-n", old, "link", "set", g.tap, "netns", h)
	run(t, "ip", "netns", "exec", h, "sysctl", "-qw", "net.ipv6.conf."+g.tap+".disable_ipv6=1")
	g.host, g.attached = h, g.attached+"-moved"
	w.taps[h][g.attached] = g.tap
	w.moved = map[string]ovnlocal.Help{g.attached: ovnlocal.HelpBegins}
	g.place()
}

const (
	syn = 0x02
	rst = 0x04
	ack = 0x10
)

// send sends TCP packets with these flags from one port of a guest to one of another, and returns the flags of all
// that comes back. No system takes a port above 61000 by itself.
func (g *vm) send(from, to netip.AddrPort, all ...byte) (back byte) {
	t := g.w.t
	t.Helper()
	family := unix.AF_INET6
	at := unix.Sockaddr(&unix.SockaddrInet6{Addr: to.Addr().As16()})
	if to.Addr().Is4() {
		family, at = unix.AF_INET, &unix.SockaddrInet4{Addr: to.Addr().As4()}
	}
	var fd int
	g.inside(func() (err error) {
		fd, err = unix.Socket(family, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.IPPROTO_TCP)
		return err
	})
	defer func() { _ = unix.Close(fd) }()
	for _, flags := range all {
		must(t, unix.Sendto(fd, segment(from, to, flags), 0, at))
	}
	b := make([]byte, 1500)
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); {
		n, _, err := unix.Recvfrom(fd, b, 0)
		if err != nil {
			time.Sleep(time.Millisecond)
			continue
		}
		p := b[:n]
		if to.Addr().Is4() {
			p = p[(p[0]&15)*4:] // only IPv4 comes with its header
		}
		if binary.BigEndian.Uint16(p) == to.Port() && binary.BigEndian.Uint16(p[2:]) == from.Port() {
			back |= p[13]
		}
	}
	return back
}

// segment is a TCP packet without data.
func segment(from, to netip.AddrPort, flags byte) []byte {
	p := []byte{0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 5 << 4, flags, 0xff, 0xff, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(p, from.Port())
	binary.BigEndian.PutUint16(p[2:], to.Port())
	sum := uint32(unix.IPPROTO_TCP + len(p))
	for _, b := range [][]byte{from.Addr().AsSlice(), to.Addr().AsSlice(), p} {
		for i := 0; i < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	p[16], p[17] = byte(^sum>>8), byte(^sum)
	return p
}

// Open TCP connections go on after a live move, whoever opened them and whoever talks, also with a limit for
// what the VM may send. A right that goes before the move does not come back with it, whoever keeps trying, and one that goes
// later ends what needs it. What nobody allows does not get in or out, but for answers to a client's port.
func TestMoveWithGroups(t *testing.T) {
	for _, limited := range []bool{false, true} {
		for _, when := range []string{"during the help", "after the help", "before the move", "to send, before the move"} {
			if when == "to send, before the move" && !limited {
				continue
			}
			t.Run(fmt.Sprintf("limited %v, a right goes %s", limited, when), func(t *testing.T) { moveWithGroups(t, limited, when) })
		}
	}
}

func moveWithGroups(t *testing.T, limited bool, when string) {
	const high = 50080 // of a service, where a client could be
	w := newWorld(t)
	x, y, z := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "two", "a2", 12, "h2"), w.boot("a", "one", "a3", 13, "h2")
	for _, g := range []*vm{x, y, z} {
		g.place()
		g.listen(80, 81, 6005, high)
	}
	on8080 := v1alpha1.PortRange{Protocol: "TCP", Port: 8080}
	ours := v1alpha1.GroupStateSpec{Ingress: rule("peer", "", on8080), LimitsEgress: limited}
	if limited {
		ours.Egress = rule("peer", "", on8080)
	}
	w.group("a", "vm", ours)
	w.group("a", "peer", v1alpha1.GroupStateSpec{Ingress: rule("vm", "", on8080)})
	x.joins("vm")
	y.joins("peer")
	w.apply()

	// By who opened it.
	flows := map[string]map[string]*flow{"the VM": {}, "the peer": {}}
	for family, a := range map[string]map[string]netip.Addr{"IPv4": {"x": x.v4, "y": y.v4}, "IPv6": {"x": x.v6, "y": y.v6}} {
		flows["the VM"]["the VM talks, "+family] = x.talk(y, a["y"], false)
		flows["the VM"]["the peer talks, "+family] = x.talk(y, a["y"], true)
		flows["the peer"]["the peer talks, "+family] = y.talk(x, a["x"], false)
		flows["the peer"]["the VM talks, "+family] = y.talk(x, a["x"], true)
		c, s := x.dial(y, a["y"])
		flows["the VM"]["both talk, to the VM, "+family], flows["the VM"]["both talk, to the peer, "+family] = talks(s, c), talks(c, s)
		c, s = y.dial(x, a["x"])
		flows["the peer"]["both talk, to the VM, "+family], flows["the peer"]["both talk, to the peer, "+family] = talks(c, s), talks(s, c)
	}
	for _, of := range flows {
		for _, f := range of {
			f.starts(t)
		}
	}
	// goOn checks who opened the connections that go on. TCP tries again at growing intervals. maybe is known, and in
	// the docs: a connection that somebody opened to the VM, and in which the VM talks.
	goOn := func(moment string, d time.Duration, theVM, thePeer, maybe bool) {
		t.Helper()
		since := time.Now()
		time.Sleep(d)
		for opener, want := range map[string]bool{"the VM": theVM, "the peer": thePeer} {
			for name, f := range flows[opener] {
				got := f.after(since) > 5
				if opener == "the peer" && maybe && !strings.HasPrefix(name, "the peer talks") {
					t.Logf("%s, %s opened it, %s: goes on: %v", moment, opener, name, got)
				} else if got != want {
					t.Errorf("%s, %s opened it, %s: goes on: %v, not %v", moment, opener, name, got, want)
				}
			}
		}
	}
	noIngress := func() { ours.Ingress = nil; w.group("a", "vm", ours) }
	switch when {
	case "before the move":
		noIngress()
	case "to send, before the move":
		ours.Egress = nil
		w.group("a", "vm", ours)
	}
	if strings.HasSuffix(when, "before the move") {
		w.apply()
		time.Sleep(500 * time.Millisecond)
		goOn("before the move", 2*time.Second, when == "before the move", when != "before the move", false)
	}

	began := time.Now()
	x.moveTo("h2")
	w.apply()
	t.Logf("the move is in effect after %v", time.Since(began).Round(time.Millisecond))
	w.moved[x.attached] = ovnlocal.HelpGoesOn
	if strings.HasSuffix(when, "before the move") {
		// Long enough for one that tried before the move to try again.
		goOn("after the move", 15*time.Second, when == "before the move", when != "before the move", false)
		w.moved[x.attached] = ovnlocal.HelpOver
		w.apply()
		goOn("after the help", 15*time.Second, when == "before the move", when != "before the move", false)
		return
	}
	goOn("after the move", 3*time.Second, true, true, false)

	own := uint16(62000)
	pairs := func(from, to *vm) [][2]netip.Addr { return [][2]netip.Addr{{from.v4, to.v4}, {from.v6, to.v6}} }
	closed := func() {
		t.Helper()
		z.sees(x)
		if limited {
			x.sees(z)
		} else {
			x.sees(z, everything...)
		}
		for _, a := range pairs(z, x) {
			own++
			if back := z.send(netip.AddrPortFrom(a[0], own), netip.AddrPortFrom(a[1], high), ack, syn); back&syn != 0 {
				t.Errorf("a SYN after an ACK gets in at %s", a[1])
			}
			if back := x.send(netip.AddrPortFrom(a[1], own), netip.AddrPortFrom(a[0], high), ack, syn); limited && back&syn != 0 {
				t.Errorf("a SYN after an ACK gets out from %s", a[1])
			}
		}
	}
	// answer checks whether a packet from the middle of a connection gets in: the VM says that it knows of none.
	answer := func(from *vm, fromPort, port uint16, want bool) {
		t.Helper()
		for _, a := range pairs(from, x) {
			if got := from.send(netip.AddrPortFrom(a[0], fromPort), netip.AddrPortFrom(a[1], port), ack)&rst != 0; got != want {
				t.Errorf("an answer from port %d of %s to port %d gets in: %v, not %v", fromPort, a[0], port, got, want)
			}
		}
	}
	answers := func(on bool) {
		t.Helper()
		own++
		answer(z, own, 82, false)
		answer(z, own, own, on && !limited) // it may have asked z, if it may send everything
		answer(y, 8080, own, on)
		answer(y, 8081, own, on && !limited)
	}
	closed()
	answers(true)
	w.connect("h2") // a restart of the agent
	w.apply()
	answers(true)
	if when == "after the help" {
		w.moved[x.attached] = ovnlocal.HelpOver
		w.apply()
		goOn("after the help", 3*time.Second, true, true, false)
		closed()
		answers(false)
	}
	noIngress()
	w.apply("h2")
	answers(false)
	goOn("after the right went", 3*time.Second, true, false, true)
}
