// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bufio"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// A load balancer in the subnet one of a VPC, for TCP port 80, which the targets have at 8080, and for UDP port
// 7. The health checks come from the last addresses of the subnets.
var (
	vip4, vip6 = netip.MustParseAddr("10.0.1.100"), netip.MustParseAddr("fd00:0:0:1::64")
	tcp80      = v1alpha1.BalancerPort{Protocol: "TCP", Port: 80, TargetPort: 8080}
	udp7       = v1alpha1.BalancerPort{Protocol: "UDP", Port: 7, TargetPort: 7}
)

func (w *world) balancer(vpc types.UID, targets ...*vm) v1alpha1.BalancerStateSpec {
	b := v1alpha1.BalancerStateSpec{
		VPC: vpc, Subnet: vpc + "-one", Addresses: []string{vip4.String(), vip6.String()}, Ports: []v1alpha1.BalancerPort{tcp80, udp7},
		Sources: []v1alpha1.CheckSource{
			{Subnet: vpc + "-one", Addresses: []string{"10.0.1.254", "fd00:0:0:1::fe"}}, {Subnet: vpc + "-two", Addresses: []string{"10.0.2.254", "fd00:0:0:2::fe"}},
		},
	}
	for _, g := range targets {
		b.Targets = append(b.Targets, v1alpha1.BalancerTarget{Endpoint: types.UID(g.name)})
	}
	return b
}

// balance makes a load balancer of a VPC, or changes it.
func (w *world) balance(vpc, id types.UID, b v1alpha1.BalancerStateSpec) {
	v := w.vpcs[vpc]
	v.Balancers = maps.Clone(v.Balancers)
	if v.Balancers == nil {
		v.Balancers = map[types.UID]v1alpha1.BalancerStateSpec{}
	}
	v.Balancers[id] = b
	w.vpcs[vpc] = v
}

// check does what the provider does with the health of the targets, once until says that it knows enough.
func (w *world) check(what string, until func(map[string][]v1alpha1.Check) bool) {
	w.t.Helper()
	found := map[string][]v1alpha1.Check{}
	for end := time.Now().Add(patience); ; time.Sleep(50 * time.Millisecond) {
		clear(found)
		for h, l := range w.locals {
			all, err := l.Health(w.ctx())
			must(w.t, err)
			for _, c := range all {
				for _, v := range w.vpcs {
					if p := v.Endpoints[string(c.Endpoint)].Place; p != nil && p.Host == h && p.Attachment == c.Attachment {
						found[string(c.Endpoint)] = append([]v1alpha1.Check{}, c.Healthy...)
					}
				}
			}
		}
		if until(found) {
			break
		}
		if time.Now().After(end) {
			w.t.Fatalf("%s: the hosts found %v", what, found)
		}
	}
	for vpc, v := range w.vpcs {
		for id, b := range v.Balancers {
			b.Targets = slices.Clone(b.Targets)
			for i, t := range b.Targets {
				b.Targets[i].Healthy = found[string(t.Endpoint)]
			}
			w.balance(vpc, id, b)
		}
	}
}

// healthy waits until these pass all checks, and all others none, and tells the hosts.
func (w *world) healthy(want ...*vm) {
	w.t.Helper()
	w.check(fmt.Sprintf("%d healthy ones", len(want)), func(found map[string][]v1alpha1.Check) bool {
		for name, checks := range found {
			is := slices.ContainsFunc(want, func(g *vm) bool { return g.name == name })
			if is && len(checks) != 4 || !is && slices.ContainsFunc(checks, func(c v1alpha1.Check) bool { return c.Protocol == "TCP" }) {
				return false
			}
		}
		return !slices.ContainsFunc(want, func(g *vm) bool { _, there := found[g.name]; return !there })
	})
	w.apply()
}

// serve answers on a TCP port: first who it is and whom it sees, and then all that it gets. "talk" makes it talk
// without an end. The function that it returns closes the port.
func (g *vm) serve(port int) func() {
	g.w.t.Helper()
	var l net.Listener
	g.inside(func() (err error) { l, err = net.Listen("tcp", fmt.Sprintf(":%d", port)); return err })
	g.w.t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				at, _ := netip.ParseAddrPort(c.RemoteAddr().String())
				_, _ = fmt.Fprintf(c, "%s sees %s\n", g.name, at.Addr().Unmap())
				r := bufio.NewReader(c)
				for {
					s, err := r.ReadString('\n')
					for err == nil && s == "talk\n" {
						_, err = c.Write(make([]byte, 1000))
						time.Sleep(5 * time.Millisecond)
					}
					if err != nil {
						return
					}
					_, _ = c.Write([]byte(s))
				}
			}()
		}
	}()
	return func() { _ = l.Close() }
}

// call is an open connection to who.
type call struct {
	net.Conn
	r         *bufio.Reader
	who, sees string
}

func (g *vm) call(at netip.Addr, port uint16) (*call, error) {
	var c net.Conn
	if err := in(g.ns, func() (err error) {
		c, err = net.DialTimeout("tcp", netip.AddrPortFrom(at, port).String(), time.Second)
		return err
	}); err != nil {
		return nil, err
	}
	g.w.t.Cleanup(func() { _ = c.Close() })
	k := &call{Conn: c, r: bufio.NewReader(c)}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	s, err := k.r.ReadString('\n')
	k.who, k.sees, _ = strings.Cut(strings.TrimSpace(s), " sees ")
	return k, err
}

// works sends a line and waits for it to come back.
func (k *call) works(d time.Duration) error {
	_ = k.SetDeadline(time.Now().Add(d))
	if _, err := k.Write([]byte("x\n")); err != nil {
		return err
	}
	_, err := k.r.ReadString('\n')
	return err
}

// calls opens connections, to IPv4 and IPv6 in turn.
func (g *vm) calls(n int) []*call {
	g.w.t.Helper()
	var all []*call
	for i := range n {
		at := []netip.Addr{vip4, vip6}[i%2]
		k, err := g.call(at, 80)
		if err != nil {
			g.w.t.Fatalf("%s gets nobody at %s: %v", g.ns, at, err)
		}
		all = append(all, k)
	}
	return all
}

// whom says who answers, with UDP, from some ports of a guest, for each port. The ports are always the same.
func (g *vm) whom(at netip.Addr, ports int) string { return g.whomFrom(20000, at, ports) }

func (g *vm) whomFrom(first int, at netip.Addr, ports int) string {
	g.w.t.Helper()
	var all []string
	for p := range ports {
		c := g.socket(fmt.Sprintf(":%d", first+p))
		who := "nobody"
		for range 5 {
			if _, err := c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(at, 7)); err != nil {
				continue
			}
			b := make([]byte, 100)
			_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			if n, _, err := c.ReadFromUDPAddrPort(b); err == nil {
				who = strings.TrimSuffix(string(b[:n]), " ?")
				break
			}
		}
		_ = c.Close()
		all = append(all, who)
	}
	return strings.Join(all, " ")
}

// refused checks that a new connection hears at once that nobody is there.
func (g *vm) refused(why string) {
	g.w.t.Helper()
	for _, at := range []netip.Addr{vip4, vip6} {
		began := time.Now()
		if _, err := g.call(at, 80); !errors.Is(err, syscall.ECONNREFUSED) || time.Since(began) > 300*time.Millisecond {
			g.w.t.Errorf("%s: %s calls %s: %v after %v", why, g.ns, at, err, time.Since(began))
		}
		var c net.Conn
		g.inside(func() (err error) { c, err = net.Dial("udp", netip.AddrPortFrom(at, 7).String()); return err })
		_, _ = c.Write([]byte("?"))
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, err := c.Read(make([]byte, 100)); !errors.Is(err, syscall.ECONNREFUSED) {
			g.w.t.Errorf("%s: %s asks %s with UDP: %v", why, g.ns, at, err)
		}
		_ = c.Close()
	}
}

// balancerWorld has clients on both hosts and in both subnets, and three targets: near the first client in
// its own subnet, and on each host in the other one.
func balancerWorld(t *testing.T) (w *world, c, c2 *vm, targets []*vm) {
	w = newWorld(t)
	c, c2 = w.boot("a", "one", "c", 11, "h1"), w.boot("a", "two", "c2", 12, "h2")
	targets = []*vm{w.boot("a", "one", "t1", 21, "h1"), w.boot("a", "two", "t2", 22, "h2"), w.boot("a", "two", "t3", 23, "h1")}
	for _, g := range append(targets, c, c2) {
		g.place()
	}
	for _, g := range targets {
		g.serve(8080)
	}
	return w, c, c2, targets
}

func names(all []*call) map[string]int {
	n := map[string]int{}
	for _, k := range all {
		n[k.who]++
	}
	return n
}

// Clients on each host and in each subnet get to targets on each host and in each subnet, with both families and
// from their own address. A target may get itself. Another customer with the same addresses has his own targets.
func TestBalancer(t *testing.T) {
	w, c, c2, targets := balancerWorld(t)
	w.balance("a", "lb", w.balancer("a", targets...))
	x, y := w.boot("b", "one", "x", 11, "h1"), w.boot("b", "one", "y", 21, "h2") // with the addresses of c and t1
	x.place()
	y.place()
	y.serve(8080)
	w.balance("b", "other", w.balancer("b", y))
	w.apply()
	c.refused("nobody knows yet whether a target is healthy")

	w.healthy(append(targets, y)...)
	for _, g := range []*vm{c, c2, targets[0], targets[1]} {
		all := g.calls(40)
		if n := names(all); len(n) != 3 {
			t.Errorf("%s gets %v", g.name, n)
		}
		for i, k := range all {
			want := []netip.Addr{g.v4, g.v6}[i%2]
			if k.who == g.name {
				want = []netip.Addr{vip4, vip6}[i%2]
			}
			if k.sees != want.String() {
				t.Errorf("%s gets %s, which sees %s, not %s", g.name, k.who, k.sees, want)
			}
			if err := k.works(time.Second); err != nil {
				t.Errorf("%s talks to %s: %v", g.name, k.who, err)
			}
		}
	}
	if n := names(x.calls(10)); n["y"] != 10 {
		t.Errorf("another VPC gets %v", n)
	}
	for _, at := range []netip.Addr{vip4, vip6} {
		if got := c.whom(at, 30); strings.Contains(got, "nobody") || !strings.Contains(got, "vm-t1") || !strings.Contains(got, "vm-t2") || !strings.Contains(got, "vm-t3") {
			t.Errorf("with UDP, %s gives %s", at, got)
		}
	}
	// Whom a client gets is nothing that OVN or the agent remember.
	was := c.whom(vip4, 30) + c2.whom(vip6, 30)
	w.connect("h1")
	w.connect("h2")
	w.apply()
	if now := c.whom(vip4, 30) + c2.whom(vip6, 30); now != was {
		t.Errorf("after a restart of the agents the clients get\n%s\nnot\n%s", now, was)
	}

	// All connections of an address to one target.
	b := w.vpcs["a"].Balancers["lb"]
	b.ClientIP = true
	w.balance("a", "lb", b)
	w.apply()
	for _, g := range []*vm{c, c2} {
		of := map[bool][]*call{}
		for i, k := range g.calls(20) {
			of[i%2 == 0] = append(of[i%2 == 0], k)
		}
		if len(names(of[true])) != 1 || len(names(of[false])) != 1 {
			t.Errorf("with ClientIP, %s gets %v and %v", g.name, names(of[true]), names(of[false]))
		}
	}

	// It goes, and so does its address, also for who has a connection. Everything else goes on.
	open := c.calls(2)
	v := w.vpcs["a"]
	v.Balancers = nil
	w.vpcs["a"] = v
	w.apply()
	if k, err := c.call(vip4, 80); err == nil {
		t.Errorf("%s still answers at the address", k.who)
	}
	for _, k := range open {
		if err := k.works(3 * time.Second); err == nil {
			t.Errorf("a connection to %s goes on without the load balancer", k.who)
		}
	}
	c.reaches(targets[1], targets[1].ns)
	x.calls(2)
}

// A group is about the client and the target, not about the load balancer, also in what it lets a client send. The
// health checks need no rule, and neither does a VM that gets itself.
func TestBalancerGroups(t *testing.T) {
	w, c, c2, targets := balancerWorld(t)
	on8080 := v1alpha1.PortRange{Protocol: "TCP", Port: 8080}
	w.group("a", "web", v1alpha1.GroupStateSpec{LimitsEgress: true, Egress: rule("api", "", on8080)})
	w.group("a", "api", v1alpha1.GroupStateSpec{Ingress: rule("web", "", on8080), LimitsEgress: true})
	c.joins("web")
	for _, g := range targets {
		g.joins("api")
	}
	w.balance("a", "lb", w.balancer("a", targets...))
	w.apply()
	w.healthy(targets...)
	if n := names(c.calls(40)); len(n) != 3 {
		t.Errorf("a client that may gets %v", n)
	}
	if k, err := c2.call(vip4, 80); err == nil {
		t.Errorf("a client that may not gets %s", k.who)
	}
	if got := c.whom(vip4, 3); strings.Contains(got, "vm-") {
		t.Errorf("a client gets what it may not send, from %s", got)
	}
	// A target may send nothing, but to itself.
	self := 0
	for range 40 {
		switch k, err := targets[0].call(vip4, 80); {
		case err == nil && k.who == "t1" && k.sees == vip4.String():
			self++
		case err == nil:
			t.Errorf("t1 gets %s, which sees %s", k.who, k.sees)
		case !errors.Is(err, syscall.ETIMEDOUT) && !strings.Contains(err.Error(), "timeout"):
			t.Errorf("t1 gets nobody: %v", err)
		}
		if self == 3 {
			break
		}
	}
	if self < 3 {
		t.Errorf("t1 gets itself %d times", self)
	}

	// A right that goes ends the connections that needed it.
	open := c.calls(10)
	w.group("a", "web", v1alpha1.GroupStateSpec{LimitsEgress: true})
	w.apply()
	for _, k := range open {
		if err := k.works(time.Second); err == nil {
			t.Errorf("the connection to %s goes on without a right", k.who)
		}
	}
	w.group("a", "web", v1alpha1.GroupStateSpec{})
	w.group("a", "api", v1alpha1.GroupStateSpec{})
	w.apply()
	if k, err := c.call(vip4, 80); err == nil {
		t.Errorf("a client that may not gets in at %s", k.who)
	}
}

// Without a healthy target new connections are refused, and open ones go on. An ill target gets no new ones, and
// the other targets keep what they have.
func TestBalancerHealth(t *testing.T) {
	w, c, c2, targets := balancerWorld(t)
	stop := targets[2].serve(8081) // to be able to close it
	b := w.balancer("a", targets...)
	b.Ports = []v1alpha1.BalancerPort{tcp80, {Protocol: "TCP", Port: 81, TargetPort: 8081}}
	w.balance("a", "lb", b)
	w.apply()
	knows := func(n int, want ...string) func(map[string][]v1alpha1.Check) bool {
		return func(found map[string][]v1alpha1.Check) bool {
			var has []string
			for _, name := range slices.Sorted(maps.Keys(found)) {
				for _, c := range found[name] {
					has = append(has, fmt.Sprintf("%s %s %d", name, c.Family, c.Port))
				}
			}
			return len(found) == n && slices.Equal(has, want)
		}
	}
	all := []string{"t1 IPv4 8080", "t1 IPv6 8080", "t2 IPv4 8080", "t2 IPv6 8080", "t3 IPv4 8080", "t3 IPv4 8081", "t3 IPv6 8080", "t3 IPv6 8081"}
	w.check("all but port 8081 of two", knows(3, all...))
	w.apply()
	k, err := c.call(vip6, 81)
	must(t, err)
	if k.who != "t3" {
		t.Errorf("port 81 is at %s", k.who)
	}
	stop()
	began := time.Now()
	w.check("nobody has 8081", knows(3, slices.DeleteFunc(slices.Clone(all), func(s string) bool { return strings.HasSuffix(s, "8081") })...))
	t.Logf("a target is ill %v after its server ended", time.Since(began).Round(10*time.Millisecond))
	w.apply()
	for _, g := range []*vm{c, c2} {
		if _, err := g.call(vip4, 81); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("%s calls port 81: %v", g.name, err)
		}
	}
	if err := k.works(time.Second); err != nil {
		t.Errorf("the open connection to port 81 ended: %v", err)
	}
	c.calls(4) // the other port goes on
	stop = targets[2].serve(8081)
	began = time.Now()
	w.check("it has it again", knows(3, all...))
	t.Logf("it is healthy %v after its server began", time.Since(began).Round(10*time.Millisecond))
	stop()

	// The host does not know at once how a VM is that has just come, and says nothing of it. With the same
	// Endpoint at the same host, what was known of the one before does not count.
	w.check("without 8081 again", func(found map[string][]v1alpha1.Check) bool { return len(found["t3"]) == 2 })
	e := w.vpcs["a"].Endpoints["t3"]
	delete(w.taps["h1"], targets[2].attached)
	output("ip", "-n", "h1", "link", "del", targets[2].tap)
	next := w.boot("a", "two", "t3@2", 23, "h1")
	next.place()
	w.apply()
	began = time.Now()
	for {
		found, err := w.locals["h1"].Health(w.ctx())
		must(t, err)
		if i := slices.IndexFunc(found, func(c v1alpha1.Checked) bool { return c.Endpoint == "t3" }); i >= 0 {
			if found[i].Attachment != next.attached || len(found[i].Healthy) > 0 || time.Since(began) < 3*time.Second {
				t.Errorf("after %v the host says %+v of a VM without a server that replaced %+v", time.Since(began), found[i], e.Place)
			}
			break
		}
		if time.Since(began) > patience {
			t.Fatal("the host says nothing of the new VM")
		}
		time.Sleep(20 * time.Millisecond)
	}
	next.serve(8080)
	w.check("it is healthy", func(found map[string][]v1alpha1.Check) bool { return len(found["t3"]) == 2 })
}

// A client gets the same target from every host. So its open connections go on after a live move, if it is the
// next to send, and all of them after one of the target. A download through a load balancer hangs.
func TestBalancerMove(t *testing.T) {
	w, c, c2, targets := balancerWorld(t)
	on8080 := v1alpha1.PortRange{Protocol: "TCP", Port: 8080}
	for _, grouped := range []bool{false, true} {
		t.Run(fmt.Sprintf("groups %v", grouped), func(t *testing.T) {
			w.t = t
			w.group("a", "web", v1alpha1.GroupStateSpec{LimitsEgress: true, Egress: rule("api", "", on8080, v1alpha1.PortRange{Protocol: "UDP", Port: 7})})
			w.group("a", "api", v1alpha1.GroupStateSpec{Ingress: rule("web", "", on8080, v1alpha1.PortRange{Protocol: "UDP", Port: 7})})
			if grouped {
				c.joins("web")
				c2.joins("web")
				for _, g := range targets {
					g.joins("api")
				}
			}
			w.balance("a", "lb", w.balancer("a", targets...))
			w.apply()
			w.healthy(targets...)
			was := c.whom(vip4, 40) + c.whom(vip6, 40)
			open, others := c.calls(40), c2.calls(40)
			download := c.calls(2)
			for _, k := range download {
				_, err := k.Write([]byte("talk\n"))
				must(t, err)
			}
			direct, err := c.call(targets[1].v4, 8080)
			must(t, err)

			c.moveTo(map[string]string{"h1": "h2", "h2": "h1"}[c.host])
			w.apply()
			for _, k := range append(open, direct) {
				if err := k.works(5 * time.Second); err != nil {
					t.Errorf("after a move of the client, a connection to %s: %v", k.who, err)
				}
			}
			for i, k := range download {
				_ = k.SetReadDeadline(time.Now().Add(time.Second))
				n := 0
				for b := make([]byte, 100_000); ; {
					m, err := k.r.Read(b)
					if n += m; err != nil {
						t.Logf("download %d: %d bytes in the second after the move, then %v", i, n, err)
						break
					}
				}
			}
			if now := c.whom(vip4, 40) + c.whom(vip6, 40); now != was {
				t.Errorf("from the other host the client gets\n%s\nnot\n%s", now, was)
			}

			targets[0].moveTo(map[string]string{"h1": "h2", "h2": "h1"}[targets[0].host])
			w.apply()
			for _, k := range append(open, others...) {
				if err := k.works(5 * time.Second); err != nil {
					t.Errorf("after a move of a target, a connection to %s: %v", k.who, err)
				}
			}
			// It keeps its place while its new host checks it for the first time.
			w.healthy(targets...)
			if now := c.whom(vip4, 40) + c.whom(vip6, 40); now != was {
				t.Errorf("after the move of a target the client gets\n%s\nnot\n%s", now, was)
			}
		})
	}
}

// Targets come and go. The connections to the others go on, also of a client that moves meanwhile.
func TestBalancerPlaces(t *testing.T) {
	w, c, _, targets := balancerWorld(t)
	b := w.balancer("a", targets...)
	w.balance("a", "lb", b)
	w.apply()
	w.healthy(targets...)
	open := c.calls(60)
	b = w.vpcs["a"].Balancers["lb"]
	b.Targets = slices.Clone(b.Targets)
	b.Targets[1] = v1alpha1.BalancerTarget{} // t2 is none any more
	w.balance("a", "lb", b)
	c.moveTo("h2")
	w.apply()
	lost := 0
	for _, k := range open {
		switch err := k.works(3 * time.Second); {
		case k.who == "t2" && err != nil:
			lost++
		case err != nil:
			t.Errorf("a connection to %s ended with t2: %v", k.who, err)
		}
	}
	t.Logf("%d connections of %d ended with their target", lost, len(open))
	if n := names(c.calls(40)); n["t2"] != 0 || n["t1"] < 5 || n["t3"] < 5 {
		t.Errorf("new connections get %v", n)
	}
}

// OVN's own choice ends at 256 targets, for all but TCP. All hosts have to choose the same, also with more.
func TestBalancerManyTargets(t *testing.T) {
	w, c, _, targets := balancerWorld(t)
	for i := range 4 {
		g := w.boot("a", "two", fmt.Sprintf("t%d", i+4), int32(24+i), []string{"h1", "h2"}[i%2])
		g.place()
		targets = append(targets, g)
	}
	for i, n := range []int{255, 256, 257, 500} {
		b := w.balancer("a")
		b.Ports = []v1alpha1.BalancerPort{udp7}
		b.Targets = nil
		for j := range n {
			b.Targets = append(b.Targets, v1alpha1.BalancerTarget{Endpoint: types.UID(targets[(j*j+j/7)%len(targets)].name), Healthy: b.ChecksOf([]string{"10.0.0.1", "fd00::1"})})
		}
		w.balance("a", "lb", b)
		w.apply()
		groups := on(t, c.host, "ovs-ofctl", "-O", "OpenFlow15", "dump-groups", "br-int")
		if !strings.Contains(groups, fmt.Sprintf("bucket_id:%d,", n-1)) || strings.Contains(groups, fmt.Sprintf("bucket_id:%d,", n)) {
			t.Errorf("Open vSwitch has not %d places", n)
		}
		// Each time from other ports: the host may still know the connection that such a port had before.
		first := 20000 + 200*i
		was := c.whomFrom(first, vip4, 100) + c.whomFrom(first, vip6, 100)
		if strings.Contains(was, "nobody") {
			t.Errorf("%d targets: %s", n, was)
		}
		c.moveTo(map[string]string{"h1": "h2", "h2": "h1"}[c.host])
		w.apply()
		if now := c.whomFrom(first, vip4, 100) + c.whomFrom(first, vip6, 100); now != was {
			t.Errorf("%d targets: from the other host the client gets\n%s\nnot\n%s", n, now, was)
		}
	}
}

// With the first load balancer, OVN begins to follow all connections of the VPC. Those that are open go on, also
// after a live move, and also when it goes again.
func TestBalancerComesLater(t *testing.T) {
	w, c, c2, targets := balancerWorld(t)
	w.apply()
	open := []*flow{c.talk(c2, c2.v4, false), c2.talk(c, c.v6, true)}
	goOn := func(when string) {
		t.Helper()
		since := time.Now()
		time.Sleep(2 * time.Second)
		for i, f := range open {
			if f.after(since) < 5 {
				t.Errorf("%s: connection %d hangs", when, i)
			}
		}
	}
	for _, f := range open {
		f.starts(t)
	}
	w.balance("a", "lb", w.balancer("a", targets...))
	w.apply()
	goOn("a load balancer came")
	w.healthy(targets...)
	c.moveTo("h2")
	w.apply()
	goOn("a live move")
	c.calls(4)
	v := w.vpcs["a"]
	v.Balancers = nil
	w.vpcs["a"] = v
	w.apply()
	goOn("the load balancer went")
}

// What takes too many flows is refused, and nothing else.
func TestBalancerTooLarge(t *testing.T) {
	w, c, _, targets := balancerWorld(t)
	w.groupFlows = 60
	w.connect("h1")
	w.balance("a", "lb", w.balancer("a", targets...))
	small := w.balancer("a", targets[0])
	small.Addresses, small.Ports = []string{"10.0.1.101"}, []v1alpha1.BalancerPort{tcp80}
	w.balance("a", "small", small)
	w.apply()
	w.healthy(targets...)
	c.calls(4)
	big := w.balancer("a", targets...)
	big.Addresses = []string{"10.0.1.102"}
	big.Ports = nil
	for p := range int32(10) {
		big.Ports = append(big.Ports, v1alpha1.BalancerPort{Protocol: "TCP", Port: 1000 + p, TargetPort: 8080})
	}
	w.balance("a", "big", big)
	refused := func(want ...types.UID) {
		t.Helper()
		wrong, err := w.locals["h1"].Apply(w.ctx(), w.state("h1"))
		must(t, err)
		if !slices.Equal(wrong.Refused, want) || wrong.LeftOut != nil {
			t.Errorf("the host refuses %v and leaves out %v, not %v", wrong.Refused, wrong.LeftOut, want)
		}
		must(t, w.locals["h1"].Settled(w.ctx()))
	}
	refused("big")
	c.calls(4)
	if _, err := c.call(netip.MustParseAddr("10.0.1.102"), 1000); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Errorf("the large one: %v", err)
	}
	v := w.vpcs["a"]
	v.Balancers = maps.Clone(v.Balancers)
	delete(v.Balancers, "big")
	w.vpcs["a"] = v
	refused()
}

// A VPC that cannot be written gets nothing new, but its load balancers have nothing left either that the provider
// took back: neither an address that a VM has now, nor a target.
func TestBalancerOfBrokenVPC(t *testing.T) {
	w, c, _, targets := balancerWorld(t)
	w.balance("a", "lb", w.balancer("a", targets...))
	gone := w.balancer("a", targets...)
	gone.Addresses = []string{"10.0.1.13"}
	w.balance("a", "gone", gone)
	w.apply()
	w.healthy(targets...)
	if _, err := c.call(netip.MustParseAddr("10.0.1.13"), 80); err != nil {
		t.Fatal(err)
	}
	v := w.vpcs["a"]
	v.Balancers = maps.Clone(v.Balancers)
	delete(v.Balancers, "gone")
	v.Subnets = append(slices.Clone(v.Subnets), v1alpha1.SubnetState{UID: "a-bad", Number: 1_000_009, IPv4: "no range"})
	w.vpcs["a"] = v
	b := v.Balancers["lb"]
	b.Targets = b.Targets[:1]
	w.balance("a", "lb", b)
	wrong, err := w.locals["h1"].Apply(w.ctx(), w.state("h1"))
	must(t, err)
	if wrong.VPCs["a"] == nil {
		t.Fatal("the VPC is not broken")
	}
	must(t, w.locals["h1"].Settled(w.ctx()))
	if k, err := c.call(netip.MustParseAddr("10.0.1.13"), 80); err == nil {
		t.Errorf("%s has the address of a load balancer that is gone", k.who)
	}
	if proxy := on(t, "h1", "ovn-nbctl", "get", "logical_switch_port", "switch-a-one", "options:arp_proxy"); strings.Contains(proxy, "10.0.1.13") || !strings.Contains(proxy, vip4.String()) {
		t.Errorf("the router answers for %s", proxy)
	}
	if n := names(c.calls(20)); n["t1"] != 20 {
		t.Errorf("the client gets %v", n)
	}
	v = w.vpcs["a"]
	v.Subnets = v.Subnets[:2]
	w.vpcs["a"] = v
	w.apply()
	c.calls(2)
}
