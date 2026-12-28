// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

func TestLimits(t *testing.T) {
	l := Limits{MbitsPerVCPU: 1000, MbitsMax: 10_000, KpacketsPerVCPU: 50, KpacketsMax: 200}
	for milliCPU, want := range map[int64]ovnlocal.Limit{
		4000:   {Mbits: 4000, Kpackets: 200},
		2500:   {Mbits: 2500, Kpackets: 125},
		64_000: {Mbits: 10_000, Kpackets: 200},
		0:      {Mbits: 1000, Kpackets: 50}, // core did not say
		1:      {Mbits: 1, Kpackets: 1},     // and not 0, which would be no limit
	} {
		if got := l.of(milliCPU); got != want {
			t.Errorf("%d: %+v, not %+v", milliCPU, got, want)
		}
	}
	if got := (Limits{KpacketsPerVCPU: 5, KpacketsMax: 5}).of(8000); got != (ovnlocal.Limit{Kpackets: 5}) {
		t.Errorf("without a base for the bandwidth: %+v", got)
	}
	for l, ok := range map[Limits]bool{
		{}: true, l: true, {MbitsPerVCPU: 5}: false, {KpacketsPerVCPU: 5, KpacketsMax: 4}: false, {MbitsPerVCPU: -1, MbitsMax: 1}: false,
		{MbitsPerVCPU: 1, MbitsMax: 4_294_967}: true, {MbitsPerVCPU: 1, MbitsMax: 4_294_968}: false,
	} {
		if err := l.Check(); (err == nil) != ok {
			t.Errorf("%+v: %v", l, err)
		}
	}
}
