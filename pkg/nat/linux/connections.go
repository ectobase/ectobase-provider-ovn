// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"context"
	"encoding/binary"
	"errors"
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
	ctaBothZones                 = 18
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

// connection is one of a VPC, in the kernel's table.
type connection struct {
	vpc      int // the number, by the zone
	protocol uint8
	inner    netip.Addr // of the VM
	to       netip.Addr
	toPort   uint16
	public   netip.Addr // where the answers go
	port     uint16
	over     bool // with TCP: it has ended, and the kernel gives its port to a new one if there is no other
	own      bool // by a whole address, or from outside to one
	either   bool // with own: nothing is translated, as the VM has the same address inside. So to may be the VM as well, and inner the other side

	family             uint8
	original, id, zone []byte // as the kernel said it
}

// translated: answers do not go to the VM's own address.
func (c *connection) translated() bool { return c.public != c.inner }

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
func read(m []byte) *connection {
	if len(m) < nl.SizeofNfgenmsg {
		return nil
	}
	c := &connection{family: m[0]}
	var reply []byte
	var both uint16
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
		case ctaBothZones:
			c.zone, c.own = whole, true
			both = binary.BigEndian.Uint16(v)
		}
	})
	if len(c.original) < 4 {
		return nil
	}
	sent := tupleOf(c.original[4:])
	c.vpc = int(max(sent.zone, both)) - ovnlocal.FirstZone + 1
	if c.vpc < 1 || c.vpc > nat.MaxVPCs {
		return nil
	}
	back := tupleOf(reply)
	c.either = c.own && sent.source == back.to && sent.to == back.source
	if c.own && sent.source == back.to && !c.either { // the VM did not begin it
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

// few is for how many addresses it costs less to look for each than to read all.
const few = 8

// connectionsOf calls f for each connection of these, or with nil for each of a VPC. Of these it finds those that they began themselves, and with arrived those
// from outside too. What f gets is only good until it returns.
func connectionsOf(ctx context.Context, of []nat.From, arrived bool, f func(*connection) error) error {
	some := f
	if of != nil {
		some = func(c *connection) error {
			if slices.ContainsFunc(c.ends(), func(x nat.From) bool { return slices.Contains(of, x) }) {
				return f(c)
			}
			return nil
		}
	}
	if of != nil && len(of) <= few {
		seen := map[netip.Addr]bool{} // two VPCs may have the same
		for _, x := range of {
			family := netlink.FAMILY_V4
			if x.Inner.Is6() {
				family = netlink.FAMILY_V6
			}
			if seen[x.Inner] {
				continue
			}
			seen[x.Inner] = true
			if err := dump(ctx, family, x.Inner, ctaOriginal, some); err != nil {
				return err
			}
			if !arrived {
				continue
			}
			if err := dump(ctx, family, x.Inner, ctaReply, some); err != nil {
				return err
			}
		}
		return nil
	}
	for _, family := range families {
		if err := dump(ctx, family, netip.Addr{}, 0, some); err != nil {
			return err
		}
	}
	return nil
}

// dump reads a family of the table. With from, it reads what comes from this address, in whatever VPC, by the first packet or by the answer (side). The
// kernel walks through all for that too, but it writes only these.
func dump(ctx context.Context, family int, from netip.Addr, side int, f func(*connection) error) error {
	// A change of the table while it is read: from the beginning. After some of those, what was there all the time was
	// seen all the same.
	var err error
	for range 5 {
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
		err = r.ExecuteIter(unix.NETLINK_NETFILTER, 0, func(m []byte) bool {
			if c := read(m); c != nil {
				wrong = f(c)
			}
			return wrong == nil && ctx.Err() == nil
		})
		if wrong != nil || ctx.Err() != nil {
			return errors.Join(wrong, ctx.Err())
		}
		if !errors.Is(err, nl.ErrDumpInterrupted) {
			break
		}
	}
	if err != nil && !errors.Is(err, nl.ErrDumpInterrupted) {
		return err
	}
	return nil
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

func padded(b []byte) []byte { return append(append([]byte{}, b...), make([]byte, (4-len(b)%4)%4)...) }

// from is whose it is.
func (c *connection) from() nat.From { return nat.From{VPC: c.vpc, Inner: c.inner} }

// ends are all whose it may be.
func (c *connection) ends() []nat.From {
	if c.either {
		return []nat.From{c.from(), {VPC: c.vpc, Inner: c.to}}
	}
	return []nat.From{c.from()}
}

// blocks are those of each address of a VPC.
type blocks map[nat.From][]nat.Block

func blocksOf(all []nat.Mapping) blocks {
	of := blocks{}
	for _, m := range all {
		of[m.From()] = append(of[m.From()], m.Block)
	}
	return of
}

// of is the block that a connection goes by.
func (b blocks) of(c *connection) (nat.Block, bool) {
	for _, b := range b[c.from()] {
		if b.Address == c.public && b.First <= c.port && c.port <= b.Last {
			return b, true
		}
	}
	if c.either { // Two VMs of a VPC reach each other by its router. So if the other side has its address in this VPC, it is the VM.
		for _, b := range b[nat.From{VPC: c.vpc, Inner: c.to}] {
			if b.Address == c.to && b.Whole() {
				return b, true
			}
		}
	}
	return nat.Block{}, false
}

// endOthers ends each connection that is not of one of these. If only some have others, of says whose to look at. The rules have to be as they should be by then. A packet that
// met the old ones may be on its way still, and gets into the table a moment later: so it looks again until there is nothing
// to end.
func endOthers(ctx context.Context, stay []nat.Mapping, of []nat.From) error {
	has := blocksOf(stay)
	quiet := 0
	for range 50 {
		var others []*connection
		if err := connectionsOf(ctx, of, true, func(c *connection) error {
			if _, stays := has.of(c); stays {
				return nil
			}
			c.original, c.id, c.zone = padded(c.original), padded(c.id), padded(c.zone) // a copy
			others = append(others, c)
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
