// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
)

// h2 is a host and the only forwarder. Its VM z leaves by the address of h2, and asks the own addresses of two VMs of another VPC: e on h1, and x on h2 itself. The answers
// come back by edge0, for the address of the machine, and Linux has to know whose they are.
func TestHostAddressToPublicOnForwarder(t *testing.T) {
	w := &ownWorld{edgeWorld: newEdgeWorld(t, true, natFlags(8, time.Second)...)} // ports 40000 to 40511
	w.dump()
	h2 := w.agents["h2"]
	z := h2.guest(otherNetwork, "z", 13)
	w.x = h2.guest(theNetwork, "x", 14)
	open := []v1alpha1.GroupRule{{Prefix: "0.0.0.0/0"}, {Prefix: "::/0"}}
	w.allows(theNetwork, open...)
	for _, g := range []*vm{w.e, w.x} {
		w.joins(g, "open")
		serveIn(t, g.ns, callPort, " "+g.ns)
	}
	w.says(true)
	z.getsOut()
	w.has(slices.Concat(pieces(1024), ownOfE.pieces("e", 7, v1alpha1.PieceOpen))...)
	h2.has(ownOfX.pieces("x", 8, v1alpha1.PieceOpen)...)
	w.gets(w.e, ownOfE)
	w.gets(w.x, ownOfX)
	w.settled(h2)
	targets := map[*vm]own{w.e: ownOfE, w.x: ownOfX}

	// asks has z ask a target, and returns the port that the target sees.
	asks := func(network string, g *vm, v4 bool) (port uint16, err error) {
		var c net.Conn
		if err := in(z.ns, func() (err error) {
			c, err = net.DialTimeout(network, netip.AddrPortFrom(targets[g].of(v4), callPort).String(), 2*time.Second)
			return err
		}); err != nil {
			return 0, err
		}
		defer func() { _ = c.Close() }()
		who, err := says(c)
		if err != nil {
			return 0, err
		}
		from, name, _ := strings.Cut(who, " ")
		at, err := netip.ParseAddrPort(from)
		if err != nil || name != g.ns || at.Addr().Unmap() != publicOf("h2", v4) || at.Port() < 40000 || at.Port() > 40511 {
			return 0, fmt.Errorf("%s answers %q", g.ns, who)
		}
		return at.Port(), nil
	}
	each := func(f func(g *vm, v4 bool)) {
		for _, g := range []*vm{w.e, w.x} {
			for _, v4 := range []bool{true, false} {
				f(g, v4)
			}
		}
	}

	t.Run("out and back", func(t *testing.T) {
		each(func(g *vm, v4 bool) {
			for _, network := range []string{"udp", "tcp"} {
				if _, err := asks(network, g, v4); err != nil {
					t.Errorf("z asks %s with %s: %v", targets[g].of(v4), network, err)
				}
			}
			if !z.pings(targets[g].of(v4)) {
				t.Errorf("z gets no answer to a ping from %s", targets[g].of(v4))
			}
			u := from(t, z.ns, netip.AddrPort{}, netip.AddrPortFrom(targets[g].of(v4), 9)) // nobody is there
			_, _ = u.Write([]byte("?"))
			_ = u.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := u.Read(make([]byte, 10)); err == nil || errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout") {
				t.Errorf("nobody is at port 9 of %s, and z hears %v", targets[g].of(v4), err)
			}
		})
	})

	t.Run("the group of the target", func(t *testing.T) {
		ports := []v1alpha1.PortRange{{Protocol: "UDP", Port: callPort}}
		w.allows(theNetwork, v1alpha1.GroupRule{Prefix: "0.0.0.0/0", Ports: ports}, v1alpha1.GroupRule{Prefix: "::/0", Ports: ports})
		w.settled(w.host)
		w.settled(h2)
		each(func(g *vm, v4 bool) {
			if _, err := asks("udp", g, v4); err != nil {
				t.Errorf("the group allows it: %v", err)
			}
			if port, err := asks("tcp", g, v4); err == nil {
				t.Errorf("the group does not allow it, and %s answers port %d", targets[g].of(v4), port)
			}
		})
		w.allows(theNetwork, open...)
		w.settled(w.host)
		w.settled(h2)
	})

	// The machine itself asks the same targets from ports of z's block.
	t.Run("the same ports", func(t *testing.T) {
		each(func(g *vm, v4 bool) {
			to := netip.AddrPortFrom(targets[g].of(v4), callPort)
			port, err := asks("udp", g, v4)
			if err != nil {
				t.Error(err)
				return
			}
			// Some of these ports are still z's for this target. Then the machine gets others.
			first := port - (port-40000)%64
			mine, taken := map[string]*net.UDPConn{}, 0
			for i := range uint16(32) {
				c := from(t, "h2", netip.AddrPortFrom(publicOf("h2", v4), first+i), to)
				defer func() { _ = c.Close() }()
				who, err := says(c)
				at, name, _ := strings.Cut(who, " ")
				if err != nil || name != g.ns || mine[at] != nil {
					t.Errorf("the machine asks %s from %s and hears %q: %v", to, c.LocalAddr(), who, err)
					continue
				}
				if at != c.LocalAddr().String() {
					taken++
				}
				mine[at] = c
			}
			t.Logf("%d of 32 ports were z's for %s, and the machine got others", taken, to)
			for range 20 {
				port, err := asks("udp", g, v4)
				if err != nil {
					t.Errorf("z beside the machine: %v", err)
				} else if mine[netip.AddrPortFrom(publicOf("h2", v4), port).String()] != nil {
					t.Errorf("z has port %d of the machine for the same target", port)
				}
			}
			for at, c := range mine {
				if who, err := says(c); err != nil || who != at+" "+g.ns {
					t.Errorf("the machine at %s hears %q: %v", at, who, err)
				}
			}
		})
	})

	// A VM with a public address sends to the address of the machine, as if it were answers. None of it may get into the table of the kernel.
	t.Run("a flood", func(t *testing.T) {
		number := func(file string) int {
			n, err := strconv.Atoi(strings.TrimSpace(on(t, "h2", "cat", file)))
			must(t, err)
			return n
		}
		const entries, came = "/proc/sys/net/netfilter/nf_conntrack_count", "/sys/class/net/edge0/statistics/rx_packets"
		before, packets := number(entries), number(came)
		const n = 4000
		for _, v4 := range []bool{true, false} {
			w.e.connections(n/2, func(i uint16) netip.AddrPort { return netip.AddrPortFrom(publicOf("h2", v4), 40000+i%512) })
		}
		time.Sleep(500 * time.Millisecond)
		if got := number(came) - packets; got < n*9/10 {
			t.Errorf("only %d of %d packets came", got, n)
		}
		after := number(entries)
		t.Logf("%d packets came by edge0, and the table had %d entries before and %d after", number(came)-packets, before, after)
		if after > before+100 { // the tunnels count too: they have a port for each connection in them
			t.Errorf("the table of the machine had %d entries, and has %d", before, after)
		}
		for _, v4 := range []bool{true, false} {
			all := output("ip", "netns", "exec", "h2", "conntrack", "-L", "-f", map[bool]string{true: "ipv4", false: "ipv6"}[v4], "-p", "udp", "--orig-src", ownOfE.of(v4).String())
			if n := strings.Count(all, "src="+ownOfE.of(v4).String()); n > 0 || !strings.Contains(all, " 0 flow entries") {
				t.Errorf("the table of the machine has %d entries of the flood:\n%.1000s", n, all)
			}
		}
		each(func(g *vm, v4 bool) {
			if _, err := asks("udp", g, v4); err != nil {
				t.Errorf("after the flood: %v", err)
			}
		})
	})

	must(t, in("h1", func() error { // it still answers to looks
		ctx, cancel := timeout(t, 2*time.Second)
		defer cancel()
		_, err := forward.Forwarders(ctx, []int32{w.tunnel.Spec.ForwarderNumber}, 100*time.Millisecond)
		return err
	}))
	w.says(true)
}
