// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// kernelMemory is what the kernel has for itself, in kB.
func kernelMemory(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile("/proc/meminfo")
	must(t, err)
	n, err := strconv.Atoi(regexp.MustCompile(`SUnreclaim:\s+(\d+)`).FindStringSubmatch(string(b))[1])
	must(t, err)
	return n
}

// swallow takes connections in a network namespace, and all that they bring.
func swallow(t *testing.T, ns string, at string) {
	t.Helper()
	var l net.Listener
	must(t, in(ns, func() (err error) {
		l, err = net.Listen("tcp", at)
		return err
	}))
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		}
	}()
}

// stream sends for some seconds over one connection, and returns Gbit/s.
func (g *vm) stream(to netip.AddrPort, d time.Duration) float64 {
	g.w.t.Helper()
	var c net.Conn
	g.inside(func() (err error) {
		c, err = net.DialTimeout("tcp", to.String(), 2*time.Second)
		return err
	})
	defer func() { _ = c.Close() }()
	b := make([]byte, 1<<20)
	n, began := 0, time.Now()
	for time.Since(began) < d {
		k, err := c.Write(b)
		must(g.w.t, err)
		n += k
	}
	return float64(n) * 8 / time.Since(began).Seconds() / 1e9
}

// opens makes this many connections one after the other, closes each at once, and says how long one took.
func (g *vm) opens(to netip.AddrPort, n int) (took []time.Duration) {
	g.w.t.Helper()
	g.inside(func() error {
		for range n {
			began := time.Now()
			c, err := net.DialTimeout("tcp", to.String(), 2*time.Second)
			if err != nil {
				return err
			}
			took = append(took, time.Since(began))
			_ = c.(*net.TCPConn).SetLinger(0)
			_ = c.Close()
		}
		return nil
	})
	slices.Sort(took)
	return took
}

// What does the way out cost? It is no test: it prints numbers, and runs only if it is named.
func TestMeasureWayOut(t *testing.T) {
	if f := flag.Lookup("test.run"); f == nil || !strings.Contains(f.Value.String(), "TestMeasureWayOut") {
		t.Skip("make test-ovn RUN=TestMeasureWayOut KEEP=1 MEASURE_CPUS=4")
	}
	var limit unix.Rlimit
	must(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &limit))
	limit.Cur = limit.Max
	must(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
	w := newNATWorld(t)
	a, b, c := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h1"), w.boot("a", "one", "a3", 13, "h2")
	for _, g := range []*vm{a, b, c} {
		g.place()
	}
	w.give(a, 0)
	w.translate("h1", "h2")
	a.reaches(b, "vm-a2")
	a.reaches(c, "vm-a3")

	swallow(t, outNS, ":5001")
	t.Log("Connections to one destination, with 1024 ports:")
	for _, to := range []netip.Addr{server4, other4, server6} {
		var failed []int
		open, slowest := 0, time.Duration(0)
		var first, last time.Duration
		var all []net.Conn
		for i := range 1100 {
			began := time.Now()
			var k net.Conn
			var err error
			g := a
			g.inside(func() error {
				d := net.Dialer{Timeout: 100 * time.Millisecond}
				k, err = d.Dial("tcp", netip.AddrPortFrom(to, 5001).String())
				return nil
			})
			took := time.Since(began)
			if err != nil {
				failed = append(failed, i)
				continue
			}
			if open++; open <= 100 {
				first += took / 100
			}
			last, slowest = took, max(slowest, took)
			all = append(all, k)
		}
		t.Logf("  %s: %d open of 1100 tries. The first that failed was number %v. One took %s at first, the last one %s, the slowest %s",
			to, open, failed[:min(1, len(failed))], first, last, slowest)
		for _, k := range all {
			_ = k.(*net.TCPConn).SetLinger(0)
			_ = k.Close()
		}
	}

	swallow(t, b.ns, ":5001")
	swallow(t, c.ns, ":5001")
	ways := []struct {
		name string
		to   netip.Addr
	}{{"to the outside, IPv4", server4}, {"to the outside, IPv6", server6}, {"in the VPC, same host, IPv4", b.v4}, {"in the VPC, same host, IPv6", b.v6},
		{"in the VPC, other host, IPv4", c.v4}, {"in the VPC, other host, IPv6", c.v6}}
	t.Log("One TCP connection, in Gbit/s, three runs. And a new connection, median and the slowest of a hundred, of 500:")
	for _, x := range ways {
		at := netip.AddrPortFrom(x.to, 5001)
		var rates []string
		for range 3 {
			rates = append(rates, fmt.Sprintf("%.1f", a.stream(at, 2*time.Second)))
		}
		time.Sleep(11 * time.Second) // until then the kernel remembers those that ended
		took := a.opens(at, 500)
		t.Logf("  %-30s %s    %s %s", x.name, strings.Join(rates, " "), took[250], took[495])
	}

	t.Log("The rules of a host, by how many VMs have a block (each IPv4 and IPv6, in 10 VPCs):")
	tr := w.translators["h2"]
	free := 0
	for _, n := range []int{0, 24, 128, 500} {
		var s nat.State
		for i := range n {
			block := nat.Block{Address: publicOf("h2", true), First: uint16(1024 + i*64), Last: uint16(1024 + i*64 + 63)}
			six := block
			six.Address = publicOf("h2", false)
			number := 1 + i%10
			s.Mappings = append(s.Mappings, nat.Mapping{VPC: number, Inner: netip.AddrFrom4([4]byte{10, 0, 1, byte(i / 10)}), Block: block, Local: i + 1},
				nat.Mapping{VPC: number, Inner: netip.MustParseAddr(fmt.Sprintf("fd00::%x", i/10)), Block: six, Local: i + 1})
			if i < 10 {
				s.VPCs = append(s.VPCs, number)
			}
		}
		began := time.Now()
		must(t, in("h2", func() error {
			if err := tr.Apply(w.ctx(), s); err != nil && n == 0 {
				return err
			}
			return nil
		}))
		took := time.Since(began)
		lines := strings.Count(on(t, "h2", "nft", "list", "table", "inet", "ectobase-nat"), "\n")
		time.Sleep(time.Second)
		memory := kernelMemory(t)
		if n == 0 {
			free = memory
		}
		t.Logf("  %4d VMs: %4d lines of rules, %6d kB of the kernel more than without, %s to write", n, lines, memory-free, took)
	}
	must(t, in("h2", func() error { return tr.Apply(w.ctx(), nat.State{}) }))

	t.Log("The agent's look at the connections, by how many there are:")
	u := a.socket(":0")
	defer func() { _ = u.Close() }()
	filled := 0
	for _, n := range []int{0, 10_000, 30_000, 100_000} {
		before := kernelMemory(t)
		for ; filled < n; filled++ {
			_, _ = u.WriteToUDPAddrPort([]byte("x"), netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(1 + filled/50000)}), uint16(1000+filled%50000)))
			if filled%200 == 0 {
				time.Sleep(4 * time.Millisecond)
			}
		}
		began := time.Now()
		must(t, in("h1", func() error { _, err := w.translators["h1"].Use(w.ctx(), nil); return err }))
		took := time.Since(began)
		count := strings.TrimSpace(on(t, "h1", "cat", "/proc/sys/net/netfilter/nf_conntrack_count"))
		t.Logf("  %7s: %s, and %d kB of the kernel more than the step before", count, took, kernelMemory(t)-before)
	}
}
