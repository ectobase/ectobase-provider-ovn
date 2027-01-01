// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// publicPort is the port of a host at the switch that it shares with the forwarders. It has none unless a VPC here gets out that way and
// there is a forwarder: any other host stays as it is. Its MTU is what the VMs send, and what the forwarders do: if that is more than a VPC takes,
// Linux has to get it to say so.
func publicPort(host string, s ovnlocal.State) (p ovnlocal.PublicPort) {
	forwarders, mtu := false, int32(0)
	for _, h := range s.Hosts {
		forwarders, mtu = forwarders || h.ForwarderNumber != 0, max(mtu, h.ForwarderMTU)
	}
	number := s.Hosts[host].Number
	if !forwarders || number == 0 {
		return p
	}
	for _, v := range s.VPCs {
		if v.NAT == v1alpha1.NATDedicated {
			p = ovnlocal.PublicPort{Number: number, MTU: max(p.MTU, v.MTU, mtu)}
		}
	}
	return p
}
