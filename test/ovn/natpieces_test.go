// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// enter puts an open TCP connection into the kernel's table, as if somebody had made it: the n-th of the block of a mapping. It is there twice, as Open vSwitch and Linux have it.
func enter(m nat.Mapping, n int, to netip.AddrPort) error {
	port := func(kind int, p uint16) *nl.RtAttr { return nl.NewRtAttr(kind, binary.BigEndian.AppendUint16(nil, p)) }
	four := func(kind int, n uint32) *nl.RtAttr { return nl.NewRtAttr(kind, binary.BigEndian.AppendUint32(nil, n)) }
	nest := func(kind int, in ...*nl.RtAttr) *nl.RtAttr {
		a := nl.NewRtAttr(kind|unix.NLA_F_NESTED, nil)
		for _, x := range in {
			a.AddChild(x)
		}
		return a
	}
	family, source := unix.AF_INET, 1
	if m.Inner.Is6() {
		family, source = unix.AF_INET6, 3
	}
	tuple := func(kind int, from, to netip.AddrPort) *nl.RtAttr {
		return nest(kind, nest(1, nl.NewRtAttr(source, from.Addr().AsSlice()), nl.NewRtAttr(source+1, to.Addr().AsSlice())),
			nest(2, nl.NewRtAttr(1, []byte{unix.IPPROTO_TCP}), port(2, from.Port()), port(3, to.Port())))
	}
	enter := func(zone int, from, by netip.AddrPort) error {
		r := nl.NewNetlinkRequest(unix.NFNL_SUBSYS_CTNETLINK<<8, unix.NLM_F_CREATE|unix.NLM_F_EXCL|unix.NLM_F_ACK)
		r.AddData(&nl.Nfgenmsg{NfgenFamily: uint8(family)})
		r.AddData(tuple(1, from, to))
		r.AddData(tuple(2, to, by))
		if zone != 0 {
			r.AddData(port(18, uint16(zone)))
		}
		r.AddData(four(3, 2|4|8)) // it has an answer
		r.AddData(four(7, 3600))
		r.AddData(nest(4, nest(1, nl.NewRtAttr(1, []byte{3})))) // established
		_, err := r.Execute(unix.NETLINK_NETFILTER, 0)
		return err
	}
	inner, local := netip.AddrPortFrom(m.Inner, m.First+uint16(n)), netip.AddrPortFrom(nat.DefaultLocals.Address(m.Local, m.Inner.Is4()), m.First+uint16(n))
	return errors.Join(enter(ovnlocal.FirstZone-1+m.VPC, inner, local), enter(0, local, netip.AddrPortFrom(m.Address, m.First+uint16(n%m.Size()))))
}

// What does it cost that blocks grow? It is no test: it prints numbers, and runs only if it is named.
func TestMeasureBlocks(t *testing.T) {
	if f := flag.Lookup("test.run"); f == nil || !strings.Contains(f.Value.String(), "TestMeasureBlocks") {
		t.Skip("make test-ovn RUN=TestMeasureBlocks KEEP=1 MEASURE_CPUS=4")
	}
	run(t, "sysctl", "-qw", "net.netfilter.nf_conntrack_max=1000000", "net.netfilter.nf_conntrack_buckets=262144")
	w := newNATWorld(t)
	a := w.boot("a", "one", "a1", 11, "h1")
	a.place()
	w.give(a, 0)
	w.translate("h1")
	tr := w.translators["h1"]
	median := func(name string, n int, f func() error) {
		t.Helper()
		var took []time.Duration
		must(t, in("h1", func() error {
			for range n {
				began := time.Now()
				if err := f(); err != nil {
					return err
				}
				took = append(took, time.Since(began))
			}
			return nil
		}))
		slices.Sort(took)
		t.Logf("  %-60s %10s, the slowest of %d %s", name, took[n/2].Round(10*time.Microsecond), n, took[n-1].Round(10*time.Microsecond))
	}
	connect := func(name string) {
		took := a.opens(netip.AddrPortFrom(server4, 7), 1000)
		t.Logf("  %-60s %10s, 99 of 100 below %s", name, took[500], took[990])
	}
	connect("a new connection, with 1 VM")

	// 1,000 VMs with 64+64+128+256+512 ports, on two addresses, and with IPv4 and IPv6.
	s := w.stateOf("h1")
	s.Mappings = slices.Clone(s.Mappings)
	var all []nat.Mapping
	for i := range 1000 {
		vpc := 2 + i%10
		for _, v4 := range []bool{true, false} {
			inner := netip.AddrFrom4([4]byte{10, 7, byte(i / 250), byte(i % 250)})
			if !v4 {
				inner = netip.AddrFrom16([16]byte{0: 0xfd, 13: 7, 14: byte(i / 250), 15: byte(i % 250)})
			}
			at := i * 1024
			for _, size := range []int{64, 64, 128, 256, 512} {
				public := publicOf("h1", v4).As16()
				public[14], public[15] = public[14]^byte(at>>16), public[15]+byte(at>>12)
				all = append(all, nat.Mapping{VPC: vpc, Inner: inner, Block: nat.Block{Address: netip.AddrFrom16(public).Unmap(), First: uint16(1024 + at%61440), Last: uint16(1024 + at%61440 + size - 1)}, Local: i + 2})
				at += size
			}
		}
		if i < 10 {
			s.VPCs = append(s.VPCs, vpc)
		}
	}
	s.Mappings = append(s.Mappings, all...)
	apply := func() error {
		if err := tr.Apply(w.ctx(), s); err != nil && !strings.Contains(err.Error(), nat.ErrNoPort.Error()) {
			return err
		}
		return nil
	}
	median("the rules of 1,000 VMs with 5 blocks each, v4 and v6", 1, apply)
	median("the same again, nothing changed", 5, apply)
	connect("a new connection, with 1,001 VMs")

	filled := 0
	for _, n := range []int{0, 50_000, 200_000} {
		var entries []func() error
		for ; filled < n; filled++ { // 200 for each VM, half of them IPv6, to 5 destinations
			m := all[filled%(len(all))]
			to := server4
			if m.Inner.Is6() {
				to = server6
			}
			k := filled / len(all)
			entries = append(entries, func() error { return enter(m, k, netip.AddrPortFrom(to, uint16(5000+k%5))) })
		}
		must(t, in("h1", func() error {
			for _, f := range entries {
				if err := f(); err != nil {
					return err
				}
			}
			return nil
		}))
		t.Logf("With %s connections:", strings.TrimSpace(on(t, "h1", "cat", "/proc/sys/net/netfilter/nf_conntrack_count")))
		median("who is busy", 20, func() error { _, err := tr.Busy(w.ctx()); return err })
		for _, of := range []int{1, 2, 4} {
			some := []nat.From{}
			for i := range of {
				some = append(some, all[i*10].From())
			}
			median(fmt.Sprintf("the connections of %d VMs", of), 10, func() error {
				u, err := tr.Use(w.ctx(), some)
				if err == nil && n > 0 && len(u.Most) != of {
					t.Errorf("found %d of %d: %v", len(u.Most), of, u)
				}
				return err
			})
		}
		median("all connections", 10, func() error { _, err := tr.Use(w.ctx(), nil); return err })
		s.Mappings = s.Mappings[:len(s.Mappings)-1]
		median("one block goes", 1, apply)
		connect("a new connection")
	}
	run(t, "ip", "netns", "exec", "h1", "conntrack", "-F") // to end each by itself takes longer than the clean-up may
}
