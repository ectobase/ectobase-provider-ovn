// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// A VM sends something that nobody answers yet, and gets another way out meanwhile. What it began goes on by the old one, and the answers find it.
func TestUnansweredGoesOn(t *testing.T) {
	w := newOwnWorld(t, false)
	const silent, id = 1003, 77
	echo := func(ignore string) {
		run(t, "ip", "netns", "exec", outNS, "sysctl", "-qw", "net.ipv4.icmp_echo_ignore_all="+ignore, "net.ipv6.icmp.echo_ignore_all="+ignore)
	}
	echo("1")
	t.Cleanup(func() { echo("0") })
	type side struct {
		to, public, mine netip.Addr
		outside          *net.UDPConn
		from             netip.AddrPort
	}
	sides := []*side{{to: server4, public: public4, mine: w.e.v4}, {to: server6, public: public6, mine: w.e.v6}}
	for _, s := range sides {
		must(t, in(outNS, func() (err error) {
			s.outside, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(s.to, silent)))
			return err
		}))
		t.Cleanup(func() { _ = s.outside.Close() })
	}
	u := w.e.socket(":0")
	// sends says by which address and port a packet gets there.
	sends := func(s *side) (from netip.AddrPort, err error) {
		b := make([]byte, 100)
		for range 3 {
			if _, err := u.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(s.to, silent)); err != nil {
				return from, err
			}
			_ = s.outside.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			if _, from, err = s.outside.ReadFromUDPAddrPort(b); err == nil {
				return netip.AddrPortFrom(from.Addr().Unmap(), from.Port()), nil
			}
		}
		return from, err
	}
	pings := func(s *side) (string, int) {
		w.out.forget()
		out, _ := pingFrom(w.e.ns, s.mine, s.to, id)
		return out, len(w.out.seen(func(p packet) bool { return p.from.Addr() == s.public && p.to.Addr() == s.to }))
	}
	for _, s := range sides {
		var err error
		if s.from, err = sends(s); err != nil || s.from.Addr() != s.public {
			t.Fatalf("e sends to %s as %s: %v", s.to, s.from, err)
		}
		if out, n := pings(s); n == 0 || !strings.Contains(out, "100% packet loss") {
			t.Fatalf("%d pings to %s: %s", n, s.to, out)
		}
	}

	rests := pieces(1024)
	for i := range rests {
		rests[i].State = v1alpha1.PieceResting
	}
	w.has(slices.Concat(rests, ownOfE.pieces("e", 7, v1alpha1.PieceOpen))...)
	w.gets(w.e, ownOfE)
	for range 2 { // the second time the first packet of before is long gone
		for _, s := range sides {
			if from, err := sends(s); err != nil || from != s.from {
				t.Errorf("e has an address of its own now, and sends to %s as %s, not %s: %v", s.to, from, s.from, err)
			}
			if _, n := pings(s); n == 0 {
				t.Errorf("e has an address of its own now, and no ping gets to %s", s.to)
			}
		}
	}

	echo("0")
	for _, s := range sides {
		_, err := s.outside.WriteToUDPAddrPort([]byte("at last"), s.from)
		must(t, err)
		b := make([]byte, 100)
		_ = u.SetReadDeadline(time.Now().Add(time.Second))
		if n, from, err := u.ReadFromUDPAddrPort(b); err != nil || string(b[:n]) != "at last" {
			t.Errorf("%s answers, and e hears %q from %s: %v", s.to, b[:n], from, err)
		}
		if out, _ := pings(s); !strings.Contains(out, " 0% packet loss") {
			t.Errorf("%s answers again, and e hears nothing: %s", s.to, out)
		}
	}
	w.does("what it begins now", w.e, ownOfE)
}
