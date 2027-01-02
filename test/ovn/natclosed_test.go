// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// send lets a VM send one IP packet as it is.
func (g *vm) sendRaw(ip []byte) {
	g.w.t.Helper()
	fd, link := g.packets(unix.ETH_P_IP)
	defer func() { _ = unix.Close(fd) }()
	kind := uint16(unix.ETH_P_IP)
	if ip[0]>>4 == 6 {
		kind = unix.ETH_P_IPV6
	}
	frame := append(append(append([]byte{}, hardware(g.routerMAC())...), hardware(g.mac())...), byte(kind>>8), byte(kind))
	must(g.w.t, unix.Sendto(fd, append(frame, ip...), 0, &unix.SockaddrLinklayer{Ifindex: link}))
}

func checksum(parts ...[]byte) uint16 {
	sum := uint32(0)
	for i, b := range bytes.Join(parts, nil) {
		sum += uint32(b) << (8 * (1 - i%2))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}

// datagram is an IP packet with UDP.
func datagram(from, to netip.AddrPort, body []byte) []byte {
	udp := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, from.Port()), to.Port())
	udp = binary.BigEndian.AppendUint16(udp, uint16(8+len(body)))
	size := udp[4:6]
	pseudo := append(append(append([]byte{}, from.Addr().AsSlice()...), to.Addr().AsSlice()...), 0, unix.IPPROTO_UDP, size[0], size[1])
	udp = binary.BigEndian.AppendUint16(udp, checksum(pseudo, udp, []byte{0, 0}, body))
	udp = append(udp, body...)
	return packetOf(from.Addr(), to.Addr(), unix.IPPROTO_UDP, udp, 0, 0)
}

// packetOf is an IPv4 or IPv6 packet. With IPv4, fragment is the field with the flags.
func packetOf(from, to netip.Addr, protocol byte, body []byte, id, fragment uint16) []byte {
	if from.Is4() {
		h := []byte{0x45, 0, 0, 0, 0, 0, 0, 0, 64, protocol, 0, 0}
		binary.BigEndian.PutUint16(h[2:], uint16(20+len(body)))
		binary.BigEndian.PutUint16(h[4:], id)
		binary.BigEndian.PutUint16(h[6:], fragment)
		h = append(append(h, from.AsSlice()...), to.AsSlice()...)
		binary.BigEndian.PutUint16(h[10:], checksum(h))
		return append(h, body...)
	}
	h := []byte{0x60, 0, 0, 0, 0, 0, protocol, 64}
	binary.BigEndian.PutUint16(h[4:], uint16(len(body)))
	return append(append(append(h, from.AsSlice()...), to.AsSlice()...), body...)
}

// refusal is what a VM hears when it calls an address with TCP.
func (g *vm) refusal(to netip.AddrPort) (err error) {
	g.inside(func() error {
		var c net.Conn
		if c, err = net.DialTimeout("tcp", to.String(), time.Second); err == nil {
			_ = c.Close()
		}
		return nil
	})
	return err
}

// What a VM does not reach: the hosts, and all ranges that are not public.
func TestWayOutIsClosed(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 0)
	w.translate("h1")
	a.goesOut(w, b)
	// Something listens on the host, at every address.
	for _, h := range []string{"h1", "h2"} {
		must(t, in(h, func() error {
			l, err := net.Listen("tcp", ":7")
			if err == nil {
				t.Cleanup(func() { _ = l.Close() })
			}
			return err
		}))
	}
	w.forget()
	addresses := func(all ...string) (out []netip.Addr) {
		for _, s := range all {
			out = append(out, netip.MustParseAddr(s))
		}
		return out
	}
	host := addresses("203.0.113.1", "10.9.0.1", "2001:db8:5::1", "fd09::1")
	closed := addresses("10.200.0.9", "100.64.0.5", "172.16.0.5", "172.31.255.255", "192.168.0.5", "169.254.169.254", "169.254.1.2", "224.0.0.5", "240.0.0.5", "255.255.255.255",
		"10.9.0.2", "fd09::2", "fd00:9::9", "fe80::2", "fec0::1", "ff0e::5", "100::1", "64:ff9b::10.200.0.9", "64:ff9b::192.168.0.5", "64:ff9b::169.254.169.254", "64:ff9b:1::10.200.0.9", "2002:ac8:9::1", "2002:c0a8:5::1",
		"::ffff:10.200.0.9", "::ffff:198.51.100.7", "::10.200.0.9", "::1")
	check := func(all []netip.Addr) {
		t.Helper()
		for _, to := range all {
			from := a.v4
			if to.Is6() {
				from = a.v6
			}
			a.sendRaw(datagram(netip.AddrPortFrom(from, 999), netip.AddrPortFrom(to, 7), []byte("closed")))
			if to.Is4In6() || to.IsMulticast() || to.IsLoopback() || to.IsLinkLocalUnicast() {
				continue // Linux in the VM sends nothing like that by itself
			}
			if err := a.refusal(netip.AddrPortFrom(to, 7)); err == nil || errors.Is(err, syscall.ETIMEDOUT) || strings.Contains(err.Error(), "timeout") {
				t.Errorf("a VM calls %s, and hears: %v", to, err)
			}
		}
	}
	check(append(host, closed...))
	// The last of all addresses that are open, and the first ones.
	for _, s := range []string{"64:ff9b::198.51.100.7", "2002:c633:6407::1", "11.0.0.1", "100.128.0.1", "172.32.0.1", "223.255.255.255"} {
		to := netip.MustParseAddr(s)
		from := a.v4
		if to.Is6() {
			from = a.v6
		}
		a.sendRaw(datagram(netip.AddrPortFrom(from, 999), netip.AddrPortFrom(to, 7), []byte("open")))
		if n := w.seen(func(p packet) bool { return p.to.Addr() == to && p.protocol == unix.IPPROTO_UDP }); len(n) != 1 {
			t.Errorf("%d packets came to %s, which is open", len(n), to)
		}
	}
	// A VM that says that it is another one, or the host.
	w.forget()
	for _, from := range addresses("10.0.1.99", "203.0.113.1", "203.0.113.77") {
		a.sendRaw(datagram(netip.AddrPortFrom(from, 999), netip.AddrPortFrom(server4, 7), []byte("forged")))
	}
	if n := w.seen(func(p packet) bool { return p.protocol == unix.IPPROTO_UDP }); len(n) > 0 {
		t.Errorf("came to the outside: %v", n)
	}

	// The operator opens a range. The host has addresses in it, which stay closed, and those of the other hosts too.
	w.translators["h1"].AllowPrivate = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fc00::/7")}
	w.never = addresses("10.9.0.1", "10.9.0.2", "fd09::1", "fd09::2", "10.200.0.8", "fd00:9::8") // the last two: a host with one interface for all
	w.translate("h1")
	run(t, "ip", "netns", "exec", outNS, "ip", "-6", "route", "add", "local", "fd00:9::/64", "dev", "lo")
	for _, to := range []netip.Addr{netip.MustParseAddr("10.200.0.9"), netip.MustParseAddr("fd00:9::9")} {
		w.fromPort(a.asks(to), b)
	}
	check(append(host, addresses("10.9.0.2", "fd09::2", "10.200.0.8", "fd00:9::8", "192.168.0.5", "100.64.0.5", "fe80::2")...))
	w.noLeak()
}

// geneve returns what one host says to another when a VM sends a body to another one: the packet of the tunnel.
func (w *world) geneve(from, to *vm, body string) []byte {
	w.t.Helper()
	var fd int
	must(w.t, in(from.host, func() (err error) {
		all := int(binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL}))
		fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, all)
		return err
	}))
	defer func() { _ = unix.Close(fd) }()
	must(w.t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 200_000}))
	c := from.socket(":0")
	b := make([]byte, 2000)
	for range 20 {
		_, err := c.WriteToUDPAddrPort([]byte(body), netip.AddrPortFrom(to.v4, 9))
		must(w.t, err)
		for {
			n, _, err := unix.Recvfrom(fd, b, 0)
			if err != nil {
				break
			}
			if p, ok := parse(b[:n]); ok && p.protocol == unix.IPPROTO_UDP && p.to.Port() == 6081 && bytes.Contains(b[:n], []byte(body)) {
				return bytes.Clone(b[28:n])
			}
		}
	}
	w.t.Fatal("no packet of the tunnel")
	return nil
}

// A VM sends a packet of the tunnel to another host, for a VM of another VPC. Translated, it comes from the address of a
// host, and the other one would believe it. Here the way out is the network of the tunnels, its range is open, and
// the host does not know the other one as a host: it may be new, or have a new address.
func TestForgedTunnelPacket(t *testing.T) {
	w := newNATWorld(t)
	w.public = func(h string, v4 bool) netip.Addr {
		if v4 {
			return netip.MustParseAddr("10.9.0." + strings.TrimPrefix(h, "h"))
		}
		return netip.MustParseAddr("fd09::" + strings.TrimPrefix(h, "h"))
	}
	tr := w.translators["h1"]
	tr.Interface, tr.AllowPrivate = "underlay", []netip.Prefix{netip.MustParsePrefix("10.9.0.0/24")}
	attacker := w.boot("a", "one", "a1", 11, "h1")
	b1, victim := w.boot("b", "one", "b1", 11, "h1"), w.boot("b", "one", "b2", 12, "h2")
	for _, g := range []*vm{attacker, b1, victim} {
		g.place()
	}
	w.give(attacker, 0)
	w.translate("h1", "h2")

	c := victim.socket(":9")
	forged := w.geneve(b1, victim, "forged")
	hears := func(d time.Duration) (n int) {
		b := make([]byte, 100)
		for end := time.Now().Add(d); ; {
			_ = c.SetReadDeadline(end)
			size, _, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return n
			}
			if string(b[:size]) == "forged" {
				n++
			}
		}
	}
	if hears(time.Second) == 0 {
		t.Fatal("the packet that was copied did not arrive")
	}
	to := netip.MustParseAddrPort("10.9.0.2:6081")
	out := attacker.socket(":0")
	try := func() int {
		for range 5 {
			_, _ = out.WriteToUDPAddrPort(forged, to) // may say that the last one was refused
		}
		return hears(500 * time.Millisecond)
	}
	if n := try(); n > 0 {
		t.Errorf("%d forged packets came to a VM of another VPC", n)
	}
	// The control: without that rule they do.
	for _, udp := range []string{"udp", "udp6"} {
		on(t, "h1", "ovs-ofctl", "-O", "OpenFlow15", "del-flows", "br-nat", udp+",tp_dst=6081")
	}
	if n := try(); n == 0 {
		t.Error("without the rule they do not arrive either, so this tests nothing")
	}
	w.translators["h1"].Close()
	w.translators["h1"] = translatorOn(t, "h1", w.translators["h1"].Config) // it writes everything
	w.translate("h1")
	if n := try(); n > 0 {
		t.Errorf("%d forged packets came to a VM of another VPC, after the agent started again", n)
	}
}

// Somebody throws away all rules of nftables. Until they are there again nobody gets answers, and nothing gets out with an inner address: Open vSwitch translated that.
func TestFlushedRules(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 0)
	w.translate("h1")
	c, err := a.tcp(server4)
	must(t, err)
	before, err := says(c)
	must(t, err)
	run(t, "ip", "netns", "exec", "h1", "nft", "flush", "ruleset")
	w.forget()
	for _, to := range []netip.Addr{server4, server6} {
		if got := a.asks(to); got != "nobody" {
			t.Errorf("%s answers", to)
		}
	}
	if n := w.seen(func(p packet) bool {
		return p.protocol == unix.IPPROTO_UDP && nat.DefaultLocals.Number(p.from.Addr()) == 0
	}); len(n) > 0 {
		t.Errorf("came to the outside: %v", n)
	}
	w.forget()
	w.translate("h1")
	a.goesOut(w, b)
	if after, err := says(c); err != nil || after != before {
		t.Errorf("the open connection: %s, %v", after, err)
	}
	w.noLeak()
}

// Two VMs of two VPCs with one address send fragments with one id to one destination.
func TestFragments(t *testing.T) {
	w := newNATWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	x.place()
	y.place()
	w.give(x, 0)
	w.give(y, 1)
	w.translate("h1")
	// Large packets of both families go there and come back.
	for _, g := range []*vm{x, y} {
		for _, to := range []netip.Addr{server4, server6} {
			if out := output("ip", "netns", "exec", g.ns, "ping", "-c3", "-i0.1", "-W1", "-s", "4000", to.String()); !strings.Contains(out, " 0% packet loss") {
				t.Errorf("%s pings %s with 4000 bytes: %s", g.ns, to, out)
			}
		}
	}
	got := make(chan string, 100)
	var c *net.UDPConn
	must(t, in(outNS, func() (err error) {
		c, err = net.ListenUDP("udp4", &net.UDPAddr{Port: 99})
		return err
	}))
	defer func() { _ = c.Close() }()
	go func() {
		b := make([]byte, 5000)
		for {
			n, _, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			got <- string(b[:n])
		}
	}()
	to := netip.AddrPortFrom(server4, 99)
	whole := func(g *vm, c byte) []byte {
		return datagram(netip.AddrPortFrom(g.v4, 500), to, bytes.Repeat([]byte{c}, 1192))[20:]
	}
	const more = 0x2000
	for id := range uint16(20) {
		p, q := whole(x, 'x'), whole(y, 'y')
		x.sendRaw(packetOf(x.v4, to.Addr(), unix.IPPROTO_UDP, p[:600], id, more))
		y.sendRaw(packetOf(y.v4, to.Addr(), unix.IPPROTO_UDP, q[:600], id, more))
		y.sendRaw(packetOf(y.v4, to.Addr(), unix.IPPROTO_UDP, q[600:], id, 75))
		x.sendRaw(packetOf(x.v4, to.Addr(), unix.IPPROTO_UDP, p[600:], id, 75))
	}
	time.Sleep(300 * time.Millisecond)
	n := map[string]int{}
	for len(got) > 0 {
		s := <-got
		kind := "mixed"
		if s == strings.Repeat(s[:1], len(s)) {
			kind = s[:1]
		}
		n[kind]++
	}
	if n["x"] != 20 || n["y"] != 20 || n["mixed"] != 0 {
		t.Errorf("of 20 packets of each came: %v", n)
	}
	w.noLeak()
}

// A VPC goes from a host while answers come for it, and while its VMs ask for what they may not. Neither the answers nor what the
// host says to the VMs may go the way of the host then: that leads to the operator's network.
func TestVPCGoes(t *testing.T) {
	w := newNATWorld(t)
	a, b := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	a.place()
	b.place()
	of := w.give(b, 1)
	stop := make(chan struct{})
	var all sync.WaitGroup
	defer all.Wait()
	defer close(stop)
	always := func(f func()) {
		all.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Microsecond):
					f()
				}
			}
		})
	}
	asks := a.socket(":0")
	services := []*late{w.late(server4), w.late(server6)}
	var to [2]atomic.Pointer[netip.AddrPort]
	for i, s := range services {
		always(func() {
			if p := to[i].Load(); p != nil {
				_, _ = s.c.WriteToUDPAddrPort([]byte("!"), *p)
			}
		})
	}
	always(func() {
		for _, no := range []string{"10.200.0.9", "fd00:9::9"} {
			_, _ = asks.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(netip.MustParseAddr(no), 9))
		}
	})
	// asked: a has a way out, and answers come for it.
	asked := func() {
		w.give(a, 0)
		w.translate("h1")
		c := a.socket(":0")
		for i, s := range services {
			eventually(t, "a question arrives", func() error {
				if _, err := c.WriteToUDPAddrPort([]byte("question"), s.at); err != nil {
					return err
				}
				_ = s.c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
				_, from, err := s.c.ReadFromUDPAddrPort(make([]byte, 100))
				if err == nil {
					to[i].Store(&from)
				}
				return err
			})
		}
	}
	for round := range 10 {
		asked()
		if round%2 == 0 { // its port goes first, as somebody removed it, or as OVN was faster
			run(t, "lab", "on", "h1", "ovs-vsctl", "del-port", "br-int", nat.Port(w.ways["h1"][a.vpc]))
			time.Sleep(100 * time.Millisecond)
		}
		w.take(a)
		delete(w.ways["h1"], a.vpc)
		must(t, in("h1", func() error { return w.translators["h1"].Apply(w.ctx(), w.stateOf("h1")) }))
		w.translate("h1")
	}
	b.goesOut(w, of)
	// The last VPC goes, and its port is there for a while.
	w.take(b)
	delete(w.ways["h1"], b.vpc)
	for range 5 {
		asked()
		w.take(a)
		delete(w.ways["h1"], a.vpc)
		must(t, in("h1", func() error { return w.translators["h1"].Apply(w.ctx(), w.stateOf("h1")) }))
		time.Sleep(100 * time.Millisecond)
		w.translate("h1")
	}
	// And all of it is switched off, on a host where others translate too: only then the kernel still does it for the answers.
	others := "table inet theirs { chain postrouting { type nat hook postrouting priority srcnat; }; }"
	run(t, "lab", "on", "h1", "nft", others)
	defer output("lab", "on", "h1", "nft", "delete", "table", "inet", "theirs")
	for range 5 {
		asked()
		must(t, in("h1", func() error { return w.translators["h1"].Remove(w.ctx()) }))
		time.Sleep(50 * time.Millisecond)
	}
	w.noLeak()
}
