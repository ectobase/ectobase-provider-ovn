// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// connections sends n small UDP packets, each from another port, so each one is a connection of its own.
func (g *vm) connections(n int, to func(i uint16) netip.AddrPort) {
	g.w.t.Helper()
	g.inside(func() error {
		mine, family := g.v4, unix.AF_INET
		if to(0).Addr().Is6() {
			mine, family = g.v6, unix.AF_INET6
		}
		fd, err := unix.Socket(family, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_RAW)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(fd) }()
		for i := range uint16(n) { //nolint:gosec // some thousands
			to := to(i)
			var at unix.Sockaddr = &unix.SockaddrInet6{Addr: to.Addr().As16()}
			if to.Addr().Is4() {
				at = &unix.SockaddrInet4{Addr: to.Addr().As4()}
			}
			if err := unix.Sendto(fd, datagram(netip.AddrPortFrom(mine, 10000+i), to, []byte("one more")), 0, at); err != nil {
				return err
			}
			time.Sleep(200 * time.Microsecond) // each needs a flow of its own on the way
		}
		return nil
	})
}

// A connection between VMs on two hosts takes its place in the table of the kernel, and the tunnel takes none for it. Linux would remember the tunnel as soon as anything on the
// host makes it remember connections: our NAT, or the rules of others. With OVN alone it does not.
func TestTunnelsTakeNoPlace(t *testing.T) {
	const n = 2000
	theirs := "add table inet theirs\nadd chain inet theirs in { type filter hook input priority filter; }\nadd rule inet theirs in ct state invalid counter\n"
	for _, c := range []struct {
		name   string
		flags  []string
		others bool
		place  bool // without our rules the tunnel takes places
	}{
		{"OVN alone", nil, false, false},
		{"rules of others", nil, true, true},
		{"our NAT", natFlags(8, time.Second), false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.flags != nil {
				newOutside(t)
			}
			p := newProvider(t, c.flags...)
			h1, h2 := p.agents["h1"], p.agents["h2"]
			if c.others {
				for _, h := range []string{"h1", "h2"} {
					run(t, "ip", "netns", "exec", h, "bash", "-c", "nft -f - <<< '"+theirs+"'")
					t.Cleanup(func() { output("ip", "netns", "exec", h, "nft", "delete", "table", "inet", "theirs") })
				}
			}
			x, y := h1.guest(theNetwork, "x", 5), h2.guest(theNetwork, "y", 6)
			for _, to := range []netip.Addr{y.v4, y.v6} {
				eventually(t, "x reaches y", func() error {
					if got := x.ask(to); got != y.ns {
						return fmt.Errorf("%s answers at %s", got, to)
					}
					return nil
				})
			}
			if c.flags != nil {
				x.getsOut()
				y.getsOut()
			}
			tunnels := func() (all []int) {
				for _, h := range []string{"h1", "h2"} {
					output("ip", "netns", "exec", h, "conntrack", "-F")
				}
				for _, to := range []netip.Addr{y.v4, y.v6} {
					x.connections(n/2, func(uint16) netip.AddrPort { return netip.AddrPortFrom(to, 7) })
				}
				for _, h := range []string{"h1", "h2"} {
					entries := output("ip", "netns", "exec", h, "conntrack", "-L", "-p", "udp")
					entries += output("ip", "netns", "exec", h, "conntrack", "-L", "-p", "udp", "-f", "ipv6")
					if of := strings.Count(entries, "dport=7 "); of < n*9/10 {
						t.Errorf("%s has %d entries for %d connections of the VM:\n%.600s", h, of, n, entries)
					}
					all = append(all, strings.Count(entries, "dport=6081 "))
				}
				return all
			}
			if got := tunnels(); slices.Max(got) > 0 {
				t.Errorf("for %d connections the tunnel takes %d places on the two hosts", n, got)
			}
			// What the rules are for.
			for _, a := range []*agent{h1, h2} {
				a.kill()
				run(t, "ip", "netns", "exec", a.host, "nft", "delete", "table", "inet", "ectobase-tunnels")
			}
			got := tunnels()
			t.Logf("without our rules, the tunnel takes %d places for %d connections", got, n)
			if (slices.Min(got) > n/2) != c.place || !c.place && slices.Max(got) > 0 {
				t.Errorf("without our rules the tunnel takes %d places, and that it takes some is %v", got, c.place)
			}
			h1.start() // it writes them again, also if somebody takes them away later
			for range 2 {
				eventually(t, "the rules are back", func() error {
					if tables := output("ip", "netns", "exec", "h1", "nft", "list", "tables"); !strings.Contains(tables, "ectobase-tunnels") {
						return fmt.Errorf("there is %q", tables)
					}
					return nil
				})
				run(t, "ip", "netns", "exec", "h1", "nft", "delete", "table", "inet", "ectobase-tunnels")
			}
			h1.says("that it is ready", func(hs v1alpha1.HostState) bool { return hs.Status.Ready })
		})
	}
}
