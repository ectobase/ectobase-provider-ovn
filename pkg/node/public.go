// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// publicPort is the port of a host at the switch that it shares with the forwarders. It has none unless a VPC here gets out that way and
// there is a forwarder: any other host stays as it is.
func publicPort(host string, s ovnlocal.State) (p ovnlocal.PublicPort) {
	forwarders := false
	for _, h := range s.Hosts {
		forwarders = forwarders || h.ForwarderNumber != 0
	}
	number := s.Hosts[host].Number
	if !forwarders || number == 0 {
		return p
	}
	for _, v := range s.VPCs {
		if v.NAT == v1alpha1.NATDedicated {
			p = ovnlocal.PublicPort{Number: number, MTU: max(p.MTU, v.MTU)}
		}
	}
	return p
}
