// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// moveTo takes a guest with its open connections to another host, as a live move does: the far end of its
// device goes there.
func (g *vm) moveTo(h string) {
	w, t := g.w, g.w.t
	old := g.host
	delete(w.taps[old], g.attached)
	output("lab", "on", old, "ovs-vsctl", "--if-exists", "del-port", g.tap)
	run(t, "ip", "-n", old, "link", "set", g.tap, "netns", h)
	run(t, "ip", "netns", "exec", h, "sysctl", "-qw", "net.ipv6.conf."+g.tap+".disable_ipv6=1")
	g.host, g.attached = h, g.attached+"-moved"
	w.taps[h][g.attached] = g.tap
	w.moved = map[string]ovnlocal.Help{g.attached: ovnlocal.HelpBegins}
	g.place()
}

const (
	syn = 0x02
	rst = 0x04
	ack = 0x10
)

// send sends TCP packets with these flags to a port of another guest, all from one port, and returns the flags
// of all that comes back.
func (g *vm) send(from, to netip.Addr, port uint16, all ...byte) (back byte) {
	t := g.w.t
	t.Helper()
	family := unix.AF_INET6
	at := unix.Sockaddr(&unix.SockaddrInet6{Addr: to.As16()})
	if to.Is4() {
		family, at = unix.AF_INET, &unix.SockaddrInet4{Addr: to.As4()}
	}
	for range 3 {
		var fd int
		g.inside(func() (err error) {
			fd, err = unix.Socket(family, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.IPPROTO_TCP)
			return err
		})
		own := uint16(20000 + time.Now().UnixNano()/1000%10000)
		for _, flags := range all {
			must(t, unix.Sendto(fd, segment(from, to, own, port, flags), 0, at))
		}
		b := make([]byte, 1500)
		for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); {
			n, _, err := unix.Recvfrom(fd, b, 0)
			if err != nil {
				time.Sleep(time.Millisecond)
				continue
			}
			p := b[:n]
			if to.Is4() {
				p = p[(p[0]&15)*4:] // only IPv4 comes with its header
			}
			if uint16(p[2])<<8|uint16(p[3]) == own {
				back |= p[13]
			}
		}
		_ = unix.Close(fd)
	}
	return back
}

// segment is a TCP packet without data.
func segment(src, dst netip.Addr, from, to uint16, flags byte) []byte {
	p := []byte{byte(from >> 8), byte(from), byte(to >> 8), byte(to), 0, 0, 1, 0, 0, 0, 1, 0, 5 << 4, flags, 0xff, 0xff, 0, 0, 0, 0}
	sum := uint32(unix.IPPROTO_TCP + len(p))
	for _, b := range [][]byte{src.AsSlice(), dst.AsSlice(), p} {
		for i := 0; i < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	p[16], p[17] = byte(^sum>>8), byte(^sum)
	return p
}

// Open TCP connections go on after a live move, whoever opened them and whoever talks, also with a limit for
// what the VM may send. A right that is taken away during or after the help ends what needs it. What nobody
// allows does not get in or out meanwhile, but for packets from the middle of a connection.
func TestMoveWithGroups(t *testing.T) {
	const opened, talks = "the peer opened it, the peer talks", "the peer opened it, the VM talks"
	for _, limited := range []bool{false, true} {
		for _, when := range []string{"during the help", "after the help", "before the move"} {
			t.Run(fmt.Sprintf("limited %v, a rule goes %s", limited, when), func(t *testing.T) {
				w := newWorld(t)
				x, y, z := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "two", "a2", 12, "h2"), w.boot("a", "one", "a3", 13, "h2")
				for _, g := range []*vm{x, y, z} {
					g.place()
					g.listen(80, 81, 6005)
				}
				on8080 := v1alpha1.PortRange{Protocol: "TCP", Port: 8080}
				vm := v1alpha1.GroupStateSpec{Ingress: rule("peer", "", on8080), LimitsEgress: limited}
				if limited {
					vm.Egress = rule("peer", "", on8080)
				}
				w.group("a", "vm", vm)
				w.group("a", "peer", v1alpha1.GroupStateSpec{Ingress: rule("vm", "", on8080)})
				x.joins("vm")
				y.joins("peer")
				w.apply()

				flows := map[string]*flow{}
				for family, a := range map[string][2]netip.Addr{"IPv4": {x.v4, y.v4}, "IPv6": {x.v6, y.v6}} {
					flows["the VM opened it, the VM talks, "+family] = x.talk(y, a[1], false)
					flows["the VM opened it, the peer talks, "+family] = x.talk(y, a[1], true)
					flows[opened+", "+family] = y.talk(x, a[0], false)
					flows[talks+", "+family] = y.talk(x, a[0], true)
				}
				for _, f := range flows {
					f.starts(t)
				}
				// alive says which of them go on. TCP tries again at growing intervals.
				alive := func() map[string]bool {
					var mu sync.Mutex
					var wg sync.WaitGroup
					since, got := time.Now(), map[string]bool{}
					for name, f := range flows {
						wg.Go(func() {
							time.Sleep(3 * time.Second)
							mu.Lock()
							defer mu.Unlock()
							got[name] = f.after(since) > 5
						})
					}
					wg.Wait()
					return got
				}
				allAlive := func(when string) {
					t.Helper()
					for name, on := range alive() {
						if !on {
							t.Errorf("%s: it hangs %s", name, when)
						}
					}
				}
				take := func() {
					vm.Ingress = nil
					w.group("a", "vm", vm)
				}
				if when == "before the move" {
					take()
					w.apply()
					time.Sleep(500 * time.Millisecond)
				}

				began := time.Now()
				x.moveTo("h2")
				w.apply()
				t.Logf("the move is in effect after %v", time.Since(began).Round(time.Millisecond))
				w.moved[x.attached] = ovnlocal.HelpGoesOn
				if when == "before the move" {
					// Known, and in the docs: such a connection may go on again, as nothing on the new host knows
					// that its rule went.
					for name, on := range alive() {
						t.Logf("%s: goes on: %v", name, on)
					}
					return
				}
				allAlive("after the move")

				closed := func() {
					t.Helper()
					z.sees(x)
					if limited {
						x.sees(z)
					} else {
						x.sees(z, everything...)
					}
					for _, a := range [][2]netip.Addr{{z.v4, x.v4}, {z.v6, x.v6}} {
						if back := z.send(a[0], a[1], 81, ack, syn); back&syn != 0 {
							t.Errorf("a SYN after an ACK gets in at %s", a[1])
						}
						if back := x.send(a[1], a[0], 81, ack, syn); limited && back&syn != 0 {
							t.Errorf("a SYN after an ACK gets out from %s", a[1])
						}
					}
				}
				middle := func(want bool) {
					t.Helper()
					for _, a := range [][2]netip.Addr{{z.v4, x.v4}, {z.v6, x.v6}} {
						if got := z.send(a[0], a[1], 82, ack)&rst != 0; got != want {
							t.Errorf("a packet from the middle of a connection gets in at %s: %v, not %v", a[1], got, want)
						}
					}
				}
				closed()
				middle(true)
				w.connect("h2") // a restart of the agent
				w.apply()
				middle(true)
				if when == "after the help" {
					w.moved[x.attached] = ovnlocal.HelpOver
					w.apply()
					allAlive("after the help")
					closed()
					middle(false)
				}
				take()
				w.apply("h2")
				middle(false)
				for name, on := range alive() {
					switch name {
					case opened + ", IPv4", opened + ", IPv6":
						if on {
							t.Errorf("%s: it goes on without its rule", name)
						}
					case talks + ", IPv4", talks + ", IPv6":
						t.Logf("%s: goes on without its rule: %v", name, on) // known, and in the docs
					default:
						if !on {
							t.Errorf("%s: it hangs, and nobody took its rule", name)
						}
					}
				}
			})
		}
	}
}
