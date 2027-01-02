// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// Somebody outside sends to all ports of a VM before it asks, with the address of the service that it is going to ask. That takes no port away from the VM: each of its questions gets there, and each answer gets back.
func TestStrangersTakeNoPorts(t *testing.T) {
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	b := w.give(a, 0)
	w.translate("h1")
	for _, to := range []netip.Addr{server4, server6} {
		public := w.public("h1", to.Is4())
		l := w.late(to)
		network := map[bool]string{true: "ip4:tcp", false: "ip6:tcp"}[to.Is4()]
		for p := int(b.First); p <= int(b.Last); p++ {
			at := netip.AddrPortFrom(public, uint16(p)) //nolint:gosec // a port
			_, err := l.c.WriteToUDPAddrPort([]byte("stranger"), at)
			must(t, err)
			s := []byte{0, 7, byte(p >> 8), byte(p), 0, 0, 0, 1, 0, 0, 0, 1, 0x50, 0x10, 0xff, 0xff, 0, 0, 0, 0} // an ACK from port 7
			pseudo := append(append([]byte{}, to.AsSlice()...), public.AsSlice()...)
			binary.BigEndian.PutUint16(s[16:], checksum(append(pseudo, 0, unix.IPPROTO_TCP, 0, byte(len(s))), s))
			must(t, in(outNS, func() error {
				c, err := net.DialIP(network, &net.IPAddr{IP: to.AsSlice()}, &net.IPAddr{IP: public.AsSlice()})
				if err != nil {
					return err
				}
				defer func() { _ = c.Close() }()
				_, err = c.Write(s)
				return err
			}))
		}
		time.Sleep(200 * time.Millisecond)

		const questions = 200
		var all []*net.UDPConn
		for range questions {
			u := a.socket(":0")
			_, err := u.WriteToUDPAddrPort([]byte("question"), l.at)
			must(t, err)
			all = append(all, u)
		}
		came, answered := 0, 0
		buffer := make([]byte, 100)
		for {
			_ = l.c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			n, from, err := l.c.ReadFromUDPAddrPort(buffer)
			if err != nil {
				break
			}
			if string(buffer[:n]) == "question" {
				came++
				_, err = l.c.WriteToUDPAddrPort([]byte("answer"), from)
				must(t, err)
			}
		}
		for _, u := range all {
			_ = u.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			if n, _, err := u.ReadFromUDPAddrPort(buffer); err == nil && string(buffer[:n]) == "answer" {
				answered++
			}
			_ = u.Close()
		}
		if came != questions || answered != questions {
			t.Errorf("of %d questions to %s %d get there, and %d are answered", questions, l.at, came, answered)
		}
		for range 50 {
			since := time.Now()
			c, err := a.tcp(to)
			if err != nil || time.Since(since) > 500*time.Millisecond {
				t.Errorf("a connection to %s with TCP: %v, after %s", to, err, time.Since(since))
				break
			}
			defer func() { _ = c.Close() }()
		}
	}
}

// A VM has an address on the host itself, which nobody outside should know. What comes to it from outside, or from it, gets to nobody: not to the VM, and not to a
// program of the host. And nobody answers.
func TestStrangersWithTheAddressOnTheHost(t *testing.T) {
	w := newTwins(t)
	const body = "a stranger"
	var host *net.UDPConn
	var mac string
	must(t, in("h1", func() (err error) {
		d, err := net.InterfaceByName("wan0")
		if err != nil {
			return err
		}
		mac = d.HardwareAddr.String()
		host, err = net.ListenUDP("udp", &net.UDPAddr{Port: 1030})
		return err
	}))
	defer func() { _ = host.Close() }()
	number := w.mappings["h1"][0].Local
	for _, v4 := range []bool{true, false} {
		local, public, service := nat.DefaultLocals.Address(number, v4), publicOf("h1", v4), server4
		if !v4 {
			service = server6
		}
		for what, x := range map[string][2]netip.Addr{"to it": {service, local}, "from it": {local, public}} {
			from, to := x[0], x[1]
			count, a, b := sniff(t, "h1", "wan0", body), sniff(t, w.a.ns, "eth0", body), sniff(t, w.b.ns, "eth0", body)
			w.forget()
			sendFrame(t, outNS, "eth0", mac, datagram(netip.AddrPortFrom(from, strangerPort), netip.AddrPortFrom(to, 1030), []byte(body)))
			for _, flags := range []byte{0x02, 0x12, 0x10} { // SYN, its answer, and a later one
				sendFrame(t, outNS, "eth0", mac, packetOf(from, to, unix.IPPROTO_TCP, tcpTo1030(from, to, flags, body), 0, 0))
			}
			came, went := count()
			if came != 4 {
				t.Errorf("%s, %s: of 4 packets %d came to the host, so this tests less than it should", what, local, came)
			}
			if got := w.seen(func(p packet) bool { return p.to.Port() == strangerPort }); went > 0 || len(got) > 0 {
				t.Errorf("%s, %s: the host answers with %d errors and %v", what, local, went, got)
			}
			for _, count := range []func() (int, int){a, b} {
				if got, _ := count(); got > 0 {
					t.Errorf("%s, %s: a VM gets %d", what, local, got)
				}
			}
			_ = host.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			if _, by, err := host.ReadFromUDPAddrPort(make([]byte, 100)); err == nil {
				t.Errorf("%s, %s: a program of the host gets one from %s", what, local, by)
			}
		}
	}
	if wrong, lost := w.strays(); len(wrong) > 0 || lost > 0 {
		t.Errorf("of %d connections of the VMs %d get no answer, and %v", len(w.open), lost, wrong)
	}
}
