// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"

	"strings"
	"testing"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// After a live move the new host does not know the connections, and both sides may send at once. The kernel has a flow for the packet of one side, and the other one has to go through ovs-vswitchd. It was looked up
// before the first one begins the connection, and comes back after that. Whoever it is, the connection goes on, and it ends with the address: the agent looks for one address in another way than for all.
func TestLatePacket(t *testing.T) {
	w := newOwnWorld(t, false)
	pieces := ownOfX.pieces("x", 7, v1alpha1.PieceOpen) // IPv4, and IPv6
	w.has(pieces...)
	w.gets(w.x, ownOfX)
	port := uint16(21000)
	for _, network := range []string{"tcp", "udp"} {
		for _, v4 := range []bool{true, false} {
			for _, late := range []string{"the VM", "the client"} {
				t.Run(fmt.Sprintf("%s, IPv4 %t, %s is late", network, v4, late), func(t *testing.T) {
					port++
					inner, server, family, piece := w.x.v4, netip.AddrPortFrom(server4, port), "ipv4", &pieces[0]
					if !v4 {
						inner, server, family, piece = w.x.v6, netip.AddrPortFrom(server6, port), "ipv6", &pieces[1]
					}
					var vm, client net.Conn
					if network == "tcp" {
						client, vm = connected(t, outNS, server, w.x.ns, netip.AddrPortFrom(ownOfX.of(v4), port))
					} else {
						vm = from(t, w.x.ns, netip.AddrPortFrom(inner, port), server)
						client = from(t, outNS, server, netip.AddrPortFrom(ownOfX.of(v4), port))
					}
					defer func() { _, _ = vm.Close(), client.Close() }()
					n := 0
					sends := func(by net.Conn) string {
						n++
						line := fmt.Sprintf("%6d\n", n)
						_, err := io.WriteString(by, line)
						must(t, err)
						return line
					}
					hears := func(who net.Conn, line string) error {
						_ = who.SetReadDeadline(time.Now().Add(2 * time.Second))
						got := make([]byte, 7)
						for { // what was sent before may come late
							if _, err := io.ReadFull(who, got); err != nil || string(got) == line {
								return err
							}
						}
					}
					carries := func(what string, by, to net.Conn) {
						t.Helper()
						if err := hears(to, sends(by)); err != nil {
							t.Fatalf("%s: %v", what, err)
						}
					}
					entries := func() (all []string) {
						for l := range strings.Lines(on(t, "h1", "conntrack", "-L", "-f", family, "-p", network)) {
							if strings.Contains(l, fmt.Sprintf("port=%d ", port)) {
								all = append(all, strings.TrimSpace(l))
							}
						}
						return all
					}
					first, second := vm, client
					if late == "the VM" {
						first, second = client, vm
					}

					// The kernel gets all flows but the one for what the late side begins in the zone of the VPC.
					on(t, "h1", "ovs-appctl", "revalidator/purge")
					on(t, "h1", "conntrack", "-F")
					carries("the first one begins", first, second)
					carries("and gets an answer", second, first)
					if late == "the VM" { // it is new in OVN's zone, which comes before that
						for _, l := range entries() {
							if _, zone, _ := strings.Cut(l, " zone="); !strings.HasPrefix(zone, "64") {
								on(t, "h1", "conntrack", "-D", "-f", family, "-w", strings.Fields(zone)[0])
							}
						}
						carries("it is new only in OVN", second, first)
					}
					time.Sleep(200 * time.Millisecond) // TCP says a little later that it has heard something
					on(t, "h1", "conntrack", "-F")
					freeze(t, "h1", "ovs-vswitchd")
					_ = sends(second)
					time.Sleep(50 * time.Millisecond)
					_ = sends(first)
					time.Sleep(50 * time.Millisecond)
					if !slices.ContainsFunc(entries(), func(l string) bool { return strings.Contains(l, " zone=64") }) {
						t.Fatalf("the packet of the first one began nothing in the zone of the VPC: %q", entries())
					}
					thaw("h1", "ovs-vswitchd")
					time.Sleep(50 * time.Millisecond)

					for range 2 {
						if err := hears(first, sends(second)); err != nil {
							t.Errorf("the one that was late is not heard any more: %v", err)
						}
						if err := hears(second, sends(first)); err != nil {
							t.Errorf("the first one is not heard any more: %v", err)
						}
					}

					// Only this address, so the agent looks for its connections by it.
					piece.State = v1alpha1.PieceClosing
					w.has(pieces...)
					w.closed("it is taken", *piece)
					piece.State, piece.Giving = v1alpha1.PieceOpen, piece.Giving+100
					w.has(pieces...)
					w.gets(w.x, ownOfX)
				})
			}
		}
	}
}

// A public address went from one VM to another one of its VPC, and the agent has ended all connections of the first one. Then ovs-vswitchd sends on a packet by the flows of before, which makes an entry for the first VM.
// Nothing that comes for the address gets to that VM by it, and the agent ends it. Such a packet cannot be held for so long, so this gives ovs-vswitchd one with the actions of before.
func TestLatePacketOfOldVM(t *testing.T) {
	w := newOwnWorld(t, false)
	w.joins(w.f, "open")
	serveIn(t, w.f.ns, callPort, " "+w.f.ns)
	all := ownOfE.pieces("e", 7, v1alpha1.PieceOpen)
	w.has(all...)
	w.gets(w.e, ownOfE)
	for i := range all {
		all[i].State = v1alpha1.PieceClosing
	}
	w.has(all...)
	w.closed("it is taken", all...)
	w.has(ownOfE.pieces("f", 8, v1alpha1.PieceOpen)...)
	w.gets(w.f, ownOfE)
	c := from(t, w.f.ns, netip.AddrPortFrom(w.f.v4, 22999), netip.AddrPortFrom(server4, 7))
	if _, err := says(c); err != nil {
		t.Fatal(err)
	}
	zone := w.zoneWith(22999)
	const body = "for the new one"
	port := uint16(23000)
	for _, v4 := range []bool{true, false} {
		for _, byVM := range []bool{true, false} {
			t.Run(fmt.Sprintf("IPv4 %t, by the VM %t", v4, byVM), func(t *testing.T) {
				port++
				server, inner, family := netip.AddrPortFrom(server4, port), w.e.v4, "ipv4"
				if !v4 {
					server, inner, family = netip.AddrPortFrom(server6, port), w.e.v6, "ipv6"
				}
				public := netip.AddrPortFrom(ownOfE.of(v4), port)
				old, now, client := sniff(t, w.e.ns, "eth0", body), sniff(t, w.f.ns, "eth0", body), from(t, outNS, server, public)
				there := func() bool {
					return strings.Contains(on(t, "h1", "conntrack", "-L", "-f", family, "-p", "udp", "--orig-port-src", fmt.Sprint(port)), inner.String()+" ")
				}
				// The agent looks every 10 seconds, and that may be just now.
				eventually(t, "the entry stays for long enough", func() error {
					if byVM {
						sendLate(t, zone, netip.AddrPortFrom(inner, port), server, "src="+public.Addr().String(), 1<<20|1023<<10)
					} else {
						sendLate(t, zone, server, public, "dst="+inner.String(), 1<<21|1023<<10)
					}
					for range 5 {
						_, _ = io.WriteString(client, body) // it may fail: no VM has this port open, and says so
					}
					time.Sleep(100 * time.Millisecond)
					if !there() {
						return errors.New("it is gone")
					}
					return nil
				})
				within(t, 20*time.Second, "the new VM hears the client", func() error {
					_, _ = io.WriteString(client, body)
					time.Sleep(20 * time.Millisecond)
					if came, _ := now(); came == 0 {
						return errors.New("it hears nothing")
					}
					return nil
				})
				if came, _ := old(); came > 0 {
					t.Errorf("the VM that had the address before gets %d packets", came)
				}
			})
		}
	}
}

// Two packets of a new connection may be on their way at once while its VM gets a block. The second one then writes another block than that of the connection, and no packet of it leaves any more. The agent ends it, and it
// begins anew.
func TestConnectionOfOtherBlock(t *testing.T) {
	w := newEdgeWorld(t, false)
	w.has(pieces(1024)...)
	w.settled(w.host)
	w.e.leavesBy(1024)
	for i, a := range []netip.Addr{server4, server6} {
		at, public := netip.AddrPortFrom(w.e.v4, uint16(24000+i)), public4 //nolint:gosec // one of two
		if a.Is6() {
			at, public = netip.AddrPortFrom(w.e.v6, at.Port()), public6
		}
		to := netip.AddrPortFrom(a, 7)
		c := from(t, w.e.ns, at, to)
		if who, err := says(c); err != nil {
			t.Fatalf("%s hears %q: %v", at, who, err)
		}
		sendLate(t, w.zoneWith(at.Port()), at, to, "src="+public.String(), 1<<20|48<<10|48) // from 3072 on
		if who, err := says(c); err == nil {
			t.Errorf("with the block of somebody else %s goes on, and hears %q", at, who)
		}
		within(t, 20*time.Second, "it begins anew", func() error {
			_, err := says(c)
			return err
		})
	}
}

// zoneWith is the zone of the VPC that has a connection with this port of the sender on the host.
func (w *edgeWorld) zoneWith(port uint16) string {
	w.t.Helper()
	all := on(w.t, "h1", "sh", "-c", fmt.Sprintf("conntrack -L -p udp --orig-port-src %d; conntrack -L -f ipv6 -p udp --orig-port-src %d", port, port))
	for l := range strings.Lines(all) {
		if _, zone, there := strings.Cut(l, " zone=6"); there {
			return "6" + strings.Fields(zone)[0]
		}
	}
	w.t.Fatalf("no VPC has a connection with the port %d: %s", port, all)
	return ""
}

// sendLate has Open vSwitch do with a datagram what flows did that are gone now: it begins a connection, or writes its mark over that of the one that is there.
func sendLate(t *testing.T, zone string, from, to netip.AddrPort, translate string, mark int) {
	t.Helper()
	kind := []byte{8, 0}
	if from.Addr().Is6() {
		kind = []byte{0x86, 0xdd}
	}
	frame := slices.Concat([]byte{2, 0, 0, 0, 0, 2, 2, 0, 0, 0, 0, 1}, kind, datagram(from, to, []byte("late")))
	on(t, "h1", "ovs-ofctl", "-O", "OpenFlow15", "packet-out", "br-nat",
		fmt.Sprintf("in_port=LOCAL packet=%x actions=ct(commit,force,zone=%s,nat(%s),exec(load:%#x->NXM_NX_CT_MARK[]))", frame, zone, translate, mark))
}
