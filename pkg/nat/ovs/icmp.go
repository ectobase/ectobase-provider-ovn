// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
	"cmp"
	"net/netip"
	"slices"
	"sync/atomic"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// icmp finds the VM for the pings and ICMP errors that come for a public address with several VMs. A ping has its ID where others have ports, and an error has the ports of the packet
// inside, and no flow can look there. So Open vSwitch gives them to us, and we give them back with the numbers of the VM and its VPC. What belongs to no connection ends there.
type icmp struct {
	blocks atomic.Pointer[[]nat.Mapping] // by address and first port
	vms    atomic.Pointer[map[nat.From]uint32]
}

func (i *icmp) know(all []nat.Mapping, vms map[nat.From]uint32) {
	i.vms.Store(&vms)
	all = slices.DeleteFunc(slices.Clone(all), func(m nat.Mapping) bool { return !m.Public || m.Whole() })
	slices.SortFunc(all, func(a, b nat.Mapping) int {
		return cmp.Or(a.Address.Compare(b.Address), cmp.Compare(a.First, b.First))
	})
	i.blocks.Store(&all)
}

// of is the block with a port.
func (i *icmp) of(a netip.Addr, port uint16) (m nat.Mapping, ok bool) {
	all := i.blocks.Load()
	if all == nil {
		return m, false
	}
	at, found := slices.BinarySearchFunc(*all, port, func(m nat.Mapping, port uint16) int {
		return cmp.Or(m.Address.Compare(a), cmp.Compare(m.First, port))
	})
	if !found {
		at--
	}
	if at < 0 || (*all)[at].Address != a || port > (*all)[at].Last {
		return m, false
	}
	return (*all)[at], true
}

// pass handles one.
func (i *icmp) pass(p vswitch.Packet, send func(packet []byte, do ...vswitch.Action) error) {
	e, ok := vswitch.ICMPEnds(p.Data)
	if !ok {
		return
	}
	m, ok := i.of(e.Destination, e.DestinationPort)
	if !ok {
		return
	}
	zone := zoneOf(m.VPC)
	if e.SourcePort == dns && e.Protocol == vswitch.UDP {
		zone = quick(m.VPC)
	}
	_ = send(p.Data, toVM((*i.vms.Load())[m.From()], m.VPC, zone)...) // one that is lost is lost
}
