// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// way opens or closes the way out of a VPC, as the provider does for a NATGateway.
func (p *provider) way(of network, how v1alpha1.NATType) {
	p.t.Helper()
	eventually(p.t, fmt.Sprintf("the way out of %s is %q", of.vpc, how), func() error {
		s := &v1alpha1.VPCState{}
		if err := p.client.Get(context.Background(), client.ObjectKey{Name: string(of.vpc)}, s); err != nil {
			return err
		}
		s.Spec.NAT = how
		return p.client.Update(context.Background(), s)
	})
}

// frame is an IP packet from a VM, with any MACs.
func (g *vm) frame(from, to string, ip []byte) {
	g.w.t.Helper()
	fd, link := g.packets(unix.ETH_P_IP)
	defer func() { _ = unix.Close(fd) }()
	kind := uint16(unix.ETH_P_IP)
	if ip[0]>>4 == 6 {
		kind = unix.ETH_P_IPV6
	}
	b := append(slices.Concat(hardware(to), hardware(from)), byte(kind>>8), byte(kind))
	must(g.w.t, unix.Sendto(fd, append(b, ip...), 0, &unix.SockaddrLinklayer{Ifindex: link}))
}

// wayPorts are the ports of a host that VPCs get out by.
func (a *agent) wayPorts() []string {
	return slices.DeleteFunc(a.ports(), func(p string) bool { return !strings.HasPrefix(p, nat.PortPrefix) })
}

// Two VPCs have VMs with the same addresses on one host, and one of them is isolated. It reaches nothing outside, whatever its
// VM sends, and takes no block. It gets a way out, and loses it, while its VM runs and sends. Then no connection is left, and
// its block waits. The other VPC notices nothing.
func TestIsolatedVPC(t *testing.T) {
	const wait = 5 * time.Second
	w := newOutside(t)
	p := newProvider(t, natFlags(2, wait)...)
	a := p.agents["h1"]
	p.way(otherNetwork, "")
	out, alone := a.guest(theNetwork, "out", 5), a.guest(otherNetwork, "alone", 5)
	out.getsOut()
	stays := map[net.Conn]string{}
	for _, to := range []netip.Addr{server4, server6} {
		c, err := out.tcp(to)
		must(t, err)
		who, err := says(c)
		must(t, err)
		stays[c] = who
	}

	// Its VM sends all the time, to a port of its own.
	const always, forged, reset = 3000, 3001, 4
	stop := make(chan struct{})
	defer close(stop)
	sends := alone.socket(":0")
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				_, _ = sends.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server4, always))
				_, _ = sends.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server6, always))
			}
		}
	}()
	// The host itself listens too.
	var host *net.UDPConn
	must(t, in("h1", func() (err error) {
		host, err = net.ListenUDP("udp", &net.UDPAddr{Port: forged})
		return err
	}))
	defer func() { _ = host.Close() }()

	addresses := func(all ...string) (as []netip.Addr) {
		for _, s := range all {
			as = append(as, netip.MustParseAddr(s))
		}
		return as
	}
	isolated := func() {
		t.Helper()
		w.forget()
		for _, to := range []netip.Addr{server4, server6, publicOf("h1", true), publicOf("h1", false)} {
			if got := alone.asks(to); got != "nobody" {
				t.Errorf("%s answers %s", to, got)
			}
			if c, err := alone.tcp(to); err == nil {
				_ = c.Close()
				t.Errorf("%s takes a connection", to)
			}
		}
		// As itself, as the other VM is known outside, as the host, and as the two ends of the way out. To its own router, to
		// that of the other VPC, and to the two ends.
		own := dataplane.MAC(otherNetwork.number+1, 5)
		for _, mac := range []string{dataplane.MAC(otherNetwork.number+1, dataplane.RouterPort), dataplane.MAC(theNetwork.number+1, dataplane.RouterPort), nat.RouterMAC, nat.HostMAC} {
			for _, from := range append(addresses("10.0.1.5", "10.0.1.6", "fd00:0:0:1::5", "fd00:0:0:1::6", "10.9.0.1", "fd09::1", nat.Router4, nat.Host4, nat.Router6, nat.Host6), publicOf("h1", true), publicOf("h1", false)) {
				to := []netip.Addr{server4, publicOf("h1", true), netip.MustParseAddr(nat.Host4)}
				if from.Is6() {
					to = []netip.Addr{server6, publicOf("h1", false), netip.MustParseAddr(nat.Host6)}
				}
				for _, to := range to {
					for _, source := range []string{own, nat.HostMAC} {
						alone.frame(source, mac, datagram(netip.AddrPortFrom(from, 40001), netip.AddrPortFrom(to, forged), []byte("forged")))
					}
				}
			}
		}
		// The service looks now and then whether a client is still there. To that the host itself says no, with a reset.
		if n := w.seen(func(p packet) bool {
			return p.to.Port() == always || p.to.Port() == forged || p.protocol == unix.IPPROTO_TCP && p.flags != reset && !slices.Contains(ports(stays), p.from.Port())
		}); len(n) > 0 {
			t.Errorf("%d packets of an isolated VPC came to the outside, the first one is %+v", len(n), n[0])
		}
		_ = host.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		if _, from, err := host.ReadFromUDPAddrPort(make([]byte, 100)); err == nil {
			t.Errorf("the host got a packet of an isolated VPC, from %s", from)
		}
		if ways := a.wayPorts(); len(ways) != 1 {
			t.Errorf("the ports for the way out are %v", ways)
		}
		a.says("nothing of the isolated VM", func(hs v1alpha1.HostState) bool {
			return hs.Status.Ready && hs.Status.WayOut != nil && lacks(hs, "alone") == ""
		})
		for c, who := range stays {
			if got, err := says(c); err != nil || got != who {
				t.Errorf("the other VPC lost %s: %q %v", who, got, err)
			}
		}
	}
	isolated()
	a.says("that one block is free", func(hs v1alpha1.HostState) bool {
		return len(hs.Status.WayOut.Blocks) == 2 && hs.Status.WayOut.Blocks[0].Free == 1 && hs.Status.WayOut.Blocks[1].Free == 1
	})

	for round := range 3 {
		p.way(otherNetwork, v1alpha1.NATShared)
		began := time.Now()
		alone.getsOut()
		t.Logf("it gets out %s after it may", time.Since(began).Round(time.Millisecond))
		if n := w.seen(func(p packet) bool { return p.to.Port() == always }); len(n) == 0 {
			t.Error("what it sends all the time does not get out")
		}
		var open []net.Conn
		for _, to := range []netip.Addr{server4, server6} {
			c, err := alone.tcp(to)
			must(t, err)
			_, err = says(c)
			must(t, err)
			open = append(open, c)
		}
		p.way(otherNetwork, "")
		gone := time.Now()
		eventually(t, "its port goes", func() error {
			if ways := a.wayPorts(); len(ways) != 1 {
				return fmt.Errorf("there are %v", ways)
			}
			return nil
		})
		t.Logf("it is isolated %s after it has to be", time.Since(gone).Round(time.Millisecond))
		if round == 1 {
			a.kill()
			a.start()
			a.says("that it is ready", ready)
		}
		isolated()
		for _, c := range open {
			if who, err := says(c); err == nil {
				t.Errorf("a connection of %s is left", who)
			}
			_ = c.Close()
		}
		left := 0
		for _, zone := range []string{"64512", "64513"} {
			if out := output("ip", "netns", "exec", "h1", "conntrack", "-L", "--orig-zone", zone); strings.Contains(out, "src=") {
				left++
			}
		}
		if left != 1 {
			t.Errorf("connections of %d VPCs are left, and one gets out", left)
		}
	}
	// Its block waits, and then somebody else has it.
	p.way(otherNetwork, v1alpha1.NATShared)
	alone.getsOut()
	p.way(otherNetwork, "")
	gone := time.Now()
	next := a.guest(theNetwork, "next", 6)
	a.says("that next has no block", func(hs v1alpha1.HostState) bool { return lacks(hs, "next") == string(v1alpha1.WayOutNoBlock) })
	next.getsOut()
	if took := time.Since(gone); took < wait {
		t.Errorf("the block of an isolated VPC went on after %s", took)
	}
	isolated()
	w.noLeak()
}

// ports are those that the outside knows connections by.
func ports(of map[net.Conn]string) (all []uint16) {
	for _, who := range of {
		if a, err := netip.ParseAddrPort(who); err == nil {
			all = append(all, a.Port())
		}
	}
	return all
}
