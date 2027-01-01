// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"bytes"
	"sync/atomic"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// icmp passes on the pings and ICMP errors of shared addresses. A ping has its ID where others have ports, and an error has the ports of the packet inside, and no flow
// can look there. So Open vSwitch gives them to us, and we send them on, to the host that has the piece, or to Linux.
//
// Nothing is remembered, as with all others. Open vSwitch limits how many come here.
type icmp struct {
	table atomic.Pointer[Table]
	// What was dropped here.
	wrong, nobody atomic.Uint64
}

// pass handles one.
func (i *icmp) pass(p vswitch.Packet, send func(packet []byte, port uint32) error) {
	t := i.table.Load()
	e, ok := vswitch.ICMPEnds(p.Data)
	in := p.In == ovnlocal.ForwarderToLinux
	mine, port := e.Source, e.SourcePort
	if in {
		mine, port = e.Destination, e.DestinationPort
	}
	var to int32
	if t != nil && ok {
		to = t.Grains[Grain{mine, port &^ uint16(dataplane.SmallestPiece-1)}]
	}
	switch {
	case in && to == 0:
		i.nobody.Add(1)
	case in:
		copy(p.Data, macOf(to))
		_ = send(p.Data, ovnlocal.ForwarderToOVN) // one that is lost is lost
	case to == 0 || !bytes.Equal(p.Data[6:12], macOf(to)):
		i.wrong.Add(1)
	default:
		_ = send(p.Data, ovnlocal.ForwarderToLinux)
	}
}
