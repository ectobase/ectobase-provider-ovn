// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

func TestLimits(t *testing.T) {
	l := Limits{MbitsPerVCPU: 1000, MbitsMax: 10_000, KpacketsPerVCPU: 50, KpacketsMax: 200, ConnectionsPerVCPU: 8000, ConnectionsMax: 32_000}
	for milliCPU, want := range map[int64]ovnlocal.Limit{
		4000:   {Mbits: 4000, Kpackets: 200, Connections: 32_000},
		2500:   {Mbits: 2500, Kpackets: 125, Connections: 20_000},
		64_000: {Mbits: 10_000, Kpackets: 200, Connections: 32_000},
		0:      {Mbits: 1000, Kpackets: 50, Connections: 8000}, // core did not say
		1:      {Mbits: 1, Kpackets: 1, Connections: 8},        // and not 0, which would be no limit
	} {
		if got := l.of(milliCPU); got != want {
			t.Errorf("%d: %+v, not %+v", milliCPU, got, want)
		}
	}
	if got := (Limits{KpacketsPerVCPU: 5, KpacketsMax: 5}).of(8000); got != (ovnlocal.Limit{Kpackets: 5}) {
		t.Errorf("without a base for the bandwidth: %+v", got)
	}
	for l, ok := range map[Limits]bool{
		{}: true, l: true, {MbitsPerVCPU: 5}: false, {KpacketsPerVCPU: 5, KpacketsMax: 4}: false, {MbitsPerVCPU: -1, MbitsMax: 1}: false, {ConnectionsPerVCPU: 5, ConnectionsMax: 4}: false,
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
	for milliCPU, want := range map[int64][2]int{1000: {1000, 8000}, 4000: {4000, 32_000}, 16_000: {10_000, 32_000}, 500: {500, 4000}, 0: {1000, 8000}} {
		if got := DefaultLimits.of(milliCPU); got != (ovnlocal.Limit{Mbits: want[0], Connections: want[1]}) {
			t.Errorf("%d: %+v, not %d Mbit/s and connections, and any number of packets", milliCPU, got, want)
		}
	}
}

// The table of connections is made larger, never smaller, and what was changed by hand comes back.
func TestConnectionTable(t *testing.T) {
	d := t.TempDir()
	if err := ConnectionTable(d); err == nil {
		t.Error("nobody says that the kernel has no such table")
	}
	if err := os.Mkdir(filepath.Join(d, "netfilter"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{filepath.Join(d, "netfilter/nf_conntrack_max"), filepath.Join(d, "netfilter/nf_conntrack_tcp_timeout_time_wait")}
	for _, c := range []struct{ has, want [2]string }{
		{[2]string{"262144\n", "120\n"}, [2]string{"1000000", "30"}},
		{[2]string{"2000000\n", "10\n"}, [2]string{"2000000\n", "10\n"}}, // better already
	} {
		for i, f := range files {
			if err := os.WriteFile(f, []byte(c.has[i]), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := ConnectionTable(d); err != nil {
				t.Fatal(err)
			}
		}
		for i, f := range files {
			if b, err := os.ReadFile(f); err != nil || string(b) != c.want[i] {
				t.Errorf("%s: %q becomes %q, not %q, %v", f, c.has[i], b, c.want[i], err)
			}
		}
	}
}

// Without enough buckets, a full table is slow. There are made more, never fewer, and only once. Somebody who may not write goes on, and says so.
func TestBuckets(t *testing.T) {
	d := t.TempDir()
	f := filepath.Join(d, "netfilter/nf_conntrack_buckets")
	var said []string
	log := funcr.New(func(_, args string) { said = append(said, args) }, funcr.Options{})
	raise := func(has string, mode os.FileMode, times int) string {
		t.Helper()
		said = nil
		must(t, os.RemoveAll(f))
		must(t, os.WriteFile(f, []byte(has), mode))
		b := &Buckets{Sysctls: d, Log: log}
		for range times {
			b.Raise()
		}
		got, err := os.ReadFile(f)
		must(t, err)
		return string(got)
	}
	must(t, os.Mkdir(filepath.Join(d, "netfilter"), 0o755))
	if got := raise("65536\n", 0o600, 2); got != "1000000" || len(said) != 1 || !strings.Contains(said[0], `"before"=65536`) {
		t.Errorf("65,536 become %q, and the log says %q", got, said)
	}
	for _, enough := range []string{"1000448\n", "4194304\n"} {
		if got := raise(enough, 0o600, 2); got != enough || len(said) != 0 {
			t.Errorf("%q becomes %q, and the log says %q", enough, got, said)
		}
	}
	// The kernel has no table yet, and then somebody changes it.
	must(t, os.RemoveAll(f))
	said = nil
	b := &Buckets{Sysctls: d, Log: log}
	b.Raise()
	for _, c := range [][2]string{{"65536", "1000000"}, {"262144", "262144"}} {
		must(t, os.WriteFile(f, []byte(c[0]), 0o600))
		b.Raise()
		if got, err := os.ReadFile(f); err != nil || string(got) != c[1] || len(said) != 1 {
			t.Errorf("%s become %q, %v, and the log says %q", c[0], got, err, said)
		}
	}
	if os.Getuid() == 0 {
		t.Skip("root may always write")
	}
	if got := raise("65536\n", 0o400, 3); got != "65536\n" || len(said) != 1 || !strings.Contains(said[0], "permission denied") {
		t.Errorf("65,536 become %q where nobody may write, and the log says %q", got, said)
	}
}

// The metrics say how full that table is, also on a host where nobody leaves, and nothing where there is no such table.
func TestConnections(t *testing.T) {
	d := t.TempDir()
	h := growHost(t, 1)
	h.cfg.Connections = func() (int, int, error) { return Connections(d) }
	h.restart()
	const name = "\nectobase_ovn_host_connections"
	if got := metricsOf(t, h.Node); strings.Contains(got, name) {
		t.Errorf("without a table: %s", got)
	}
	if err := os.Mkdir(filepath.Join(d, "netfilter"), 0o755); err != nil {
		t.Fatal(err)
	}
	for f, has := range map[string]string{"nf_conntrack_count": "950000\n", "nf_conntrack_max": "1000000\n"} {
		if err := os.WriteFile(filepath.Join(d, "netfilter", f), []byte(has), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := metricsOf(t, h.Node); !strings.Contains(got, name+" 950000\n") || !strings.Contains(got, name+"_max 1e+06\n") {
		t.Errorf("with one: %s", got)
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
