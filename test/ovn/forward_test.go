// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat/linux"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// The addresses that the forwarders pass on. The outside sends them to all that announce them.
var (
	pool4, pool6     = netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8:7::/64")
	public4, public6 = netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8:7::1")
)

const edgeMTU = 1422

// forwarderWorld is a world with an outside and forwarders, where h1 is a host.
type forwarderWorld struct {
	*world
	out    *outside
	host   string
	number int32 // of the host at the switch public
	linux  map[string]*forward.Linux
	edge   string // one of these, that the calls are for
}

func forwardOn(t *testing.T, h string) *forward.Linux {
	return &forward.Linux{SysctlDir: "/proc/sys/net", RunDir: "/run/lab/hosts/" + h, Log: testr.NewWithOptions(t, testr.Options{Verbosity: 0})}
}

// portOf is the number of a forwarder at the switch public.
var portOf = map[string]int32{"h1": 300, "h2": 301}

func newForwarderWorld(t *testing.T, edges ...string) *forwarderWorld {
	w := &forwarderWorld{world: newWorld(t), out: newOutside(t), host: "h1", number: 2, linux: map[string]*forward.Linux{}, edge: edges[0]}
	for id, v := range w.vpcs {
		v.MTU = edgeMTU
		w.vpcs[id] = v
	}
	w.shared = map[string]ovnlocal.Public{w.host: {Host: ovnlocal.PublicPort{Number: w.number, MTU: edgeMTU}}}
	h := w.hosts[w.host]
	h.Number = w.number
	w.hosts[w.host] = h
	for _, e := range edges {
		h, p := w.hosts[e], w.shared[e]
		h.Forwarder, h.ForwarderNumber = e, portOf[e]
		p.Forwarder = ovnlocal.PublicPort{Number: portOf[e], MTU: edgeMTU}
		w.hosts[e], w.shared[e], w.linux[e] = h, p, forwardOn(t, e)
	}
	w.apply()
	for _, e := range edges {
		must(t, in(e, func() error { _, err := w.linux[e].Found(t.Context()); return err }))
		t.Cleanup(func() {
			delete(w.shared, e)
			clear(w.taps[e]) // its VMs are gone already
			w.apply(e)
			must(t, in(e, func() error { return w.linux[e].Remove(w.ctx()) }))
			if left := forwarderLeft(e); left != "" {
				t.Errorf("left on %s:\n%s", e, left)
			}
		})
	}
	run(t, "ip", "-n", w.host, "link", "set", "pub0", "up")
	run(t, "ip", "-n", w.host, "addr", "replace", dataplane.PublicAddress(w.number).String()+"/64", "dev", "pub0", "nodad")
	on(t, w.host, "sysctl", "-qw", "net.ipv4.conf.pub0.rp_filter=2", "net.ipv4.tcp_max_tw_buckets=0")
	for _, ns := range []string{w.host, edges[0], outNS} { // each error counts here
		run(t, "ip", "netns", "exec", ns, "sysctl", "-qw", "net.ipv4.icmp_ratelimit=0", "net.ipv6.icmp.ratelimit=0",
			"net.ipv4.fwmark_reflect=0", "net.ipv6.fwmark_reflect=0", inboundIs+"=0") // as on a router
	}
	return w
}

// hostTable is the routing table of a host for what goes to forwarders.
const hostTable = "77"

// sends gives a host the public addresses itself, as if its VMs were behind them, and has it send what is from there to a forwarder.
func sends(t *testing.T, host string, port int32) {
	for _, a := range []netip.Addr{public4, public6} {
		family, bits := "-4", "/32"
		if a.Is6() {
			family, bits = "-6", "/128"
		}
		run(t, "ip", "-n", host, "addr", "add", a.String()+bits, "dev", "lo")
		run(t, "ip", "-n", host, family, "rule", "add", "from", a.String(), "table", hostTable, "pref", hostTable)
		t.Cleanup(func() {
			output("ip", "-n", host, "addr", "del", a.String()+bits, "dev", "lo")
			output("ip", "-n", host, family, "rule", "del", "pref", hostTable)
			output("ip", "-n", host, family, "route", "flush", "table", hostTable)
		})
	}
	viaForwarder(t, host, port)
}

// viaForwarder makes the routes of a host to a forwarder.
func viaForwarder(t *testing.T, host string, port int32) {
	to := dataplane.PublicAddress(port).String()
	for _, family := range []string{"-4", "-6"} {
		run(t, "ip", "-n", host, family, "route", "replace", "default", "via", "inet6", to, "dev", "pub0", "table", hostTable)
	}
	// The number says the MAC, so a host does not have to ask for it. From its own forwarder it would get no answer.
	run(t, "ip", "-n", host, "neigh", "replace", to, "lladdr", dataplane.PublicMAC(port), "dev", "pub0", "nud", "permanent")
}

// routes has the outside send the public addresses to a forwarder.
func routes(t *testing.T, edge string) {
	run(t, "ip", "-n", outNS, "route", "replace", pool4.String(), "via", publicOf(edge, true).String())
	run(t, "ip", "-n", outNS, "-6", "route", "replace", pool6.String(), "via", publicOf(edge, false).String())
}

// forwarderLeft is what of a forwarder is still in the kernel.
func forwarderLeft(h string) string {
	return strings.TrimSpace(output("sh", "-c", "lab on "+h+" nft list tables | grep forwarder; (ip -n "+h+" rule; ip -n "+h+" -6 rule) | grep -E '^9[45]:'; "+
		"(ip -n "+h+" route show table all; ip -n "+h+" -6 route show table all) | grep -E 'edge0|proto 94'; lab on "+h+" ovs-vsctl list-br | grep br-edge; lab on "+h+" ovs-vsctl list-ports br-int | grep edge"))
}

func (w *forwarderWorld) write(table *forward.Table) {
	w.t.Helper()
	must(w.t, in(w.edge, func() error {
		changed, err := w.linux[w.edge].Write(w.ctx(), table)
		if err != nil || !changed {
			return err
		}
		return w.linux[w.edge].Settled(w.ctx()) // as the agent does before it says so
	}))
}

// wrongTable has the bridge of a forwarder send all to the hosts that its Linux does, as one with an old or a wrong table could, until the function that it returns is called.
func wrongTable(t *testing.T, h string) (right func()) {
	t.Helper()
	on(t, h, "ovs-ofctl", "-O", "OpenFlow15", "add-flow", "br-edge", "priority=65535,in_port=2,actions=output:1")
	on(t, h, "ovs-appctl", "revalidator/wait") // until then the kernel may still drop some by the flow of before
	right = func() {
		output("lab", "on", h, "ovs-ofctl", "-O", "OpenFlow15", "--strict", "del-flows", "br-edge", "priority=65535,in_port=2")
	}
	t.Cleanup(right)
	return right
}

func (w *forwarderWorld) announce(ready bool) {
	w.t.Helper()
	must(w.t, in(w.edge, func() error { return w.linux[w.edge].Announce(w.ctx(), ready, []netip.Prefix{pool4, pool6}) }))
}

// dropped is how many packets were dropped since the last call, by the reason.
func (w *forwarderWorld) dropped() func() map[string]uint64 {
	read := func() (n map[string]uint64) {
		on(w.t, w.edge, "ovs-appctl", "revalidator/wait") // what the kernel passed on is in the numbers after the next look of Open vSwitch
		must(w.t, in(w.edge, func() (err error) { n, err = w.linux[w.edge].Dropped(w.t.Context()); return err }))
		return n
	}
	was := read()
	return func() map[string]uint64 {
		now, since := read(), map[string]uint64{}
		for k, n := range now {
			if n != was[k] {
				since[k] = n - was[k]
			}
		}
		was = now
		return since
	}
}

// from opens a UDP socket at an address and port of a network namespace. "" asks for any.
func from(t *testing.T, ns string, at netip.AddrPort, to netip.AddrPort) *net.UDPConn {
	t.Helper()
	var c *net.UDPConn
	must(t, in(ns, func() (err error) {
		var peer *net.UDPAddr
		if to.IsValid() {
			peer = net.UDPAddrFromAddrPort(to)
		}
		if peer == nil {
			c, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(at))
		} else {
			c, err = net.DialUDP("udp", net.UDPAddrFromAddrPort(at), peer)
		}
		return err
	}))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// asksFrom sends size bytes from there to the outside, and returns as whom it knows them.
func asksFrom(t *testing.T, ns string, at netip.AddrPort, to netip.Addr, size int) (string, error) {
	t.Helper()
	c := from(t, ns, at, netip.AddrPortFrom(to, 7))
	defer func() { _ = c.Close() }()
	b := make([]byte, 100)
	var err error
	for range 3 {
		if _, err = c.Write(make([]byte, size)); err != nil {
			return "", err
		}
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		var n int
		if n, err = c.Read(b); err == nil {
			return string(b[:n]), nil
		}
		if errors.Is(err, syscall.ECONNREFUSED) {
			return "", err
		}
	}
	return "", err
}

func pingFrom(ns string, from, to netip.Addr, id uint16, more ...string) (string, error) {
	b, err := exec.Command("ip", slices.Concat([]string{"netns", "exec", ns, "ping", "-n", "-c2", "-i0.2", "-W1", "-e", fmt.Sprint(id), "-I", from.String()}, more, []string{to.String()})...).CombinedOutput()
	return string(b), err
}

func grains(host int32, first uint16, all ...netip.Addr) map[forward.Grain]int32 {
	g := map[forward.Grain]int32{}
	for _, a := range all {
		g[forward.Grain{Address: a, First: first}] = host
	}
	return g
}

func (w *forwarderWorld) table(more ...map[forward.Grain]int32) *forward.Table {
	t := &forward.Table{History: "one", Public: []netip.Prefix{pool4, pool6}, Grains: grains(w.number, 1024, public4, public6)}
	for _, m := range more {
		maps.Copy(t.Grains, m)
	}
	return t
}

// What a forwarder passes on, both ways: UDP, TCP, ping, errors about them, and fragments. And what it does not.
func TestForwarder(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	w.write(w.table(grains(77, 2048, public4, public6))) // the second piece is that of another host
	w.announce(true)
	eventually(t, "the forwarder gets out", func() error {
		_, err := asksFrom(t, w.host, netip.AddrPortFrom(public4, 1030), server4, 1)
		return err
	})
	tracked := func() string {
		return strings.TrimSpace(on(t, w.edge, "sysctl", "-n", "net.netfilter.nf_conntrack_count"))
	}
	before := tracked()

	w.exchange(t)
	if after := tracked(); after != before {
		t.Errorf("the forwarder's kernel tracks connections: %s before, %s now", before, after)
	}

	t.Run("the NAT of a host starts on the same machine", func(t *testing.T) {
		inbound := func() string { return strings.TrimSpace(on(t, w.edge, "sysctl", "-n", inboundIs)) }
		if got := inbound(); got != "0" {
			t.Errorf("a router has no NAT of ours, and %s is %s now", inboundIs, got)
		}
		on(t, w.edge, "sysctl", "-qw", "net.ipv4.fwmark_reflect=1", "net.ipv6.fwmark_reflect=1")
		w.write(w.table(grains(77, 2048, public4, public6))) // the agent does it every second
		if got := inbound(); got != "0" {
			t.Errorf("%s is %s", inboundIs, got)
		}
		tooLarge(t, server4, public4)
		tooLarge(t, server6, public6)
	})

	t.Run("what it drops", func(t *testing.T) {
		dropped := w.dropped()
		expect := func(what, reason string, f func()) {
			t.Helper()
			w.out.forget()
			dropped()
			f()
			got := dropped()
			if got[reason] == 0 || len(got) != 1 {
				t.Errorf("%s: dropped %v, not only %s", what, got, reason)
			}
			if out := w.out.seen(func(p packet) bool { return pool4.Contains(p.from.Addr()) || pool6.Contains(p.from.Addr()) }); len(out) > 0 {
				t.Errorf("%s: %v got outside", what, out)
			}
		}
		for _, c := range []struct{ mine, server netip.Addr }{{public4, server4}, {public6, server6}} {
			expect("a port of another host", forward.WrongSender, func() { _, _ = asksFrom(t, w.host, netip.AddrPortFrom(c.mine, 2050), c.server, 1) })
			expect("a port of nobody", forward.WrongSender, func() { _, _ = asksFrom(t, w.host, netip.AddrPortFrom(c.mine, 1088), c.server, 1) })
			expect("a ping with a wrong ID", forward.WrongSender, func() { _, _ = pingFrom(w.host, c.mine, c.server, 1023) })
			expect("another protocol", forward.Unsupported, func() { sendRaw(t, w.host, c.mine, c.server, 47) })
			expect("a ping in parts", forward.Unsupported, func() { _, _ = pingFrom(w.host, c.mine, c.server, 1050, "-s", "3000") })
			expect("a ping in parts from outside", forward.Unsupported, func() { _, _ = pingFrom(outNS, c.server, c.mine, 1050, "-s", "3000") })
			expect("another protocol from outside", forward.Unsupported, func() { sendRaw(t, outNS, c.server, c.mine, 47) })
			expect("nobody has the port", forward.NoPiece, func() {
				u := from(t, outNS, netip.AddrPortFrom(c.server, 0), netip.AddrPort{})
				_, _ = u.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(c.mine, 9000))
				time.Sleep(50 * time.Millisecond)
			})
		}
	})

	t.Run("looks", func(t *testing.T) {
		var who int32
		look := func(numbers ...int32) error {
			return in(w.edge, func() (err error) {
				ctx, cancel := timeout(t, node.DefaultProbes.Timeout)
				defer cancel()
				who, err = w.linux[w.edge].Hosts(ctx, numbers, node.DefaultProbes.Retry)
				return err
			})
		}
		if err := look(99, w.number); err != nil || who != w.number {
			t.Errorf("a host that is there: %d, %v", who, err)
		}
		if err := look(99); err == nil {
			t.Error("a host that is not there answers")
		}
		// The network between the hosts lost some of its MTU.
		on(t, w.edge, "ip", "link", "set", "underlay", "mtu", "1450")
		if err := look(w.number); err == nil {
			t.Error("a packet of full size gets through a network that is too small for it")
		}
		on(t, w.edge, "ip", "link", "set", "underlay", "mtu", "1500")
		eventually(t, "the look at full size", func() error { return look(w.number) })

		answers := func() bool {
			return ping(w.host, dataplane.PublicAddress(portOf[w.edge]), edgeMTU, "-I", "pub0") == nil
		}
		if !answers() {
			t.Error("it is ready, and does not answer the host")
		}
		w.announce(false)
		if answers() {
			t.Error("it is not ready, and answers the host")
		}
		if got := output("sh", "-c", "(ip -n h2 route; ip -n h2 -6 route) | grep 'proto 94'"); got != "" {
			t.Errorf("it is not ready, and announces %s", got)
		}
		if _, err := asksFrom(t, w.host, netip.AddrPortFrom(public4, 1030), server4, 1); err != nil {
			t.Errorf("it is not ready, and does not pass on what still comes: %v", err)
		}
		// nft fails once. The next call has to do it.
		path := os.Getenv("PATH")
		t.Setenv("PATH", t.TempDir())
		err := in(w.edge, func() error { return w.linux[w.edge].Announce(w.ctx(), true, []netip.Prefix{pool4, pool6}) })
		t.Setenv("PATH", path)
		if err == nil {
			t.Error("there is no nft, and it says that the hosts get answers")
		}
		w.announce(true)
		if !answers() {
			t.Error("it is ready again, and does not answer the host")
		}

		hops := map[bool][]forward.Hop{}
		must(t, in(w.edge, func() (err error) { hops, err = w.linux[w.edge].Routers(); return err }))
		router := func(h forward.Hop) error {
			return in(w.edge, func() error {
				ctx, cancel := timeout(t, node.DefaultProbes.Timeout)
				defer cancel()
				return w.linux[w.edge].Router(ctx, h, node.DefaultProbes.Retry)
			})
		}
		for v4, want := range map[bool]netip.Addr{true: server4, false: server6} {
			if len(hops[v4]) != 1 || hops[v4][0].Address != want {
				t.Errorf("the next routers are %v, not %s", hops[v4], want)
				continue
			}
			h := hops[v4][0]
			if err := router(h); err != nil {
				t.Errorf("the next router: %v", err)
			}
			run(t, "ip", "link", "set", "wan-out", "down")
			if err := router(h); err == nil {
				t.Errorf("%s answers, and is not there", h.Address)
			}
			run(t, "ip", "link", "set", "wan-out", "up")
		}
	})

	// Each time the first answer is lost, or the first question, which the sender hears of (ENOBUFS). To lose some of all packets is no reason to leave,
	// and with one question for a look, three bad looks in a row come soon.
	t.Run("looks with losses", func(t *testing.T) {
		loses := func(t *testing.T, ns, device, hook, what string) {
			t.Helper()
			script := "table netdev lossy { chain in { type filter hook " + hook + " device " + device + " priority 0; " + what + " numgen inc mod 2 == 0 counter drop; }; }"
			run(t, "ip", "netns", "exec", ns, "nft", script)
			t.Cleanup(func() { output("ip", "netns", "exec", ns, "nft", "delete table netdev lossy") })
		}
		dropped := func(ns string) int {
			n := 0
			_, _ = fmt.Sscanf(regexp.MustCompile(`packets \d+`).FindString(output("ip", "netns", "exec", ns, "nft", "list", "table", "netdev", "lossy")), "packets %d", &n)
			return n
		}
		hops := map[bool][]forward.Hop{}
		must(t, in(w.edge, func() (err error) { hops, err = w.linux[w.edge].Routers(); return err }))
		for _, c := range []struct {
			name, ns, device, answer, question string
			look                               func(ctx context.Context) error
		}{
			{"a next router, IPv4", w.edge, "wan0", "arp operation reply", "arp operation request", func(ctx context.Context) error {
				return w.linux[w.edge].Router(ctx, hops[true][0], node.DefaultProbes.Retry)
			}},
			{"a next router, IPv6", w.edge, "wan0", "icmpv6 type nd-neighbor-advert", "icmpv6 type nd-neighbor-solicit", func(ctx context.Context) error {
				return w.linux[w.edge].Router(ctx, hops[false][0], node.DefaultProbes.Retry)
			}},
			{"a host", w.edge, "edge0", "icmpv6 type echo-reply", "icmpv6 type echo-request", func(ctx context.Context) error {
				_, err := w.linux[w.edge].Hosts(ctx, []int32{w.number}, node.DefaultProbes.Retry)
				return err
			}},
			{"a forwarder", w.host, "pub0", "icmpv6 type echo-reply", "icmpv6 type echo-request", func(ctx context.Context) error {
				who, err := forward.Forwarders(ctx, []int32{portOf[w.edge]}, node.DefaultProbes.Retry)
				if err == nil && len(who) != 1 {
					err = errors.New("it does not answer")
				}
				return err
			}},
		} {
			for hook, what := range map[string]string{"ingress": c.answer, "egress": c.question} {
				t.Run(c.name+", "+hook, func(t *testing.T) {
					loses(t, c.ns, c.device, hook, what)
					for range 5 {
						must(t, in(c.ns, func() error {
							ctx, cancel := timeout(t, node.DefaultProbes.Timeout)
							defer cancel()
							return c.look(ctx)
						}))
					}
					if n := dropped(c.ns); n < 5 {
						t.Errorf("only %d packets were lost, so this shows nothing", n)
					}
				})
			}
		}
	})

	t.Run("routes of others", func(t *testing.T) {
		theirs := []string{"198.18.7.0/24 via 203.0.113.100 dev wan0", "198.18.8.0/24 dev edge0"}
		for _, r := range theirs {
			run(t, "sh", "-c", "ip -n "+w.edge+" route add "+r+" proto static")
			t.Cleanup(func() { output("sh", "-c", "ip -n "+w.edge+" route del "+r) })
		}
		stay := func(when string) {
			t.Helper()
			if got := output("ip", "-n", w.edge, "route", "show", "proto", "static"); strings.Count(got, "198.18.") != 2 {
				t.Errorf("%s: of the routes of somebody else there are\n%s", when, got)
			}
		}
		err := in(w.edge, func() error {
			return w.linux[w.edge].Announce(t.Context(), true, []netip.Prefix{pool4, pool6, netip.MustParsePrefix("198.18.7.0/24")})
		})
		if err == nil || !strings.Contains(err.Error(), "not ours") {
			t.Errorf("a pool's range has a route already, and it says %v", err)
		}
		stay("ready")
		w.linux[w.edge].Close() // it was killed
		w.linux[w.edge] = forwardOn(t, w.edge)
		must(t, in(w.edge, func() error { _, err := w.linux[w.edge].Found(t.Context()); return err }))
		w.announce(false)
		stay("killed, and not ready")
		if got := output("sh", "-c", "(ip -n h2 route; ip -n h2 -6 route) | grep 'proto 94'"); got != "" {
			t.Errorf("killed, and not ready: its own routes stay:\n%s", got)
		}
	})
}

const inboundIs = "net.ipv4.icmp_errors_use_inbound_ifaddr"

// tooLarge has the outside send a packet that does not fit into the tunnel. It has to hear that.
func tooLarge(t *testing.T, from, to netip.Addr) {
	t.Helper()
	output("ip", "-n", outNS, map[bool]string{true: "-4", false: "-6"}[to.Is4()], "route", "flush", "cache") // it may know the MTU already
	if out, _ := pingFrom(outNS, from, to, 1072, "-M", "do", "-s", "1440"); !strings.Contains(out, "mtu") || !strings.Contains(out, strconv.Itoa(edgeMTU)) {
		t.Errorf("a packet that is too large: %s", out)
	}
}

// sendRaw sends a packet of another protocol.
func sendRaw(t *testing.T, ns string, at, to netip.Addr, protocol int) {
	t.Helper()
	must(t, in(ns, func() error {
		c, err := net.DialIP("ip:"+strconv.Itoa(protocol), &net.IPAddr{IP: at.AsSlice()}, &net.IPAddr{IP: to.AsSlice()})
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		_, err = c.Write(make([]byte, 20))
		time.Sleep(50 * time.Millisecond)
		return err
	}))
}

func timeout(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), d)
}

// A machine that is host and forwarder: a VM there gets out by its own forwarder, by another one and by both, and the answers come by each.
func TestHostAndForwarder(t *testing.T) {
	w := newForwarderWorld(t, "h1", "h2")
	g := w.boot("a", "one", "a1", 11, w.host)
	g.place()
	w.ways[w.host] = map[types.UID]int{"a": 1}
	w.apply()
	translator := &linux.Translator{Config: nat.DefaultConfig, SysctlDir: "/proc/sys/net"}
	t.Cleanup(func() { must(t, in(w.host, func() error { return translator.Remove(w.ctx()) })) })
	b4 := nat.Block{Address: public4, First: 1024, Last: 1087}
	b6 := b4
	b6.Address = public6
	by := func(edges ...string) { // the VM sends by these
		t.Helper()
		public := nat.Public{Device: "pub0", Address: dataplane.PublicAddress(w.number)}
		for _, e := range edges {
			public.Forwarders = append(public.Forwarders, nat.Forwarder{Address: dataplane.PublicAddress(portOf[e]), MAC: dataplane.PublicMAC(portOf[e])})
		}
		must(t, in(w.host, func() error {
			return translator.Apply(w.ctx(), nat.State{VPCs: []int{1}, Dedicated: []int{1}, Public: public, Mappings: []nat.Mapping{{VPC: 1, Inner: g.v4, Block: b4}, {VPC: 1, Inner: g.v6, Block: b6}}})
		}))
	}
	by() // without the first rules, pub0 takes nothing from a forwarder
	for w.edge = range w.linux {
		w.write(w.table())
		w.announce(true)
		// With only one host, each forwarder has to hear from that one, also the one on the same machine.
		eventually(t, w.edge+" looks at the host", func() error {
			return in(w.edge, func() error {
				ctx, cancel := timeout(t, node.DefaultProbes.Timeout)
				defer cancel()
				_, err := w.linux[w.edge].Hosts(ctx, []int32{w.number}, node.DefaultProbes.Retry)
				return err
			})
		})
	}
	for _, out := range []string{"h1", "h2"} {
		for _, back := range []string{"h1", "h2"} {
			t.Run("out by "+out+", back by "+back, func(t *testing.T) {
				by(out)
				routes(t, back)
				w.edge = out
				outBy := w.passes(true)
				w.edge = back
				backBy := w.passes(false)
				for _, x := range []struct {
					mine, server netip.Addr
				}{{public4, server4}, {public6, server6}} {
					who := g.asks(x.server)
					if a, err := netip.ParseAddrPort(who); err != nil || a.Addr() != x.mine || a.Port() < 1024 || a.Port() > 1087 {
						t.Errorf("UDP: the outside knows it as %s", who)
					}
					if conn, err := g.tcp(x.server); err != nil {
						t.Errorf("TCP: %v", err)
					} else if who, err := says(conn); err != nil {
						t.Errorf("TCP: %q, %v", who, err)
					}
					if !g.pings(x.server) {
						t.Errorf("no answer to a ping from %s", x.server)
					}
					u := from(t, g.ns, netip.AddrPortFrom(map[bool]netip.Addr{true: g.v4, false: g.v6}[x.mine.Is4()], 0), netip.AddrPortFrom(x.server, 9))
					_, _ = u.Write([]byte("?"))
					_ = u.SetReadDeadline(time.Now().Add(time.Second))
					if _, err := u.Read(make([]byte, 10)); !errors.Is(err, syscall.ECONNREFUSED) {
						t.Errorf("no error comes from %s: %v", x.server, err)
					}
				}
				if outBy() == 0 || backBy() == 0 {
					t.Error("it did not go by them")
				}
			})
		}
	}

	t.Run("out by both", func(t *testing.T) {
		policies := []string{"net.ipv4.fib_multipath_hash_policy", "net.ipv6.fib_multipath_hash_policy"}
		spreads := func(want bool) {
			t.Helper()
			must(t, in(w.host, func() error {
				if h, err := translator.Host(w.ctx()); err != nil || h.ByPort != want {
					t.Errorf("it says that it spreads connections: %v, %v", h.ByPort, err)
				}
				return nil
			}))
		}
		for _, p := range policies {
			on(t, w.host, "sysctl", "-qw", p+"=0")
		}
		spreads(false)
		for _, p := range policies {
			on(t, w.host, "sysctl", "-qw", p+"=1")
		}
		spreads(true)
		by("h1", "h2")
		routes(t, "h2")
		for _, server := range []netip.Addr{server4, server6} {
			counts := map[string]func() int{}
			for w.edge = range w.linux {
				counts[w.edge] = w.passes(true)
			}
			var all []net.Conn
			for range 30 {
				c, err := g.tcp(server)
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, c)
			}
			for e, n := range counts {
				if n := n(); n < 6 { // at least 2 for each connection. Chance gives one of them less than 3 of 30 once in a million times
					t.Errorf("%d packets to %s by %s", n, server, e)
				}
			}
			// One of them is left out: its connections go on by the other one.
			for _, left := range []string{"h2", "h1"} {
				by(left)
				for _, f := range []string{"-4", "-6"} {
					if got := on(t, w.host, "sh", "-c", "ip "+f+" route show table all | grep default | grep -o \"via.*pub0\""); strings.Count(got, "pub0") != 1 || !strings.Contains(got, dataplane.PublicAddress(portOf[left]).String()) {
						t.Errorf("only %s is left, and the routes are %s", left, got)
					}
				}
				w.edge = map[string]string{"h1": "h2", "h2": "h1"}[left]
				other := w.passes(true)
				w.out.answer("by "+left, all)
				if n := other(); n > 15 { // what it says about other things
					t.Errorf("%d packets still go by %s", n, w.edge)
				}
			}
			by("h1", "h2")
			w.out.answer("by both again", all)
			hangUp(all)
		}
		by()
		if err := g.refusal(netip.AddrPortFrom(server4, 7)); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("without a forwarder the VM hears %v", err)
		}
	})
}

// passes counts what a forwarder lets through its interface to the outside: out, or in.
func (w *forwarderWorld) passes(out bool) func() int {
	h, file := w.edge, "/sys/class/net/wan0/statistics/"+map[bool]string{true: "tx", false: "rx"}[out]+"_packets"
	read := func() int {
		n, err := strconv.Atoi(strings.TrimSpace(on(w.t, h, "cat", file)))
		must(w.t, err)
		return n
	}
	was := read()
	return func() int { return read() - was }
}

// exchange has the host and the outside send each other all that there is.
func (w *forwarderWorld) exchange(t *testing.T) {
	for _, c := range []struct{ mine, server netip.Addr }{{public4, server4}, {public6, server6}, {public4, other4}} {
		family := map[bool]string{true: "IPv4", false: "IPv6"}[c.mine.Is4()]
		t.Run(family+" to "+c.server.String(), func(t *testing.T) {
			// The first and the last port of the piece.
			for _, port := range []uint16{1024, 1087} {
				at := netip.AddrPortFrom(c.mine, port)
				if who, err := asksFrom(t, w.host, at, c.server, 1); who != at.String() {
					t.Errorf("UDP from %s: the outside says %q, %v", at, who, err)
				}
			}
			at := netip.AddrPortFrom(c.mine, 1040)
			var conn net.Conn
			err := in(w.host, func() (err error) {
				conn, err = (&net.Dialer{Timeout: 2 * time.Second, LocalAddr: net.TCPAddrFromAddrPort(at)}).Dial("tcp", netip.AddrPortFrom(c.server, 7).String())
				return err
			})
			if err != nil {
				t.Errorf("TCP: %v", err)
			} else {
				if who, err := says(conn); who != at.String() {
					t.Errorf("TCP from %s: the outside says %q, %v", at, who, err)
				}
				_ = conn.Close()
			}
			if out, err := pingFrom(w.host, c.mine, c.server, 1050); err != nil {
				t.Errorf("ping: %v: %s", err, out)
			}
			// Fragments, both ways: the answer to a large packet is small, so the outside also sends a large one.
			if who, err := asksFrom(t, w.host, at, c.server, 5000); who != at.String() {
				t.Errorf("5000 bytes from %s: the outside says %q, %v", at, who, err)
			}
			mine := from(t, w.host, netip.AddrPortFrom(c.mine, 1060), netip.AddrPort{})
			theirs := from(t, outNS, netip.AddrPortFrom(c.server, 0), netip.AddrPort{})
			for _, size := range []int{1300, 5000} {
				var n int
				var err error
				for range 2 { // no router cuts IPv6, so the sender learns of the MTU first
					if _, err := theirs.WriteToUDPAddrPort(make([]byte, size), netip.AddrPortFrom(c.mine, 1060)); err != nil {
						t.Error(err)
					}
					_ = mine.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
					if n, _, err = mine.ReadFromUDPAddrPort(make([]byte, 9000)); n == size {
						break
					}
				}
				if n != size {
					t.Errorf("%d of %d bytes from outside came: %v", n, size, err)
				}
			}

			// An error from outside about what the host sent: nobody listens there.
			refused := func(ns string, at, to netip.AddrPort) error {
				u := from(t, ns, at, to)
				_, _ = u.Write([]byte("?"))
				_ = u.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := u.Read(make([]byte, 10)); !errors.Is(err, syscall.ECONNREFUSED) {
					return fmt.Errorf("%s to %s: no error comes back: %w", at, to, err)
				}
				return nil
			}
			if err := refused(w.host, netip.AddrPortFrom(c.mine, 1070), netip.AddrPortFrom(c.server, 9)); err != nil {
				t.Errorf("an error for the host: %v", err)
			}
			// And one of the host about what came from outside.
			if err := refused(outNS, netip.AddrPortFrom(c.server, 0), netip.AddrPortFrom(c.mine, 1071)); err != nil {
				t.Errorf("an error of the host: %v", err)
			}
			// The forwarder itself says that a packet is too large for the tunnel, and that one was on the way for too long.
			tooLarge(t, c.server, c.mine)
			if out, _ := pingFrom(w.host, c.mine, c.server, 1073, "-t", "1"); !strings.Contains(strings.ToLower(out), "time") || !strings.Contains(strings.ToLower(out), "exceeded") {
				t.Errorf("an old packet: %s", out)
			}
		})
	}
}

// The same with the way to the outside in a VRF, as on a router that has the hosts and the outside apart.
func TestForwarderVRF(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	run(t, "ip", "-n", w.edge, "link", "add", "public", "type", "vrf", "table", "100")
	t.Cleanup(func() { output("ip", "-n", w.edge, "link", "del", "public") })
	run(t, "ip", "-n", w.edge, "link", "set", "public", "up")
	run(t, "ip", "-n", w.edge, "link", "set", "wan0", "master", "public")
	run(t, "ip", "-n", w.edge, "addr", "replace", publicOf(w.edge, false).String()+"/64", "dev", "wan0", "nodad")
	for _, f := range []struct{ family, via string }{{"-4", server4.String()}, {"-6", server6.String()}} {
		output("ip", "-n", w.edge, f.family, "route", "del", "default")
		run(t, "ip", "-n", w.edge, f.family, "route", "add", "default", "via", f.via, "dev", "wan0", "table", "100")
	}
	w.linux[w.edge].VRF = "public"
	on(t, w.edge, "sysctl", "-qw", "net.ipv4.fwmark_reflect=1", "net.ipv6.fwmark_reflect=1") // as on a host of ectobase
	w.write(w.table())
	w.announce(true)
	if got := output("sh", "-c", "(ip -n h2 route show table 100; ip -n h2 -6 route show table 100) | grep -c 'dev edge0 proto 94'"); strings.TrimSpace(got) != "2" {
		t.Errorf("the VRF has %s routes of the forwarder, not 2", got)
	}
	if got := output("sh", "-c", "(ip -n h2 route; ip -n h2 -6 route) | grep 'proto 94'"); got != "" {
		t.Errorf("the main table has %s", got)
	}
	hops := map[bool][]forward.Hop{}
	must(t, in(w.edge, func() (err error) { hops, err = w.linux[w.edge].Routers(); return err }))
	if len(hops[true]) != 1 || len(hops[false]) != 1 {
		t.Errorf("the next routers are %v", hops)
	}
	eventually(t, "wan0 has IPv6 again, after it went into the VRF", func() error {
		_, err := asksFrom(t, w.host, netip.AddrPortFrom(public6, 1030), server6, 1)
		return err
	})
	w.exchange(t)
}

// The operator has routes for the public ranges too. And when a range goes, nothing of it takes the default route back to where it came from.
func TestForwarderRoutesOfOthers(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	// The ranges have the network of the uplink in them, and with it the next router.
	uplink := []netip.Prefix{netip.MustParsePrefix("203.0.112.0/23"), netip.PrefixFrom(publicOf("h2", false), 48).Masked()}
	table := func(public ...netip.Prefix) *forward.Table {
		n := w.table()
		n.Public = append(n.Public, public...)
		return n
	}
	way := func(to netip.Addr, more ...string) string {
		family, from := "-4", server4
		if to.Is6() {
			family, from = "-6", server6
		}
		if len(more) == 0 {
			more = []string{"from", from.String(), "iif", "wan0"}
		}
		return output(slices.Concat([]string{"ip", "-n", w.edge, family, "route", "get", to.String()}, more)...)
	}
	works := func(t *testing.T) {
		t.Helper()
		for _, c := range []struct{ mine, server netip.Addr }{{public4, server4}, {public6, server6}} {
			eventually(t, "a packet from "+c.mine.String(), func() error {
				_, err := asksFrom(t, w.host, netip.AddrPortFrom(c.mine, 1030), c.server, 1)
				return err
			})
		}
	}
	w.write(table())
	w.announce(true)
	works(t)

	t.Run("the network of the uplink is in a range", func(t *testing.T) {
		w.write(table(uplink...))
		works(t)
		for _, a := range []netip.Addr{server4, server6} {
			if _, err := asksFrom(t, w.edge, netip.AddrPortFrom(publicOf(w.edge, a.Is4()), 0), a, 1); err != nil {
				t.Errorf("the forwarder itself does not reach %s any more: %v", a, err)
			}
		}
		if got := way(uplink[0].Addr().Next()); !strings.Contains(got, "dev edge0") {
			t.Errorf("the rest of the range goes another way: %s", got)
		}
		w.write(table())
	})

	t.Run("somebody has a route for the whole range", func(t *testing.T) {
		w.announce(false)
		for _, p := range []netip.Prefix{pool4, pool6} {
			family := map[bool]string{true: "-4", false: "-6"}[p.Addr().Is4()]
			run(t, "ip", "-n", w.edge, family, "route", "add", "blackhole", p.String(), "proto", "static")
			t.Cleanup(func() { output("ip", "-n", w.edge, family, "route", "del", "blackhole", p.String(), "proto", "static") })
		}
		w.linux[w.edge].Close() // and the agent starts with them
		w.linux[w.edge] = forwardOn(t, w.edge)
		must(t, in(w.edge, func() error { _, err := w.linux[w.edge].Found(t.Context()); return err }))
		w.write(table())
		works(t)
	})
	w.announce(true)

	t.Run("a packet of another VRF", func(t *testing.T) {
		run(t, "ip", "-n", w.edge, "link", "add", "other", "type", "vrf", "table", "200")
		t.Cleanup(func() { output("ip", "-n", w.edge, "link", "del", "other") })
		run(t, "ip", "-n", w.edge, "link", "set", "other", "up")
		for _, a := range []netip.Addr{public4, public6} {
			if got := way(a, "vrf", "other"); !strings.Contains(got, "dev edge0") {
				t.Errorf("the docs say that a public address is that of the VMs in each VRF, and it goes %s", got)
			}
		}
	})

	t.Run("a range goes", func(t *testing.T) {
		more := []netip.Prefix{netip.MustParsePrefix("198.18.7.0/24"), netip.MustParsePrefix("2001:db8:77::/64")}
		w.write(table(more...))
		stays := table()
		w.write(stays)
		began := time.Now()
		for _, p := range more {
			if got := way(p.Addr().Next()); !strings.Contains(got, "dev edge0") {
				t.Errorf("the range just went, and a packet that still comes goes %s", got)
			}
		}
		eventually(t, "it is as if it had never been there", func() error {
			w.write(stays) // the agent does it every second
			for _, p := range more {
				if got := way(p.Addr().Next()); !strings.Contains(got, "dev wan0") {
					return errors.New(got)
				}
			}
			return nil
		})
		if took := time.Since(began); took < 9*time.Second {
			t.Errorf("after %s already", took)
		}
	})

	t.Run("edge0 is gone", func(t *testing.T) {
		on(t, w.edge, "ovs-vsctl", "del-port", "br-edge", "edge0")
		for _, a := range []netip.Addr{public4, public6} {
			if got := way(a); strings.Contains(got, "dev wan0") {
				t.Errorf("without edge0 a packet from outside goes back there: %s", got)
			}
		}
		w.apply(w.edge)
		w.write(table())
		works(t)
	})
}

// explains logs what the kernel of both machines has if the test fails. Call it once all is set up, as what is cleaned up is gone then.
func (w *forwarderWorld) explains(t *testing.T) {
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, h := range []string{"h1", "h2"} {
			for _, c := range []string{"ip rule", "ip route show table all", "ip neigh", "ip -6 neigh", "ip -s addr", "nstat", "nft list ruleset", "conntrack -L", "ovs-appctl dpctl/dump-flows"} {
				t.Logf("%s: %s\n%s", h, c, output(append([]string{"lab", "on", h}, strings.Fields(c)...)...))
			}
		}
	})
}

// What a host sends to a public address of another host comes back to that one, with the address of the sender.
func TestForwarderBetweenHosts(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	to4, to6 := public4.Next(), public6.Next()
	w.write(w.table(grains(w.number, 2048, to4, to6)))
	run(t, "ip", "netns", "exec", w.host, "nft", "table inet test { counter four { }; counter six { }; chain in { type filter hook prerouting priority raw; "+
		"iifname pub0 ip saddr "+public4.String()+" ip daddr "+to4.String()+" udp sport 1030 udp dport 2050 counter name four; "+
		"iifname pub0 ip6 saddr "+public6.String()+" ip6 daddr "+to6.String()+" udp sport 1030 udp dport 2050 counter name six; }; }")
	t.Cleanup(func() { output("ip", "netns", "exec", w.host, "nft", "delete table inet test") })
	w.explains(t)
	for _, c := range [][2]netip.Addr{{public4, to4}, {public6, to6}} {
		u := from(t, w.host, netip.AddrPortFrom(c[0], 1030), netip.AddrPortFrom(c[1], 2050))
		eventually(t, "a packet from "+c[0].String()+" to "+c[1].String(), func() error {
			_, _ = u.Write([]byte("?"))
			time.Sleep(20 * time.Millisecond)
			name := map[bool]string{true: "four", false: "six"}[c[0].Is4()]
			if got := output("ip", "netns", "exec", w.host, "nft", "list", "counter", "inet", "test", name); strings.Contains(got, "packets 0 ") {
				return errors.New(got)
			}
			return nil
		})
	}
}

// 100,000 pieces of 64 ports: how long the whole table takes, one change of it, and a look of the agent when nothing changed.
func TestForwarderMeasure(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	const pieces, hosts = 100_000, 1000
	fill := func() map[forward.Grain]int32 {
		all := map[forward.Grain]int32{}
		four, six := netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("2001:db8:7::2")
		for i := 0; len(all) < pieces; i += 2 {
			if i > 0 && i/2%1008 == 0 {
				four, six = four.Next(), six.Next()
			}
			first := uint16(1024 + i/2%1008*64)
			all[forward.Grain{Address: four, First: first}] = int32(1000 + i%hosts)
			all[forward.Grain{Address: six, First: first}] = int32(1000 + i%hosts)
		}
		return all
	}
	all := fill()
	table := w.table(all)
	took := func(what string, f func()) time.Duration {
		began := time.Now()
		f()
		d := time.Since(began)
		t.Logf("%s: %s", what, d.Round(time.Millisecond))
		return d
	}
	first := took(fmt.Sprintf("the whole table of %d pieces of %d hosts", len(table.Grains), hosts), func() { w.write(table) })
	w.announce(true)
	works := func() {
		t.Helper()
		if _, err := asksFrom(t, w.host, netip.AddrPortFrom(public4, 1030), server4, 1); err != nil {
			t.Errorf("a packet: %v", err)
		}
	}
	works()
	one := w.table(all, grains(w.number, 2048, public4))
	change := took("one piece more", func() { w.write(one) })
	took("nothing new", func() { w.write(one) })
	again := w.table(all)
	again.History = "two"
	took("the whole table in place of another one, as after a restore", func() { w.write(again) })
	works()
	found := forward.Found{}
	took("what the agent finds at its start", func() {
		must(t, in(w.edge, func() (err error) {
			l := forwardOn(t, w.edge)
			defer l.Close()
			found, err = l.Found(t.Context())
			return err
		}))
	})
	if len(found.Hosts) != hosts/2+1 || found.History != "two" || !found.Answers || len(found.Announced) != 2 || found.Port != (ovnlocal.PublicPort{Number: portOf["h2"], MTU: edgeMTU}) {
		t.Errorf("found %d hosts, %q, %v, %v, %v", len(found.Hosts), found.History, found.Answers, found.Announced, found.Port)
	}
	if first > 10*time.Second || change > time.Second {
		t.Errorf("that is too long")
	}
}

// owns has hosts as those of both public addresses. The first one gets what comes from outside, unless nobody does.
func (w *forwarderWorld) owns(open bool, hosts ...int32) *forward.Table {
	t := &forward.Table{History: "one", Public: []netip.Prefix{pool4, pool6}, Whole: map[netip.Addr]forward.Whole{}}
	for _, a := range []netip.Addr{public4, public6} {
		one := forward.Whole{From: slices.Sorted(slices.Values(hosts))}
		if open {
			one.To = hosts[0]
		}
		t.Whole[a] = one
	}
	return t
}

// Whole addresses: all that passes with ports passes here too, by every port, and only the host that has the address may send as it. With two hosts, both send,
// and one gets what comes.
func TestForwarderWhole(t *testing.T) {
	const other = 77
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	w.write(w.owns(true, w.number))
	w.announce(true)
	w.explains(t)
	eventually(t, "the forwarder gets out", func() error {
		_, err := asksFrom(t, w.host, netip.AddrPortFrom(public4, 1030), server4, 1)
		return err
	})
	w.exchange(t)

	all := []struct{ mine, server netip.Addr }{{public4, server4}, {public6, server6}}
	comes := func(mine, server netip.Addr, port uint16) bool {
		t.Helper()
		in := from(t, w.host, netip.AddrPortFrom(mine, port), netip.AddrPort{})
		defer func() { _ = in.Close() }()
		out := from(t, outNS, netip.AddrPortFrom(server, 0), netip.AddrPort{})
		defer func() { _ = out.Close() }()
		_, err := out.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(mine, port))
		must(t, err)
		_ = in.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, _, err = in.ReadFromUDPAddrPort(make([]byte, 10))
		return err == nil
	}
	goes := func(mine, server netip.Addr, port uint16) bool { // the answer may go to another host
		t.Helper()
		at, to := netip.AddrPortFrom(mine, port), netip.AddrPortFrom(server, 1003)
		u := from(t, w.host, at, to)
		defer func() { _ = u.Close() }()
		w.out.forget()
		_, err := u.Write([]byte("?"))
		must(t, err)
		time.Sleep(50 * time.Millisecond)
		return len(w.out.seen(func(p packet) bool { return p.from == at && p.to == to })) > 0
	}
	check := func(what string, in, out bool) {
		t.Helper()
		for _, c := range all {
			for _, port := range []uint16{1, 80, 1023, 32768, 65535} {
				if got := comes(c.mine, c.server, port); got != in {
					t.Errorf("%s: a packet for port %d of %s comes: %v", what, port, c.mine, got)
				}
				if got := goes(c.mine, c.server, port); got != out {
					t.Errorf("%s: a packet from port %d of %s gets out: %v", what, port, c.mine, got)
				}
			}
		}
	}
	dropped := w.dropped()
	expect := func(what string, reasons ...string) {
		t.Helper()
		got := dropped()
		for _, r := range reasons {
			if got[r] == 0 {
				t.Errorf("%s: dropped %v, and not for %s", what, got, r)
			}
		}
		if len(got) != len(reasons) {
			t.Errorf("%s: dropped %v, not only for %v", what, got, reasons)
		}
	}
	check("it has the address", true, true)
	expect("it has the address")
	w.write(w.owns(true, other, w.number))
	check("the VM went to another host", false, true)
	expect("the VM went to another host")
	w.write(w.owns(false, w.number))
	check("it is open nowhere", false, true)
	expect("it is open nowhere", forward.NoPiece)
	w.write(w.owns(true, other))
	check("another host has it", false, false)
	expect("another host has it", forward.WrongSender)
	w.write(w.owns(true, w.number))
	check("it came back", true, true)
	expect("it came back")

	for _, c := range all {
		sendRaw(t, w.host, c.mine, c.server, 47)
		expect("another protocol", forward.Unsupported)
		sendRaw(t, outNS, c.server, c.mine, 47)
		expect("another protocol from outside", forward.Unsupported)
		for ns, ends := range map[string][2]netip.Addr{w.host: {c.mine, c.server}, outNS: {c.server, c.mine}} {
			if out, err := pingFrom(ns, ends[0], ends[1], 1050, "-s", "3000"); err != nil {
				t.Errorf("a ping in parts from %s: %v: %s", ends[0], err, out)
			}
		}
		expect("pings in parts")
	}
}

// 10,000 whole addresses of 1,000 hosts: how long all of them take, and one change.
func TestForwarderMeasureWhole(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	const addresses, hosts = 10_000, 1000
	full := func() *forward.Table {
		all := w.owns(true, w.number)
		four, six := netip.MustParseAddr("100.70.0.0"), netip.MustParseAddr("2001:db8:7::1:0")
		for i := range int32(addresses / 2) {
			h := 1000 + i%hosts
			all.Whole[four], all.Whole[six] = forward.Whole{To: h, From: []int32{h}}, forward.Whole{To: h, From: []int32{h}}
			four, six = four.Next(), six.Next()
		}
		return all
	}
	took := func(what string, f func()) time.Duration {
		began := time.Now()
		f()
		d := time.Since(began)
		t.Logf("%s: %s", what, d.Round(time.Millisecond))
		return d
	}
	table := full()
	first := took(fmt.Sprintf("%d whole addresses", len(table.Whole)), func() { w.write(table) })
	w.announce(true)
	if _, err := asksFrom(t, w.host, netip.AddrPortFrom(public4, 1030), server4, 1); err != nil {
		t.Errorf("a packet: %v", err)
	}
	moved := full()
	moved.Whole[netip.MustParseAddr("100.70.0.9")] = forward.Whole{To: 1001, From: []int32{1001, 1009}}
	change := took("one of them moves", func() { w.write(moved) })
	took("nothing new", func() { w.write(moved) })
	if first > 10*time.Second || change > time.Second {
		t.Error("that is too long")
	}
}
