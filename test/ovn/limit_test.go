// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	if free, err := w.locals["h1"].Unlimited(w.ctx()); err != nil || !strings.Contains(free, "a1") {
		t.Errorf("nobody notices that Linux has no limit: %q, %v", free, err)
	}

	delete(w.limits, x.attached)
	w.apply("h1")
	small(0)
}

// What OVN does at the limit of connections (options:ct-zone-limit of a port). Nothing of ours sets it yet: our
// rules look at each packet alone, so there are no connections. A rule with a state stands in for the security
// groups.
func TestConnectionLimit(t *testing.T) {
	w := newWorld(t)
	x, y, other := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("a", "one", "a3", 13, "h1")
	for _, g := range []*vm{x, y, other} {
		g.place()
	}
	w.apply()
	t.Cleanup(func() { output("lab", "on", "h1", "ovs-dpctl", "flush-conntrack") })

	// connect sends from n ports that were not used before, and returns who got an answer.
	port := uint16(20000)
	connect := func(g *vm, n int) (through []*net.UDPConn) {
		for range n {
			port++
			c := g.socket(fmt.Sprintf(":%d", port))
			if answers(c, y.v4) {
				through = append(through, c)
			}
		}
		return through
	}
	count := func() string { return on(t, "h1", "ovs-appctl", "dpctl/ct-get-limits") }

	const limit = 20
	on(t, "h1", "ovn-nbctl", "--wait=hv", "set", "logical_switch_port", x.name, fmt.Sprintf("options:ct-zone-limit=%d", limit))
	if got := len(connect(x, 2*limit)); got != 2*limit {
		t.Errorf("without a rule that has a state, %d of %d connections get through", got, 2*limit)
	}
	t.Logf("without a rule that has a state:\n%s", count())

	on(t, "h1", "ovn-nbctl", "--wait=hv", "acl-add", "a-one", "from-lport", "3002", "ip", "allow-related")
	first := connect(x, 2*limit)
	t.Logf("with one, %d of %d new connections get through:\n%s", len(first), 2*limit, count())
	if len(first) == 0 || len(first) > limit {
		t.Errorf("the limit is %d", limit)
	}
	alive := 0
	for _, c := range first {
		if answers(c, y.v4) {
			alive++
		}
	}
	if alive != len(first) {
		t.Errorf("at the limit, %d of the %d connections that were there go on", alive, len(first))
	}
	if got := len(connect(other, 2*limit)); got != 2*limit {
		t.Errorf("another VM of the host gets %d of %d connections", got, 2*limit)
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
