// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// flood sends small packets, each to another address of a subnet, where nobody is. So each one is a new flow for
// Open vSwitch. rate is per second, 0 is as many as it can. The function that it returns ends it and says how many
// it sent. cpu is where all of it comes from, or -1 for wherever Linux puts it.
func (g *vm) flood(prefix netip.Prefix, rate, cpu int) func() int {
	g.w.t.Helper()
	const senders = 2
	stop, sent := make(chan struct{}), atomic.Int64{}
	var all sync.WaitGroup
	for range senders {
		var fd int
		g.inside(func() (err error) {
			fd, err = unix.Socket(unix.AF_INET6, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_UDP)
			return err
		})
		all.Go(func() {
			defer func() { _ = unix.Close(fd) }()
			stayOn(cpu)
			to := &unix.SockaddrInet6{Addr: prefix.Addr().As16()}
			packet := []byte{0x30, 0, 0x30, 0, 0, 12, 0, 0, 'm', 'a', 'n', 'y'}
			began := time.Now()
			for n := 0; ; n++ {
				if n%16 == 0 {
					select {
					case <-stop:
						return
					default:
					}
					if rate > 0 {
						time.Sleep(time.Until(began.Add(time.Duration(n) * time.Second * senders / time.Duration(rate))))
					}
				}
				binary.BigEndian.PutUint64(to.Addr[8:], rand.Uint64()|1<<32) // not one of the first, which are taken
				if unix.Sendto(fd, packet, 0, to) == nil {
					sent.Add(1)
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

// stayOn keeps the goroutine on a CPU, until it ends. -1: it does nothing.
func stayOn(cpu int) {
	if cpu < 0 {
		return
	}
	runtime.LockOSThread() // the thread ends with the goroutine
	var one unix.CPUSet
	one.Set(cpu)
	if err := unix.SchedSetaffinity(0, &one); err != nil {
		panic(err)
	}
}

// probe asks another guest for a while, 20 times a second, and returns how long the answers took. Each question has
// another hop limit, which makes it a new flow, as the router counts it down. One without an answer within half a
// second is lost.
func (g *vm) probe(to *vm, d time.Duration) (took []time.Duration, lost int) {
	g.w.t.Helper()
	c := g.socket(":0")
	defer func() { _ = c.Close() }()
	raw, err := c.SyscallConn()
	must(g.w.t, err)
	b := make([]byte, 100)
	for n, end := uint32(0), time.Now().Add(d); time.Now().Before(end); n++ {
		began := time.Now()
		var failed error
		err := raw.Control(func(fd uintptr) {
			failed = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_UNICAST_HOPS, int(3+n%250))
		})
		must(g.w.t, errors.Join(err, failed))
		question := fmt.Sprintf("%d", n)
		_, _ = c.WriteToUDPAddrPort([]byte(question), netip.AddrPortFrom(to.v6, 7))
		_ = c.SetReadDeadline(began.Add(500 * time.Millisecond))
		for {
			size, _, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				lost++
				break
			}
			if strings.HasSuffix(string(b[:size]), " "+question) { // else it is a late one
				took = append(took, time.Since(began))
				break
			}
		}
		time.Sleep(time.Until(began.Add(50 * time.Millisecond)))
	}
	return took, lost
}

// upcalls are the packets that the kernel gave to ovs-vswitchd, and those that it could not, since the start.
func upcalls(t *testing.T, h string) (missed, lost int) {
	t.Helper()
	m := regexp.MustCompile(`missed:(\d+) lost:(\d+)`).FindStringSubmatch(on(t, h, "ovs-appctl", "dpctl/show"))
	if m == nil {
		t.Fatal("Open vSwitch does not say how many packets it missed")
	}
	missed, _ = strconv.Atoi(m[1])
	lost, _ = strconv.Atoi(m[2])
	return missed, lost
}

// How many new flows does a host manage, and from which rate do the new connections of another VPC suffer? It is no
// test: it takes three minutes, prints three tables, and runs only if it is named. MEASURE_CPUS=8 gives the VM
// that many CPUs.
func TestMeasureFlood(t *testing.T) {
	if !strings.Contains(flag.Lookup("test.run").Value.String(), "Measure") {
		t.Skip("make test-ovn RUN=TestMeasureFlood KEEP=1 MEASURE_CPUS=4")
	}
	w := newWorld(t)
	x := w.boot("a", "one", "a1", 11, "h1")
	from, to := w.boot("b", "one", "b1", 11, "h1"), w.boot("b", "two", "b2", 12, "h2")
	for _, g := range []*vm{x, from, to} {
		g.place()
	}
	w.apply()
	from.reaches(to, to.ns)
	empty := netip.MustParsePrefix(w.vpcs["a"].Subnets[1].IPv6)

	const seconds = 6
	// flooder and neighbour are CPUs, or -1.
	step := func(name string, rate int, floods bool, flooder, neighbour int) string {
		on(t, "h1", "ovs-appctl", "dpctl/del-flows")
		missed, dropped := upcalls(t, "h1")
		end := func() int { return 0 }
		if floods {
			end = x.flood(empty, rate, flooder)
		}
		var took []time.Duration
		var lost int
		done := make(chan struct{})
		go func() {
			defer close(done)
			stayOn(neighbour)
			took, lost = from.probe(to, seconds*time.Second)
		}()
		<-done
		sent := end()
		m, d := upcalls(t, "h1")
		slices.Sort(took)
		at := func(percent int) string {
			if len(took) == 0 {
				return "-"
			}
			return took[(len(took)-1)*percent/100].Round(10 * time.Microsecond).String()
		}
		return fmt.Sprintf("%-22s %12d %12d %12d %10s %10s %6d of %d\n", name, sent/seconds, (m-missed)/seconds, (d-dropped)/seconds, at(50), at(99), lost, lost+len(took))
	}
	head := fmt.Sprintf("%-22s %12s %12s %12s %10s %10s %6s\n", "", "sent/s", "upcalls/s", "lost/s", "median", "99 %", "without an answer")
	cpu, _ := os.ReadFile("/proc/cpuinfo")
	model := regexp.MustCompile(`model name.*`).Find(cpu)
	out := &strings.Builder{}
	fmt.Fprintf(out, "%d CPUs, %s\n", runtime.NumCPU(), model)
	out.WriteString("\nOne VM sends each packet to a new address. New flows of a VM in another VPC on the same host:\n" + head)
	out.WriteString(step("no flood", 0, false, -1, -1))
	for _, rate := range []int{1000, 2000, 5000, 10_000, 20_000, 50_000, 100_000} {
		out.WriteString(step(fmt.Sprintf("flood, %d/s", rate), rate, true, -1, -1))
	}
	out.WriteString(step("flood, all it can", 0, true, -1, -1))
	out.WriteString("\nThe same VM sends all it can, with a limit:\n" + head)
	for _, limit := range []int{1, 2, 5, 10, 20, 50} {
		w.limits[x.attached] = ovnlocal.Limit{Kpackets: limit}
		w.apply("h1")
		out.WriteString(step(fmt.Sprintf("limit %d000/s", limit), 0, true, -1, -1))
	}
	// Open vSwitch has a thread for each CPU, which takes the new flows that come from there.
	w.limits[x.attached] = ovnlocal.Limit{}
	w.apply("h1")
	last := runtime.NumCPU() - 1
	fmt.Fprintf(out, "\nThe flood comes from CPU 0. The other VM sends from CPU %d, or from CPU 0 too:\n%s", last, head)
	for _, rate := range []int{10_000, 20_000, 50_000, 100_000} {
		out.WriteString(step(fmt.Sprintf("apart, %d/s", rate), rate, true, 0, last))
		out.WriteString(step(fmt.Sprintf("same CPU, %d/s", rate), rate, true, 0, 0))
	}
	t.Logf("\n%s", out)
}

// What do security groups cost a host with 5,000 VMs in a VPC, and what does a packet pay for them? It is no test: it
// takes some minutes, prints two tables, and runs only if it is named.
func TestMeasureGroups(t *testing.T) {
	if !strings.Contains(flag.Lookup("test.run").Value.String(), "Measure") {
		t.Skip("make test-ovn RUN=TestMeasureGroups KEEP=1")
	}
	const members, groups, seconds = 5000, 20, 5
	defer func(d time.Duration) { patience = d }(patience)
	patience = 3 * time.Minute
	w := newWorld(t)
	from, to := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "two", "a2", 12, "h2")
	from.place()
	to.place()
	out := &strings.Builder{}

	var l net.Listener
	to.inside(func() (err error) { l, err = net.Listen("tcp", ":80"); return err })
	t.Cleanup(func() { _ = l.Close() })
	var arrived atomic.Int64
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				b := make([]byte, 1<<20)
				for {
					n, err := c.Read(b)
					arrived.Add(int64(n))
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	dial := func(at netip.Addr) net.Conn {
		var c net.Conn
		from.inside(func() (err error) {
			c, err = net.DialTimeout("tcp", netip.AddrPortFrom(at, 80).String(), 5*time.Second)
			return err
		})
		return c
	}
	fmt.Fprintf(out, "%d CPUs. Between VMs of two hosts:\n%-22s %14s %14s %18s\n", runtime.NumCPU(), "", "Gbit/s, IPv4", "Gbit/s, IPv6", "new connection, ms")
	packets := func(name string) {
		w.apply()
		fmt.Fprintf(out, "%-22s", name)
		for _, at := range []netip.Addr{to.v4, to.v6} {
			c := dial(at)
			arrived.Store(0)
			_ = c.SetDeadline(time.Now().Add(seconds * time.Second))
			for b := make([]byte, 1<<20); ; {
				if _, err := c.Write(b); err != nil {
					break
				}
			}
			fmt.Fprintf(out, " %14.1f", float64(arrived.Load())*8/seconds/1e9)
			_ = c.Close()
		}
		var took []time.Duration
		for range 1000 {
			began := time.Now()
			c := dial(to.v4)
			took = append(took, time.Since(began))
			_ = c.(*net.TCPConn).SetLinger(0)
			_ = c.Close()
		}
		slices.Sort(took)
		fmt.Fprintf(out, " %18.2f\n", took[len(took)/2].Seconds()*1000)
	}
	packets("without a group")
	w.group("a", "web", v1alpha1.GroupStateSpec{})
	w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: rule("web", "", on80("TCP"))})
	from.joins("web")
	to.joins("db")
	packets("with a group")

	// From here on only h1 hears of it. It has 20 VMs more, one in each group.
	fmt.Fprintf(out, "\nOne host with %d VMs, in a VPC with %d:\n", groups+1, members)
	median := func(what string, f func(i int)) {
		var took []time.Duration
		for i := range 10 {
			f(i)
			began := time.Now()
			w.apply("h1")
			took = append(took, time.Since(began))
		}
		slices.Sort(took)
		fmt.Fprintf(out, "%-42s median %6d ms, longest %6d ms\n", what, took[5].Milliseconds(), took[9].Milliseconds())
	}
	once := func(what string) {
		began := time.Now()
		w.apply("h1")
		took := time.Since(began)
		_, flows, _ := strings.Cut(on(t, "h1", "ovs-ofctl", "-O", "OpenFlow15", "dump-aggregate", "br-int"), "flow_count=")
		fmt.Fprintf(out, "%-42s %6d ms, then %s flows, %d MB for OVN and Open vSwitch\n", what, took.Milliseconds(), strings.TrimSpace(flows), memoryOf(t, "h1"))
	}
	name := func(i int) string { return fmt.Sprintf("g%d", i%groups) }
	here := map[int]*vm{}
	for i := range groups {
		here[i] = w.boot("a", []string{"one", "two"}[i%2], fmt.Sprintf("h%d", i), int32(100+i), "h1")
		here[i].place()
	}
	for i := range members - groups {
		w.vpcs["a"].Endpoints[fmt.Sprintf("m-%d", i)] = v1alpha1.EndpointSpec{
			VPC: "a", Subnet: "a-two", Number: int32(1000 + i), Place: &v1alpha1.Place{Host: "h2", Attachment: fmt.Sprintf("m-%d", i)},
			Addresses: []string{fmt.Sprintf("10.9.%d.%d", i/250, i%250+1), fmt.Sprintf("fd00:0:0:9::%x", i+1)},
		}
	}
	once("the others come, without groups")
	for i := range groups {
		w.group("a", name(i), v1alpha1.GroupStateSpec{Ingress: rule(name(i+1), "", on80("TCP"))})
		here[i].joins(name(i))
	}
	for i := range members - groups {
		(&vm{w: w, vpc: "a", name: fmt.Sprintf("m-%d", i)}).joins(name(i))
	}
	once(fmt.Sprintf("%d groups, each lets in one other", groups))
	median("nothing changes", func(int) {})
	median("a member elsewhere leaves or joins", func(i int) {
		(&vm{w: w, vpc: "a", name: "m-0"}).joins([][]string{{}, {name(0)}}[i%2]...)
	})
	median("a rule gets another port", func(i int) {
		w.group("a", name(0), v1alpha1.GroupStateSpec{Ingress: rule(name(1), "", v1alpha1.PortRange{Protocol: "TCP", Port: int32(81 + i)})})
	})
	median("a VM here leaves its group or joins it", func(i int) { here[1].joins([][]string{{}, {name(1)}}[i%2]...) })
	t.Logf("\n%s", out)
}

// memoryOf is what the programs of a host's OVN and Open vSwitch have in memory, in MB.
func memoryOf(t *testing.T, h string) (mb int) {
	t.Helper()
	for _, p := range []string{"ovsdb-nb", "ovsdb-sb", "ovn-northd", "ovn-controller", "ovs-vswitchd"} {
		b, err := os.ReadFile("/proc/" + strings.TrimSpace(output("systemctl", "show", "-P", "MainPID", h+"-"+p)) + "/status")
		must(t, err)
		_, kb, _ := strings.Cut(string(b), "VmRSS:")
		var n int
		_, err = fmt.Sscan(kb, &n)
		must(t, err)
		mb += n / 1024
	}
	return mb
}

// What do load balancers cost a host in a VPC with 5,000 VMs in 10 subnets, and what does a new connection pay for
// them? Does it hurt the others on a host if a VM knocks at one that refuses all? It is no test: it takes some minutes,
// prints three tables, and runs only if it is named.
func TestMeasureBalancers(t *testing.T) {
	if !strings.Contains(flag.Lookup("test.run").Value.String(), "Measure") {
		t.Skip("make test-ovn RUN=TestMeasureBalancers KEEP=1")
	}
	defer func(d time.Duration) { patience = d }(patience)
	patience = 3 * time.Minute
	w, c, _, targets := balancerWorld(t)
	x := w.boot("b", "one", "x", 11, "h1")
	x.place()
	out := &strings.Builder{}
	calls := func(what string, at netip.Addr, port uint16) {
		var took []time.Duration
		for range 2000 {
			began := time.Now()
			k, err := c.call(at, port)
			must(t, err)
			took = append(took, time.Since(began))
			_ = k.Close()
		}
		slices.Sort(took)
		fmt.Fprintf(out, "%-42s median %4d µs, 99 percent %4d µs\n", what, took[1000].Microseconds(), took[1980].Microseconds())
	}
	fmt.Fprintf(out, "%d CPUs. A new connection, until the first answer:\n", runtime.NumCPU())
	w.apply()
	calls("directly", targets[1].v4, 8080)
	w.balance("a", "lb", w.balancer("a", targets...))
	w.apply()
	w.healthy(targets...)
	calls("directly, in a VPC with a load balancer", targets[1].v4, 8080)
	calls("through the load balancer", vip4, 80)

	// Nobody is healthy. How long does DHCP take for a VM of another customer meanwhile?
	b := w.balancer("a", targets...)
	w.balance("a", "lb", b)
	w.apply()
	knock := func() func() int {
		stop, sent := make(chan struct{}), atomic.Int64{}
		var fd int
		c.inside(func() (err error) {
			fd, err = unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
			return err
		})
		var all sync.WaitGroup
		for i := range 2 {
			all.Go(func() {
				for port := uint16(1024 + i); ; port += 2 {
					select {
					case <-stop:
						return
					default:
					}
					if unix.Sendto(fd, segment(netip.AddrPortFrom(c.v4, max(port, 1024)), netip.AddrPortFrom(vip4, 80), syn), 0, &unix.SockaddrInet4{Addr: vip4.As4()}) == nil {
						sent.Add(1)
					}
				}
			})
		}
		return func() int { close(stop); all.Wait(); _ = unix.Close(fd); return int(sent.Load()) }
	}
	cpu := func() int {
		b, err := os.ReadFile("/proc/" + strings.TrimSpace(output("systemctl", "show", "-P", "MainPID", "h1-ovn-controller")) + "/stat")
		must(t, err)
		f := strings.Fields(string(b)[strings.LastIndex(string(b), ")")+1:])
		user, _ := strconv.Atoi(f[11])
		system, _ := strconv.Atoi(f[12])
		return user + system
	}
	fmt.Fprintf(out, "\nA VM knocks at a load balancer that refuses, all it can. A VM of another VPC gets its addresses by DHCP:\n")
	for _, how := range []string{"nobody knocks", "with the limit", "without a limit"} {
		if how == "without a limit" {
			on(t, "h1", "ovn-nbctl", "--wait=hv", "clear", "logical_switch", "a-one", "copp")
		} else {
			w.apply("h1")
		}
		end := func() int { return 0 }
		began, used := time.Now(), cpu()
		if how != "nobody knocks" {
			end = knock()
			time.Sleep(3 * time.Second)
		}
		asked := time.Now()
		lease := "none"
		if x.leased() == "" {
			lease = fmt.Sprintf("%d ms", time.Since(asked).Milliseconds())
		}
		time.Sleep(time.Second)
		n, took := end(), time.Since(began)
		fmt.Fprintf(out, "%-18s %8d a second, DHCP took %8s, ovn-controller used %3.0f %% of a CPU\n", how, int(float64(n)/took.Seconds()), lease, float64(cpu()-used)/took.Seconds())
	}
	w.apply("h1")

	// From here on only h1 hears of it: a VPC of its own, with 100 of the VMs here.
	const members, subnets, here = 5000, 10, 100
	v := ovnlocal.VPC{VPCStateSpec: v1alpha1.VPCStateSpec{Number: 1000, MTU: 1500}, Endpoints: map[string]v1alpha1.EndpointSpec{}}
	for s := range subnets {
		sub := v1alpha1.SubnetState{UID: types.UID(fmt.Sprintf("s%d", s)), Number: int32(1001 + s), IPv4: fmt.Sprintf("10.1.%d.0/22", 4*s), IPv6: fmt.Sprintf("fd00:0:1:%d::/64", s)}
		v.Subnets = append(v.Subnets, sub)
		a4, a6 := netip.MustParsePrefix(sub.IPv4).Addr().Next(), netip.MustParsePrefix(sub.IPv6).Addr().Next()
		for i := range members / subnets {
			a4, a6 = a4.Next(), a6.Next()
			e := v1alpha1.EndpointSpec{VPC: "v", Subnet: sub.UID, Number: int32(i + 10), Addresses: []string{a4.String(), a6.String()}, Place: &v1alpha1.Place{Host: "h2", Attachment: "at"}}
			if i < here/subnets {
				e.Place.Host = "h1"
			}
			v.Endpoints[fmt.Sprintf("e%d-%d", s, i)] = e
		}
	}
	w.vpcs = map[types.UID]ovnlocal.VPC{"v": v}
	var ports []string
	for s := range subnets {
		for i := range here / subnets {
			n := fmt.Sprintf("e%d-%d", s, i)
			ports = append(ports, "--", "add-port", "br-int", "i-"+n, "--", "set", "interface", "i-"+n, "type=internal", "external_ids:iface-id="+n, "external_ids:iface-id-ver=at")
			t.Cleanup(func() { output("lab", "on", "h1", "ovs-vsctl", "--if-exists", "del-port", "i-"+n) })
		}
	}
	w.apply("h1")
	on(t, "h1", append([]string{"ovs-vsctl"}, ports[1:]...)...)
	flows := func() int {
		_, n, _ := strings.Cut(on(t, "h1", "ovs-ofctl", "-O", "OpenFlow15", "dump-aggregate", "br-int"), "flow_count=")
		f, err := strconv.Atoi(strings.TrimSpace(n))
		must(t, err)
		return f
	}
	on(t, "h1", "ovn-nbctl", "--wait=hv", "sync")
	none := flows()
	// The agent waits for Open vSwitch, also after no change.
	var idle []time.Duration
	for range 5 {
		began := time.Now()
		w.apply("h1")
		idle = append(idle, time.Since(began))
	}
	slices.Sort(idle)
	fmt.Fprintf(out, "\nOne host with %d VMs, in a VPC with %d in %d subnets: %d flows, %d MB for OVN and Open vSwitch\n", here, members, subnets, none, memoryOf(t, "h1"))
	fmt.Fprintf(out, "The times are those beyond the %d ms that the agent takes if nothing changes\n", idle[2].Milliseconds())
	fmt.Fprintf(out, "%-34s %14s %14s %8s %10s %12s %12s\n", "load balancers, targets of each", "flows more", "we count", "MB", "all come", "one is ill", "one is new")
	spec := func(lb, n int) v1alpha1.BalancerStateSpec {
		b := v1alpha1.BalancerStateSpec{VPC: "v", Subnet: "s0", Addresses: []string{fmt.Sprintf("10.1.3.%d", 1+lb%250), fmt.Sprintf("fd00:0:1:0::f%x", lb)}, Ports: []v1alpha1.BalancerPort{{Protocol: "TCP", Port: int32(80 + lb/250), TargetPort: int32(30000 + lb)}}}
		for i := range n {
			e := fmt.Sprintf("e%d-%d", i%subnets, (lb+i/subnets)%(members/subnets))
			b.Targets = append(b.Targets, v1alpha1.BalancerTarget{Endpoint: types.UID(e), Healthy: b.ChecksOf(v.Endpoints[e].Addresses)})
		}
		for s := range subnets {
			b.Sources = append(b.Sources, v1alpha1.CheckSource{Subnet: types.UID(fmt.Sprintf("s%d", s)), Addresses: []string{fmt.Sprintf("10.1.%d.250", 4*s+3), fmt.Sprintf("fd00:0:1:%d::fe", s)}})
		}
		return b
	}
	for _, n := range [][2]int{{1, 10}, {100, 10}, {1000, 10}, {100, 100}, {100, 250}} {
		counted := 0
		for lb := range n[0] {
			b := spec(lb, n[1])
			counted += len(b.Addresses) * len(b.Ports) * (2*subnets + 2 + len(b.Targets))
			w.balance("v", types.UID(fmt.Sprintf("lb-%d", lb)), b)
		}
		time.Sleep(time.Second)
		began := time.Now()
		w.apply("h1")
		come := time.Since(began)
		var ill, fresh []time.Duration
		for i := range 10 {
			b := spec(0, n[1])
			if i%2 == 0 {
				b.Targets[1].Healthy = nil
			}
			w.balance("v", "lb-0", b)
			began := time.Now()
			w.apply("h1")
			ill = append(ill, time.Since(began))
		}
		for i := range 5 {
			w.balance("v", "new", spec(n[0]+i, n[1]))
			began := time.Now()
			w.apply("h1")
			fresh = append(fresh, time.Since(began))
		}
		slices.Sort(ill)
		slices.Sort(fresh)
		now := w.vpcs["v"]
		delete(now.Balancers, "new")
		w.apply("h1")
		on(t, "h1", "ovn-nbctl", "--wait=hv", "sync")
		fmt.Fprintf(out, "%-34s %14d %14d %8d %7d ms %9d ms %9d ms\n", fmt.Sprintf("%d, %d", n[0], n[1]), flows()-none, counted, memoryOf(t, "h1"), (come - idle[2]).Milliseconds(), (ill[5] - idle[2]).Milliseconds(), (fresh[2] - idle[2]).Milliseconds())
		now.Balancers = nil
		w.vpcs["v"] = now
		w.apply("h1")
	}
	t.Logf("\n%s", out)
}
