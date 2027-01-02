// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Dedicated NAT with the real agents of a host and of a forwarder. The test is the controller, and writes HostPorts.

// leavesBy checks that a VM gets out from one of its pieces, both ways and with all that it may send.
func (g *vm) leavesBy(first ...uint16) {
	t := g.w.t
	t.Helper()
	for _, to := range []netip.Addr{server4, other4, server6, other6} {
		mine := public4
		if to.Is6() {
			mine = public6
		}
		ours := func(who string) bool {
			a, err := netip.ParseAddrPort(who)
			return err == nil && a.Addr().Unmap() == mine && slices.ContainsFunc(first, func(f uint16) bool { return a.Port() >= f && a.Port() < f+64 })
		}
		if who := g.asks(to); !ours(who) {
			t.Errorf("%s asks %s as %s", g.ns, to, who)
		}
		c, err := g.tcp(to)
		if err != nil {
			t.Errorf("%s: %v", g.ns, err)
			continue
		}
		if who, err := says(c); err != nil || !ours(who) {
			t.Errorf("%s calls %s as %s: %v", g.ns, to, who, err)
		}
		_ = c.Close()
		if !g.pings(to) {
			t.Errorf("%s gets no answer to a ping from %s", g.ns, to)
		}
	}
}

// hostPorts is what the host says of its pieces.
func (w *edgeWorld) hostPorts() v1alpha1.HostPortsStatus {
	w.t.Helper()
	p := &v1alpha1.HostPorts{}
	must(w.t, w.client.Get(w.t.Context(), client.ObjectKey{Name: w.host.name}, p))
	return p.Status
}

// closed waits until the host says that just these are. Then the kernel must not have a connection by one of them, whoever began it: the agent has to find the same by the address of a VM as in the whole table.
func (w *edgeWorld) closed(what string, all ...v1alpha1.HostPiece) {
	w.t.Helper()
	eventually(w.t, what+": the host says what is closed", func() error {
		got := w.hostPorts().Closed
		if len(got) != len(all) {
			return fmt.Errorf("it says %v", got)
		}
		for _, x := range all {
			if !slices.Contains(got, v1alpha1.ClosedPiece{Address: x.Address, First: x.First, Giving: x.Giving}) {
				return fmt.Errorf("it says %v, without %v", got, x)
			}
		}
		return nil
	})
	for l := range strings.Lines(on(w.t, w.host.host, "sh", "-c", "conntrack -L; conntrack -L -f ipv6")) {
		zone, to := 0, ""
		if _, v, there := strings.Cut(l, " zone="); there {
			zone, _ = strconv.Atoi(strings.Fields(v)[0])
		}
		for _, f := range strings.Fields(l) {
			name, v, _ := strings.Cut(f, "=")
			if name == "dst" {
				to = v
			}
			if port, err := strconv.Atoi(v); name == "dport" && err == nil && zone >= ovnlocal.FirstDNSZone && slices.ContainsFunc(all, func(x v1alpha1.HostPiece) bool {
				return x.Address == to && int(x.First) <= port && port < int(x.First)+int(x.Ports)
			}) {
				w.t.Errorf("%s: the host says that it is closed, and has %s", what, strings.TrimSpace(l))
			}
		}
	}
}

// refused checks that a VM hears at once that it does not get out, and why the host says so.
func (w *edgeWorld) refused(g *vm, why v1alpha1.WayOutReason) {
	w.t.Helper()
	w.host.says("why "+g.attached+" does not get out", func(hs v1alpha1.HostState) bool { return lacks(hs, g.attached) == string(why) })
	w.settled(w.host) // it may say that before OVN opened the port of a new VM
	for _, to := range []netip.Addr{server4, server6} {
		began := time.Now()
		if err := g.refusal(netip.AddrPortFrom(to, 7)); !errors.Is(err, syscall.ECONNREFUSED) || time.Since(began) > 500*time.Millisecond {
			w.t.Errorf("%s calls %s, and hears after %s: %v", g.ns, to, time.Since(began), err)
		}
	}
}

// noSharedWay checks that nothing of a VM left by an address of a host.
func (w *edgeWorld) noSharedWay() {
	w.t.Helper()
	bad := map[string]int{}
	for _, p := range w.out.seen(func(p packet) bool { return true }) {
		a := p.from.Addr()
		// The errors of the two machines themselves are about packets of the outside.
		if !pool4.Contains(a) && !pool6.Contains(a) && !a.IsLinkLocalUnicast() && !a.IsUnspecified() && !p.answer && p.protocol != unix.IPPROTO_ICMPV6 && p.protocol != unix.IPPROTO_ICMP {
			bad[fmt.Sprintf("%s to %s, protocol %d", p.from, p.to, p.protocol)]++
		}
	}
	if len(bad) > 0 {
		w.t.Errorf("left without a public address: %v", bad)
	}
}

func changed(all []v1alpha1.HostPiece, state v1alpha1.PieceState, first int32) []v1alpha1.HostPiece {
	all = slices.Clone(all)
	for i := range all {
		if all[i].First == first {
			all[i].State = state
		}
	}
	return all
}

// large has a VM and the outside send each other UDP packets that are in parts on the way.
func (w *edgeWorld) large(t *testing.T, g *vm, to netip.Addr) {
	t.Helper()
	l := w.out.late(to)
	defer func() { _ = l.c.Close() }()
	c := from(t, g.ns, netip.AddrPort{}, l.at)
	defer func() { _ = c.Close() }()
	b := make([]byte, 9000)
	gets := func(what string, send func() error, by *net.UDPConn) (from netip.AddrPort) {
		t.Helper()
		var n int
		var err error
		for range 3 { // no router cuts IPv6, so the sender learns of the MTU first
			must(t, send())
			_ = by.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			if n, from, err = by.ReadFromUDPAddrPort(b); n == 4000 {
				return from
			}
		}
		t.Errorf("%s: %d of 4000 bytes came: %v", what, n, err)
		return from
	}
	back := gets("UDP from "+g.ns+" to "+to.String(), func() error { _, err := c.Write(make([]byte, 4000)); return err }, l.c)
	if back.IsValid() {
		gets("UDP from "+to.String()+" to "+g.ns, func() error { _, err := l.c.WriteToUDPAddrPort(make([]byte, 4000), back); return err }, c)
	}
}

func TestDedicated(t *testing.T) {
	w := newEdgeWorld(t, false)
	w.dump()
	w.says(true)
	w.e.getsOut()

	t.Run("out and back", func(t *testing.T) {
		w.e.leavesBy(1024)
		for _, to := range []netip.Addr{server4, server6} { // in fragments
			if out := output("ip", "netns", "exec", w.e.ns, "ping", "-c3", "-i0.1", "-W1", "-s", "4000", to.String()); !strings.Contains(out, " 100% packet loss") {
				t.Errorf("a ping of 4000 bytes from a shared address to %s is not dropped: %s", to, out)
			}
			w.large(t, w.e, to)
		}
		w.refused(w.f, v1alpha1.WayOutNoBlock)
		w.noSharedWay()
	})

	t.Run("errors", func(t *testing.T) {
		for _, to := range []netip.Addr{server4, server6} {
			w.e.inside(func() error {
				c, err := net.Dial("udp", netip.AddrPortFrom(to, 9).String()) // nobody is there
				if err != nil {
					return err
				}
				defer func() { _ = c.Close() }()
				_, _ = c.Write([]byte("?"))
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				if _, err := c.Read(make([]byte, 10)); !errors.Is(err, syscall.ECONNREFUSED) {
					t.Errorf("nobody is at %s, and the VM hears %v", to, err)
				}
				return nil
			})
			w.out.hearsOfNobody(t, w.e, to)
			// The forwarder answers that it was on the way for too long. It is the second hop: the host is none.
			if out := output("ip", "netns", "exec", w.e.ns, "ping", "-n", "-c2", "-i0.2", "-W1", "-t", "2", to.String()); !strings.Contains(out, "exceeded") {
				t.Errorf("with few hops to %s: %s", to, out)
			}
		}
	})

	t.Run("the host has no way out of its own", func(t *testing.T) {
		defer noWayOut(t)()
		w.e.leavesBy(1024)
	})

	t.Run("ovn-controller is away", func(t *testing.T) {
		run(t, "lab", "stop", "h1", "ovn-controller")
		run(t, "ip", "-n", "h1", "neigh", "flush", "dev", "pub0") // what it has learned would end at some time
		w.e.leavesBy(1024)
		run(t, "lab", "start", "h1", "ovn-controller")
		w.host.says("that it is ready", ready)
	})

	t.Run("strangers", func(t *testing.T) {
		defer wrongTable(t, "h2")()
		w.strangers(t, "a forwarder with an old table", "h2", "edge0")
	})

	t.Run("the host gets a ping in parts", func(t *testing.T) {
		const body = "an answer"
		for i, to := range []netip.Addr{server4, server6} {
			w.out.forget()
			output("ip", "netns", "exec", w.e.ns, "ping", "-c1", "-W1", to.String())
			asked := w.out.seen(func(p packet) bool { return p.to.Addr() == to && !p.answer && p.from.Port() != 0 })
			if len(asked) == 0 {
				t.Fatalf("no ping came to %s", to)
			}
			at := asked[0].from
			echo := append([]byte{0, 0, 0, 0, byte(at.Port() >> 8), byte(at.Port()), 0, 2}, body+strings.Repeat(".", 64-8-len(body))...)
			protocol, pseudo := byte(unix.IPPROTO_ICMP), []byte(nil)
			if to.Is6() {
				echo[0], protocol = 129, unix.IPPROTO_ICMPV6
				pseudo = append(slices.Concat(to.AsSlice(), at.Addr().AsSlice()), 0, 0, 0, byte(len(echo)), 0, 0, 0, protocol)
			}
			binary.BigEndian.PutUint16(echo[2:], checksum(pseudo, echo))
			parts := [][]byte{packetOf(to, at.Addr(), protocol, echo[:32], 7, 0x2000), packetOf(to, at.Addr(), protocol, echo[32:], 7, 32/8)}
			if to.Is6() {
				parts[0] = packetOf(to, at.Addr(), unix.IPPROTO_FRAGMENT, append([]byte{protocol, 0, 0, 1, 0, 0, 0, 7}, echo[:32]...), 0, 0)
				parts[1] = packetOf(to, at.Addr(), unix.IPPROTO_FRAGMENT, append([]byte{protocol, 0, 0, 32, 0, 0, 0, 7}, echo[32:]...), 0, 0)
			}
			got := sniff(t, w.e.ns, "eth0", body)
			for _, c := range []struct {
				what    string
				packets [][]byte
				want    int
			}{{"in one", [][]byte{packetOf(to, at.Addr(), protocol, echo, 0, 0)}, 1}, {"in parts", parts, 0}} {
				right := wrongTable(t, "h2") // the forwarder drops the parts too
				for _, p := range c.packets {
					sendFrame(t, "h2", "edge0", dataplane.PublicMAC(w.number), p)
				}
				if n, _ := got(); n != c.want {
					t.Errorf("IPv%d, an answer %s: the VM gets %d, not %d", []int{4, 6}[i], c.what, n, c.want)
				}
				right()
			}
		}
	})

	t.Run("a VM needs more", func(t *testing.T) {
		all, _ := w.e.opensMany(server4, 50)
		needs := v1alpha1.PortsNeed{Endpoint: "e", Family: "IPv4", Has: 64}
		eventually(t, "the host says so", func() error {
			if got := w.hostPorts().Needs; !slices.Equal(got, []v1alpha1.PortsNeed{needs}) {
				return fmt.Errorf("it says %+v", got)
			}
			return nil
		})
		more := append(pieces(1024), v1alpha1.HostPiece{Address: public4.String(), First: 4096, Ports: 128, Giving: 5, Endpoint: "e", State: v1alpha1.PieceOpen})
		w.has(more...)
		next, late := w.e.opensMany(server4, 40)
		t.Logf("%d of 40 connections waited for a port", late)
		all = append(all, next...)
		w.out.answer("it has more", all)
		hangUp(all)
		eventually(t, "it does not need more any more", func() error {
			if got := w.hostPorts().Needs; len(got) != 0 {
				return fmt.Errorf("it says %+v", got)
			}
			return nil
		})
		w.has(pieces(1024)...)
		w.settled(w.host)
		w.closed("the piece is gone")
	})

	call := func(t *testing.T, g *vm, to netip.Addr) (net.Conn, string) {
		t.Helper()
		c, err := g.tcp(to)
		must(t, err)
		who, err := says(c)
		must(t, err)
		return c, who
	}
	t.Run("a piece rests, and has to close", func(t *testing.T) {
		second := append(pieces(1024), v1alpha1.HostPiece{Address: public4.String(), First: 5120, Ports: 64, Giving: 6, Endpoint: "e", State: v1alpha1.PieceOpen})
		four, was := call(t, w.e, server4)
		six, was6 := call(t, w.e, server6)
		w.has(changed(second, v1alpha1.PieceResting, 1024)...)
		eventually(t, "new connections go by the other one", func() error {
			for range 5 {
				if who := w.e.asks(server4); !strings.HasPrefix(who, public4.String()+":51") {
					return errors.New(who)
				}
			}
			return nil
		})
		for c, who := range map[net.Conn]string{four: was, six: was6} {
			if got, err := says(c); err != nil || got != who {
				t.Errorf("the connection of %s: %s, %v", who, got, err)
			}
		}
		// With IPv6 it has no other.
		if err := w.e.refusal(netip.AddrPortFrom(server6, 7)); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("without a piece for new connections the VM hears %v", err)
		}
		w.has(changed(second, v1alpha1.PieceClosing, 1024)...)
		w.closed("both have to close", pieces(1024)...)
		for c, who := range map[net.Conn]string{four: was, six: was6} {
			if got, err := says(c); err == nil {
				t.Errorf("the connection of %s goes on as %s", who, got)
			}
		}
		if who := w.e.asks(server4); !strings.HasPrefix(who, public4.String()+":51") {
			t.Errorf("it asks as %s", who)
		}
		w.has(pieces()...)
		w.closed("none is left")
		// The VPC has no way out here now, as with shared NAT, so nobody is there to refuse it.
		w.host.says("why e does not get out", func(hs v1alpha1.HostState) bool { return lacks(hs, "e") == string(v1alpha1.WayOutNoBlock) })
		if who := w.e.asks(server4); who != "nobody" {
			t.Errorf("without a piece it asks as %s", who)
		}
		w.has(pieces(1024)...)
		w.e.getsOut()
	})

	four, six := w.stream(w.e, server4), w.stream(w.e, server6)
	eventually(t, "both get out", func() error {
		if four.last().IsZero() || six.last().IsZero() {
			return errors.New("not yet")
		}
		return nil
	})
	noGap := func(t *testing.T, since time.Time) {
		t.Helper()
		if a, b := four.gap(since), six.gap(since); a > 150*time.Millisecond || b > 150*time.Millisecond {
			t.Errorf("%s without an answer with IPv4, and %s with IPv6", a, b)
		}
	}
	t.Run("the agent starts again", func(t *testing.T) {
		c, who := call(t, w.e, server4)
		since := time.Now()
		w.host.kill()
		time.Sleep(time.Second)
		w.host.start()
		w.host.says("that it is ready", ready)
		w.settled(w.host)
		if got, err := says(c); err != nil || got != who {
			t.Errorf("the connection of %s: %s, %v", who, got, err)
		}
		w.closed("nothing is closed")
		noGap(t, since)
	})

	t.Run("no word of the provider, and pieces of a backup", func(t *testing.T) {
		p := &v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: w.host.name}}
		must(t, w.client.Delete(t.Context(), p))
		time.Sleep(2 * time.Second) // the forwarder has dropped them by then, and the host may not
		if got := on(t, "h1", "ovs-ofctl", "-O", "OpenFlow15", "dump-flows", "br-nat"); strings.Count(got, "1024-1087)") != 2 {
			t.Errorf("the host has not kept what it has: %s", got)
		}
		w.create(&v1alpha1.HostPorts{ObjectMeta: p.ObjectMeta, Spec: v1alpha1.HostPortsSpec{Restored: true, Pieces: pieces(1024, 2048)}})
		w.settled(w.host)
		since := time.Now()
		w.refused(w.f, v1alpha1.WayOutNoBlock)
		w.closed("it goes on with what it has, and opens nothing")
		noGap(t, since)
		w.edit(&v1alpha1.HostPorts{ObjectMeta: p.ObjectMeta}, func(o client.Object) { o.(*v1alpha1.HostPorts).Spec.Restored = false })
		w.f.getsOut()
		w.f.leavesBy(2048)
		noGap(t, since)
	})

	t.Run("no forwarder", func(t *testing.T) {
		w.out.forget()
		must(t, w.client.Delete(t.Context(), w.forwarder))
		must(t, w.client.Delete(t.Context(), w.tunnel))
		w.refused(w.e, v1alpha1.WayOutNoForwarder)
		w.noSharedWay()
		w.gives(false)
		w.says(true)
		w.e.getsOut()
		w.e.leavesBy(1024)
		w.noSharedWay()
	})

	t.Run("the forwarder does not answer", func(t *testing.T) {
		// There is no other one, so it still gets all.
		open := deaf(t, "h1", "pub0")
		time.Sleep(3 * time.Second)
		since := time.Now()
		open()
		w.e.leavesBy(1024)
		if took := time.Since(since); took > 10*time.Second {
			t.Errorf("after %s", took)
		}
	})

	t.Run("the VPC has a smaller MTU than the forwarder", func(t *testing.T) {
		w.edit(&v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(theVPC)}}, func(o client.Object) { o.(*v1alpha1.VPCState).Spec.MTU = 1300 })
		w.settled(w.host)
		run(t, "ip", "-n", w.e.ns, "link", "set", "eth0", "mtu", "1300")
		defer noWayOut(t)()                               // it has to say so by the forwarder
		for _, to := range []netip.Addr{other4, other6} { // the host has no other way to these
			if !w.out.learns(w.e, to, 1380) {
				t.Errorf("%s sends more than the VPC takes, and does not learn it", to)
			}
		}
	})

	t.Run("the VPC leaves by the host again", func(t *testing.T) {
		w.way(theNetwork, "")
		w.settled(w.host)
		eventually(t, "nothing is left on the host", func() error {
			left := output("ip", "netns", "exec", "h1", "nft", "list", "tables") + strings.Join(w.host.wayPorts(), " ")
			left += output("ip", "-n", "h1", "link") + output("lab", "on", "h1", "ovs-vsctl", "show")
			if strings.Contains(left, "ectobase-nat") || strings.Contains(left, "pub0") || strings.Contains(left, "br-nat") || strings.Contains(left, nat.PortPrefix) {
				return errors.New(left)
			}
			return nil
		})
		w.closed("all pieces", pieces(1024, 2048)...)
		w.noSharedWay()
	})
}

// noWayOut has h1 without a default route, until the function that it returns is called.
func noWayOut(t *testing.T) (back func()) {
	t.Helper()
	all := [][]string{{"-4", "via", server4.String()}, {"-6", "via", server6.String()}}
	for _, r := range all {
		run(t, "ip", "-n", "h1", r[0], "route", "del", "default")
	}
	return func() {
		for _, r := range all {
			run(t, "ip", "-n", "h1", r[0], "route", "add", "default", r[1], r[2])
		}
	}
}

// learns says whether a service outside learns that its answers of this size are too large. Nobody may cut them.
func (w *outside) learns(g *vm, at netip.Addr, size int) bool {
	t := w.t
	t.Helper()
	network := map[bool]string{true: "udp4", false: "udp6"}[at.Is4()]
	var s *net.UDPConn
	must(t, in(outNS, func() (err error) {
		s, err = net.ListenUDP(network, &net.UDPAddr{IP: at.AsSlice(), Port: 98})
		return err
	}))
	defer func() { _ = s.Close() }()
	raw, err := s.SyscallConn()
	must(t, err)
	_ = raw.Control(func(fd uintptr) {
		if at.Is4() {
			err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
		} else {
			err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_DO)
		}
	})
	must(t, err)
	c := g.socket(":0")
	defer func() { _ = c.Close() }()
	_, err = c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(at, 98))
	must(t, err)
	_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, from, err := s.ReadFromUDPAddrPort(make([]byte, 2000))
	must(t, err)
	for range 5 {
		if _, err := s.WriteToUDPAddrPort(make([]byte, size-48), from); errors.Is(err, unix.EMSGSIZE) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// sniff counts the packets with a body at a device, those that come and those that go.
func sniff(t *testing.T, ns, device, body string) (count func() (come, go_ int)) {
	t.Helper()
	var fd int
	must(t, in(ns, func() error {
		d, err := net.InterfaceByName(device)
		if err != nil {
			return err
		}
		all := binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL})
		if fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, int(all)); err != nil {
			return err
		}
		return unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: all, Ifindex: d.Index})
	}))
	t.Cleanup(func() { _ = unix.Close(fd) })
	return func() (come, go_ int) {
		time.Sleep(200 * time.Millisecond)
		b := make([]byte, 2000)
		for {
			n, from, err := unix.Recvfrom(fd, b, 0)
			if err != nil {
				return come, go_
			}
			if !bytes.Contains(b[:n], []byte(body)) {
				continue
			}
			if from.(*unix.SockaddrLinklayer).Pkttype == unix.PACKET_OUTGOING {
				go_++
			} else {
				come++
			}
		}
	}
}

// strangers sends to the bridge of the host, from a device of another machine, what belongs to no connection of a VM: nobody gets it, and nobody
// answers.
func (w *edgeWorld) strangers(t *testing.T, who, machine, device string) {
	t.Helper()
	const body = "a stranger"
	// Something on the host listens, at every address.
	var host *net.UDPConn
	must(t, in("h1", func() (err error) {
		host, err = net.ListenUDP("udp", &net.UDPAddr{Port: 1030})
		return err
	}))
	defer func() { _ = host.Close() }()
	count, vm := sniff(t, "h1", wire, body), sniff(t, w.e.ns, "eth0", body)
	w.out.forget()

	to := []netip.Addr{public4, public6, w.e.v4, w.e.v6, publicOf("h1", true), publicOf("h1", false), netip.MustParseAddr("10.9.0.1"), netip.MustParseAddr("fd09::1"),
		netip.MustParseAddr(nat.Host4), netip.MustParseAddr("127.0.0.1"), dataplane.PublicAddress(w.number), other4, other6}
	n := 0
	for _, a := range to {
		froms := []netip.Addr{server4, netip.MustParseAddr("10.0.1.12")}
		switch {
		case a.Is6() && a.IsLinkLocalUnicast():
			froms = []netip.Addr{dataplane.PublicAddress(w.tunnel.Spec.ForwarderNumber), server6}
		case a.Is6():
			froms = []netip.Addr{server6, netip.MustParseAddr("fd00:0:0:1::c")}
		}
		for _, from := range froms {
			echo := []byte{8, 0, 0, 0, 4, 6, 0, 1}
			protocol := byte(unix.IPPROTO_ICMP)
			if a.Is6() {
				echo[0], protocol = 128, unix.IPPROTO_ICMPV6
			}
			echo = append(echo, body...)
			pseudo := []byte{}
			if a.Is6() {
				pseudo = append(append(append(pseudo, from.AsSlice()...), a.AsSlice()...), 0, 0, 0, byte(len(echo)), 0, 0, 0, protocol)
			}
			binary.BigEndian.PutUint16(echo[2:], checksum(pseudo, echo))
			packets := [][]byte{datagram(netip.AddrPortFrom(from, strangerPort), netip.AddrPortFrom(a, 1030), []byte(body))}
			if a.Is4() || !a.IsLinkLocalUnicast() { // such a look is what a forwarder may do
				packets = append(packets, packetOf(from, a, protocol, echo, 0, 0))
			}
			for _, flags := range []byte{0x02, 0x12, 0x10} { // SYN, its answer, and a later one
				packets = append(packets, packetOf(from, a, unix.IPPROTO_TCP, tcpTo1030(from, a, flags, body), 0, 0))
			}
			for _, p := range packets {
				sendFrame(t, machine, device, dataplane.PublicMAC(w.number), p)
				n++
			}
		}
	}
	came, went := count()
	if came < n {
		t.Errorf("%s: of %d packets %d came to the host, so this tests less than it should", who, n, came)
	}
	if went > 0 {
		t.Errorf("%s: the host answers %d of %d", who, went, n)
	}
	if got, _ := vm(); got > 0 {
		t.Errorf("%s: the VM gets %d", who, got)
	}
	_ = host.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, from, err := host.ReadFromUDPAddrPort(make([]byte, 100)); err == nil {
		t.Errorf("%s: a program on the host gets one from %s", who, from)
	}
	if got := w.out.seen(func(p packet) bool { return p.from.Port() == strangerPort || p.to.Port() == strangerPort }); len(got) > 0 {
		t.Errorf("%s: outside are %v", who, got)
	}
	if got := on(t, "h1", "sh", "-c", fmt.Sprintf("conntrack -L 2>/dev/null | grep -c 'port=%d ' || true", strangerPort)); strings.TrimSpace(got) != "0" {
		t.Errorf("%s: the host keeps %s connections for them", who, got)
	}
}

// strangerPort is where the packets of strangers are from. No VM asks there. What comes from port 7 may be the answer to one of its own
// connections, as port 1030 is in its piece.
const strangerPort = 4999

// tcpTo1030 is one of TCP, from a stranger to port 1030.
func tcpTo1030(from, to netip.Addr, flags byte, body string) []byte {
	s := []byte{strangerPort >> 8, strangerPort & 0xff, 1030 >> 8, 1030 & 0xff, 0, 0, 0, 1, 0, 0, 0, 1, 0x50, flags, 0xff, 0xff, 0, 0, 0, 0}
	s = append(s, body...)
	pseudo := append(append([]byte{}, from.AsSlice()...), to.AsSlice()...)
	pseudo = append(pseudo, 0, unix.IPPROTO_TCP, byte(len(s)>>8), byte(len(s)))
	binary.BigEndian.PutUint16(s[16:], checksum(pseudo, s))
	return s
}

// sendFrame sends an IP packet from a device to a MAC.
func sendFrame(t *testing.T, ns, device, to string, ip []byte) {
	t.Helper()
	kind := uint16(unix.ETH_P_IP)
	if ip[0]>>4 == 6 {
		kind = unix.ETH_P_IPV6
	}
	must(t, in(ns, func() error {
		d, err := net.InterfaceByName(device)
		if err != nil {
			return err
		}
		fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		b := append(slices.Concat(hardware(to), d.HardwareAddr), byte(kind>>8), byte(kind))
		return unix.Sendto(fd, append(b, ip...), 0, &unix.SockaddrLinklayer{Ifindex: d.Index})
	}))
}

// dump says what the host has, for a test that failed.
func (w *edgeWorld) dump() {
	w.t.Cleanup(func() {
		if w.t.Failed() {
			b, _ := json.Marshal(w.hostPorts())
			w.t.Logf("%s\n%s", b, output("sh", "-c", "ip netns exec h1 nft list ruleset; ip -n h1 addr show pub0; ip -n h1 neigh show dev pub0; lab on h1 ovs-ofctl -O OpenFlow15 dump-flows br-nat; lab on h1 ovs-ofctl -O OpenFlow15 dump-groups br-nat; conntrack -L 2>/dev/null"))
		}
	})
}
