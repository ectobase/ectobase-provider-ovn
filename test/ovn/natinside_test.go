// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// connectionsOf are those of a host that have an address somewhere.
func connectionsOf(t *testing.T, h string, a netip.Addr) (all []string) {
	t.Helper()
	family := "ipv4"
	if a.Is6() {
		family = "ipv6"
	}
	for l := range strings.Lines(on(t, h, "sh", "-c", "conntrack -L -f "+family+" 2>/dev/null")) {
		if strings.Contains(l, "="+a.String()+" ") {
			all = append(all, strings.TrimSpace(l))
		}
	}
	return all
}

// opensAlways has a VM open a connection every few milliseconds, until the test ends or somebody calls end.
func (g *vm) opensAlways(to netip.AddrPort) (end func()) {
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		_ = in(g.ns, func() error {
			for {
				select {
				case <-stop:
					return nil
				case <-time.After(2 * time.Millisecond):
				}
				if c, err := net.ListenUDP("udp", nil); err == nil {
					_, _ = c.WriteToUDPAddrPort([]byte("?"), to)
					_ = c.Close()
				}
			}
		})
	}()
	return func() { close(stop); <-ended }
}

// A VPC may have the range of the addresses that VMs have on the host, and a VM the very address that it gets there. Open vSwitch translates nothing then.
func TestAddressOnTheHostIsThatOfTheVM(t *testing.T) {
	w := newNATWorld(t)
	v := w.vpcs["a"]
	v.Subnets[0].IPv6 = nat.DefaultLocals.V6.String()
	w.vpcs["a"] = v
	w.numbers["h1"] = 11
	a, b, c := w.boot("a", "one", "a1", 13, "h1"), w.boot("b", "one", "b1", 11, "h1"), w.boot("b", "one", "b2", 12, "h1")
	for _, g := range []*vm{a, b, c} {
		g.place()
	}
	block, other := w.give(a, 0), w.give(b, 1)
	if local := nat.DefaultLocals.Address(w.mappings["h1"][0].Local, false); local != a.v6 {
		t.Fatalf("a has %s inside and %s on the host", a.v6, local)
	}
	w.translate("h1")
	a.goesOut(w, block)
	b.goesOut(w, other)

	call := func(g *vm) (net.Conn, string) {
		t.Helper()
		c, err := g.tcp(server6)
		must(t, err)
		who, err := says(c)
		must(t, err)
		return c, who
	}
	mine, who := call(a)
	block6 := w.mappings["h1"][1].Block
	tr := w.translators["h1"]
	must(t, in("h1", func() error {
		use, err := tr.Use(w.ctx(), nil)
		if use.Open[block6] < 3 { // UDP, TCP and ping
			t.Errorf("%s has %d connections", block6, use.Open[block6])
		}
		return err
	}))

	end := a.opensAlways(netip.AddrPortFrom(server6, 1003))
	tr.Close() // the agent starts again
	w.translators["h1"] = translatorOn(t, "h1", tr.Config)
	third := w.give(c, 2)
	w.translate("h1")
	c.goesOut(w, third)
	if got, err := says(mine); err != nil || got != who {
		t.Errorf("the agent started again, and the connection of %s is that of %q: %v", who, got, err)
	}

	w.take(a)
	w.translate("h1")
	if left := connectionsOf(t, "h1", a.v6); len(left) > 0 && strings.Contains(strings.Join(left, " "), "zone=645") {
		t.Errorf("a has no block any more, and there are %d connections, such as %s", len(left), left[0])
	}
	if got, err := says(mine); err == nil {
		t.Errorf("a has no block any more, and the connection of %s goes on", got)
	}
	end()
	b.goesOut(w, other)
	c.goesOut(w, third)
	w.noLeak()
}
