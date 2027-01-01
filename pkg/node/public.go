// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// publicPort is the port of a host at the switch that it shares with the forwarders. It has none unless a VPC here gets out that way, or an interface is in it that has
// something open of a public address or gets a whole one (by), and there is a forwarder: any other host stays as it is. Its MTU is what the VMs send, and what the forwarders do: if that is more than a VPC takes,
// Linux has to get it to say so.
func publicPort(host string, s ovnlocal.State, by map[types.UID]bool) (p ovnlocal.PublicPort) {
	forwarders, mtu := false, int32(0)
	for _, h := range s.Hosts {
		forwarders, mtu = forwarders || h.ForwarderNumber != 0, max(mtu, h.ForwarderMTU)
	}
	number := s.Hosts[host].Number
	if !forwarders || number == 0 {
		return p
	}
	for _, v := range s.VPCs {
		has := v.NAT == v1alpha1.NATDedicated
		for uid := range by {
			_, there := v.Endpoints[string(uid)]
			has = has || there
		}
		if has {
			p = ovnlocal.PublicPort{Number: number, MTU: max(p.MTU, v.MTU, mtu)}
		}
	}
	return p
}
