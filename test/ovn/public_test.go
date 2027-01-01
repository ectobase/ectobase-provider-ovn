// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"maps"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// ping sends one packet with so many bytes of IP, which nobody may cut, and says whether an answer came.
func ping(ns string, to netip.Addr, size int, more ...string) error {
	header := 28
	if to.Is6() {
		header = 48
	}
	out, err := exec.Command("ip", slices.Concat([]string{"netns", "exec", ns, "ping", "-n", "-c1", "-W1", "-M", "do", "-s", fmt.Sprint(size - header)}, more, []string{to.String()})...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s to %s with %d bytes: %w: %s", ns, to, size, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// The switch public, with each machine of the lab as host and forwarder: pub0 reaches each edge0, also its own, with packets
// of full size, and an IPv4 packet goes by an IPv6 neighbour. The bridge before edge0 lets nothing pass before it has flows.
func TestPublicSwitch(t *testing.T) {
	w := newWorld(t)
	names := slices.Sorted(maps.Keys(w.hosts))[:2]
	const mtu = 1422
	public := map[string]ovnlocal.Public{}
	for i, h := range names {
		s := w.hosts[h]
		s.Number, s.Forwarder, s.ForwarderNumber = int32(2+i), h, int32(300+i)
		w.hosts[h] = s
		public[h] = ovnlocal.Public{Host: ovnlocal.PublicPort{Number: s.Number, MTU: mtu}, Forwarder: ovnlocal.PublicPort{Number: s.ForwarderNumber, MTU: mtu}}
	}
	w.shared = public
	w.apply()
	up := func(h string) {
		for _, d := range []string{"pub0", "edge0"} {
			run(t, "ip", "-n", h, "link", "set", d, "up")
		}
	}
	pass := func(h string) {
		on(t, h, "ovs-ofctl", "-O", "OpenFlow15", "add-flow", "br-edge", "in_port=1,actions=output:2")
		on(t, h, "ovs-ofctl", "-O", "OpenFlow15", "add-flow", "br-edge", "in_port=2,actions=output:1")
	}
	for _, h := range names {
		up(h)
		joined(t, h)
	}
	reach := func(from, to string, size int) error {
		n := w.hosts[to].ForwarderNumber
		return ping(from, dataplane.PublicAddress(n), size, "-I", "pub0")
	}
	eventually(t, "the switch is there", func() error {
		if got := on(t, names[0], "ovs-ofctl", "dump-flows", "br-int", "table=0"); !strings.Contains(got, "priority=") {
			return fmt.Errorf("%s", got)
		}
		return nil
	})
	if err := reach(names[0], names[1], mtu); err == nil {
		t.Error("a packet gets to edge0, and its bridge has no flows")
	}
	for _, h := range names {
		pass(h)
	}
	for _, from := range names {
		for _, to := range names {
			if from == to {
				continue // the kernel does not send to itself by a link; the forwarder's test has that case
			}
			eventually(t, from+" reaches "+to, func() error { return reach(from, to, mtu) })
			if err := reach(from, to, mtu+1); err == nil {
				t.Errorf("%s: a packet of %d bytes gets through", from, mtu+1)
			}
			a, b := netip.MustParseAddr("198.18.0.1"), netip.MustParseAddr("198.18.0.2")
			run(t, "ip", "-n", from, "addr", "add", a.String()+"/32", "dev", "lo")
			run(t, "ip", "-n", to, "addr", "add", b.String()+"/32", "dev", "lo")
			run(t, "ip", "-n", from, "route", "add", b.String(), "via", "inet6", dataplane.PublicAddress(w.hosts[to].ForwarderNumber).String(), "dev", "pub0", "src", a.String())
			run(t, "ip", "-n", to, "route", "add", a.String(), "via", "inet6", dataplane.PublicAddress(w.hosts[from].Number).String(), "dev", "edge0", "src", b.String())
			if err := ping(from, b, mtu); err != nil {
				t.Errorf("IPv4: %v", err)
			}
			run(t, "ip", "-n", from, "route", "del", b.String())
			run(t, "ip", "-n", to, "route", "del", a.String())
			run(t, "ip", "-n", from, "addr", "del", a.String()+"/32", "dev", "lo")
			run(t, "ip", "-n", to, "addr", "del", b.String()+"/32", "dev", "lo")
		}
	}

	// One that is dropped is left out, as for all else.
	h1, h2 := names[0], names[1]
	s := w.hosts[h2]
	s.DroppedFor = []string{"x"}
	w.hosts[h2] = s
	w.apply(h1)
	if err := reach(h1, h2, 100); err == nil {
		t.Errorf("%s still reaches %s, which is dropped", h1, h2)
	}
	if got := on(t, h1, "ovn-nbctl", "show", "public"); strings.Contains(got, h2) {
		t.Errorf("the switch has %s:\n%s", h2, got)
	}
	s.DroppedFor = nil
	w.hosts[h2] = s
	w.apply(h1)
	eventually(t, "it is back", func() error { return reach(h1, h2, mtu) })

	// Somebody takes a port away. Settled finds that, and the next Apply mends it.
	on(t, h1, "ovs-vsctl", "del-port", "br-edge", "edge0")
	eventually(t, "Settled sees that edge0 is gone", func() error {
		if err := w.locals[h1].Settled(w.ctx()); err == nil {
			return fmt.Errorf("it says that all is in effect")
		}
		return nil
	})
	w.apply(h1)
	up(h1)
	eventually(t, "it is there again", func() error { return reach(h2, h1, mtu) })

	// A forwarder that is none any more has no port left.
	delete(w.shared, h1)
	w.apply(h1)
	if got := on(t, h1, "ovs-vsctl", "list-ports", "br-int") + on(t, h1, "ovs-vsctl", "list-br") + on(t, h1, "ovn-nbctl", "show"); strings.Contains(got, "pub0") || strings.Contains(got, "edge") || strings.Contains(got, "public") {
		t.Errorf("left: %s", got)
	}
}

// wholeHost is what the agent of a host could have changed there. The tunnels to the others are not in it.
func wholeHost(t *testing.T, h string) string {
	t.Helper()
	var b strings.Builder
	keep := func(what, s string) {
		for line := range strings.Lines(s) {
			// The marker is another one each time.
			if !strings.Contains(line, "ectobase-marker") && !strings.Contains(line, "0a:00:00:00:00:01") && !strings.Contains(line, "ovn-chassis-id") && !strings.Contains(line, "geneve") {
				fmt.Fprintf(&b, "%s: %s", what, line)
			}
		}
	}
	for _, table := range []string{"Logical_Switch", "Logical_Switch_Port", "Logical_Router", "Logical_Router_Port", "Logical_Router_Static_Route", "ACL", "DHCP_Options", "Copp", "Meter"} {
		keep(table, on(t, h, "ovsdb-client", "dump", "unix:/run/lab/hosts/"+h+"/nb.sock", "OVN_Northbound", table))
	}
	keep("Port", on(t, h, "ovs-vsctl", "--columns=name,external_ids,interfaces", "--format=csv", "list", "port"))
	keep("Interface", on(t, h, "ovs-vsctl", "--columns=name,external_ids,type,mac,mtu_request", "--format=csv", "list", "interface"))
	for _, c := range [][]string{
		{"ip", "-o", "link"}, {"ip", "-o", "addr"}, {"ip", "rule"}, {"ip", "-6", "rule"}, {"ip", "route", "show", "table", "all"}, {"ip", "-6", "route", "show", "table", "all"},
		{"nft", "--stateless", "list", "ruleset"}, {"sh", "-c", "sysctl -a 2>/dev/null | grep '^net.ipv[46].conf'"},
	} {
		keep(strings.Join(c, " "), on(t, h, c...))
	}
	return b.String()
}

// Every host has this code, so one that has no use for the switch public has to stay exactly as it is: a forwarder alone changes
// nothing, and neither does a VPC with dedicated NAT without a forwarder.
func TestPublicSwitchLeavesOthersAlone(t *testing.T) {
	p := newProvider(t)
	a := p.agents["h1"]
	setNAT := func(kind v1alpha1.NATType) {
		eventually(t, "the VPC", func() error {
			v := &v1alpha1.VPCState{}
			if err := p.client.Get(t.Context(), client.ObjectKey{Name: string(theVPC)}, v); err != nil {
				return err
			}
			v.Spec.NAT = kind
			return p.client.Update(t.Context(), v)
		})
	}
	setNumber := func() {
		eventually(t, "the TunnelHost", func() error {
			h := &v1alpha1.TunnelHost{}
			if err := p.client.Get(t.Context(), client.ObjectKey{Name: a.name}, h); err != nil {
				return err
			}
			h.Spec.Number = 2
			return p.client.Update(t.Context(), h)
		})
	}
	edge := &v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: v1alpha1.TunnelHostSpec{Address: "10.9.0.77", Forwarder: "edge", ForwarderNumber: 300, ForwarderMTU: 1400}}
	setNAT("")
	p.settled(a)
	before := wholeHost(t, a.host)
	same := func(what string) {
		t.Helper()
		p.settled(a)
		if now := wholeHost(t, a.host); now != before {
			t.Errorf("%s changed the host:\n%s", what, difference(before, now))
		}
	}
	setNumber()
	same("a number")
	setNAT(v1alpha1.NATDedicated)
	same("dedicated NAT without a forwarder")
	setNAT("")
	p.create(edge)
	same("a forwarder")

	setNAT(v1alpha1.NATDedicated)
	p.settled(a)
	if got := wholeHost(t, a.host); !strings.Contains(got, "pub0") || !strings.Contains(got, "edge-edge") {
		t.Errorf("both together do not give the host its port:\n%s", difference(before, got))
	}
	must(t, p.client.Delete(t.Context(), edge))
	same("a forwarder that is gone")
}

// settled waits until a host has applied all that there is now.
func (p *provider) settled(a *agent) {
	p.t.Helper()
	h := &v1alpha1.TunnelHostList{}
	must(p.t, p.client.List(p.t.Context(), h))
	at := h.ResourceVersion // of the whole store
	eventually(p.t, "a catch-up", func() error {
		hs, err := a.state()
		if err != nil {
			return err
		}
		hs.Spec.CatchUp = &v1alpha1.Version{History: "one", ResourceVersion: at}
		return p.client.Update(p.t.Context(), &hs)
	})
	a.says("that it is up to "+at, func(hs v1alpha1.HostState) bool {
		if !hs.Status.Ready || hs.Status.Applied == nil {
			return false
		}
		has := hs.Status.Applied.ResourceVersion
		return len(has) > len(at) || len(has) == len(at) && has >= at // 101 is later than 99
	})
}

// difference is the lines that only one of the two has.
func difference(before, now string) string {
	count := map[string]int{}
	for l := range strings.Lines(before) {
		count[l]--
	}
	for l := range strings.Lines(now) {
		count[l]++
	}
	var all []string
	for l, n := range count {
		if n != 0 {
			all = append(all, fmt.Sprintf("%+d %s", n, l))
		}
	}
	slices.Sort(all)
	return strings.Join(all, "")
}
