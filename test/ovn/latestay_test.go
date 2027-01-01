// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// As TestLateAnswer, but other VMs stay on the host, one of the same VPC and one of another, as is usual. So the bridge stays, and what the old VM had open has to be ended
// one by one. The new VM gets its ports, and maybe its address too, and asks the same service, once from the same port as the old one. Nobody may get what is for the old
// one, not even as a packet that no program waits for. And the new VM gets the answer that is for itself.
func TestLateAnswerWhileOthersStay(t *testing.T) {
	type place struct {
		out              *outside
		host             *agent
		old, same, other *vm
		ends             func()          // the old one goes, and has no ports any more
		gives            func(young *vm) // the new one gets them
	}
	byHost := func(t *testing.T) *place {
		w := newOutside(t)
		a := newProvider(t, natFlags(3, 12*time.Second)...).agents["h1"]
		return &place{out: w, host: a, same: a.guest(theNetwork, "same", 12), other: a.guest(otherNetwork, "other", 12), old: a.guest(theNetwork, "old", 11),
			ends: func() { a.end("old") },
			gives: func(young *vm) { // by itself, after the wait
				a.says("that young has no block", func(hs v1alpha1.HostState) bool { return lacks(hs, young.attached) == string(v1alpha1.WayOutNoBlock) })
			}}
	}
	byShared := func(t *testing.T) *place {
		w := newEdgeWorld(t, false)
		w.dump()
		w.says(true)
		w.way(otherNetwork, v1alpha1.NATDedicated)
		of := func(first int32, giving int64, who string) []v1alpha1.HostPiece {
			all := pieces(first)
			for i := range all {
				all[i].Giving, all[i].Endpoint = giving, types.UID(who)
			}
			return all
		}
		stay := slices.Concat(pieces(2048), of(3072, 3072, "other"))
		w.has(slices.Concat(pieces(1024), stay)...)
		return &place{out: w.out, host: w.host, old: w.e, same: w.f, other: w.host.guest(otherNetwork, "other", 12),
			ends: func() {
				w.host.end("e")
				w.has(slices.Concat(changed(pieces(1024), v1alpha1.PieceClosing, 1024), stay)...)
				w.closed("those of the old one", pieces(1024)...)
				w.has(stay...)
				w.closed("nothing is closed")
			},
			gives: func(young *vm) { w.has(slices.Concat(of(1024, 4096, young.attached), stay)...) }}
	}
	for way, begin := range map[string]func(*testing.T) *place{"by the host": byHost, "by a shared address": byShared} {
		for _, c := range []struct {
			name   string
			in     network
			number int32
		}{
			{"another VPC with the same address", otherNetwork, 11},
			{"the same VPC", theNetwork, 13},
			{"the same VPC with the same address", theNetwork, 11},
		} {
			t.Run(way+", "+c.name, func(t *testing.T) {
				p := begin(t)
				// An entry of UDP lives for 30 seconds, and one of TCP for days. Here it is there as long as nobody ends it.
				run(t, "lab", "on", "h1", "sysctl", "-qw", "net.netfilter.nf_conntrack_udp_timeout=600", "net.netfilter.nf_conntrack_udp_timeout_stream=600")
				t.Cleanup(func() {
					output("lab", "on", "h1", "sysctl", "-qw", "net.netfilter.nf_conntrack_udp_timeout=30", "net.netfilter.nf_conntrack_udp_timeout_stream=120")
				})
				// All may come in, so that no group hides what should not have come as far as that.
				w := &ownWorld{edgeWorld: &edgeWorld{provider: p.host.p, t: t}}
				for _, n := range []network{theNetwork, otherNetwork} {
					w.allows(n, v1alpha1.GroupRule{Prefix: "0.0.0.0/0"}, v1alpha1.GroupRule{Prefix: "::/0"})
				}
				for _, g := range []*vm{p.old, p.same, p.other} {
					w.joins(g, "open")
					g.getsOut()
				}
				type question struct {
					*late
					by   netip.AddrPort // as the wire has it
					port int            // in the VM
				}
				var all []question
				for _, s := range []*late{p.out.late(server4), p.out.late(server6)} {
					u := p.old.socket(":0")
					_, err := u.WriteToUDPAddrPort([]byte("question"), s.at)
					must(t, err)
					_ = s.c.SetReadDeadline(time.Now().Add(5 * time.Second))
					_, by, err := s.c.ReadFromUDPAddrPort(make([]byte, 100))
					must(t, err)
					all = append(all, question{s, netip.AddrPortFrom(by.Addr().Unmap(), by.Port()), u.LocalAddr().(*net.UDPAddr).Port})
				}
				const old = "for the old one"
				// late lets the answers come, and says who got one.
				late := func(among ...*vm) (got []string) {
					t.Helper()
					var counts []func() (int, int)
					for _, g := range among {
						counts = append(counts, sniff(t, g.ns, "eth0", old))
					}
					for _, q := range all {
						_, err := q.c.WriteToUDPAddrPort([]byte(old), q.by)
						must(t, err)
					}
					for i, count := range counts {
						if n, _ := count(); n > 0 {
							got = append(got, fmt.Sprintf("%s: %d", among[i].name, n))
						}
					}
					return got
				}
				if got := late(p.old, p.same, p.other); !slices.Equal(got, []string{p.old.name + ": 2"}) {
					t.Fatalf("while the old one is there, the answers go to %v", got)
				}

				p.ends()
				young := p.host.guest(c.in, "young", c.number)
				w.joins(young, "open")
				w.settled(p.host)
				if got := late(young, p.same, p.other); len(got) > 0 {
					t.Errorf("before anybody has the ports again, late answers get to %v", got)
				}
				p.gives(young)
				young.getsOut()
				if got := late(young, p.same, p.other); len(got) > 0 {
					t.Errorf("once another VM has the ports, late answers get to %v", got)
				}

				for _, q := range all {
					p.out.forget()
					sockets := []*net.UDPConn{young.socket(fmt.Sprintf(":%d", q.port))}
					for len(sockets) < 64 { // one for each port
						sockets = append(sockets, young.socket(":0"))
					}
					for _, u := range sockets {
						_, err := u.WriteToUDPAddrPort([]byte("question"), q.at)
						must(t, err)
					}
					if same := p.out.seen(func(x packet) bool { return x.to == q.at && x.from == q.by }); len(same) != 1 {
						t.Errorf("the new VM asks %s by all its ports, and %d questions come from %s", q.at, len(same), q.by)
						continue
					}
					_, err := q.c.WriteToUDPAddrPort([]byte("for the new one"), q.by)
					must(t, err)
					time.Sleep(200 * time.Millisecond)
					got := 0
					for _, u := range sockets {
						b := make([]byte, 100)
						_ = u.SetReadDeadline(time.Now().Add(time.Millisecond))
						if n, _, err := u.ReadFromUDPAddrPort(b); err == nil && string(b[:n]) == "for the new one" {
							got++
						}
					}
					if got != 1 {
						t.Errorf("the answer of %s by %s, which is for the new VM, comes %d times", q.at, q.by, got)
					}
				}
			})
		}
	}
}
