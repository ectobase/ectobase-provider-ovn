// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat/ovs"
)

// The outside is a network namespace that all hosts reach by their wan0. It takes every address for its own, so it also
// sees what must not get there.
const outNS = "outside"

var (
	server4, server6 = netip.MustParseAddr("203.0.113.100"), netip.MustParseAddr("2001:db8:5::100")
	other4, other6   = netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("2001:db8:6::7")
)

func publicOf(h string, v4 bool) netip.Addr {
	n := strings.TrimPrefix(h, "h")
	if v4 {
		return netip.MustParseAddr("203.0.113." + n)
	}
	return netip.MustParseAddr("2001:db8:5::" + n)
}

// outside is what is behind the way out.
type outside struct {
	t      *testing.T
	hosts  []string
	public func(h string, v4 bool) netip.Addr // the address of a host that VMs use

	mu      sync.Mutex
	packets []packet
}

// natWorld is a world with an outside, and with a translator on each host.
type natWorld struct {
	*world
	*outside
	t           *testing.T
	translators map[string]*ovs.Translator
	mappings    map[string][]nat.Mapping // of each host
	never       []netip.Addr
	numbers     map[string]int // the last number that a VM of each host got (nat.Locals)
}

// packet is one that came to the outside.
type packet struct {
	at               time.Time
	from, to         netip.AddrPort // for a ping, its id is both ports
	protocol         byte
	flags            byte // of TCP
	size             int
	fragment, answer bool
}

func newOutside(t *testing.T) *outside {
	w := &outside{t: t, hosts: hosts(t), public: publicOf}
	clean := func() {
		output("ip", "netns", "del", outNS)
		output("ip", "link", "del", "wan")
		output("ip", "link", "del", "wan-out")
		for _, h := range w.hosts {
			output("ip", "link", "del", "wan-"+h)
		}
	}
	clean()
	t.Cleanup(clean)
	script := []string{
		"ip link add wan mtu 1500 type bridge mcast_snooping 0", "ip link set wan up",
		"ip netns add " + outNS, "ip -n $o link set lo up", "ip link add wan-out type veth peer name eth0 netns $o", "ip link set wan-out master wan up",
		"ip netns exec $o sysctl -qw net.ipv6.conf.eth0.accept_dad=0 net.ipv4.ip_nonlocal_bind=1 net.ipv6.ip_nonlocal_bind=1",
		"ip -n $o addr add 203.0.113.100/24 dev eth0", "ip -n $o addr add 2001:db8:5::100/64 dev eth0 nodad", "ip -n $o link set eth0 up",
		"ip -n $o route add local 0.0.0.0/0 dev lo table 7", "ip -n $o -6 route add local ::/0 dev lo table 7",
		"ip -n $o rule add iif eth0 table 7 pref 7", "ip -n $o -6 rule add iif eth0 table 7 pref 7",
		// An answer may only come from an address of these.
		"ip -n $o route add local 198.51.100.0/24 dev lo", "ip -n $o route add local 10.200.0.0/16 dev lo", "ip -n $o route add local 100.64.0.0/10 dev lo",
	}
	for _, h := range w.hosts {
		v4, v6 := publicOf(h, true), publicOf(h, false)
		script = append(script, "ip link add wan-"+h+" type veth peer name wan0 netns "+h, "ip link set wan-"+h+" master wan up",
			"ip -n "+h+" addr add "+v4.String()+"/24 dev wan0", "ip -n "+h+" addr add "+v6.String()+"/64 dev wan0 nodad", "ip -n "+h+" link set wan0 up",
			"ip -n "+h+" route add default via 203.0.113.100", "ip -n "+h+" -6 route add default via 2001:db8:5::100",
			"ip netns exec "+h+" sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1 net.ipv4.conf.wan0.rp_filter="+map[bool]string{true: "1", false: "2"}[h == "h1"]) // both are common
	}
	for _, c := range script {
		run(t, strings.Fields(strings.ReplaceAll(c, "$o", outNS))...)
	}
	w.watch()
	w.serve()
	return w
}

func translatorOn(t *testing.T, h string, c nat.Config) *ovs.Translator {
	tr := &ovs.Translator{Config: c, SysctlDir: "/proc/sys/net", RunDir: "/run/lab/hosts/" + h, Log: testr.NewWithOptions(t, testr.Options{Verbosity: 0})}
	t.Cleanup(tr.Close)
	return tr
}

// wire is the device of a host that Open vSwitch sends its tunnels by. What passes between a host and the forwarders is seen there.
const wire = "genev_sys_6081"

func newNATWorld(t *testing.T) *natWorld {
	w := &natWorld{t: t, world: newWorld(t), outside: newOutside(t), translators: map[string]*ovs.Translator{}, mappings: map[string][]nat.Mapping{}, numbers: map[string]int{}}
	for h := range w.world.hosts {
		c := nat.DefaultConfig
		c.Interface = "wan0"
		c.StartPorts = 1024 // what give gives
		w.translators[h], w.ways[h] = translatorOn(t, h, c), map[types.UID]int{}
		t.Cleanup(func() {
			must(t, in(h, func() error { return w.translators[h].Remove(w.ctx()) }))
			if left := strings.TrimSpace(output("lab", "on", h, "nft", "list", "tables")); left != "" {
				t.Errorf("left on %s: %s", h, left)
			}
		})
	}
	return w
}

// translate gives each VM on a host its part of the ports, and brings the host to the present state.
func (w *natWorld) translate(hosts ...string) {
	w.t.Helper()
	w.apply(hosts...)
	for _, h := range hosts {
		must(w.t, in(h, func() error { return w.translators[h].Apply(w.ctx(), w.stateOf(h)) }))
	}
}

func (w *natWorld) stateOf(h string) nat.State {
	return nat.State{VPCs: slices.Collect(maps.Values(w.ways[h])), Mappings: w.mappings[h], Never: w.never}
}

// gives a VM the n-th block of its host, for each family, and returns that with IPv4.
func (w *natWorld) give(g *vm, n int) nat.Block {
	if w.ways[g.host][g.vpc] == 0 {
		w.ways[g.host][g.vpc] = len(w.ways[g.host]) + 1
	}
	c := w.translators[g.host].Config
	first := c.First + uint16(n*c.StartPorts)
	b := nat.Block{Address: w.public(g.host, true), First: first, Last: first + uint16(c.StartPorts-1)}
	b6 := b
	b6.Address = w.public(g.host, false)
	number := w.ways[g.host][g.vpc]
	local := w.localOf(g.host, nat.From{VPC: number, Inner: g.v4})
	w.mappings[g.host] = append(w.mappings[g.host], nat.Mapping{VPC: number, Inner: g.v4, Block: b, Local: local}, nat.Mapping{VPC: number, Inner: g.v6, Block: b6, Local: local})
	return b
}

// localOf is the number that a VM has on a host, or the next one.
func (w *natWorld) localOf(h string, of nat.From) int {
	for _, m := range w.mappings[h] {
		if m.From() == of {
			return m.Local
		}
	}
	w.numbers[h]++
	return w.numbers[h]
}

// take takes the block of a VM.
func (w *natWorld) take(g *vm) {
	w.mappings[g.host] = slices.DeleteFunc(w.mappings[g.host], func(m nat.Mapping) bool {
		return m.VPC == w.ways[g.host][g.vpc] && (m.Inner == g.v4 || m.Inner == g.v6)
	})
}

func parse(b []byte) (p packet, ok bool) {
	p = packet{at: time.Now(), size: len(b)}
	var from, to netip.Addr
	var rest []byte
	switch {
	case len(b) >= 20 && b[0]>>4 == 4:
		from, to, p.protocol = netip.AddrFrom4([4]byte(b[12:16])), netip.AddrFrom4([4]byte(b[16:20])), b[9]
		p.fragment = binary.BigEndian.Uint16(b[6:])&0x3fff != 0
		if binary.BigEndian.Uint16(b[6:])&0x1fff == 0 {
			rest = b[int(b[0]&15)*4:]
		}
	case len(b) >= 40 && b[0]>>4 == 6:
		from, to, p.protocol = netip.AddrFrom16([16]byte(b[8:24])), netip.AddrFrom16([16]byte(b[24:40])), b[6]
		rest = b[40:]
		if p.protocol == unix.IPPROTO_FRAGMENT && len(rest) >= 8 {
			p.fragment, p.protocol = true, rest[0]
			if binary.BigEndian.Uint16(rest[2:])&0xfff8 != 0 {
				rest = nil
			} else {
				rest = rest[8:]
			}
		}
	default:
		return p, false
	}
	var ports [2]uint16
	if len(rest) >= 8 {
		switch p.protocol {
		case unix.IPPROTO_TCP, unix.IPPROTO_UDP:
			ports = [2]uint16{binary.BigEndian.Uint16(rest), binary.BigEndian.Uint16(rest[2:])}
			if p.protocol == unix.IPPROTO_TCP && len(rest) >= 14 {
				p.flags = rest[13]
			}
		case unix.IPPROTO_ICMP, unix.IPPROTO_ICMPV6:
			if rest[0] == 8 || rest[0] == 128 {
				id := binary.BigEndian.Uint16(rest[4:])
				ports = [2]uint16{id, id}
			} else {
				p.answer = true
			}
		}
	}
	p.from, p.to = netip.AddrPortFrom(from, ports[0]), netip.AddrPortFrom(to, ports[1])
	return p, true
}

// watch notes each packet that comes to the outside, as it was on the wire.
func (w *outside) watch() {
	var fd int
	must(w.t, in(outNS, func() (err error) {
		all := int(binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL}))
		fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, all)
		return err
	}))
	must(w.t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 100_000}))
	stop, done := make(chan struct{}), make(chan struct{})
	w.t.Cleanup(func() { close(stop); <-done; _ = unix.Close(fd) })
	go func() {
		defer close(done)
		b := make([]byte, 70000)
		for {
			select {
			case <-stop:
				return
			default:
			}
			n, from, err := unix.Recvfrom(fd, b, 0)
			if l, ok := from.(*unix.SockaddrLinklayer); err != nil || !ok || l.Pkttype == unix.PACKET_OUTGOING {
				continue
			}
			if p, ok := parse(b[:n]); ok {
				w.mu.Lock()
				w.packets = append(w.packets, p)
				w.mu.Unlock()
			}
		}
	}()
}

// seen are the packets that came to the outside so far, and that f wants.
func (w *outside) seen(f func(packet) bool) (out []packet) {
	time.Sleep(20 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range w.packets {
		if f(p) {
			out = append(out, p)
		}
	}
	return out
}

func (w *outside) forget() {
	time.Sleep(20 * time.Millisecond)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.packets = nil
}

// noLeak checks that all that came from the hosts had one of their addresses, and a port of a block.
// inside is where the VMs are. Nothing outside comes from there or goes there.
var inside = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("fd00:0:0:0::/56")}

func (w *outside) noLeak() {
	w.t.Helper()
	bad := map[string]int{}
	for _, p := range w.seen(func(p packet) bool { return true }) {
		ours := false
		for _, h := range w.hosts {
			ours = ours || p.from.Addr() == publicOf(h, p.from.Addr().Is4())
		}
		if slices.ContainsFunc(inside, func(n netip.Prefix) bool { return n.Contains(p.to.Addr()) }) {
			bad[fmt.Sprintf("%s to %s, protocol %d", p.from, p.to, p.protocol)]++
		}
		if nat.DefaultLocals.Number(p.from.Addr()) != 0 || !ours && !p.from.Addr().IsLinkLocalUnicast() && !p.from.Addr().IsUnspecified() {
			bad[fmt.Sprintf("%s to %s, protocol %d", p.from, p.to, p.protocol)]++
		}
	}
	if len(bad) > 0 {
		w.t.Errorf("packets with an inner address got outside: %v", bad)
	}
}

// serve lets the outside answer on port 7, with UDP and TCP, at every address: with who asked.
func (w *outside) serve() { serveIn(w.t, outNS, 7, "") }

// serveIn has a network namespace answer on a port with who asked, and its own name.
func serveIn(t *testing.T, ns string, port int, name string) {
	for _, a := range []string{fmt.Sprintf("0.0.0.0:%d", port), fmt.Sprintf("[::]:%d", port)} {
		network := map[bool]string{true: "4", false: "6"}[a[0] == '0']
		var u *net.UDPConn
		var l net.Listener
		must(t, in(ns, func() (err error) {
			at, err := net.ResolveUDPAddr("udp"+network, a)
			if err != nil {
				return err
			}
			if u, err = net.ListenUDP("udp"+network, at); err != nil {
				return err
			}
			l, err = net.Listen("tcp"+network, a)
			return err
		}))
		t.Cleanup(func() { _, _ = u.Close(), l.Close() })
		must(t, answerFrom(u, network == "4", name))
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer func() { _ = c.Close() }()
					b := make([]byte, 100)
					for {
						if _, err := c.Read(b); err != nil {
							return
						}
						if _, err := fmt.Fprintf(c, "%s%s\n", c.RemoteAddr(), name); err != nil {
							return
						}
					}
				}()
			}
		}()
	}
}

// answerFrom answers from the address that was asked, whichever it is.
func answerFrom(c *net.UDPConn, v4 bool, name string) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	if err2 := raw.Control(func(fd uintptr) {
		if v4 {
			err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_PKTINFO, 1)
		} else {
			err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_RECVPKTINFO, 1)
		}
	}); err != nil || err2 != nil {
		return errors.Join(err, err2)
	}
	go func() {
		b, oob := make([]byte, 65536), make([]byte, 200)
		for {
			_, n, _, from, err := c.ReadMsgUDPAddrPort(b, oob)
			if err != nil {
				return
			}
			control := oob[:n]
			if v4 { // the kernel takes ipi_spec_dst, which is where it came to
				binary.NativeEndian.PutUint32(control[unix.CmsgLen(0):], 0)
			} else {
				binary.NativeEndian.PutUint32(control[unix.CmsgLen(0)+16:], 0)
			}
			_, _, _ = c.WriteMsgUDPAddrPort([]byte(from.String()+name), control, from)
		}
	}()
	return nil
}

// asks sends a question to the outside, and returns as whom it knows the VM, or "nobody".
func (g *vm) asks(to netip.Addr) string {
	g.w.t.Helper()
	c := g.socket(":0")
	defer func() { _ = c.Close() }()
	b := make([]byte, 100)
	for range 5 {
		if _, err := c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, 7)); err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if n, _, err := c.ReadFromUDPAddrPort(b); err == nil {
			return string(b[:n])
		}
	}
	return "nobody"
}

// tcp opens a connection to the outside.
func (g *vm) tcp(to netip.Addr) (c net.Conn, err error) {
	g.inside(func() error {
		c, err = net.DialTimeout("tcp", netip.AddrPortFrom(to, 7).String(), 2*time.Second)
		return nil
	})
	if err == nil {
		g.w.t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

// says asks over a connection, and returns as whom the outside knows it.
func says(c net.Conn) (string, error) {
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, "?"); err != nil {
		return "", err
	}
	b := make([]byte, 100)
	n, err := c.Read(b)
	return strings.TrimSpace(string(b[:n])), err
}

func (g *vm) pings(to netip.Addr) bool {
	return strings.Contains(output("ip", "netns", "exec", g.ns, "ping", "-c3", "-i0.1", "-W1", to.String()), " 0% packet loss")
}

// fromPort checks that an answer names one of the ports of a block.
func (w *outside) fromPort(who string, b nat.Block) {
	w.t.Helper()
	a, err := netip.ParseAddrPort(who)
	if err != nil {
		w.t.Errorf("no answer from the outside: %q (%s)", who, b)
		return
	}
	if a.Addr().Unmap() != b.Address && a.Addr().Is4() || a.Port() < b.First || a.Port() > b.Last {
		w.t.Errorf("%s asks the outside, not %s", who, b)
	}
}

// goesOut checks all that a VM may do outside.
func (g *vm) goesOut(w *natWorld, b nat.Block) {
	w.t.Helper()
	b6 := b
	b6.Address = w.public(g.host, false)
	for _, c := range []struct {
		to netip.Addr
		b  nat.Block
	}{{server4, b}, {other4, b}, {server6, b6}, {other6, b6}} {
		w.fromPort(g.asks(c.to), c.b)
		conn, err := g.tcp(c.to)
		if err != nil {
			w.t.Errorf("%s: %v", g.ns, err)
			continue
		}
		who, err := says(conn)
		if err != nil {
			w.t.Errorf("%s: %v", g.ns, err)
		}
		w.fromPort(who, c.b)
		if !g.pings(c.to) {
			w.t.Errorf("%s gets no answer to a ping from %s", g.ns, c.to)
		}
	}
}

// Two VPCs with the same addresses, on two hosts.
func TestWayOut(t *testing.T) {
	w := newNATWorld(t)
	a, b := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	c := w.boot("a", "one", "a2", 12, "h2")
	for _, g := range []*vm{a, b, c} {
		g.place()
	}
	x, y, z := w.give(a, 0), w.give(b, 1), w.give(c, 0)
	w.translate("h1", "h2")
	a.goesOut(w, x)
	b.goesOut(w, y)
	c.goesOut(w, z)
	a.reaches(c, "vm-a2")
	w.noLeak()
}
