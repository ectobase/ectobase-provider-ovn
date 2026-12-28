// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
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
