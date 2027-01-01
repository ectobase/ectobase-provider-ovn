// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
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

func TestProbeFlags(t *testing.T) {
	required := []string{"--forwarder=edge-1", "--forwarder-cert-file=cert", "--forwarder-key-file=key", "--server=https://ovn", "--server-ca-file=ca"}
	ms := time.Millisecond
	for _, c := range []struct {
		flags []string
		want  node.Probes
	}{
		{want: node.Probes{Period: 500 * ms, Timeout: 400 * ms, Retry: 100 * ms, Failures: 3, Successes: 10}},
		{flags: []string{"--probe-period=1s", "--probe-timeout=900ms", "--probe-retry-interval=300ms", "--probe-failure-threshold=5", "--probe-success-threshold=20"},
			want: node.Probes{Period: 1000 * ms, Timeout: 900 * ms, Retry: 300 * ms, Failures: 5, Successes: 20}},
	} {
		o, err := parse(append(slices.Clone(required), c.flags...))
		if err != nil {
			t.Errorf("%v: %v", c.flags, err)
			continue
		}
		host, forwarder := o.hostConfig(nil, nil, logr.Discard()).Probes, o.forwarderConfig(nil, nil, nil, nil, logr.Discard()).Probes
		if host != c.want || forwarder != c.want {
			t.Errorf("%v: the agent of a host gets %+v, and that of a forwarder %+v", c.flags, host, forwarder)
		}
	}
	for _, wrong := range []string{"--probe-period=400ms", "--probe-timeout=99ms", "--probe-retry-interval=0s", "--probe-failure-threshold=20", "--probe-success-threshold=121"} {
		if _, err := parse(append(slices.Clone(required), wrong)); err == nil || !strings.Contains(err.Error(), wrong) {
			t.Errorf("%s: %v", wrong, err)
		}
	}
}

func TestNATFlags(t *testing.T) {
	required := []string{"--host=cell-a.host-1", "--tunnel-address=10.0.0.1", "--server=https://ovn", "--server-ca-file=ca", "--cert-file=cert", "--key-file=key"}
	o, err := parse(required)
	if err != nil || o.nat.On() {
		t.Errorf("without a flag there is a way out: %+v, %v", o.nat, err)
	}
	// As the chart gives them.
	o, err = parse(append(required, "--nat-interface=bond0", "--nat-address-ranges=203.0.113.0/28,2001:db8::/64", "--nat-ports=40000-48191", "--nat-start-ports=128", "--nat-max-ports=2048", "--nat-vms-per-host=16", "--nat-allow-private=10.20.0.0/16", "--nat-local-ranges=169.254.64.0/20,fd00:1::/64"))
	want := nat.Config{Interface: "bond0", Ranges: []netip.Prefix{netip.MustParsePrefix("203.0.113.0/28"), netip.MustParsePrefix("2001:db8::/64")}, First: 40000, Last: 48191,
		StartPorts: 128, MaxPorts: 2048, VMsPerHost: 16, AllowPrivate: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/16")}, Wait: 10 * time.Minute, Idle: 5 * time.Minute,
		Locals: nat.Locals{V4: netip.MustParsePrefix("169.254.64.0/20"), V6: netip.MustParsePrefix("fd00:1::/64")}}
	if err != nil {
		t.Error(err)
	} else if !reflect.DeepEqual(o.nat, want) {
		t.Errorf("%+v, not %+v", o.nat, want)
	}
	for _, wrong := range []string{"--nat-ports=40000", "--nat-ports=5-4", "--nat-ports=1-70000", "--nat-start-ports=100", "--nat-start-ports=32", "--nat-max-ports=1000", "--nat-max-ports=65536", "--nat-allow-private=8.8.8.0/24", "--nat-allow-private=127.0.0.0/8", "--nat-address-ranges=x", "--nat-local-ranges=169.254.64.0/20", "--nat-local-ranges=169.254.64.0/24,fd00:1::/64"} {
		if o, err := parse(append(required, "--nat-interface=bond0", wrong)); err == nil {
			t.Errorf("%s is taken as %+v", wrong, o.nat)
		}
	}
}

// A machine is a host, a forwarder, or both.
func TestRoles(t *testing.T) {
	server := []string{"--server=https://ovn", "--server-ca-file=ca"}
	host := []string{"--host=cell-a.host-1", "--tunnel-address=10.0.0.1", "--cert-file=cert", "--key-file=key"}
	forwarder := []string{"--forwarder=edge-1", "--forwarder-cert-file=fcert", "--forwarder-key-file=fkey"}
	for name, c := range map[string]struct {
		flags  []string
		system string // the name that OVN has, or "": it is refused
	}{
		"a host":                         {host, "cell-a.host-1"},
		"a forwarder":                    {forwarder, "edge-1"},
		"both":                           {slices.Concat(host, forwarder), "cell-a.host-1"},
		"none":                           {nil, ""},
		"a forwarder with a dot":         {append(slices.Clone(forwarder), "--forwarder=a.b"), ""},
		"a forwarder without its key":    {forwarder[:2], ""},
		"a host with a forwarder's cert": {slices.Concat(host[:2], forwarder), ""},
	} {
		o, err := parse(slices.Concat(server, c.flags))
		switch {
		case err != nil && c.system != "":
			t.Errorf("%s: %v", name, err)
		case err == nil && o.ovn.Host != c.system:
			t.Errorf("%s: OVN is that of %q, not %q", name, o.ovn.Host, c.system)
		}
	}
}
