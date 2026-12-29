// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
)

func TestLimitFlags(t *testing.T) {
	required := []string{"--host=cell-a.host-1", "--tunnel-address=10.0.0.1", "--server=https://ovn", "--server-ca-file=ca", "--cert-file=cert", "--key-file=key"}
	for _, c := range []struct {
		flags []string
		want  node.Limits
	}{
		{want: node.Limits{MbitsPerVCPU: 1000, MbitsMax: 10_000, ConnectionsPerVCPU: 8000, ConnectionsMax: 32_000}},
		{flags: []string{"--vm-bandwidth-per-vcpu=0", "--vm-connections-per-vcpu=0"}, want: node.Limits{MbitsMax: 10_000, ConnectionsMax: 32_000}}, // off
		{flags: []string{"--vm-packets-per-vcpu=50", "--vm-packets-max=200", "--vm-connections-per-vcpu=10", "--vm-connections-max=20"},
			want: node.Limits{MbitsPerVCPU: 1000, MbitsMax: 10_000, KpacketsPerVCPU: 50, KpacketsMax: 200, ConnectionsPerVCPU: 10, ConnectionsMax: 20}},
	} {
		o, err := parse(append(required, c.flags...))
		if err != nil {
			t.Errorf("%v: %v", c.flags, err)
		} else if o.limits != c.want || o.ovn.GroupFlows != 200_000 {
			t.Errorf("%v: %+v and %d flows, not %+v", c.flags, o.limits, o.ovn.GroupFlows, c.want)
		}
	}
}
