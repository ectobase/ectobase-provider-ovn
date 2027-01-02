// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// blast sends packets of a size to another guest for a while, as fast as it can, and returns how many it sent
// and how many arrived.
func (g *vm) blast(to *vm, size int, d time.Duration) (sent, arrived int) {
	g.w.t.Helper()
	in, out := to.socket(net.JoinHostPort(to.v4.String(), "0")), g.socket(":0")
	must(g.w.t, in.SetReadBuffer(64<<20)) // what is lost here is not the limit's
	defer func() { _ = out.Close() }()
	var n atomic.Int64
	go func() {
		for b := make([]byte, 2000); ; n.Add(1) {
			if _, _, err := in.ReadFromUDPAddrPort(b); err != nil {
				return
			}
		}
	}()
	at := netip.AddrPortFrom(to.v4, in.LocalAddr().(*net.UDPAddr).AddrPort().Port())
	b := make([]byte, size)
	for end := time.Now().Add(d); time.Now().Before(end); sent++ {
		_, _ = out.WriteToUDPAddrPort(b, at)
	}
	time.Sleep(200 * time.Millisecond)
	_ = in.Close()
	return sent, int(n.Load())
}

// A VM at its limit, once with small packets and once with large ones. The limit is one of that VM alone, and
// what somebody changes by hand comes back.
func TestLimit(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	free, peer := w.boot("b", "one", "b1", 11, "h1"), w.boot("b", "one", "b2", 12, "h2")
	for _, g := range []*vm{x, y, free, peer} {
		g.place()
	}
	const seconds = 3
	// What gets through at most: a full bucket, and the rate as long as it lasts. A tenth more is for the clock.
	most := func(rate int) int { return (rate*8/10 + rate*seconds) * 11 / 10 }
	small := func(limit int) {
		t.Helper()
		sent, arrived := x.blast(y, 20, seconds*time.Second)
		t.Logf("small packets, a limit of %d a second: %d sent, %d arrived", limit, sent, arrived)
		if limit > 0 && (arrived > most(limit) || arrived < limit) || limit == 0 && arrived < most(5000) {
			t.Errorf("it is not the limit of %d a second", limit)
		}
	}

	w.apply()
	small(0)
	w.limits[x.attached] = ovnlocal.Limit{Mbits: 1000, Kpackets: 5}
	w.apply()
	small(5000)
	sent, arrived := free.blast(peer, 20, seconds*time.Second)
	t.Logf("a VM without a limit: %d sent, %d arrived", sent, arrived)
	if arrived < most(5000) {
		t.Error("the limit is one of another VM too")
	}

	from := y.sendTo(x)
	from.starts(t)
	large := func(limit int) {
		t.Helper()
		sent, arrived := x.blast(y, 1400, seconds*time.Second)
		mbits := arrived * 1442 * 8 / 1_000_000 // with the headers
		t.Logf("large packets, a limit of %d Mbit/s: %d sent, %d arrived, %d Mbit", limit, sent, arrived, mbits)
		if mbits > most(limit) || mbits < limit*seconds*8/10 {
			t.Errorf("it is not the limit of %d Mbit/s", limit)
		}
		if free, err := w.locals["h1"].Unlimited(w.ctx()); err != nil || free != "" {
			t.Errorf("not in effect: %q, %v", free, err)
		}
	}
	w.limits[x.attached] = ovnlocal.Limit{Mbits: 10, Kpackets: 1000}
	w.apply()
	large(10)

	// It changes while the VM runs, and comes back when a program starts again.
	began := time.Now()
	w.limits[x.attached] = ovnlocal.Limit{Mbits: 20, Kpackets: 1000}
	w.apply()
	large(20)
	if gap := from.gap(began); gap > 100*time.Millisecond {
		t.Errorf("another limit made a gap of %v", gap)
	}
	for _, program := range []string{"ovn-controller", "ovs-vswitchd"} {
		run(t, "lab", "stop", "h1", program)
		run(t, "lab", "start", "h1", program)
		w.apply("h1")
		from.starts(t)
		large(20)
	}

	// By hand.
	on(t, "h1", "ovs-vsctl", "set", "interface", x.tap, "ingress_policing_rate=5000", "ingress_policing_kpkts_rate=7")
	if err := w.locals["h1"].Settled(w.ctx()); err == nil {
		t.Error("nobody notices that the limit was changed by hand")
	}
	w.apply("h1")
	on(t, "h1", "ovn-nbctl", "clear", "logical_switch", "a-one", "qos_rules")
	if err := w.locals["h1"].Settled(w.ctx()); err == nil {
		t.Error("nobody notices that the limit for the bandwidth was removed by hand")
	}
	w.apply("h1")
	large(20)
	if got := strings.Fields(on(t, "h1", "ovs-vsctl", "get", "interface", x.tap, "ingress_policing_rate", "ingress_policing_burst", "ingress_policing_kpkts_rate", "ingress_policing_kpkts_burst")); fmt.Sprint(got) != "[0 0 1000 800]" {
		t.Errorf("the limit did not come back: %v", got)
	}
	x.reaches(y, y.ns)

	// ovs-vswitchd only logs it when Linux takes no limit.
	run(t, "tc", "-n", "h1", "qdisc", "del", "dev", x.tap, "ingress")
	soon, cancel := context.WithTimeout(w.ctx(), 500*time.Millisecond)
	defer cancel()
	if _, err := w.locals["h1"].Unlimited(soon); err == nil || !strings.Contains(err.Error(), "a1") {
		t.Errorf("it does not say what it waited for: %v", err)
	}
	if free, err := w.locals["h1"].Unlimited(w.ctx()); err != nil || !strings.Contains(free, "a1") {
		t.Errorf("nobody notices that Linux has no limit: %q, %v", free, err)
	}

	delete(w.limits, x.attached)
	w.apply("h1")
	small(0)
}

// At its limit of connections, a VM gets no new ones, for both families together, and keeps those that it has. No other VM
// notices.
func TestConnectionLimit(t *testing.T) {
	w := newWorld(t)
	x, y, other := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("b", "one", "b1", 11, "h1")
	peer := w.boot("b", "one", "b2", 12, "h2")
	for _, g := range []*vm{x, y, other, peer} {
		g.place()
	}
	const limit = 20
	allow := func(connections int, hosts ...string) {
		w.limits[x.attached] = ovnlocal.Limit{Connections: connections}
		w.apply(hosts...)
		for _, h := range slices.Sorted(maps.Keys(w.locals)) { // Open vSwitch gets it a moment after the flows, and this waits
			if free, err := w.locals[h].Unlimited(w.ctx()); err != nil || free != "" {
				t.Errorf("%s: not in effect: %q, %v", h, free, err)
			}
		}
	}
	allow(limit)
	t.Cleanup(func() { output("lab", "on", "h1", "ovs-dpctl", "flush-conntrack") })

	// connect sends from n ports that were not used before, and returns who got an answer.
	port := uint16(20000)
	connect := func(g *vm, at netip.Addr, n int) (through []*net.UDPConn) {
		for range n {
			port++
			c := g.socket(fmt.Sprintf(":%d", port))
			if answers(c, at) {
				through = append(through, c)
			}
		}
		return through
	}
	count := func() string { return on(t, "h1", "ovs-appctl", "dpctl/ct-get-limits") }
	goOn := func(all []*net.UDPConn) {
		t.Helper()
		alive := 0
		for _, c := range all {
			if answers(c, y.v4) {
				alive++
			}
		}
		if alive != len(all) {
			t.Errorf("%d of the %d connections that were there go on", alive, len(all))
		}
	}

	first := connect(x, y.v4, 2*limit)
	t.Logf("%d of %d new connections get through:\n%s", len(first), 2*limit, count())
	if len(first) == 0 || len(first) > limit {
		t.Errorf("the limit is %d", limit)
	}
	goOn(first)
	if got := len(connect(x, y.v6, 5)); got > 0 {
		t.Errorf("at the limit, %d new connections with IPv6 get through", got)
	}
	if got := len(connect(other, peer.v4, 2*limit)); got != 2*limit {
		t.Errorf("another customer's VM on the host gets %d of %d connections", got, 2*limit)
	}

	// It changes while the VM runs. A lower one ends nothing.
	allow(2*limit, "h1")
	more := connect(x, y.v4, limit/2)
	if len(more) != limit/2 {
		t.Errorf("with a limit of %d, %d of %d more get through", 2*limit, len(more), limit/2)
	}
	allow(limit/2, "h1")
	goOn(append(first, more...))
	if got := len(connect(x, y.v4, 5)); got > 0 {
		t.Errorf("above a lower limit, %d new connections get through", got)
	}

	// By hand, and off again.
	on(t, "h1", "ovn-nbctl", "remove", "logical_switch_port", x.name, "options", "ct-zone-limit")
	if err := w.locals["h1"].Settled(w.ctx()); err == nil {
		t.Error("nobody notices that the limit was removed by hand")
	}
	allow(limit/2, "h1")
	if got := len(connect(x, y.v4, 5)); got > 0 {
		t.Errorf("the limit did not come back: %d new connections get through", got)
	}
	// Only the kernel has lost it. ovs-vswitchd refuses to do that, as the limit comes from its database.
	on(t, "h1", "ovs-dpctl", "ct-del-limits", "zone="+strings.Trim(strings.TrimSpace(on(t, "h1", "ovs-vsctl", "get", "bridge", "br-int", "external_ids:ct-zone-"+x.name)), `"`))
	if free, err := w.locals["h1"].Unlimited(w.ctx()); err != nil || !strings.Contains(free, x.name) {
		t.Errorf("nobody notices that Linux has no limit: %q, %v", free, err)
	}
	allow(limit, "h1") // another one, as OVN does not know
	allow(0, "h1")
	if got := len(connect(x, y.v4, 2*limit)); got != 2*limit {
		t.Errorf("without a limit, %d of %d get through", got, 2*limit)
	}
}

// A closed TCP connection of a VM leaves the host's table after 30 seconds, and not after 120.
func TestClosedConnectionGoesSoon(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	y.listen(80)
	w.apply()
	// The size is one for the whole kernel, and only its first network may change it.
	run(t, "sysctl", "-qw", "net.netfilter.nf_conntrack_buckets=65536")
	(&node.Buckets{Sysctls: "/proc/sys/net"}).Raise()
	must(t, node.ConnectionTable("/proc/sys/net"))
	must(t, in("h1", func() error { return node.ConnectionTable("/proc/sys/net") }))
	if got := strings.Fields(on(t, "h1", "sysctl", "-n", "net.netfilter.nf_conntrack_max", "net.netfilter.nf_conntrack_tcp_timeout_time_wait", "net.netfilter.nf_conntrack_buckets")); fmt.Sprint(got) != "[1000000 30 1000448]" { // the kernel takes whole pages of buckets
		t.Fatalf("the size, the seconds and the buckets are %v", got)
	}
	closed := func() (all []string) {
		for l := range strings.Lines(output("lab", "on", "h1", "conntrack", "-L", "-p", "tcp")) {
			if strings.Contains(l, "TIME_WAIT") && strings.Contains(l, "dst="+y.v4.String()+" ") {
				all = append(all, strings.TrimSpace(l))
			}
		}
		return all
	}
	if got := x.gets(y); !slices.Contains(got, "tcp 80 IPv4") {
		t.Fatalf("it gets %q", got)
	}
	time.Sleep(time.Second)
	was := closed()
	if len(was) == 0 {
		t.Fatalf("no closed connection is there:\n%s", output("lab", "on", "h1", "conntrack", "-L", "-p", "tcp"))
	}
	t.Logf("a second after it was closed: %q", was)
	time.Sleep(32 * time.Second)
	if left := closed(); len(left) > 0 {
		t.Errorf("after 33 seconds: %q", left)
	}
}

// answers: whether the guest at an address answers on a socket within a moment.
func answers(c *net.UDPConn, at netip.Addr) bool {
	b := make([]byte, 100)
	for range 3 {
		if _, err := c.WriteToUDPAddrPort(binary.BigEndian.AppendUint16(nil, 1), netip.AddrPortFrom(at, 7)); err != nil {
			continue
		}
		_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, _, err := c.ReadFromUDPAddrPort(b); err == nil {
			return true
		}
	}
	return false
}
