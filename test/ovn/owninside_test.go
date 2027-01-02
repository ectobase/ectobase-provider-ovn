// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Who makes a Subnet chooses its range, and with IPv4 that may be the range of a pool too. So a VM can have the same address inside as outside. Nothing is
// translated then, and the kernel's entry does not say by itself which side is the VM.

// sameRange is a VPC with such a Subnet.
var sameRange = network{"v-same", "s-same", vpcNumber + 20, "192.0.2."} // as in pool4

// withSameRange has the host know that VPC.
func (w *edgeWorld) withSameRange(how v1alpha1.NATType) {
	w.t.Helper()
	s := sameRange.state()
	s.Spec.NAT = how
	w.create(s)
	w.edit(&v1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: w.host.name}}, func(o client.Object) {
		hs := o.(*v1alpha1.HostState)
		hs.Spec.VPCs = append(hs.Spec.VPCs, sameRange.vpc)
	})
}

type entry struct {
	kind  string // the protocol, and who began it
	left  int    // seconds
	whole string
}

var entryOf = regexp.MustCompile(`^(\w+) +\d+ (\d+) .*?src=(\S+) dst=(\S+) .* dst=(\S+) .*zone=(\d+) .*id=(\d+)`)

// entries are the connections of VPCs that go by a public address, by their id.
func entries(t *testing.T, a netip.Addr) map[string]entry {
	t.Helper()
	all := map[string]entry{}
	for l := range strings.Lines(on(t, "h1", "sh", "-c", "conntrack -L -o id 2>/dev/null")) {
		m := entryOf.FindStringSubmatch(l)
		if m == nil || m[4] != a.String() && m[5] != a.String() {
			continue
		}
		if zone, _ := strconv.Atoi(m[6]); zone < ovnlocal.FirstZone { // OVN's
			continue
		}
		who := "the VM"
		if m[4] == a.String() {
			who = "the outside"
		}
		left, _ := strconv.Atoi(m[2])
		all[m[7]] = entry{m[1] + " by " + who, left, strings.TrimSpace(l)}
	}
	return all
}

// zoneIn is that of the connections that go by a public address.
func zoneIn(t *testing.T, h string, a netip.Addr) int {
	t.Helper()
	for l := range strings.Lines(on(t, h, "sh", "-c", "conntrack -L -p udp 2>/dev/null")) {
		if m := regexp.MustCompile(`=` + regexp.QuoteMeta(a.String()) + ` .*zone=(\d+)`).FindStringSubmatch(l); m != nil {
			if zone, _ := strconv.Atoi(m[1]); zone >= ovnlocal.FirstZone {
				return zone
			}
		}
	}
	t.Fatalf("%s has no connection", a)
	return 0
}

func kinds(all map[string]entry) []string {
	of := map[string]bool{}
	for _, e := range all {
		of[e.kind] = true
	}
	return slices.Sorted(maps.Keys(of))
}

func TestOwnAddressIsThatOfTheVM(t *testing.T) {
	w := &ownWorld{edgeWorld: newEdgeWorld(t, false, natFlags(8, time.Second)...)}
	w.dump()
	w.withSameRange(v1alpha1.NATShared)
	w.x = w.host.guest(sameRange, "x", 50)
	z := w.host.guest(otherNetwork, "z", 13)
	if w.x.v4 != ownOfX.v4 {
		t.Fatalf("x has %s inside", w.x.v4)
	}
	open := []v1alpha1.GroupRule{{Prefix: "0.0.0.0/0"}, {Prefix: "::/0"}}
	w.allows(sameRange, open...)
	w.allows(otherNetwork, open...)
	for _, g := range []*vm{w.x, z} {
		w.joins(g, "open")
		serveIn(t, g.ns, callPort, " "+g.ns)
	}
	w.says(true)
	for _, g := range []*vm{w.e, w.x, z} {
		g.getsOut()
	}
	ofX := ownOfX.pieces("x", 7, v1alpha1.PieceOpen)
	w.has(slices.Concat(pieces(1024), ofX)...)
	w.gets(w.x, ownOfX)
	called, calls, others := w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false), w.pairs(w.e, own{public4, public6}, false)
	six := []string{"icmp by the VM", "icmp by the outside", "tcp by the VM", "tcp by the outside", "udp by the VM", "udp by the outside"}

	// From now on x opens connections all the time.
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		_ = in(w.x.ns, func() error {
			for {
				select {
				case <-stop:
					return nil
				case <-time.After(2 * time.Millisecond):
				}
				if c, err := net.ListenUDP("udp", nil); err == nil {
					_, _ = c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server4, 1003))
					_ = c.Close()
				}
			}
		})
	}()
	defer func() { close(stop); <-ended }()

	t.Run("the agent starts again", func(t *testing.T) {
		w.does("x has its address", w.x, ownOfX)
		before, since := entries(t, ownOfX.v4), time.Now()
		if got := kinds(before); !slices.Equal(got, six) {
			t.Errorf("there are only connections with %v", got)
		}
		w.host.kill()
		w.host.start()
		w.has(slices.Concat(pieces(1024, 2048), ofX)...) // and the VPC of f gets a block
		w.settled(w.host)
		after, took, gone, lost := entries(t, ownOfX.v4), int(time.Since(since).Seconds())+2, 0, entry{}
		for id, e := range before {
			if _, there := after[id]; !there && e.left > took {
				gone, lost = gone+1, e
			}
		}
		t.Logf("after %d s, %d of %d connections are there", took-2, len(before)-gone, len(before))
		if gone > 0 {
			t.Errorf("%d connections ended, such as %s", gone, lost.whole)
		}
		called.goOn("the agent started again")
		calls.goOn("the agent started again")
		others.goOn("the agent started again")
		w.f.leavesBy(2048)
		w.does("the agent started again", w.x, ownOfX)
	})

	t.Run("its address is taken", func(t *testing.T) {
		if got := kinds(entries(t, ownOfX.v4)); !slices.Equal(got, six) {
			t.Errorf("there are only connections with %v", got)
		}
		closing := ownOfX.pieces("x", 7, v1alpha1.PieceClosing)
		w.has(slices.Concat(pieces(1024, 2048), closing)...)
		w.closed("it is taken", closing...)
		w.out.forget()
		if left := entries(t, ownOfX.v4); len(left) > 0 {
			t.Errorf("the host says that it is closed, and has %d connections with %v", len(left), kinds(left))
		}
		called.ended("the address is taken")
		calls.ended("the address is taken")
		others.goOn("the address of another VM is taken")
	})

	t.Run("another VM of this host gets it", func(t *testing.T) {
		w.has(slices.Concat(pieces(1024, 2048), ownOfX.pieces("z", 9, v1alpha1.PieceOpen))...)
		w.gets(z, ownOfX)
		w.does("z has it", z, ownOfX)
		called.ended("another VM has the address")
		calls.ended("another VM has the address")
		// All the time x went on, and what it sends leaves with an address of the host.
		if seen := w.out.seen(func(p packet) bool { return p.from.Addr() == ownOfX.v4 && p.to == netip.AddrPortFrom(server4, 1003) }); len(seen) > 0 {
			t.Errorf("%d packets of x leave with the address that is z's now", len(seen))
		}
		if seen := w.out.seen(func(p packet) bool {
			return p.from.Addr() == publicOf("h1", true) && p.to == netip.AddrPortFrom(server4, 1003)
		}); len(seen) == 0 {
			t.Error("x sends nothing")
		}
	})
}

// The same with an address that several VMs share: the VM has only a block of it.
func TestSharedAddressIsThatOfTheVM(t *testing.T) {
	w := newEdgeWorld(t, false)
	w.dump()
	w.withSameRange(v1alpha1.NATDedicated)
	g := w.host.guest(sameRange, "s", 77)
	block := func(first int32, state v1alpha1.PieceState) v1alpha1.HostPiece {
		return v1alpha1.HostPiece{Address: g.v4.String(), First: first, Ports: 64, Giving: int64(first), Endpoint: "s", State: state}
	}
	has := func(all ...v1alpha1.HostPiece) { w.has(slices.Concat(pieces(1024, 2048), all)...) }
	asks := func(what string, first uint16) {
		t.Helper()
		who := g.asks(server4)
		if a, err := netip.ParseAddrPort(who); err != nil || a.Addr() != g.v4 || a.Port() < first || a.Port() > first+63 {
			t.Errorf("%s: it asks as %s, and not from the block %d", what, who, first)
		}
		if !g.pings(server4) {
			t.Errorf("%s: it gets no answer to a ping", what)
		}
	}
	has(block(3072, v1alpha1.PieceOpen))
	w.says(true)
	w.e.getsOut()
	eventually(t, "s gets out", func() error {
		if g.asks(server4) == "nobody" {
			return errors.New("not yet")
		}
		return nil
	})
	asks("it has a block", 3072)

	all, _ := g.opensMany(server4, 40)
	needs := []v1alpha1.PortsNeed{{Endpoint: "s", Family: "IPv4", Has: 64}}
	needed := func(what string) {
		t.Helper()
		eventually(t, what+": the host says that it needs more", func() error {
			if got := w.hostPorts().Needs; !slices.Equal(got, needs) {
				return fmt.Errorf("it says %+v", got)
			}
			return nil
		})
	}
	goOn := func(what string) {
		t.Helper()
		for _, c := range all {
			if who, err := says(c); err != nil || !strings.HasPrefix(who, g.v4.String()+":") {
				t.Errorf("%s: a connection is that of %q: %v", what, who, err)
			}
		}
	}
	needed("40 of 64 ports")
	w.host.kill()
	w.host.start()
	w.settled(w.host)
	goOn("the agent started again")
	needed("the agent started again")

	has(block(3072, v1alpha1.PieceResting), block(4096, v1alpha1.PieceOpen))
	w.settled(w.host)
	goOn("the block rests")
	w.closed("it is in use")
	asks("the block rests", 4096)

	has(block(3072, v1alpha1.PieceClosing), block(4096, v1alpha1.PieceOpen))
	w.closed("it is taken", block(3072, v1alpha1.PieceClosing))
	for _, c := range all[:5] {
		if who, err := says(c); err == nil {
			t.Errorf("the block is closed, and the connection of %s goes on", who)
		}
	}
	for _, e := range entries(t, g.v4) {
		if regexp.MustCompile(`dst=` + regexp.QuoteMeta(g.v4.String()) + ` sport=\d+ dport=3(0[789]|1[0-3])\d`).MatchString(e.whole) {
			t.Errorf("the block is closed, and the kernel has %s", e.whole)
		}
	}
	asks("the other block", 4096)

	// Even a connection that the agent missed leaves by no port that is closed, and neither does an error about it. By one that is open both do.
	for i, c := range []struct {
		first uint16
		whose string
		want  bool
	}{{4096, "its own", true}, {3072, "nobody's", false}, {3072, "another VPC's", false}} {
		if c.whose == "another VPC's" {
			given := block(3072, v1alpha1.PieceOpen)
			given.Endpoint, given.Giving = "e", 5000
			has(given, block(4096, v1alpha1.PieceOpen))
			w.settled(w.host)
		}
		from, to := netip.AddrPortFrom(g.v4, c.first+5+uint16(i)), netip.AddrPortFrom(server4, 1000+c.first) //nolint:gosec // up to 2
		on(t, "h1", "conntrack", "-I", "-w", fmt.Sprint(zoneIn(t, "h1", g.v4)), "-p", "udp", "-s", from.Addr().String(), "-d", to.Addr().String(), "--sport", fmt.Sprint(from.Port()), "--dport", fmt.Sprint(to.Port()),
			"-r", to.Addr().String(), "-q", from.Addr().String(), "--reply-port-src", fmt.Sprint(to.Port()), "--reply-port-dst", fmt.Sprint(from.Port()), "-t", "60", "-u", "SEEN_REPLY", "-m", fmt.Sprint(1<<20|uint32(c.first/64)|uint32(c.first/64)<<10))
		w.out.forget()
		nobody := append([]byte{3, 3, 0, 0, 0, 0, 0, 0}, datagram(to, from, nil)...)
		binary.BigEndian.PutUint16(nobody[2:], checksum(nobody))
		for range 5 {
			for _, p := range [][]byte{datagram(from, to, []byte("missed")), packetOf(from.Addr(), to.Addr(), unix.IPPROTO_ICMP, nobody, 0, 0)} {
				sendFrame(t, g.ns, "eth0", dataplane.MAC(sameRange.number+1, dataplane.RouterPort), p)
			}
		}
		time.Sleep(500 * time.Millisecond)
		packets := w.out.seen(func(p packet) bool { return p.from == from && p.to == to })
		errs := w.out.seen(func(p packet) bool {
			return p.protocol == unix.IPPROTO_ICMP && p.answer && p.from.Addr() == from.Addr() && p.to.Addr() == to.Addr()
		})
		if len(packets) > 0 != c.want || len(errs) > 0 != c.want {
			t.Errorf("the agent missed a connection of the block %d, which is %s now: %d packets of it leave, and %d errors about it", c.first, c.whose, len(packets), len(errs))
		}
	}
	has(block(4096, v1alpha1.PieceOpen))
	w.settled(w.host)
	w.e.leavesBy(1024)
	w.f.leavesBy(2048)
}
