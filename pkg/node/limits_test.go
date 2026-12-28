// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"testing"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"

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

func TestDefaultLimits(t *testing.T) {
	if err := DefaultLimits.Check(); err != nil {
		t.Error(err)
	}
	for milliCPU, mbits := range map[int64]int{1000: 1000, 4000: 4000, 16_000: 10_000, 500: 500, 0: 1000} {
		if got := DefaultLimits.of(milliCPU); got != (ovnlocal.Limit{Mbits: mbits}) {
			t.Errorf("%d: %+v, not %d Mbit/s and any number of packets", milliCPU, got, mbits)
		}
	}
}

// The limit follows the CPU of the last Attach, also after a restart of the agent.
func TestLimitOfAttachment(t *testing.T) {
	m := newMachine(t)
	m.order()
	who := owner{"m", "eth0", 1}
	for _, milliCPU := range []int64{4000, 4000, 2000, 0} {
		if _, err := m.Attach(t.Context(), &networkpluginv1alpha1.AttachRequest{AttachmentId: "a", Subject: subjectFor(who), Epoch: who.Epoch, Mode: active,
			Context: m.context, AcceptedDeviceKinds: []corev1alpha1.DeviceKind{corev1alpha1.DeviceKind_DEVICE_KIND_TAP}, CpuMillis: milliCPU}); err != nil {
			t.Fatal(err)
		}
		m.restart()
		m.cfg.Limits = Limits{MbitsPerVCPU: 100, MbitsMax: 1000}
		want, _, _, err := m.wantLocked(&seen{changes: 1})
		if err != nil {
			t.Fatal(err)
		}
		if got := want.Limits["a"].Mbits; got != int(max(milliCPU, 1000)/10) {
			t.Errorf("%d: %d Mbit/s", milliCPU, got)
		}
	}
}
