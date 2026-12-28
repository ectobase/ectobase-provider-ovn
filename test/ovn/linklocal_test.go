// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

// Types of ICMPv6.
const routerAdvertisement, solicitation, advertisement, redirect = 134, 135, 136, 137

var allNodes = netip.MustParseAddr("ff02::1")

func hardware(mac string) net.HardwareAddr {
	m, err := net.ParseMAC(mac)
	if err != nil {
		panic(err)
	}
	return m
}

// linkLocal is the address that follows from a MAC.
func linkLocal(mac string) netip.Addr {
	m := hardware(mac)
	return netip.AddrFrom16([16]byte{0xfe, 0x80, 8: m[0] ^ 2, m[1], m[2], 0xff, 0xfe, m[3], m[4], m[5]})
}

// number returns that of the guest's subnet.
func (g *vm) number() int32 {
	s := g.w.vpcs[g.vpc]
	for _, n := range s.Subnets {
		if n.UID == s.Endpoints[g.name].Subnet {
			return n.Number
		}
	}
	panic("no subnet")
}

func (g *vm) mac() string { return dataplane.MAC(g.number(), g.w.vpcs[g.vpc].Endpoints[g.name].Number) }

func (g *vm) routerMAC() string { return dataplane.MAC(g.number(), dataplane.RouterPort) }

// forger sends ICMPv6 messages from a guest, with any source address and to any MAC.
func (g *vm) forger() func(toMAC string, src, dst netip.Addr, hops, kind byte, body []byte) {
	g.w.t.Helper()
	fd, link := g.packets(0)
	return func(toMAC string, src, dst netip.Addr, hops, kind byte, body []byte) {
		msg := append([]byte{kind, 0, 0, 0}, body...)
		sum := uint32(len(msg)) + unix.IPPROTO_ICMPV6
		for b := range slices.Chunk(slices.Concat(src.AsSlice(), dst.AsSlice(), msg), 2) { // all of them are even
			sum += uint32(binary.BigEndian.Uint16(b))
		}
		sum = sum>>16 + sum&0xffff
		binary.BigEndian.PutUint16(msg[2:], ^uint16(sum>>16+sum))
		p := slices.Concat(hardware(toMAC), hardware(g.mac()), []byte{0x86, 0xdd, 0x60, 0, 0, 0},
			binary.BigEndian.AppendUint16(nil, uint16(len(msg))), []byte{unix.IPPROTO_ICMPV6, hops}, src.AsSlice(), dst.AsSlice(), msg)
		must(g.w.t, unix.Sendto(fd, p, 0, &unix.SockaddrLinklayer{Ifindex: link, Halen: 6}))
	}
}

// packets opens a packet socket in a guest, which gets all of a protocol, or nothing.
func (g *vm) packets(protocol uint16) (fd, link int) {
	g.w.t.Helper()
	g.inside(func() error {
		eth0, err := net.InterfaceByName("eth0")
		if err != nil {
			return err
		}
		link = eth0.Index
		fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK,
			int(binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, protocol))))
		return err
	})
	g.w.t.Cleanup(func() { _ = unix.Close(fd) })
	return fd, link
}

// forged returns the hop limits of the router and neighbour messages that a guest got and that name a MAC,
// each time since the last call. They name it wherever a router forwards them to.
func (g *vm) forged(mac string) func() []byte {
	fd, _ := g.packets(unix.ETH_P_IPV6)
	return func() (hops []byte) {
		b := make([]byte, 2000)
		for {
			n, _, err := unix.Recvfrom(fd, b, 0)
			if err != nil {
				return hops
			}
			if n > 54 && b[20] == unix.IPPROTO_ICMPV6 && b[54] >= 133 && b[54] <= redirect && bytes.Contains(b[54:n], hardware(mac)) {
				hops = append(hops, b[21])
			}
		}
	}
}

// believes says what a guest took over from a MAC: neighbours, or routes over its address.
func (g *vm) believes(mac string) string {
	var bad []string
	for line := range strings.Lines(output("ip", "-n", g.ns, "neigh", "show") + output("ip", "-n", g.ns, "-6", "route", "show")) {
		if strings.Contains(line, mac) || strings.Contains(line, "via "+linkLocal(mac).String()+" ") {
			bad = append(bad, strings.TrimSpace(line))
		}
	}
	return strings.Join(bad, "; ")
}

// gullible has a guest believe router and neighbour messages as readily as the kernel can.
func (g *vm) gullible() {
	run(g.w.t, "ip", "netns", "exec", g.ns, "sysctl", "-qw", "net.ipv6.conf.eth0.accept_ra=2", "net.ipv6.conf.eth0.accept_untracked_na=1", "net.ipv6.conf.eth0.accept_redirects=1")
}

// messages are what a guest can say of an address: it is mine, and I am the router.
func messages(mac string, of netip.Addr) map[byte][]byte {
	target, source := append([]byte{2, 1}, hardware(mac)...), append([]byte{1, 1}, hardware(mac)...)
	return map[byte][]byte{
		routerAdvertisement: slices.Concat([]byte{64, 0, 7, 8, 0, 0, 0, 0, 0, 0, 0, 0}, source),
		solicitation:        slices.Concat([]byte{0, 0, 0, 0}, of.AsSlice(), source),
		advertisement:       slices.Concat([]byte{0x20, 0, 0, 0}, of.AsSlice(), target),
		redirect:            slices.Concat([]byte{0, 0, 0, 0}, linkLocal(mac).AsSlice(), of.AsSlice(), target),
	}
}

// A guest that chose its link-local address itself gets a router and its addresses.
func TestRandomLinkLocal(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	w.apply()
	run(t, "ip", "-n", x.ns, "addr", "flush", "dev", "eth0", "scope", "link")
	run(t, "ip", "-n", x.ns, "addr", "add", "fe80::1234:5678:9abc:def0/64", "dev", "eth0")
	x.lease()
	x.reaches(y, y.ns)
	y.reaches(x, x.ns)
}

// The address that a VM was given is its own: another VM of its subnet cannot claim it, nor send from it.
func TestAssignedAddressIsSafe(t *testing.T) {
	w := newWorld(t)
	x, near, far, owner := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a4", 14, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("a", "one", "a5", 15, "h2")
	for _, g := range []*vm{x, near, far, owner} {
		g.place()
		g.gullible()
	}
	w.apply()
	forge, own := x.forger(), linkLocal(x.mac())
	for _, victim := range []*vm{near, far} {
		victim.reaches(owner, owner.ns) // it knows the right one
		got := victim.forged(x.mac())
		// The test sees what arrives.
		forge(victim.mac(), own, linkLocal(victim.mac()), 255, advertisement, messages(x.mac(), own)[advertisement])
		time.Sleep(200 * time.Millisecond)
		if len(got()) == 0 {
			t.Errorf("%s does not get what %s says of itself", victim.ns, x.ns)
		}
		for _, src := range []netip.Addr{own, owner.v6} {
			for to, dst := range map[string]netip.Addr{victim.mac(): linkLocal(victim.mac()), "33:33:00:00:00:01": allNodes} {
				for kind, body := range messages(x.mac(), owner.v6) {
					if src == own && kind != advertisement {
						continue // it does not claim the address
					}
					forge(to, src, dst, 255, kind, body)
					time.Sleep(100 * time.Millisecond)
					if n := len(got()); n > 0 {
						t.Errorf("%s got the message %d from %s to %s about %s", victim.ns, kind, src, dst, owner.v6)
					}
				}
			}
		}
		if neighbour := output("ip", "-n", victim.ns, "neigh", "show", owner.v6.String()); strings.Contains(neighbour, x.mac()) {
			t.Errorf("%s believes that %s is %s: %s", victim.ns, owner.v6, x.ns, neighbour)
		}
		victim.reaches(owner, owner.ns)
	}
}

// VMs of one subnet trust each other's router and neighbour messages. Nobody else gets to see them: not
// another subnet, not another VPC, not the host.
func TestForgedMessagesStayInTheSubnet(t *testing.T) {
	w := newWorld(t)
	x, near := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a4", 14, "h1")
	subnet := []*vm{w.boot("a", "two", "a6", 16, "h1"), w.boot("a", "two", "a7", 17, "h2")}
	vpc := []*vm{w.boot("b", "one", "b1", 14, "h1"), w.boot("b", "one", "b2", 12, "h2"), w.boot("b", "two", "b3", 16, "h1")}
	others := slices.Concat(subnet, vpc)
	for _, g := range append([]*vm{x, near}, others...) {
		g.place()
		g.gullible()
	}
	w.apply()
	host := func() string {
		s := ""
		for _, h := range []string{"h1", "h2"} {
			s += output("ip", "-n", h, "-brief", "addr") + output("ip", "-n", h, "-6", "route") + output("ip", "-n", h, "route") + output("ip", "-n", h, "neigh", "show", "nud", "permanent")
		}
		return s
	}
	before := host()
	forge, own := x.forger(), linkLocal(x.mac())
	nearGot := near.forged(x.mac())
	for _, victim := range others {
		got := victim.forged(x.mac())
		gateway := linkLocal(victim.routerMAC())
		sent := 0
		for _, to := range []string{victim.mac(), "33:33:00:00:00:01", "ff:ff:ff:ff:ff:ff", x.routerMAC(), victim.routerMAC()} {
			for _, dst := range []netip.Addr{victim.v6, linkLocal(victim.mac()), allNodes} {
				for _, src := range []netip.Addr{own, x.v6, gateway, linkLocal(x.routerMAC())} {
					for _, of := range []netip.Addr{gateway, victim.v6.Next()} {
						for kind, body := range messages(x.mac(), of) {
							for _, hops := range []byte{255, 64} {
								forge(to, src, dst, hops, kind, body)
								sent++
							}
						}
					}
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		hops := got()
		if slices.Contains(vpc, victim) && len(hops) > 0 {
			t.Errorf("%s is in another VPC, and got %d of %d", victim.ns, len(hops), sent)
		}
		// The router of the VPC forwards what is no router or neighbour message, as its hop limit is not
		// 255, to where it is sent to. Nobody may take it for one.
		if slices.Contains(hops, 255) {
			t.Errorf("%s is in another subnet, and got one as from its own: %v", victim.ns, hops)
		}
		t.Logf("%s got %d of %d", victim.ns, len(hops), sent)
		if bad := victim.believes(x.mac()); bad != "" {
			t.Errorf("%s believes %s", victim.ns, bad)
		}
	}
	if len(nearGot()) == 0 {
		t.Error("the VM in the same subnet got nothing: the test does not see it")
	}
	if after := host(); after != before {
		t.Errorf("the hosts were\n%s\nand are\n%s", before, after)
	}
	for _, h := range []string{"h1", "h2"} {
		if s := output("ip", "-n", h, "neigh"); strings.Contains(s, x.mac()) {
			t.Errorf("%s knows a neighbour from %s:\n%s", h, x.ns, s)
		}
		for line := range strings.Lines(on(t, h, "ovn-sbctl", "--format=csv", "--data=bare", "--no-headings", "--columns=logical_port,ip,mac", "list", "MAC_Binding")) {
			if strings.Contains(line, x.mac()) && !strings.HasPrefix(line, "router-a-one,") {
				t.Errorf("the router of %s learned from %s: %s", h, x.ns, line)
			}
		}
	}
	for _, v := range others {
		if v.vpc == "a" {
			v.reaches(near, near.ns)
		}
	}
	vpc[1].reaches(vpc[0], vpc[0].ns)
}

// A router of OVN learns the addresses that its neighbours name, into the database of the host. One VM
// must not fill that: all VPCs of the host share it.
func TestLearningHasALimit(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	w.apply()
	learned := func() int {
		return strings.Count(on(t, "h1", "ovn-sbctl", "--format=csv", "--no-headings", "--columns=ip", "list", "MAC_Binding"), "\n")
	}
	forge, router := x.forger(), linkLocal(x.routerMAC())
	began := time.Now()
	for i := range 5000 {
		of := netip.AddrFrom16([16]byte{0xfe, 0x80, 8: 9, 14: byte(i >> 8), 15: byte(i)})
		for _, kind := range []byte{advertisement, solicitation} {
			forge(x.routerMAC(), of, router, 255, kind, messages(x.mac(), of)[kind])
		}
		time.Sleep(200 * time.Microsecond)
	}
	time.Sleep(time.Second)
	// There are two rules for it, with and without the MAC in the message.
	if n, most := learned(), 5+2*int(time.Since(began).Seconds()); n > most {
		t.Errorf("the router learned %d addresses in %v, and may learn %d", n, time.Since(began), most)
	}
	x.lease()
	x.reaches(y, y.ns)
	y.reaches(x, x.ns)

	// Whoever takes the limit away finds it there again.
	on(t, "h1", "ovn-nbctl", "copp-del", "ectobase-learning")
	if err := w.locals["h1"].Settled(w.ctx()); err == nil {
		t.Error("the limit is gone, and nobody noticed")
	}
	w.apply("h1")
	if s := on(t, "h1", "ovn-nbctl", "--bare", "get", "logical_router", "a", "copp"); len(strings.TrimSpace(s)) < 36 {
		t.Errorf("the router has no limit: %q", s)
	}
}
