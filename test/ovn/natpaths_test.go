// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// far makes a network behind the outside whose packets have to be smaller.
func (w *outside) far(mtu string) (v4, v6 netip.Addr) {
	return w.farAt(mtu, "192.0.2.", "2001:db8:7::")
}

// farAt is far with the networks by their first parts.
func (w *outside) farAt(mtu, four, six string) (v4, v6 netip.Addr) {
	t := w.t
	clean := func() { output("ip", "netns", "del", "far") }
	clean()
	t.Cleanup(clean)
	for _, c := range []string{
		"ip netns add far", "ip -n far link set lo up", "ip -n $o link add far type veth peer name eth0 netns far",
		"ip netns exec far sysctl -qw net.ipv6.conf.eth0.accept_dad=0", "ip netns exec $o sysctl -qw net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1",
		"ip -n $o addr add 192.0.2.1/24 dev far", "ip -n $o addr add 2001:db8:7::1/64 dev far nodad", "ip -n far addr add 192.0.2.7/24 dev eth0", "ip -n far addr add 2001:db8:7::7/64 dev eth0 nodad",
		"ip -n $o link set far mtu " + mtu + " up", "ip -n far link set eth0 mtu " + mtu + " up", "ip -n far route add default via 192.0.2.1", "ip -n far -6 route add default via 2001:db8:7::1",
		"ip -n $o rule add to 192.0.2.0/24 table main pref 6", "ip -n $o -6 rule add to 2001:db8:7::/64 table main pref 6",
	} {
		run(t, strings.Fields(strings.NewReplacer("$o", outNS, "192.0.2.", four, "2001:db8:7::", six).Replace(c))...)
	}
	return netip.MustParseAddr(four + "7"), netip.MustParseAddr(six + "7")
}

// biggest is the size of the largest packet that arrives if none may be cut, as the VM learns it: it tries until the
// kernel knows.
func (g *vm) biggest(to netip.Addr) string {
	args := []string{"ip", "netns", "exec", g.ns, "ping", "-n", "-M", "do", "-c3", "-i0.2", "-W1", "-s", "1400", to.String()}
	return output(args...)
}

func TestPathMTU(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	w.give(a, 0)
	w.translate("h1")
	v4, v6 := w.far("1300")
	for _, to := range []netip.Addr{v4, v6} {
		if out := a.biggest(to); !strings.Contains(out, "1300") {
			t.Errorf("on the way is a link of 1300, and the VM does not learn it: %s", out)
		}
	}
	// The host's own link is smaller than that of the VPC.
	run(t, "ip", "-n", "h1", "link", "set", "wan0", "mtu", "1400")
	for _, to := range []netip.Addr{server4, server6} {
		if out := a.biggest(to); !strings.Contains(out, "1400") {
			t.Errorf("the link of the host has 1400, and the VM does not learn it: %s", out)
		}
	}
	run(t, "ip", "-n", "h1", "link", "set", "wan0", "mtu", "1500")

	for _, to := range []netip.Addr{server4, server6} {
		w.hearsOfNobody(t, a, to)
	}

	// The link of the VPC is smaller than that of the outside, which sends too much.
	v := w.vpcs["a"]
	v.MTU = 1300
	w.vpcs["a"] = v
	w.translate("h1")
	run(t, "ip", "-n", a.ns, "link", "set", "eth0", "mtu", "1300")
	for _, to := range []netip.Addr{server4, server6} {
		network := map[bool]string{true: "udp4", false: "udp6"}[to.Is4()]
		var s *net.UDPConn
		must(t, in(outNS, func() (err error) {
			s, err = net.ListenUDP(network, &net.UDPAddr{Port: 98})
			return err
		}))
		raw, err := s.SyscallConn()
		must(t, err)
		_ = raw.Control(func(fd uintptr) {
			if to.Is4() {
				err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
			} else {
				err = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_DO)
			}
		})
		must(t, err)
		c := a.socket(":0")
		_, err = c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, 98))
		must(t, err)
		b := make([]byte, 2000)
		_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, from, err := s.ReadFromUDPAddrPort(b)
		must(t, err)
		learned := false
		for range 5 {
			if _, err := s.WriteToUDPAddrPort(make([]byte, 1400), from); errors.Is(err, unix.EMSGSIZE) {
				learned = true
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !learned {
			t.Errorf("%s sends more than the VPC takes, and does not learn it", to)
		}
		_ = s.Close()
		_ = c.Close()
	}
	w.noLeak()
}

// A restart of anything on the host ends no connection. Not of the agent, of OVN or of Open vSwitch.
func TestConnectionsStay(t *testing.T) {
	w := newNATWorld(t)
	a, b := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	a.place()
	b.place()
	w.give(a, 0)
	w.give(b, 1)
	w.translate("h1")
	type open struct {
		c   net.Conn
		who string
	}
	var all []open
	for _, g := range []*vm{a, b} {
		for _, to := range []netip.Addr{server4, server6} {
			c, err := g.tcp(to)
			must(t, err)
			who, err := says(c)
			must(t, err)
			all = append(all, open{c, who})
		}
	}
	for _, what := range []string{"agent", "ovn-controller", "ovn-northd", "ovs-vswitchd"} {
		if what == "agent" {
			w.connect("h1")
			w.translators["h1"].Close()
			w.translators["h1"] = translatorOn(t, "h1", w.translators["h1"].Config)
		} else {
			run(t, "lab", "stop", "h1", what)
			run(t, "lab", "start", "h1", what)
		}
		w.translate("h1")
		for _, o := range all {
			if who, err := says(o.c); err != nil || who != o.who {
				t.Errorf("after a restart of %s, %s is %s: %v", what, o.who, who, err)
			}
		}
	}
	// What the translator finds: both blocks, which may be parts.
	must(t, in("h1", func() error {
		found, _, err := w.translators["h1"].Found(w.ctx())
		t.Logf("found: %v", found)
		for _, m := range w.mappings["h1"] {
			there := false
			for _, f := range found {
				there = there || f == m.Block
			}
			if !there {
				t.Errorf("%s is not found", m.Block)
			}
		}
		return err
	}))
	// a goes. Its connections end, those of b stay.
	w.take(a)
	w.translate("h1")
	for i, o := range all {
		who, err := says(o.c)
		if i < 2 && err == nil {
			t.Errorf("a has no way out any more, and %s goes on", o.who)
		}
		if i >= 2 && (err != nil || who != o.who) {
			t.Errorf("b lost %s: %v", o.who, err)
		}
	}
	if out := output("ip", "netns", "exec", "h1", "conntrack", "-L", "--zone", "64512"); strings.Contains(out, "src=") {
		t.Errorf("connections of a are left: %s", out)
	}
	w.noLeak()
}

// What a VM had may be that of another one as soon as the translator is done. Until then it waits for what the datapath remembers, which would still go to the old one.
func TestWaitsForTheDatapath(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 0)
	w.translate("h1")
	a.goesOut(w, b)
	w.take(a)
	delete(w.ways["h1"], a.vpc) // its number is free then
	on(t, "h1", "ovs-appctl", "revalidator/pause")
	soon, cancel := timeout(t, 2*time.Second)
	defer cancel()
	err := in("h1", func() error { return w.translators["h1"].Apply(soon, w.stateOf("h1")) })
	on(t, "h1", "ovs-appctl", "revalidator/resume") // once: without a pause before it, Open vSwitch hangs
	if !errors.Is(err, os.ErrDeadlineExceeded) {    // it waited for Open vSwitch
		t.Errorf("the datapath forgets nothing, and the translator says: %v", err)
	}
	w.translate("h1")
}

// A VM that comes from another host has connections that this one does not know. If it sends, it hears at once that
// they are over.
//
// A connection is there twice, in Open vSwitch and in Linux: each half may be the one that is missing.
func TestForeignConnectionEnds(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	w.give(a, 0)
	w.translate("h1")
	for _, half := range [][]string{{"--zone", "64512"}, {"--reply-dst"}} {
		for _, to := range []netip.Addr{server4, server6} {
			c, err := a.tcp(to)
			must(t, err)
			_, err = says(c)
			must(t, err)
			of, family := half, map[bool]string{true: "ipv4", false: "ipv6"}[to.Is4()]
			if len(of) == 1 {
				of = append(slices.Clone(of), w.public("h1", to.Is4()).String())
			}
			output(append([]string{"ip", "netns", "exec", "h1", "conntrack", "-D", "-f", family}, of...)...)
			began := time.Now()
			_ = c.SetDeadline(began.Add(3 * time.Second))
			_, _ = io.WriteString(c, "?")
			if _, err := c.Read(make([]byte, 10)); !errors.Is(err, unix.ECONNRESET) {
				t.Errorf("%s, without %v: after %s the VM hears: %v", to, of, time.Since(began), err)
			}
		}
	}
}

// A VM whose own address is also one of its host gets out all the same, and what comes for it does not get to the host.
func TestAddressOfTheHost(t *testing.T) {
	w := newNATWorld(t)
	a, b := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h1")
	a.place()
	b.place()
	x := w.give(a, 0)
	y := w.give(b, 1)
	run(t, "ip", "-n", "h1", "addr", "add", a.v4.String()+"/32", "dev", "lo")
	t.Cleanup(func() { output("ip", "-n", "h1", "addr", "del", a.v4.String()+"/32", "dev", "lo") })
	w.translate("h1")
	var host *net.UDPConn
	must(t, in("h1", func() (err error) {
		host, err = net.ListenUDP("udp4", &net.UDPAddr{Port: 4444})
		return err
	}))
	defer func() { _ = host.Close() }()
	c := a.socket(":4444")
	for range 3 {
		_, _ = c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server4, 7))
	}
	_ = host.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	if n, from, err := host.ReadFromUDPAddrPort(make([]byte, 100)); err == nil {
		t.Errorf("a program of the host got %d bytes from %s, which were for a VM", n, from)
	}
	a.goesOut(w, x)
	b.goesOut(w, y)
	w.noLeak()
}

// An operator takes other addresses for the VMs on the host itself, as a link of the host needs one of the old ones. The first agent is gone by then.
func TestOtherLocalRanges(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	x := w.give(a, 0)
	w.translate("h1")
	a.goesOut(w, x)

	c := w.translators["h1"].Config
	w.translators["h1"].Close()
	var err error
	c.Locals, err = nat.ParseLocals("100.64.16.0/20,fd00:1::/64")
	must(t, err)
	w.translators["h1"] = translatorOn(t, "h1", c)
	run(t, "ip", "-n", "h1", "link", "add", "peer0", "type", "dummy")
	t.Cleanup(func() { output("ip", "-n", "h1", "link", "del", "peer0") })
	run(t, "ip", "-n", "h1", "link", "set", "peer0", "up")
	run(t, "ip", "-n", "h1", "addr", "add", "169.254.128.5/31", "dev", "peer0")
	w.translate("h1")
	a.goesOut(w, x)
	for _, family := range []string{"-4", "-6"} {
		got := output("ip", "-n", "h1", family, "addr", "show", "dev", "nat0") + output("ip", "-n", "h1", family, "route", "show", "dev", "nat0")
		want := map[string]string{"-4": "100.64.16.0/20", "-6": "fd00:1::/64"}[family]
		if strings.Contains(got, "169.254.128.") || strings.Contains(got, "fdc8:") || !strings.Contains(got, want) {
			t.Errorf("nat0 has\n%s", got)
		}
	}
	for _, p := range w.seen(func(p packet) bool { return c.Locals.Has(p.from.Addr()) || c.Locals.Has(p.to.Addr()) }) {
		t.Errorf("came to the outside: %v", p)
	}
	w.noLeak()

	// The new ones are taken too.
	run(t, "ip", "-n", "h1", "addr", "add", "100.64.17.1/24", "dev", "peer0")
	must(t, in("h1", func() error {
		h, err := w.translators["h1"].Host(w.ctx())
		if len(h.Out) > 0 || len(h.Missing) != 1 || !strings.Contains(h.Missing[0], "100.64.17.1") || !strings.Contains(h.Missing[0], "--nat-local-ranges") {
			t.Errorf("the host offers %v and says %q", h.Out, h.Missing)
		}
		return err
	}))
}

// A device of the bridge is missing, as here pub0. Whoever is told that a port is free gives it to another VM, so no flow may be left with it.
func TestPortGoesWithoutADevice(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	at := w.give(a, 0)
	w.translate("h1")
	a.goesOut(w, at)
	tr, s := w.translators["h1"], w.stateOf("h1")
	s.Public = nat.Public{Address: netip.MustParseAddr("fe80::a"), MAC: "02:00:00:00:00:0a", Forwarders: []nat.Forwarder{{Address: netip.MustParseAddr("fe80::b"), MAC: "02:00:00:00:00:0b"}}}
	own, others := s.Mappings, slices.Clone(s.Mappings)
	shared := nat.Block{Address: netip.MustParseAddr("198.51.100.9"), First: 4096, Last: 5119}
	others = append(others, nat.Mapping{VPC: w.ways["h1"][a.vpc], Inner: a.v4, Block: shared, Public: true})
	flows := func(what string, want bool) {
		t.Helper()
		if err := in("h1", func() error { return tr.Apply(w.ctx(), s) }); !errors.Is(err, nat.ErrNoPort) {
			t.Fatalf("%s: %v", what, err)
		}
		if all := on(t, "h1", "ovs-ofctl", "-O", "OpenFlow15", "dump-flows", ovnlocal.NATBridge); strings.Contains(all, shared.Address.String()) != want {
			t.Errorf("%s, and there is a flow for %s: %v\n%s", what, shared, !want, all)
		}
	}
	s.Mappings = others
	flows("the VM has the port", true)
	s.Mappings = own
	flows("the port is free", false)
	s.Public = nat.Public{}
	must(t, in("h1", func() error { return tr.Apply(w.ctx(), s) }))
	a.goesOut(w, at)
}

// The bridge is away while a VM loses its ports. Once it is back, no flow has them, not even for a moment.
func TestPortGoesWhileTheBridgeIsAway(t *testing.T) {
	w := newNATWorld(t)
	a, b := w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	a.place()
	b.place()
	w.give(a, 0)
	at := w.give(b, 1)
	w.translate("h1")
	b.goesOut(w, at)
	local := nat.DefaultLocals.Address(w.mappings["h1"][0].Local, true).String()
	flows := func() string {
		return output("lab", "on", "h1", "ovs-ofctl", "-O", "OpenFlow15", "dump-flows", ovnlocal.NATBridge)
	}
	if !strings.Contains(flows(), local+" ") && !strings.Contains(flows(), local+",") {
		t.Fatalf("there is no flow for %s:\n%s", local, flows())
	}
	tr := w.translators["h1"]
	on(t, "h1", "ovs-vsctl", "del-br", ovnlocal.NATBridge)
	w.take(a)
	if err := in("h1", func() error { return tr.Apply(w.ctx(), w.stateOf("h1")) }); !errors.Is(err, nat.ErrNoPort) {
		t.Fatalf("without the bridge: %v", err)
	}
	w.apply("h1") // OVN's part makes it anew, and the flows come by themselves
	within(t, 10*time.Second, "the flows are back", func() error {
		all := flows()
		if strings.Contains(all, local+" ") || strings.Contains(all, local+",") {
			t.Fatalf("a has no port any more, and there is a flow for %s:\n%s", local, all)
		}
		if !strings.Contains(all, "ct(") {
			return errors.New(all)
		}
		return nil
	})
	w.translate("h1")
	b.goesOut(w, at)
	w.noLeak()
}

// Without IPv6 on the host there is no way out, also not by IPv4, and the operator hears why. With it, all is there again.
func TestHostWithoutIPv6(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	at := w.give(a, 0)
	w.apply("h1")
	off := func(v string) {
		run(t, "ip", "netns", "exec", "h1", "sysctl", "-qw", "net.ipv6.conf."+ovnlocal.NATDevice+".disable_ipv6="+v)
	}
	off("1")
	if err := in("h1", func() error { return w.translators["h1"].Apply(w.ctx(), w.stateOf("h1")) }); err == nil || !strings.Contains(err.Error(), "this host has IPv6 switched off") {
		t.Errorf("without IPv6: %v", err)
	}
	off("0")
	w.translate("h1")
	a.goesOut(w, at)
}

// If it cannot take all away, the next Apply brings all of it back.
func TestRemovedByHalf(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	at := w.give(a, 0)
	w.translate("h1")
	path := os.Getenv("PATH")
	must(t, os.Setenv("PATH", "/nowhere")) // so there is no nft
	err := in("h1", func() error { return w.translators["h1"].Remove(w.ctx()) })
	must(t, os.Setenv("PATH", path))
	if err == nil {
		t.Fatal("it removed all without nft")
	}
	if who := a.asks(server4); who != "nobody" {
		t.Errorf("it is removed by half, and a gets out as %s", who)
	}
	w.translate("h1")
	a.goesOut(w, at)
}

// The kernel chooses between the blocks of a VM, also if one is full. If Open vSwitch had to do it, each connection with TCP would cost a cached flow, and all with UDP to one address would
// take the same block.
func TestFullBlockCostsNoCachedFlows(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	w.give(a, 0)
	w.translate("h1")
	s := w.stateOf("h1")
	s.Public = nat.Public{Address: netip.MustParseAddr("fe80::a"), MAC: "02:00:00:00:00:0a", Forwarders: []nat.Forwarder{{Address: netip.MustParseAddr("fe80::b"), MAC: "02:00:00:00:00:0b"}}}
	s.Mappings = nil
	for first, share := range map[uint16]int{1024: 1, 2048: 8, 4096: 256, 8192: 512} { // the first one is full
		s.Mappings = append(s.Mappings, nat.Mapping{VPC: w.ways["h1"][a.vpc], Inner: a.v4, Block: nat.Block{Address: netip.MustParseAddr("198.51.100.9"), First: first, Last: first + 255}, Public: true, Share: share})
	}
	// The device of public addresses is not there. What goes to a forwarder ends at that, and costs the same until then.
	if err := in("h1", func() error { return w.translators["h1"].Apply(w.ctx(), s) }); !errors.Is(err, nat.ErrNoPort) {
		t.Fatal(err)
	}
	cached := func() int { return strings.Count(on(t, "h1", "ovs-appctl", "dpctl/dump-flows"), "recirc_id") }
	before := cached()
	a.inside(func() error {
		for range 300 {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer func() { _ = unix.Close(fd) }()
			if err := unix.Connect(fd, &unix.SockaddrInet4{Port: 7, Addr: server4.As4()}); !errors.Is(err, unix.EINPROGRESS) {
				return err
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	})
	after, open := cached(), len(connectionsOf(t, "h1", netip.MustParseAddr("198.51.100.9")))
	t.Logf("%d cached flows before, and %d with %d connections", before, after, open)
	if open < 200 || after-before > 150 {
		t.Errorf("%d connections cost %d cached flows", open, after-before)
	}

	for range 300 {
		_, err := a.socket(":0").WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server4, 7))
		must(t, err)
	}
	by := map[int]int{} // the first port of each block
	for _, l := range connectionsOf(t, "h1", netip.MustParseAddr("198.51.100.9")) {
		if m := regexp.MustCompile(`^udp .* dst=198\.51\.100\.9 sport=7 dport=(\d+)`).FindStringSubmatch(l); m != nil {
			port, _ := strconv.Atoi(m[1])
			by[port&^255]++
		}
	}
	t.Logf("UDP, by blocks: %v", by)
	if by[4096] < 50 || by[8192] < 50 || by[2048] > 50 || by[1024] > 0 {
		t.Errorf("what goes to one address with UDP does not spread over the blocks: %v", by)
	}
}

// Questions of DNS free their port soon, and only those.
func TestDNSFreesItsPort(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	w.give(a, 0)
	w.translate("h1")
	for _, f := range []struct {
		to     netip.Addr
		family string
	}{{server4, "ipv4"}, {server6, "ipv6"}} {
		c := a.socket(":0")
		for _, port := range []uint16{53, 54} {
			_, err := c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(f.to, port))
			must(t, err)
		}
		count := func(port string) bool {
			return strings.Contains(output("ip", "netns", "exec", "h1", "conntrack", "-L", "-f", f.family, "-p", "udp", "--reply-dst", w.public("h1", f.family == "ipv4").String(), "--dport", port), "src=")
		}
		if !count("53") || !count("54") {
			t.Fatalf("%s: they are not there", f.family)
		}
		time.Sleep(6 * time.Second)
		if count("53") || !count("54") {
			t.Errorf("%s: after 6 s, port 53: %t, port 54: %t", f.family, count("53"), count("54"))
		}
	}
}

// By a block of a public address it is the zone that says so. The rows in the database of Open vSwitch do not show whether it does as they say, also after it started again, so this asks the kernel.
func TestDNSFreesItsPublicPort(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	w.give(a, 0)
	w.translate("h1")
	s, vpc := w.stateOf("h1"), w.ways["h1"][a.vpc]
	s.Public = nat.Public{Address: netip.MustParseAddr("fe80::a"), MAC: "02:00:00:00:00:0a", Forwarders: []nat.Forwarder{{Address: netip.MustParseAddr("fe80::b"), MAC: "02:00:00:00:00:0b"}}}
	public4, public6 := netip.MustParseAddr("198.51.100.9"), netip.MustParseAddr("2001:db8:9::9")
	s.Mappings = []nat.Mapping{{VPC: vpc, Inner: a.v4, Block: nat.Block{Address: public4, First: 1024, Last: 1087}, Public: true}, {VPC: vpc, Inner: a.v6, Block: nat.Block{Address: public6, First: 1024, Last: 1087}, Public: true}}
	seconds := func(what string, to, by netip.Addr, port string) (most int) {
		t.Helper()
		for _, l := range connectionsOf(t, "h1", by) {
			if m := regexp.MustCompile(`^udp +17 (\d+) .* sport=` + port + ` dport=`).FindStringSubmatch(l); m != nil {
				n, _ := strconv.Atoi(m[1])
				most = max(most, n)
			}
		}
		if most == 0 {
			t.Fatalf("%s: no connection to %s port %s", what, to, port)
		}
		return most
	}
	look := func(what string) {
		t.Helper()
		// The device of public addresses is not there, and what goes to a forwarder ends at that.
		if err := in("h1", func() error { return w.translators["h1"].Apply(w.ctx(), s) }); !errors.Is(err, nat.ErrNoPort) {
			t.Fatal(err)
		}
		for to, by := range map[netip.Addr]netip.Addr{server4: public4, server6: public6} {
			c := a.socket(":0")
			for _, port := range []uint16{53, 54} {
				_, err := c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, port))
				must(t, err)
			}
			time.Sleep(50 * time.Millisecond)
			dns, other := seconds(what, to, by, "53"), seconds(what, to, by, "54")
			if t.Logf("%s, by %s: port 53 for %d s, port 54 for %d s", what, by, dns, other); dns > 5 || other <= 5 {
				t.Errorf("%s, by %s: port 53 is held for %d s, and port 54 for %d s", what, by, dns, other)
			}
		}
	}
	look("the VPC is new")
	run(t, "lab", "stop", "h1", "ovs-vswitchd")
	run(t, "lab", "start", "h1", "ovs-vswitchd")
	w.apply("h1")
	look("Open vSwitch started again")
	w.connect("h1")
	w.apply("h1")
	look("the agent started again")
}

// Security groups judge what goes out: without a rule for that, nothing does.
func TestWayOutWithGroups(t *testing.T) {
	w := newNATWorld(t)
	a, b := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h1")
	a.place()
	b.place()
	x, y := w.give(a, 0), w.give(b, 1)
	w.group("a", "members", v1alpha1.GroupStateSpec{Ingress: rule("members", "")}) // as the default one: it limits nothing that goes out
	w.group("a", "closed", v1alpha1.GroupStateSpec{LimitsEgress: true})
	w.group("a", "some", v1alpha1.GroupStateSpec{LimitsEgress: true, Egress: rule("", "203.0.113.0/24", v1alpha1.PortRange{Protocol: "UDP", Port: 7})})
	a.joins("members")
	b.joins("members", "closed")
	w.translate("h1")
	a.goesOut(w, x)
	for _, to := range []netip.Addr{server4, server6} {
		if got := b.asks(to); got != "nobody" {
			t.Errorf("no rule allows it, and %s answers %s", to, got)
		}
	}
	if n := w.seen(func(p packet) bool { return p.from.Port() >= y.First && p.from.Port() <= y.Last }); len(n) > 0 {
		t.Errorf("came to the outside: %v", n)
	}
	b.joins("some")
	w.translate("h1")
	w.fromPort(b.asks(server4), y)
	for _, to := range []netip.Addr{other4, server6} {
		if got := b.asks(to); got != "nobody" {
			t.Errorf("no rule allows it, and %s answers %s", to, got)
		}
	}
	// The right goes, and an open connection with it.
	c, err := a.tcp(server4)
	must(t, err)
	if _, err := says(c); err != nil {
		t.Fatal(err)
	}
	a.joins("members", "closed")
	w.translate("h1")
	if who, err := says(c); err == nil {
		t.Errorf("no rule allows it any more, and an open connection gets the answer %s", who)
	}
	w.noLeak()
}

// The ports of VMs may be those that the host takes for its own connections, as with Linux's defaults. Neither gets
// the answers of the other one, and the host can listen on such a port.
func TestHostUsesThesePorts(t *testing.T) {
	w := newNATWorld(t)
	c := &w.translators["h1"].Config
	c.StartPorts = 4
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 0)
	w.translate("h1")
	host := func(port uint16, to netip.Addr, stay bool) string {
		t.Helper()
		var conn net.Conn
		must(t, in("h1", func() (err error) {
			d := net.Dialer{Timeout: 2 * time.Second}
			from := netip.AddrPortFrom(publicOf("h1", to.Is4()), port)
			d.LocalAddr = net.TCPAddrFromAddrPort(from)
			conn, err = d.Dial("tcp", netip.AddrPortFrom(to, 7).String())
			return err
		}))
		must(t, conn.(*net.TCPConn).SetLinger(0)) // or the port stays taken for a minute
		who, err := says(conn)
		if err != nil {
			t.Errorf("the host from port %d to %s: %v", port, to, err)
		}
		if stay {
			t.Cleanup(func() { _ = conn.Close() })
		} else {
			_ = conn.Close()
		}
		return who
	}
	for _, to := range []netip.Addr{server4, server6} {
		b := b
		b.Address = publicOf("h1", to.Is4())
		for i := range uint16(3) { // the host is first
			if who, want := host(b.First+i, to, true), netip.AddrPortFrom(b.Address, b.First+i).String(); who != want {
				t.Errorf("the outside knows the host as %s, not %s", who, want)
			}
		}
		conn, err := a.tcp(to)
		if err != nil {
			t.Fatal(err)
		}
		who, err := says(conn)
		if want := netip.AddrPortFrom(b.Address, b.Last).String(); err != nil || who != want {
			t.Errorf("the VM is %s, not %s, the only port that is left: %v", who, want, err)
		}
		// The VM is first: the host gets another port, that is not of the block.
		who = host(b.Last, to, false)
		if p, err := netip.ParseAddrPort(who); err != nil || p.Port() == b.Last {
			t.Errorf("the host is %s, and so is the VM: %v", who, err)
		}
		if _, err := says(conn); err != nil {
			t.Errorf("the connection of the VM ended: %v", err)
		}
		// The host listens on a port of the block, while the VM uses it.
		var l net.Listener
		must(t, in("h1", func() (err error) {
			l, err = net.Listen("tcp", netip.AddrPortFrom(b.Address, b.Last).String())
			return err
		}))
		go func() {
			if c, err := l.Accept(); err == nil {
				_, _ = c.Write([]byte("host"))
				_ = c.Close()
			}
		}()
		must(t, in(outNS, func() error {
			c, err := net.DialTimeout("tcp", l.Addr().String(), 2*time.Second)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			who, err := says(c)
			if who != "host" {
				t.Errorf("a listener of the host on a port of a VM says %q: %v", who, err)
			}
			return nil
		}))
		_ = l.Close()
	}
	w.noLeak()
}

// Rules of others on the host, as Docker and Kubernetes have them: a masquerade takes no port that is somebody else's, what
// they drop stays dropped until the operator lets it through, and we change nothing of theirs.
func TestRulesOfOthers(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 3)
	theirs := func(rules string) string {
		t.Helper()
		text := `table inet theirs
			delete table inet theirs
			table inet theirs {
				chain forward { type filter hook forward priority filter; policy drop; ` + rules + ` }
				chain postrouting { type nat hook postrouting priority srcnat; oifname "wan0" masquerade; }
			}`
		must(t, in("h1", func() error {
			c := exec.Command("nft", "-f", "-")
			c.Stdin = strings.NewReader(text)
			out, err := c.CombinedOutput()
			if err != nil {
				return fmt.Errorf("%w: %s", err, out)
			}
			return nil
		}))
		return on(t, "h1", "nft", "list", "table", "inet", "theirs")
	}
	defer output("lab", "on", "h1", "nft", "delete", "table", "inet", "theirs")
	was := theirs("")
	w.translate("h1")
	for _, to := range []netip.Addr{server4, server6} {
		if who := a.asks(to); who != "nobody" {
			t.Errorf("others drop what is forwarded, and %s answers %s", to, who)
		}
	}
	if now := on(t, "h1", "nft", "list", "table", "inet", "theirs"); now != was {
		t.Errorf("their table was\n%s\nand is\n%s", was, now)
	}
	theirs(`iifname "nat0" accept; oifname "nat0" accept;`) // as docs/install.md says
	a.goesOut(w, b)
	w.noLeak()
}
