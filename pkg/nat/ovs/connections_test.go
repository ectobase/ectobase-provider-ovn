// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// entryOf is what the kernel says of a connection with UDP over IPv4.
func entryOf(vpc int, mark uint32, sent, back [2]netip.AddrPort) []byte {
	side := func(kind int, s [2]netip.AddrPort) []byte {
		a := nl.NewRtAttr(kind|unix.NLA_F_NESTED, nil)
		ip := a.AddRtAttr(ctaIP|unix.NLA_F_NESTED, nil)
		ip.AddRtAttr(1, s[0].Addr().AsSlice())
		ip.AddRtAttr(2, s[1].Addr().AsSlice())
		p := a.AddRtAttr(2|unix.NLA_F_NESTED, nil)
		p.AddRtAttr(1, []byte{unix.IPPROTO_UDP})
		p.AddRtAttr(2, binary.BigEndian.AppendUint16(nil, s[0].Port()))
		p.AddRtAttr(3, binary.BigEndian.AppendUint16(nil, s[1].Port()))
		return a.Serialize()
	}
	m := []byte{unix.AF_INET, 0, 0, 0}
	m = append(append(m, side(ctaOriginal, sent)...), side(ctaReply, back)...)
	m = append(m, nl.NewRtAttr(ctaMark, binary.BigEndian.AppendUint32(nil, mark)).Serialize()...)
	return append(m, nl.NewRtAttr(ctaBothZones, binary.BigEndian.AppendUint16(nil, zoneOf(vpc))).Serialize()...)
}

// Whose a connection is goes by its mark, as two VPCs, and the outside, may have the same addresses. What has none, or not that of its port, is nobody's. But it is found with its VM, so that the agent can end it.
func TestWhoseConnection(t *testing.T) {
	at := netip.MustParseAddrPort
	inner, shared, server := netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("198.51.100.1"), at("203.0.113.9:7")
	one := func(inner netip.Addr, first uint16) nat.Mapping {
		return nat.Mapping{VPC: 1, Inner: inner, Block: nat.Block{Address: shared, First: first, Last: first + 63}, Public: true}
	}
	whole := nat.Mapping{VPC: 1, Inner: netip.MustParseAddr("198.51.100.7"), Block: nat.Block{Address: netip.MustParseAddr("198.51.100.7"), Last: 65535}, Public: true}
	a, b := one(inner, 1024), one(shared, 2048)
	tr := &Translator{Config: nat.Config{Locals: nat.DefaultLocals}}
	has := tr.blocksOf([]nat.Mapping{a, b, whole, {VPC: 1, Inner: inner, Block: block("203.0.113.1", 40000), Local: 8}})
	local := netip.AddrPortFrom(nat.DefaultLocals.Address(8, true), 5)
	for _, c := range []struct {
		what       string
		mark       uint32
		sent, back [2]netip.AddrPort
		of         netip.Addr
		stays      bool
	}{
		{"by a block", byVM | blockOf(a.Block), [2]netip.AddrPort{at("10.0.0.5:5"), server}, [2]netip.AddrPort{server, at("198.51.100.1:1030")}, inner, true},
		{"by a block that it does not have", byVM | blockOf(block("198.51.100.1", 1088)), [2]netip.AddrPort{at("10.0.0.5:5"), server}, [2]netip.AddrPort{server, at("198.51.100.1:1090")}, inner, false},
		{"by the host", byVM, [2]netip.AddrPort{at("10.0.0.5:5"), server}, [2]netip.AddrPort{server, local}, inner, true},
		{"begun just as the one before it ended", byVM, [2]netip.AddrPort{at("10.0.0.5:5"), server}, [2]netip.AddrPort{server, at("10.0.0.5:5")}, inner, false},
		{"without a mark", 0, [2]netip.AddrPort{at("10.0.0.5:5"), server}, [2]netip.AddrPort{server, at("10.0.0.5:5")}, inner, false},
		{"the same address inside", byVM | blockOf(b.Block), [2]netip.AddrPort{at("198.51.100.1:5"), server}, [2]netip.AddrPort{server, at("198.51.100.1:2050")}, shared, true},
		{"the same address inside, and it was not translated", byVM, [2]netip.AddrPort{at("198.51.100.1:2050"), server}, [2]netip.AddrPort{server, at("198.51.100.1:2050")}, shared, false},
		{"the same address inside, and the port is of no block", byVM | blockOf(b.Block), [2]netip.AddrPort{at("198.51.100.1:5"), server}, [2]netip.AddrPort{server, at("198.51.100.1:5")}, shared, false},
		{"its own address, by the VM", byVM | blockOf(whole.Block), [2]netip.AddrPort{at("198.51.100.7:5"), server}, [2]netip.AddrPort{server, at("198.51.100.7:5")}, whole.Inner, true},
		{"its own address, by the outside", byOutside | blockOf(whole.Block), [2]netip.AddrPort{server, at("198.51.100.7:5")}, [2]netip.AddrPort{at("198.51.100.7:5"), server}, whole.Inner, true},
	} {
		x := tr.read(entryOf(1, c.mark, c.sent, c.back))
		if x == nil || x.vpc != 1 || x.inner != c.of {
			t.Errorf("%s: it is %+v", c.what, x)
			continue
		}
		if who, _, stays := has.of(x); stays != c.stays || who != (nat.From{VPC: 1, Inner: c.of}) {
			t.Errorf("%s: it is that of %v, and stays: %t", c.what, who, stays)
		}
	}
}

// Who reads the table has seen all of it, or hears that it has not.
func TestUninterrupted(t *testing.T) {
	other := errors.New("another one")
	for what, c := range map[string]struct {
		answers []error
		want    error
		reads   int
	}{
		"at once":            {[]error{nil}, nil, 1},
		"with the third":     {[]error{nl.ErrDumpInterrupted, nl.ErrDumpInterrupted, nil}, nil, 3},
		"another error":      {[]error{nl.ErrDumpInterrupted, other}, other, 2},
		"interrupted always": {slices.Repeat([]error{nl.ErrDumpInterrupted}, 9), nl.ErrDumpInterrupted, 5},
	} {
		reads := 0
		err := uninterrupted(func() error { reads++; return c.answers[reads-1] })
		if !errors.Is(err, c.want) || reads != c.reads {
			t.Errorf("%s: %v after %d reads", what, err, reads)
		}
	}
}
