// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// Public addresses of a VM's own, with the real agents of hosts and of a forwarder. The test is the controller, and writes HostPorts. The VMs e and x have the
// same private addresses: e is in a VPC with a NATGateway, and x in an isolated one.

// theirs are the own addresses of two VMs.
var ownOfE, ownOfX = own{netip.MustParseAddr("192.0.2.60"), netip.MustParseAddr("2001:db8:7::60")}, own{netip.MustParseAddr("192.0.2.50"), netip.MustParseAddr("2001:db8:7::50")}

type own struct{ v4, v6 netip.Addr }

func (o own) of(v4 bool) netip.Addr {
	if v4 {
		return o.v4
	}
	return o.v6
}

// pieces are both addresses, for the interface of a VM.
func (o own) pieces(endpoint string, giving int64, state v1alpha1.PieceState) (all []v1alpha1.HostPiece) {
	for _, a := range []netip.Addr{o.v4, o.v6} {
		all = append(all, v1alpha1.HostPiece{Address: a.String(), Ports: dataplane.AllPorts, Giving: giving, Endpoint: types.UID(endpoint), State: state})
	}
	return all
}

type ownWorld struct {
	*edgeWorld
	x *vm
}

// callPort is where the VMs answer with who asked, and their name.
const callPort = 8

func newOwnWorld(t *testing.T, both bool) *ownWorld {
	w := &ownWorld{edgeWorld: newEdgeWorld(t, both)}
	w.dump()
	w.way(otherNetwork, "")
	w.x = w.host.guest(otherNetwork, "x", 11)
	for _, n := range []network{theNetwork, otherNetwork} {
		w.allows(n, v1alpha1.GroupRule{Prefix: "0.0.0.0/0"}, v1alpha1.GroupRule{Prefix: "::/0"})
	}
	for _, g := range []*vm{w.e, w.x} {
		w.joins(g, "open")
		serveIn(t, g.ns, callPort, " "+g.ns)
	}
	w.says(true)
	w.e.getsOut()
	w.settled(w.host)
	return w
}

// allows says what may come in to the members of the group open of a VPC.
func (w *ownWorld) allows(n network, rules ...v1alpha1.GroupRule) {
	w.t.Helper()
	g := &v1alpha1.GroupState{ObjectMeta: metav1.ObjectMeta{Name: dataplane.GroupStateName(n.vpc, "open")}, Spec: v1alpha1.GroupStateSpec{VPC: n.vpc, Group: "open", Ingress: rules}}
	if err := w.client.Create(w.t.Context(), g); err == nil {
		return
	}
	w.edit(g, func(client.Object) { g.Spec.Ingress = rules })
}

func (w *ownWorld) joins(g *vm, groups ...string) {
	w.t.Helper()
	e := &v1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: g.name}}
	w.edit(e, func(client.Object) { e.Spec.Groups = groups })
}

// callsOwn has the outside open a connection to a port at a public address, and returns it with the answer to the first question.
func callsOwn(t *testing.T, network string, from netip.Addr, to netip.AddrPort) (c net.Conn, answer string, err error) {
	t.Helper()
	return callsOwnFor(t, time.Second, network, from, to)
}

// callsOwnFor is callsOwn that waits so long for the connection.
func callsOwnFor(t *testing.T, patience time.Duration, network string, from netip.Addr, to netip.AddrPort) (c net.Conn, answer string, err error) {
	t.Helper()
	_ = in(outNS, func() error {
		d := net.Dialer{Timeout: patience}
		if d.LocalAddr = net.Addr(net.TCPAddrFromAddrPort(netip.AddrPortFrom(from, 0))); network == "udp" {
			d.LocalAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(from, 0))
		}
		c, err = d.DialContext(t.Context(), network, to.String())
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	t.Cleanup(func() { _ = c.Close() })
	answer, err = says(c)
	return c, answer, err
}

// does checks all that a VM may do with its own address: both ways, and each port as it is.
func (w *ownWorld) does(what string, g *vm, o own) {
	t := w.t
	t.Helper()
	for _, to := range []netip.Addr{server4, other4, server6, other6} {
		mine := o.of(to.Is4())
		u := g.socket(":0")
		want := netip.AddrPortFrom(mine, u.LocalAddr().(*net.UDPAddr).AddrPort().Port()).String()
		_, _ = u.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, 7))
		_ = u.SetReadDeadline(time.Now().Add(time.Second))
		b := make([]byte, 100)
		if n, err := u.Read(b); err != nil || string(b[:n]) != want {
			t.Errorf("%s: %s asks %s as %q, not %s: %v", what, g.ns, to, b[:n], want, err)
		}
		_ = u.Close()
		if c, err := g.tcp(to); err != nil {
			t.Errorf("%s: %s calls %s: %v", what, g.ns, to, err)
		} else {
			want = netip.AddrPortFrom(mine, c.LocalAddr().(*net.TCPAddr).AddrPort().Port()).String()
			if who, err := says(c); err != nil || who != want {
				t.Errorf("%s: %s calls %s as %q, not %s: %v", what, g.ns, to, who, want, err)
			}
			_ = c.Close()
		}
		if !g.pings(to) {
			t.Errorf("%s: %s gets no answer to a ping from %s", what, g.ns, to)
		}
		// And the other way. The VM sees who it really is.
		for _, network := range []string{"udp", "tcp"} {
			c, who, err := callsOwn(t, network, to, netip.AddrPortFrom(mine, callPort))
			if err != nil {
				t.Errorf("%s: %s calls %s with %s: %v", what, to, mine, network, err)
				continue
			}
			if want := c.LocalAddr().String() + " " + g.ns; who != want {
				t.Errorf("%s: %s calls %s with %s, and hears %q, not %q", what, to, mine, network, who, want)
			}
			_ = c.Close()
		}
		if out, err := pingFrom(outNS, to, mine, 77); err != nil || !strings.Contains(out, " 0% packet loss") {
			t.Errorf("%s: %s pings %s: %s", what, to, mine, out)
		}
	}
}

// closedTo checks that nobody outside gets anything by an address.
func (w *ownWorld) closedTo(what string, o own) {
	t := w.t
	t.Helper()
	for _, from := range []netip.Addr{server4, other6} {
		for _, network := range []string{"udp", "tcp"} {
			if _, who, err := callsOwn(t, network, from, netip.AddrPortFrom(o.of(from.Is4()), callPort)); err == nil {
				t.Errorf("%s: %s calls %s with %s, and hears %q", what, from, o.of(from.Is4()), network, who)
			}
		}
	}
}

// gets waits until a VM can be called by its own addresses, and until the host and the forwarder know all.
func (w *ownWorld) gets(g *vm, o own) {
	w.t.Helper()
	eventually(w.t, g.ns+" has its address", func() error {
		for _, from := range []netip.Addr{server4, server6} {
			if _, who, err := callsOwn(w.t, "udp", from, netip.AddrPortFrom(o.of(from.Is4()), callPort)); err != nil || !strings.HasSuffix(who, " "+g.ns) {
				return fmt.Errorf("%s hears %q: %w", from, who, err)
			}
		}
		return nil
	})
	w.settled(w.host)
}

// comesToNobody sends packets for these addresses to the host, as a forwarder with an old table would, and as one that is wrong: all that begins
// something, and no VM and nobody else gets any, or answers.
func (w *ownWorld) comesToNobody(what string, all ...netip.Addr) {
	t := w.t
	t.Helper()
	const body = "for nobody"
	wired, sniffers := sniff(t, "h1", wire, body), map[string]func() (int, int){}
	for _, g := range []*vm{w.e, w.f, w.x} {
		sniffers[g.ns] = sniff(t, g.ns, "eth0", body)
	}
	defer wrongTable(t, "h2")()
	n := 0
	for _, a := range all {
		from := server4
		if a.Is6() {
			from = server6
		}
		packets := [][]byte{packetOf(from, a, unix.IPPROTO_GRE, append([]byte{0, 0, 8, 0}, body...), 0, 0)}
		for _, port := range []uint16{callPort, 1030, 6081} {
			packets = append(packets, datagram(netip.AddrPortFrom(from, strangerPort), netip.AddrPortFrom(a, port), []byte(body)))
		}
		for _, flags := range []byte{syn, ack, syn | ack} {
			packets = append(packets, packetOf(from, a, unix.IPPROTO_TCP, tcpTo1030(from, a, flags, body), 0, 0))
		}
		for _, p := range packets {
			sendFrame(t, "h2", "edge0", dataplane.PublicMAC(w.number), p)
			n++
		}
	}
	if came, went := wired(); came < n || went > 0 {
		t.Errorf("%s: of %d packets %d came to the host, and it answers %d", what, n, came, went)
	}
	for name, got := range sniffers {
		if come, _ := got(); come > 0 {
			t.Errorf("%s: %s gets %d packets for %v", what, name, come, all)
		}
	}
}

// pairs are open connections between a VM and the outside, for both families.
type pairs struct {
	w   *ownWorld
	all []pair
}

type pair struct {
	vm, out net.Conn
	name    string
}

// connected is a TCP connection from one network namespace to another, with both of its ends.
func connected(t *testing.T, ns string, from netip.AddrPort, server string, to netip.AddrPort) (c, s net.Conn) {
	t.Helper()
	var l net.Listener
	// Without the questions of Go whether the other side is there, an idle connection is idle.
	must(t, in(server, func() (err error) {
		l, err = (&net.ListenConfig{KeepAlive: -1}).Listen(t.Context(), "tcp", fmt.Sprintf(":%d", to.Port()))
		return err
	}))
	defer func() { _ = l.Close() }()
	must(t, in(ns, func() (err error) {
		d := net.Dialer{Timeout: 3 * time.Second, KeepAlive: -1}
		if from.Addr().IsValid() {
			d.LocalAddr = net.TCPAddrFromAddrPort(from)
		}
		c, err = d.DialContext(t.Context(), "tcp", to.String())
		return err
	}))
	_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
	s, err := l.Accept()
	must(t, err)
	t.Cleanup(func() { _, _ = c.Close(), s.Close() })
	return c, s
}

// pairs opens some: arrives says that the outside calls.
func (w *ownWorld) pairs(g *vm, o own, arrives bool) *pairs {
	w.t.Helper()
	p := &pairs{w: w}
	for _, a := range []netip.Addr{server4, server6, other4, other6} {
		for range 2 {
			var c pair
			if arrives {
				c.out, c.vm = connected(w.t, outNS, netip.AddrPortFrom(a, 0), g.ns, netip.AddrPortFrom(o.of(a.Is4()), 91))
				c.name = fmt.Sprintf("%s to %s", c.out.LocalAddr(), g.ns)
			} else {
				c.vm, c.out = connected(w.t, g.ns, netip.AddrPort{}, outNS, netip.AddrPortFrom(a, 91))
				c.name = fmt.Sprintf("%s, which is %s, to %s", g.ns, c.out.RemoteAddr(), a)
				if got := c.out.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap(); got != o.of(a.Is4()) {
					w.t.Errorf("%s calls %s as %s", g.ns, a, got)
				}
			}
			p.all = append(p.all, c)
		}
	}
	p.goOn("just now")
	return p
}

// hears says whether a line gets from one end to the other.
func hears(from, to net.Conn, limit time.Duration) error {
	_ = to.SetReadDeadline(time.Now().Add(limit))
	if _, err := from.Write([]byte("a line")); err != nil {
		return err
	}
	_, err := io.ReadFull(to, make([]byte, len("a line")))
	return err
}

// goOn checks both directions of each. In one half of them the VM speaks first, and in the other the outside does. It returns how long the slowest of each half
// took until both had heard the other.
func (p *pairs) goOn(what string) (vm, out time.Duration) {
	p.w.t.Helper()
	began, took := time.Now(), make([]time.Duration, len(p.all))
	var all sync.WaitGroup
	for i, c := range p.all {
		all.Go(func() {
			first, second := c.vm, c.out
			if i%2 == 1 {
				first, second = c.out, c.vm
			}
			if err := errors.Join(hears(first, second, 15*time.Second), hears(second, first, 15*time.Second)); err != nil {
				p.w.t.Errorf("%s: %s: %v", what, c.name, err)
			}
			took[i] = time.Since(began)
		})
	}
	all.Wait()
	for i, d := range took {
		if i%2 == 0 {
			vm = max(vm, d)
		} else {
			out = max(out, d)
		}
	}
	return vm.Round(time.Millisecond), out.Round(time.Millisecond)
}

// ended checks that nothing gets through any more.
func (p *pairs) ended(what string) {
	p.w.t.Helper()
	for i, c := range p.all {
		first, second := c.vm, c.out
		if i%2 == 1 {
			first, second = c.out, c.vm
		}
		if hears(first, second, 300*time.Millisecond) == nil {
			p.w.t.Errorf("%s, and it goes on: %s", what, c.name)
		}
	}
}

// forgets ends an attachment whose interface went to another host.
func (a *agent) forgets(id string) {
	a.p.t.Helper()
	a.order(id)
	a.says("that "+id+" is closed", closed(id))
	a.order()
	a.detach(id)
}

// comesTo prepares a live move to another host: the attachment is there, and the VM is not. switches moves it, as core and the provider do: its device goes
// there, and then its place. fails takes the attachment away again.
func (g *vm) comesTo(a *agent, name, id string, number int32) (switches, fails func()) {
	p, t := a.p, a.p.t
	t.Helper()
	p.of[id] = p.of[name]
	var tap string
	eventually(t, "attach "+id, func() error {
		got, err := a.tryAttachAs(id, name, number, corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET)
		tap = got.GetDevice().GetTap().GetName()
		return err
	})
	return func() {
			outer := openTap(t, a.host, tap)
			run(t, "ip", "-n", a.host, "link", "set", tap, "up")
			old := g.outer.Swap(outer)
			_ = old.Close()
			go pass(outer, func() *os.File { return g.inner })
			e := &v1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: name}}
			p.edit(e, func(client.Object) { e.Spec.Place = &v1alpha1.Place{Host: a.name, Attachment: id} })
			g.host, g.tap, g.attached = a.host, tap, id
		}, func() {
			a.detach(id)
		}
}

func TestOwnAddress(t *testing.T) {
	w := newOwnWorld(t, false)
	w.e.leavesBy(1024)
	w.closedTo("nobody has an address", ownOfX)
	w.comesToNobody("nobody has an address", ownOfX.v4, ownOfX.v6)

	ofX, ofE := ownOfX.pieces("x", 7, v1alpha1.PieceOpen), ownOfE.pieces("e", 8, v1alpha1.PieceOpen)
	w.has(slices.Concat(pieces(1024), ofX)...)
	w.gets(w.x, ownOfX)
	w.does("x has one", w.x, ownOfX)
	w.e.leavesBy(1024)
	w.closedTo("e has none yet", ownOfE)
	w.comesToNobody("x has one", ownOfE.v4, ownOfE.v6, public4, public6, w.x.v4, w.x.v6)

	t.Run("added while the VM runs", func(t *testing.T) {
		before := w.pairs(w.e, own{public4, public6}, false)
		w.has(slices.Concat(pieces(1024), ofX, ofE)...)
		w.gets(w.e, ownOfE)
		before.goOn("e has an address now")
		w.does("both have one", w.x, ownOfX)
		w.does("both have one", w.e, ownOfE)
		w.comesToNobody("both have one", public4, public6, w.x.v4, w.x.v6)
		before.goOn("after new ones")
	})

	t.Run("sizes", func(t *testing.T) {
		far4, far6 := w.out.farAt("1280", "198.18.9.", "2001:db8:9::")
		for _, g := range []*vm{w.e, w.x} {
			o := map[*vm]own{w.e: ownOfE, w.x: ownOfX}[g]
			for _, to := range []netip.Addr{server4, server6} { // in fragments
				for _, c := range [][]string{{g.ns, to.String()}, {outNS, o.of(to.Is4()).String()}} {
					ping := func(n string) string {
						return output("ip", "netns", "exec", c[0], "ping", "-c"+n, "-i0.1", "-W1", "-s", "4000", c[1])
					}
					ping("1") // the first one may have to learn the MTU
					if out := ping("3"); !strings.Contains(out, " 0% packet loss") {
						t.Errorf("4000 bytes from %s to %s: %s", c[0], c[1], out)
					}
				}
				if !w.out.learns(g, to, 1480) {
					t.Errorf("%s sends more to %s than the VPC takes, and does not learn it", to, g.ns)
				}
			}
			for _, to := range []netip.Addr{far4, far6} {
				if out := output("ip", "netns", "exec", g.ns, "ping", "-n", "-M", "do", "-c3", "-i0.2", "-W1", "-s", "1350", to.String()); !strings.Contains(out, "1280") {
					t.Errorf("on the way from %s is a link of 1280, and it does not learn it: %s", g.ns, out)
				}
				// Somebody behind that link asks, and the answer of the VM is too large.
				c, s := connected(t, "far", netip.AddrPortFrom(to, 0), g.ns, netip.AddrPortFrom(o.of(to.Is4()), 90))
				go func() { _, _ = s.Write(make([]byte, 300_000)) }()
				_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
				if n, err := io.ReadFull(c, make([]byte, 300_000)); err != nil {
					t.Errorf("%s gets %d bytes of 300000 from %s: %v", to, n, g.ns, err)
				}
			}
		}
		// The VPC is smaller than what the forwarder sends, so the host has to say it.
		w.edit(&v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(otherNetwork.vpc)}}, func(o client.Object) { o.(*v1alpha1.VPCState).Spec.MTU = 1300 })
		w.settled(w.host)
		defer noWayOut(t)()
		for _, to := range []netip.Addr{other4, other6} {
			if !w.out.learns(w.x, to, 1380) {
				t.Errorf("%s sends more than the VPC takes, and does not learn it", to)
			}
		}
		w.edit(&v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(otherNetwork.vpc)}}, func(o client.Object) { o.(*v1alpha1.VPCState).Spec.MTU = 1400 })
		w.settled(w.host)
	})

	t.Run("errors", func(t *testing.T) {
		for _, a := range []netip.Addr{server4, server6} {
			w.out.hearsOfNobody(t, w.x, a)
			for _, c := range []struct {
				ns   string
				to   netip.Addr
				hops string // to the forwarder, behind the router of the VPC. The host counts none.
			}{{w.x.ns, a, "2"}, {outNS, ownOfX.of(a.Is4()), "1"}} {
				u := from(t, c.ns, netip.AddrPort{}, netip.AddrPortFrom(c.to, 9)) // nobody is there
				_, _ = u.Write([]byte("?"))
				_ = u.SetReadDeadline(time.Now().Add(2 * time.Second))
				if _, err := u.Read(make([]byte, 10)); !errors.Is(err, syscall.ECONNREFUSED) {
					t.Errorf("nobody is at port 9 of %s, and %s hears %v", c.to, c.ns, err)
				}
				if out := output("ip", "netns", "exec", c.ns, "ping", "-n", "-c2", "-i0.2", "-W1", "-t", c.hops, c.to.String()); !strings.Contains(out, "exceeded") {
					t.Errorf("with few hops from %s to %s: %s", c.ns, c.to, out)
				}
			}
		}
	})

	t.Run("two VMs by their own addresses", func(t *testing.T) {
		for _, v4 := range []bool{true, false} {
			for _, c := range []struct {
				g      *vm
				mine   own
				to     own
				answer string
			}{{w.x, ownOfX, ownOfE, w.e.ns}, {w.e, ownOfE, ownOfX, w.x.ns}, {w.x, ownOfX, ownOfX, w.x.ns}} {
				u := from(t, c.g.ns, netip.AddrPort{}, netip.AddrPortFrom(c.to.of(v4), callPort))
				want := netip.AddrPortFrom(c.mine.of(v4), u.LocalAddr().(*net.UDPAddr).AddrPort().Port()).String() + " " + c.answer
				if got, err := says(u); err != nil || got != want {
					t.Errorf("%s asks %s, and hears %q, not %q: %v", c.g.ns, c.to.of(v4), got, want, err)
				}
			}
		}
	})

	t.Run("the group of the VM", func(t *testing.T) {
		const body = "not for this port"
		come := sniff(t, w.x.ns, "eth0", body)
		others := sniff(t, w.e.ns, "eth0", body)
		send := func(port uint16) {
			for _, a := range []netip.Addr{server4, server6} {
				u := from(t, outNS, netip.AddrPortFrom(a, 0), netip.AddrPortFrom(ownOfX.of(a.Is4()), port))
				_, _ = u.Write([]byte(body))
			}
		}
		send(81)
		if n, _ := come(); n != 2 {
			t.Errorf("the group allows all, and the VM gets %d packets, not 2", n)
		}
		send(6081) // a tunnel of the VM is its own
		if n, _ := come(); n != 2 {
			t.Errorf("the group allows all, and the VM gets %d packets for a tunnel, not 2", n)
		}
		only := []v1alpha1.PortRange{{Protocol: "UDP", Port: callPort}}
		old := w.pairs(w.x, ownOfX, true)
		w.allows(otherNetwork, v1alpha1.GroupRule{Prefix: server4.String() + "/32", Ports: only}, v1alpha1.GroupRule{Prefix: server6.String() + "/128", Ports: only})
		w.settled(w.host)
		send(81)
		for _, c := range []struct {
			network string
			from    netip.Addr
			want    bool
		}{{"udp", server4, true}, {"udp", server6, true}, {"udp", other4, false}, {"udp", other6, false}, {"tcp", server4, false}, {"tcp", server6, false}} {
			_, who, err := callsOwn(t, c.network, c.from, netip.AddrPortFrom(ownOfX.of(c.from.Is4()), callPort))
			if (err == nil) != c.want {
				t.Errorf("%s calls with %s, and hears %q, %v", c.from, c.network, who, err)
			}
		}
		if out, err := pingFrom(outNS, server4, ownOfX.v4, 78); err == nil {
			t.Errorf("the group does not allow a ping: %s", out)
		}
		for _, c := range old.all { // what the VM says may still leave
			if hears(c.out, c.vm, 300*time.Millisecond) == nil {
				t.Errorf("the group allows it no more, and it goes on: %s", c.name)
			}
		}
		w.joins(w.x) // without a group, only the VPC may
		w.settled(w.host)
		send(callPort)
		if n, _ := come(); n > 0 {
			t.Errorf("no group allows it, and the VM gets %d packets", n)
		}
		if n, _ := others(); n > 0 {
			t.Errorf("another VM gets %d packets", n)
		}
		if who := w.x.asks(server4); !strings.HasPrefix(who, ownOfX.v4.String()+":") {
			t.Errorf("without a group it asks as %q", who)
		}
		w.allows(otherNetwork, v1alpha1.GroupRule{Prefix: "0.0.0.0/0"}, v1alpha1.GroupRule{Prefix: "::/0"})
		w.joins(w.x, "open")
		w.settled(w.host)
		w.does("with the group again", w.x, ownOfX)
	})

	t.Run("a packet in the middle", func(t *testing.T) {
		// The host does not know these connections. With an own address, the packet goes on to the server, and else the host refuses it.
		for _, to := range []netip.Addr{server4, server6} {
			w.out.forget()
			at := netip.AddrPortFrom(w.x.v4, 61001)
			if to.Is6() {
				at = netip.AddrPortFrom(w.x.v6, 61001)
			}
			w.x.send(at, netip.AddrPortFrom(to, 1003), ack)
			if n := len(w.out.seen(func(p packet) bool { return p.from == netip.AddrPortFrom(ownOfX.of(to.Is4()), 61001) })); n != 1 {
				t.Errorf("the outside gets %d packets of a connection to %s, not 1", n, to)
			}
		}
	})

	t.Run("restarts", func(t *testing.T) {
		all := []*pairs{w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false), w.pairs(w.e, ownOfE, true), w.pairs(w.e, ownOfE, false)}
		for _, what := range []string{"agent", "ovs-vswitchd", "ovn-controller", "agent, with a word of nobody"} {
			switch what {
			case "agent":
				w.host.kill()
				w.host.start()
			case "agent, with a word of nobody":
				w.stop()
				w.host.kill()
				w.host.start()
				time.Sleep(5 * time.Second)
			default:
				run(t, "lab", "stop", "h1", what)
				run(t, "lab", "start", "h1", what)
			}
			if what == "agent, with a word of nobody" {
				w.does(what, w.x, ownOfX)
				w.start()
			}
			w.host.says("that it is ready", ready)
			w.settled(w.host)
			for _, p := range all {
				p.goOn("after a restart of the " + what)
			}
			w.does("after a restart of the "+what, w.x, ownOfX)
		}
		w.closed("nothing is closed")
	})

	t.Run("taken away", func(t *testing.T) {
		in, out, others := w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false), w.pairs(w.e, ownOfE, true)
		closing := ownOfX.pieces("x", 7, v1alpha1.PieceClosing)
		w.has(slices.Concat(pieces(1024), closing, ofE)...)
		w.closed("it is taken", closing...)
		// It said so, so nothing may go on from here.
		if left := on(t, "h1", "sh", "-c", "conntrack -L 2>/dev/null; conntrack -L -f ipv6 2>/dev/null"); strings.Contains(left, ownOfX.v4.String()+" ") || strings.Contains(left, ownOfX.v6.String()+" ") {
			t.Errorf("the host says that it is closed, and has: %s", left)
		}
		in.ended("the address is taken")
		out.ended("the address is taken")
		others.goOn("the address of another VM is taken")
		w.closedTo("it is taken", ownOfX)
		w.comesToNobody("it is taken", ownOfX.v4, ownOfX.v6)
		if who := w.x.asks(server4); who != "nobody" {
			t.Errorf("without its address, a VM of an isolated VPC asks as %s", who)
		}
		// And e leaves by its pieces again.
		w.has(pieces(1024)...)
		w.settled(w.host)
		others.ended("the address is taken, and there is another way out")
		w.e.leavesBy(1024)
		w.comesToNobody("the VPC goes on without it", ownOfE.v4, ownOfE.v6)
		w.has(slices.Concat(pieces(1024), ownOfX.pieces("x", 17, v1alpha1.PieceOpen))...)
		w.gets(w.x, ownOfX)
		w.does("it has it again", w.x, ownOfX)
	})

	t.Run("one that rests", func(t *testing.T) { // the forwarders send nobody here by it, but the VM goes on
		in, out := w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false)
		w.has(slices.Concat(pieces(1024), ownOfX.pieces("x", 17, v1alpha1.PieceResting))...)
		w.settled(w.host)
		eventually(t, "the forwarder sends nobody any more", func() error {
			if _, who, err := callsOwn(t, "udp", server4, netip.AddrPortFrom(ownOfX.v4, callPort)); err == nil {
				return fmt.Errorf("the outside hears %s", who)
			}
			return nil
		})
		w.has(slices.Concat(pieces(1024), ownOfX.pieces("x", 17, v1alpha1.PieceOpen))...)
		w.gets(w.x, ownOfX)
		in.goOn("it rested")
		out.goOn("it rested")
	})
	w.noSharedWay()
}

// A live move from one host to another and back, with connections that both sides opened. Before the switch the address is at both hosts. The second host is
// a forwarder too.
func TestOwnAddressMoves(t *testing.T) {
	w := newOwnWorld(t, true)
	ofE := ownOfE.pieces("e", 8, v1alpha1.PieceOpen)
	w.has(slices.Concat(ofE, ownOfX.pieces("x", 7, v1alpha1.PieceOpen))...)
	w.gets(w.x, ownOfX)
	w.gets(w.e, ownOfE)
	w.does("before", w.x, ownOfX)
	one, two := w.agents["h1"], w.agents["h2"]
	all := []*pairs{w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false)}
	others := []*pairs{w.pairs(w.e, ownOfE, true), w.pairs(w.e, ownOfE, false)}
	check := func(what string) {
		t.Helper()
		for _, p := range slices.Concat(all, others) {
			p.goOn(what)
		}
	}
	has := func(a *agent, all ...v1alpha1.HostPiece) { // e stays at h1
		if a == one {
			all = slices.Concat(ofE, all)
		}
		a.has(all...)
	}

	// The first one fails: the VM stays.
	_, leaves := w.x.comesTo(two, "x", "x-0", 11)
	has(two, ownOfX.pieces("x", 9, v1alpha1.PieceResting)...)
	w.settled(two)
	check("the address is at both hosts")
	w.does("the address is at both hosts", w.x, ownOfX)
	has(two)
	w.settled(two)
	leaves()
	check("the move failed")

	giving := int64(10)
	from, was := one, int64(7)
	for i, to := range []*agent{two, one, two, one} {
		id := fmt.Sprintf("x-%d", i+1)
		switches, _ := w.x.comesTo(to, "x", id, 11)
		has(to, ownOfX.pieces("x", giving, v1alpha1.PieceResting)...)
		w.settled(to)
		if to == one {
			w.comesToNobody("it is about to come", ownOfX.v4, ownOfX.v6)
		}
		check("before the switch")
		answers := w.stream(w.x, server4)
		eventually(t, "it gets out", func() error {
			if answers.last().IsZero() {
				return errors.New("not yet")
			}
			return nil
		})
		began := time.Now()
		if i%2 == 0 { // the host may hear of the address first, or of the place
			has(to, ownOfX.pieces("x", giving, v1alpha1.PieceOpen)...)
			switches()
		} else {
			switches()
			has(to, ownOfX.pieces("x", giving, v1alpha1.PieceOpen)...)
		}
		has(from, ownOfX.pieces("x", was, v1alpha1.PieceClosing)...)
		one := &pairs{w: w}
		for _, p := range all {
			one.all = append(one.all, p.all...)
		}
		vm, out := one.goOn(fmt.Sprintf("after switch %d", i+1))
		for _, p := range others {
			p.goOn(fmt.Sprintf("after switch %d", i+1))
		}
		t.Logf("switch %d, the host hears of the %s first: all %d connections have answered. If the VM speaks first, after %s, and if the outside does, after %s",
			i+1, map[bool]string{true: "address", false: "place"}[i%2 == 0], len(one.all), vm, out)
		t.Logf("a stream from the VM had no answer for %s", answers.gap(began).Round(time.Millisecond))
		w.settled(to)
		w.settled(from)
		w.does(fmt.Sprintf("after switch %d", i+1), w.x, ownOfX)
		w.does(fmt.Sprintf("after switch %d, the one that stays", i+1), w.e, ownOfE)
		has(from)
		from.forgets(map[bool]string{true: "x", false: fmt.Sprintf("x-%d", i)}[i == 0])
		from, was = to, giving
		giving++
		all = append(all, w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false))
	}
	w.noSharedWay()
}

// attack sends small UDP packets to an address and port, each from another address and port, so each one is a new connection: as many as it can. The function
// that it returns ends it, and says how many it sent.
func (w *ownWorld) attack(to netip.AddrPort) (end func() int) {
	w.t.Helper()
	const senders = 3
	stop, sent := make(chan struct{}), atomic.Int64{}
	var all sync.WaitGroup
	for n := range senders {
		var fd int
		must(w.t, in(outNS, func() (err error) {
			fd, err = unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_RAW)
			return err
		}))
		all.Go(func() {
			defer func() { _ = unix.Close(fd) }()
			at, random := &unix.SockaddrInet4{Addr: to.Addr().As4()}, rand.New(rand.NewPCG(7, uint64(n))) //nolint:gosec // the same each time
			for {
				select {
				case <-stop:
					return
				default:
				}
				for range 16 {
					r := random.Uint64()
					from := netip.AddrPortFrom(netip.AddrFrom4([4]byte{11, byte(r), byte(r >> 8), byte(r >> 16)}), uint16(r>>24)|1024)
					if unix.Sendto(fd, datagram(from, to, []byte("attack")), 0, at) == nil {
						sent.Add(1)
					}
				}
			}
		})
	}
	return func() int {
		close(stop)
		all.Wait()
		return int(sent.Load())
	}
}

// Somebody outside attacks the address of one VM. The other VMs of the host do not notice it. The attacked one does not either if its group refuses that, and
// if it does not, its own limit of connections is what gives.
func TestAttackOnOwnAddress(t *testing.T) {
	w := newOwnWorld(t, false)
	w.has(slices.Concat(ownOfX.pieces("x", 7, v1alpha1.PieceOpen), ownOfE.pieces("e", 8, v1alpha1.PieceOpen))...)
	w.gets(w.x, ownOfX)
	w.gets(w.e, ownOfE)
	run(t, "ip", "-n", outNS, "route", "add", "blackhole", "11.0.0.0/8", "table", "7") // nobody there answers
	attacked := netip.AddrPortFrom(ownOfX.v4, 92)
	sink := from(t, w.x.ns, netip.AddrPortFrom(w.x.v4, attacked.Port()), netip.AddrPort{}) // it takes all, and says nothing
	defer func() { _ = sink.Close() }()

	// calls opens some new connections to a VM, and returns how many of them work, and how many of those only after their first packet was sent again. Linux does
	// that after one second.
	calls := func(o own, n int, patience time.Duration) (works, again int, longest time.Duration) {
		for range n {
			began := time.Now()
			c, _, err := callsOwnFor(t, patience, "tcp", server4, netip.AddrPortFrom(o.v4, callPort))
			if err == nil {
				took := time.Since(began)
				if works++; took > 900*time.Millisecond {
					again++
				}
				longest = max(longest, took)
				_ = c.Close()
			}
		}
		return works, again, longest
	}
	for _, c := range []struct {
		name string
		open bool
		max  string
	}{{"the group refuses it", false, ""}, {"the group allows it", true, ""}, {"the table of connections is full", true, "200000"}} {
		t.Run(c.name, func(t *testing.T) {
			if c.max != "" {
				for _, name := range []string{"net.netfilter.nf_conntrack_max", "net.netfilter.nf_conntrack_buckets"} { // as many buckets as places, as a host has
					before := strings.TrimSpace(output("sysctl", "-n", name))
					run(t, "sysctl", "-qw", name+"="+c.max)
					defer run(t, "sysctl", "-qw", name+"="+before)
				}
			}
			if c.open {
				w.allows(otherNetwork, v1alpha1.GroupRule{Prefix: "0.0.0.0/0"}, v1alpha1.GroupRule{Prefix: "::/0"})
			} else {
				w.allows(otherNetwork, v1alpha1.GroupRule{Prefix: "0.0.0.0/0", Ports: []v1alpha1.PortRange{{Protocol: "TCP"}}}, v1alpha1.GroupRule{Prefix: "::/0"})
			}
			w.settled(w.host)
			others, mine := w.pairs(w.e, ownOfE, true), w.pairs(w.x, ownOfX, true)
			// What is left of an attack uses up the limit of its VM and the kernel's table, also for the test that comes next.
			defer run(t, "ip", "netns", "exec", "h1", "conntrack", "-F")
			began, end := time.Now(), w.attack(attacked)
			time.Sleep(3 * time.Second)
			works, again, longest := calls(ownOfE, 40, 3*time.Second)
			worksHere, _, longestHere := calls(ownOfX, 20, time.Second)
			others.goOn("during the attack")
			mine.goOn("during the attack, those of the VM that is attacked")
			places := strings.TrimSpace(output("ip", "netns", "exec", "h1", "sysctl", "-n", "net.netfilter.nf_conntrack_count"))
			// Only now: the kernel has no flows yet for the first packets of an attack, up to 16,000, nor for some of the connections above. What leaves goes to
			// the forwarders by the hash of its connection, and each bucket of that needs a flow of its own.
			missed, _ := upcalls(t, "h1")
			known := time.Now()
			time.Sleep(5 * time.Second)
			after, _ := upcalls(t, "h1")
			unknown := float64(after-missed) / time.Since(known).Seconds()
			n := end()
			took := time.Since(began)
			t.Logf("%.0f packets a second. Of the other VM %d of 40 new connections work, %d of them at the second try, the longest after %s. Of the attacked one %d of 20, the longest after %s. The host had %s connections, and then Open vSwitch got %.1f packets a second",
				float64(n)/took.Seconds(), works, again, longest.Round(time.Millisecond), worksHere, longestHere.Round(time.Millisecond), places, unknown)
			if works < 40 {
				t.Errorf("of the other VM only %d of 40 new connections work", works)
			}
			// If the table is full, the kernel makes room by throwing out connections that are not established yet. Now and then that is a new one of the other VM.
			if again > 2 {
				t.Errorf("of the other VM %d of 40 new connections work only at the second try", again)
			}
			if !c.open && worksHere < 20 {
				t.Errorf("the group refuses the attack, and only %d of 20 new connections to another port work", worksHere)
			}
			// If the kernel loses the flows of the attack each second, there are more.
			if unknown > 5 {
				t.Errorf("while the attack went on, the kernel had no flow for %.1f packets a second", unknown)
			}
		})
	}
}

// Connections are idle on both sides while their VM moves. Then a line goes through each, and one side ends it, and the other side hears of that.
//
// Without the line it does not: for Linux, a FIN or RST is no beginning of a connection, so it is invalid, and OVN drops it before it comes to the host. That is so
// for all connections after a live move, and not only for those by a public address.
func TestOwnAddressEndsAfterMove(t *testing.T) {
	w := newOwnWorld(t, true)
	one, two := w.agents["h1"], w.agents["h2"]
	one.has(ownOfX.pieces("x", 7, v1alpha1.PieceOpen)...)
	w.gets(w.x, ownOfX)
	type way struct {
		who   string
		reset bool
	}
	ways := []way{{"the VM", false}, {"the VM", true}, {"the outside", false}, {"the outside", true}}
	idle, silent := map[way][]*pairs{}, map[way][]*pairs{} // on the silent ones nothing is sent after the move
	for _, by := range ways {
		idle[by] = []*pairs{w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false)}
		silent[by] = []*pairs{w.pairs(w.x, ownOfX, true), w.pairs(w.x, ownOfX, false)}
	}
	switches, _ := w.x.comesTo(two, "x", "x-1", 11)
	two.has(ownOfX.pieces("x", 8, v1alpha1.PieceResting)...)
	w.settled(two)
	two.has(ownOfX.pieces("x", 8, v1alpha1.PieceOpen)...)
	switches()
	one.has(ownOfX.pieces("x", 7, v1alpha1.PieceClosing)...)
	w.settled(two)
	w.settled(one)
	one.has()
	w.does("after the move", w.x, ownOfX)
	for _, all := range idle {
		for _, p := range all {
			p.goOn("after the move")
		}
	}

	ends := func(to net.Conn, want error) error {
		_ = to.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := to.Read(make([]byte, 10)); !errors.Is(err, want) {
			return fmt.Errorf("the other side reads: %w", err)
		}
		return nil
	}
	// end has one side end these connections, and says of how many the other one hears.
	end := func(by way, of *pairs) int {
		var all sync.WaitGroup
		var heard atomic.Int32
		for _, c := range of.all {
			first, second := c.vm.(*net.TCPConn), c.out.(*net.TCPConn)
			if by.who == "the outside" {
				first, second = second, first
			}
			all.Go(func() {
				var err error
				if by.reset {
					_ = first.SetLinger(0)
					_ = first.Close()
					err = ends(second, syscall.ECONNRESET)
				} else {
					_ = first.CloseWrite()
					if err = ends(second, io.EOF); err == nil {
						_ = second.CloseWrite()
						err = ends(first, io.EOF)
					}
				}
				if err == nil {
					heard.Add(1)
				}
			})
		}
		all.Wait()
		return int(heard.Load())
	}
	heard, of := 0, 0
	for _, by := range ways {
		for i, name := range []string{"it was called", "it called"} {
			if got, n := end(by, idle[by][i]), len(idle[by][i].all); got < n {
				t.Errorf("%s ends its connections, with a reset: %v, and %s: the other side hears of %d of %d", by.who, by.reset, name, got, n)
			}
			heard, of = heard+end(by, silent[by][i]), of+len(silent[by][i].all)
		}
	}
	// That is a known limit, so here is only the number.
	t.Logf("nothing was sent after the move: the other side hears of %d of %d ends", heard, of)
}

// Of a VM in a VPC with shared NAT, only IPv4 has an address of its own. Its IPv6 still leaves by the host, and so does all of another VM of that VPC. Then the
// VPC is isolated, and nothing is left but that address. Of a VM in a VPC with a NATGateway only IPv6 has one.
func TestOwnAddressOfOneFamily(t *testing.T) {
	w := &ownWorld{edgeWorld: newEdgeWorld(t, false, natFlags(8, time.Second)...)}
	w.dump()
	w.x = w.host.guest(otherNetwork, "x", 11)
	y := w.host.guest(otherNetwork, "y", 12)
	for _, n := range []network{theNetwork, otherNetwork} {
		w.allows(n, v1alpha1.GroupRule{Prefix: "0.0.0.0/0"}, v1alpha1.GroupRule{Prefix: "::/0"})
	}
	for _, g := range []*vm{w.e, w.f, w.x, y} { // so it is not the group that keeps somebody out
		w.joins(g, "open")
		serveIn(t, g.ns, callPort, " "+g.ns)
	}
	w.says(true)
	for _, g := range []*vm{w.e, w.x, y} {
		g.getsOut()
	}
	w.has(append(pieces(1024), ownOfX.pieces("x", 7, v1alpha1.PieceOpen)[0])...)
	eventually(t, "x has its address", func() error {
		_, _, err := callsOwn(t, "udp", server4, netip.AddrPortFrom(ownOfX.v4, callPort))
		return err
	})
	w.settled(w.host)

	const body = "from whom?"
	count := sniff(t, "h1", wire, body)
	piece := func(a netip.Addr, port uint16) string { return fmt.Sprintf("%s from %d on", a, port/64*64) }
	// asks sends something from a VM to both families, and returns as whom the outside sees it, with the piece if it is an address of the NATGateway.
	asks := func(g *vm) (as [2]string) {
		for i, to := range []netip.Addr{server4, server6} {
			w.out.forget()
			_, err := g.socket(":0").WriteToUDPAddrPort([]byte(body), netip.AddrPortFrom(to, 1003))
			must(t, err)
			time.Sleep(200 * time.Millisecond)
			as[i] = "nobody"
			if seen := w.out.seen(func(p packet) bool { return p.to == netip.AddrPortFrom(to, 1003) }); len(seen) > 0 {
				from := seen[0].from
				if as[i] = from.Addr().String(); from.Addr() == public4 || from.Addr() == public6 {
					as[i] = piece(from.Addr(), from.Port())
				}
			}
		}
		return as
	}
	host4, host6 := publicOf("h1", true).String(), publicOf("h1", false).String()
	check := func(what string, g *vm, want [2]string, byForwarder int) {
		t.Helper()
		count()
		if got := asks(g); got != want {
			t.Errorf("%s: %s leaves as %v, not %v", what, g.ns, got, want)
		}
		if _, went := count(); went != byForwarder {
			t.Errorf("%s: %d packets of %s leave by the forwarders, not %d", what, went, g.ns, byForwarder)
		}
	}
	check("shared NAT", w.x, [2]string{ownOfX.v4.String(), host6}, 1)
	check("shared NAT", y, [2]string{host4, host6}, 0)
	check("shared NAT of another VPC", w.e, [2]string{piece(public4, 1024), piece(public6, 1024)}, 2)
	if got := w.x.asks(server6); !strings.HasPrefix(got, "["+host6+"]:") {
		t.Errorf("x asks with IPv6 as %q", got)
	}
	w.comesToNobody("shared NAT", ownOfX.v6, w.x.v4, w.x.v6, y.v4, y.v6)

	w.way(otherNetwork, "")
	w.settled(w.host)
	check("isolated", w.x, [2]string{ownOfX.v4.String(), "nobody"}, 1)
	check("isolated", y, [2]string{"nobody", "nobody"}, 0)
	w.comesToNobody("isolated", ownOfX.v6, w.x.v4, w.x.v6, y.v4, y.v6)
	w.way(otherNetwork, v1alpha1.NATShared)
	w.settled(w.host)
	y.getsOut()
	check("shared NAT again", w.x, [2]string{ownOfX.v4.String(), host6}, 1)
	check("shared NAT again", y, [2]string{host4, host6}, 0)

	// e and x have the same private addresses, and each has an own one of another family. The pieces of e for IPv6 are still there.
	w.has(slices.Concat(pieces(1024, 2048), ownOfX.pieces("x", 7, v1alpha1.PieceOpen)[:1], ownOfE.pieces("e", 8, v1alpha1.PieceOpen)[1:])...)
	eventually(t, "e has its address", func() error {
		_, who, err := callsOwn(t, "udp", server6, netip.AddrPortFrom(ownOfE.v6, callPort))
		if err == nil && !strings.HasSuffix(who, " "+w.e.ns) {
			err = fmt.Errorf("it hears %q", who)
		}
		return err
	})
	w.settled(w.host)
	w.f.leavesBy(2048)
	check("NATGateway", w.e, [2]string{piece(public4, 1024), ownOfE.v6.String()}, 2)
	check("NATGateway", w.f, [2]string{piece(public4, 2048), piece(public6, 2048)}, 2)
	check("NATGateway of another VPC", w.x, [2]string{ownOfX.v4.String(), host6}, 1)
	w.comesToNobody("NATGateway", public4, public6, ownOfE.v4, w.e.v4, w.e.v6, w.f.v4, w.f.v6)
}
