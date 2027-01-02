// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// The kernel's names (linux/netfilter/nfnetlink_conntrack.h).
const (
	ctaOriginal, ctaReply, ctaID = 1, 2, 12
	ctaState, ctaFilter          = 4, 25
	ctaMark, ctaBothZones        = 8, 18
	ctaTCP, ctaTCPState          = 1, 1
	ctaFilterOriginal            = 1
	ctaFilterReply               = 2
	filterSource                 = 1 << 0
	stateTimeWait, stateClose    = 7, 8
	ctaIP, ctaProto, ctaZone     = 1, 2, 3
	ctaSource4, ctaTo4           = 1, 2
	ctaSource6, ctaTo6           = 3, 4
	ctaNumber                    = 1
	ctaSourcePort, ctaToPort     = 2, 3
	ctaPing4, ctaPing6           = 4, 7
	msgGet, msgDelete            = 1, 2
)

// connection is one of a VPC, in the kernel's table. One that leaves with an address of the host is there twice: in the zone of its VPC, where Open vSwitch translates it to the address that
// the VM has on the host (nat.Local), and without a zone but for what the VM sends (sentByVMs), where Linux translates that to its block.
type connection struct {
	linux    bool // it is the half of Linux
	vpc      int  // the number, by the zone. 0 with linux
	protocol uint8
	inner    netip.Addr // of the VM, or with linux what it has on the host
	to       netip.Addr
	toPort   uint16
	public   netip.Addr // where the answers go
	port     uint16
	mark     uint32 // who began it, and by which block (flows.go). 0 with linux
	over     bool   // with TCP: it has ended, and the kernel gives its port to a new one if there is no other

	family             uint8
	original, id, zone []byte // as the kernel said it
}

type tuple struct {
	source, to         netip.Addr
	protocol           uint8
	sourcePort, toPort uint16
	ping               uint16
	zone               uint16
}

func tupleOf(b []byte) (t tuple) {
	port := func(v []byte) uint16 {
		if len(v) < 2 {
			return 0
		}
		return binary.BigEndian.Uint16(v)
	}
	nft.Attributes(b, func(kind uint16, v, _ []byte) {
		switch kind {
		case ctaZone:
			t.zone = port(v)
		case ctaIP:
			nft.Attributes(v, func(kind uint16, v, _ []byte) {
				switch a, _ := netip.AddrFromSlice(v); kind {
				case ctaSource4, ctaSource6:
					t.source = a
				case ctaTo4, ctaTo6:
					t.to = a
				}
			})
		case ctaProto:
			nft.Attributes(v, func(kind uint16, v, _ []byte) {
				switch kind {
				case ctaNumber:
					t.protocol = v[0]
				case ctaSourcePort:
					t.sourcePort = port(v)
				case ctaToPort:
					t.toPort = port(v)
				case ctaPing4, ctaPing6:
					t.ping = port(v)
				}
			})
		}
	})
	return t
}

// read returns the connection of a message, or nil if it is not of a VPC.
func (t *Translator) read(m []byte) *connection {
	if len(m) < nl.SizeofNfgenmsg {
		return nil
	}
	c := &connection{family: m[0]}
	var reply []byte
	both := 0
	nft.Attributes(m[nl.SizeofNfgenmsg:], func(kind uint16, v, whole []byte) {
		switch kind {
		case ctaOriginal:
			c.original = whole
		case ctaReply:
			reply = v
		case ctaState:
			nft.Attributes(v, func(kind uint16, v, _ []byte) {
				if kind == ctaTCP {
					nft.Attributes(v, func(kind uint16, v, _ []byte) {
						if kind == ctaTCPState && len(v) > 0 {
							c.over = v[0] == stateTimeWait || v[0] == stateClose
						}
					})
				}
			})
		case ctaID:
			c.id = whole
		case ctaMark:
			c.mark = binary.BigEndian.Uint32(v)
		case ctaBothZones:
			c.zone = whole
			both = int(binary.BigEndian.Uint16(v))
		}
	})
	if len(c.original) < 4 {
		return nil
	}
	sent := tupleOf(c.original[4:])
	for _, first := range []int{ovnlocal.FirstZone, ovnlocal.FirstDNSZone} {
		if v := both - first + 1; 1 <= v && v <= nat.MaxVPCs {
			c.vpc = v
		}
	}
	c.linux = both == 0 && t.Locals.Number(sent.source) != 0
	if c.vpc == 0 && !c.linux {
		return nil
	}
	back := tupleOf(reply)
	if c.mark&byOutside != 0 && !c.linux {
		c.protocol, c.inner, c.to, c.toPort, c.public, c.port = sent.protocol, back.source, sent.source, sent.sourcePort, sent.to, sent.toPort
		if c.protocol == unix.IPPROTO_ICMP || c.protocol == unix.IPPROTO_ICMPV6 {
			c.port = sent.ping
		}
		return c
	}
	c.protocol, c.inner, c.to, c.toPort, c.public, c.port = sent.protocol, sent.source, sent.to, sent.toPort, back.to, back.toPort
	if c.protocol == unix.IPPROTO_ICMP || c.protocol == unix.IPPROTO_ICMPV6 {
		c.port = back.ping
	}
	return c
}

func request(kind, flags int, family uint8) *nl.NetlinkRequest {
	r := nl.NewNetlinkRequest(unix.NFNL_SUBSYS_CTNETLINK<<8|kind, flags)
	r.AddData(&nl.Nfgenmsg{NfgenFamily: family, Version: nl.NFNETLINK_V0})
	return r
}

// connectionsOf calls f for each connection of these, or with nil for each of a VPC and of Linux for one. numbers are those that they have on the host. What f gets is only good until it returns.
func (t *Translator) connectionsOf(ctx context.Context, of []nat.From, numbers map[nat.From]int, f func(*connection) error) error {
	// Each read walks through all buckets. For one address these are up to four, and all takes two. With 100,000 connections two addresses by themselves would
	// take longer than all, and with 800,000 about as long.
	if len(of) == 1 {
		x, family := of[0], netlink.FAMILY_V4
		if x.Inner.Is6() {
			family = netlink.FAMILY_V6
		}
		asked := []netip.Addr{x.Inner}
		if n := numbers[x]; n != 0 {
			asked = append(asked, t.Locals.Address(n, x.Inner.Is4()))
		}
		for _, a := range asked {
			some := func(c *connection) error {
				if c.inner != a || !c.linux && c.from() != x {
					return nil
				}
				return f(c)
			}
			if err := t.dump(ctx, family, a, ctaOriginal, some); err != nil {
				return err
			}
			// What somebody outside began.
			if err := t.dump(ctx, family, a, ctaReply, some); err != nil {
				return err
			}
		}
		return nil
	}
	some := f
	if of != nil {
		mine := map[nat.From]bool{}
		for _, x := range of {
			mine[x] = true
			if n := numbers[x]; n != 0 {
				mine[nat.From{Inner: t.Locals.Address(n, x.Inner.Is4())}] = true
			}
		}
		some = func(c *connection) error {
			if mine[c.from()] {
				return f(c)
			}
			return nil
		}
	}
	for _, family := range []int{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		if err := t.dump(ctx, family, netip.Addr{}, 0, some); err != nil {
			return err
		}
	}
	return nil
}

// dump reads a family of the table. With from, it reads what comes from this address, in whatever VPC, by the first packet or by the answer (side). The
// kernel walks through all for that too, but it writes only these.
func (t *Translator) dump(ctx context.Context, family int, from netip.Addr, side int, f func(*connection) error) error {
	return uninterrupted(func() error {
		var wrong error
		r := request(msgGet, unix.NLM_F_DUMP, uint8(family)) //nolint:gosec // a family
		if from.IsValid() {
			kind := ctaSource4
			if from.Is6() {
				kind = ctaSource6
			}
			flags := ctaFilterOriginal
			if side == ctaReply {
				flags = ctaFilterReply
			}
			tuple, filter := nl.NewRtAttr(side|unix.NLA_F_NESTED, nil), nl.NewRtAttr(ctaFilter|unix.NLA_F_NESTED, nil)
			tuple.AddRtAttr(ctaIP|unix.NLA_F_NESTED, nil).AddRtAttr(kind, from.AsSlice())
			filter.AddRtAttr(flags, nl.Uint32Attr(filterSource))
			r.AddData(tuple)
			r.AddData(filter)
		}
		err := r.ExecuteIter(unix.NETLINK_NETFILTER, 0, func(m []byte) bool {
			if c := t.read(m); c != nil {
				wrong = f(c)
			}
			return wrong == nil && ctx.Err() == nil
		})
		if wrong != nil || ctx.Err() != nil {
			return errors.Join(wrong, ctx.Err())
		}
		return err
	})
}

// uninterrupted reads the table from the beginning if it changed meanwhile, a few times. If it still does, that is an error: a connection that nobody saw would go on after its
// address is somebody else's. The next pass tries again.
func uninterrupted(read func() error) (err error) {
	for range 5 {
		if err = read(); !errors.Is(err, nl.ErrDumpInterrupted) {
			return err
		}
	}
	return fmt.Errorf("the kernel's table of connections changed each time that it was read: %w", err)
}

func (c *connection) end() error {
	r := request(msgDelete, unix.NLM_F_ACK, c.family)
	r.AddRawData(slices.Concat(padded(c.original), padded(c.id), padded(c.zone)))
	_, err := r.Execute(unix.NETLINK_NETFILTER, 0)
	if errors.Is(err, syscall.ENOENT) { // it ended by itself
		return nil
	}
	return err
}

// copied is good for longer than the read that it is from.
func (c *connection) copied() *connection {
	c.original, c.id, c.zone = padded(c.original), padded(c.id), padded(c.zone)
	return c
}

func padded(b []byte) []byte { return append(append([]byte{}, b...), make([]byte, (4-len(b)%4)%4)...) }

// from is whose it is. With linux it has no VPC.
func (c *connection) from() nat.From { return nat.From{VPC: c.vpc, Inner: c.inner} }

// blocks are those of each address of a VPC, and who has which on the host.
type blocks struct {
	locals   nat.Locals
	mappings map[nat.From][]nat.Mapping
	numbers  map[nat.From]int
	whose    map[netip.Addr]nat.From
}

func (t *Translator) blocksOf(all []nat.Mapping) blocks {
	b := blocks{t.Locals, map[nat.From][]nat.Mapping{}, map[nat.From]int{}, map[netip.Addr]nat.From{}}
	for _, m := range all {
		b.mappings[m.From()] = append(b.mappings[m.From()], m)
		if m.Local != 0 && !m.Public {
			b.numbers[m.From()], b.whose[t.Locals.Address(m.Local, m.Inner.Is4())] = m.Local, m.From()
		}
	}
	return b
}

// of is whose a connection is, and the block that it goes by. For the half in Open vSwitch of one that leaves by Linux, that is none: Linux says it.
func (b blocks) of(c *connection) (nat.From, nat.Block, bool) {
	from, there := c.from(), true
	if c.linux {
		from, there = b.whose[c.inner]
	} else if c.mark&(byVM|byOutside) == 0 { // none of our flows began it
		return from, nat.Block{}, false
	} else if b.locals.Number(c.public) != 0 {
		return from, nat.Block{}, b.whose[c.public] == from
	}
	if there {
		for _, m := range b.mappings[from] {
			if m.Public != c.linux && (c.linux || blockOf(m.Block) == c.mark&blockMask) && m.Address == c.public && m.First <= c.port && c.port <= m.Last {
				return from, m.Block, true
			}
		}
	}
	return from, nat.Block{}, false
}

// endOthers ends each connection that is not of one of these. If only some have others, of says whose to look at. The rules have to be as they should be by then. A packet that
// met the old ones may be on its way still, and gets into the table a moment later: so it looks again until there is nothing
// to end.
func (t *Translator) endOthers(ctx context.Context, stay []nat.Mapping, of []nat.From, numbers map[nat.From]int) error {
	has := t.blocksOf(stay)
	quiet := 0
	for range 50 {
		var others []*connection
		if err := t.connectionsOf(ctx, of, numbers, func(c *connection) error {
			if _, _, stays := has.of(c); stays {
				return nil
			}
			others = append(others, c.copied())
			return nil
		}); err != nil {
			return err
		}
		for _, c := range others {
			if err := c.end(); err != nil {
				return err
			}
		}
		if quiet++; len(others) > 0 {
			quiet = 0
		} else if quiet == 2 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return errors.New("connections come that no rule allows")
}
