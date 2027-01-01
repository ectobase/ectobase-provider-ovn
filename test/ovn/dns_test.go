// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// The VMs learn the DNS servers of their VPC: each those of the families that its subnet has. They hear of others when they renew their lease.
// Over DHCPv6 they only do when they ask for a new lease: those of OVN have no end, and it does not answer who renews one. If this fails as a
// later OVN does, docs/use.md and docs/how-it-works/limits.md have to change.
func TestDNSServers(t *testing.T) {
	w := newWorld(t)
	v := w.vpcs["a"]
	v.Subnets = append(slices.Clone(v.Subnets), v1alpha1.SubnetState{UID: "a-three", Number: v.Number + 3, IPv4: "10.0.3.0/24", IPv6: "fd00:0:0:3::/64"})
	v.Subnets[0].IPv6, v.Subnets[1].IPv4 = "", ""
	// As many as there can be.
	v.DNSServers = []string{"10.0.1.54", "fd00:0:0:2::54", "10.0.1.53", "fd00:0:0:2::53", "192.0.2.53", "2001:db8::53", "192.0.2.52", "2001:db8::52"}
	w.vpcs["a"] = v
	began := time.Now()
	const no = "none" // of this family
	type guest struct {
		*vm
		log, learned string
		v4, v6       string // what it knows
	}
	boot := func(vpc, subnet, name string) *guest {
		g := &guest{vm: w.boot(types.UID(vpc), subnet, name, 11, "h1")}
		g.place()
		return g
	}
	four, six, both, other := boot("a", "one", "a1"), boot("a", "two", "a2"), boot("a", "three", "a3"), boot("b", "one", "b1")
	all := []*guest{four, six, both, other}
	ask := func(g *guest) { g.log, g.learned = g.client() }
	// learns waits until each of them knows what it should.
	learns := func(when string) {
		t.Helper()
		for _, g := range all {
			for file, want := range map[string]string{"v4": g.v4, "v6": g.v6} {
				got := ""
				for range 150 {
					b, err := os.ReadFile(filepath.Join(g.learned, file))
					if got = strings.TrimSpace(string(b)); err != nil {
						got = no
					}
					if got == want {
						break
					}
					time.Sleep(200 * time.Millisecond)
				}
				if got != want {
					log, _ := os.ReadFile(g.log)
					t.Fatalf("%s: %s learned %q by %s, not %q:\n%s", when, g.name, got, file, want, log)
				}
			}
		}
	}
	rows := func() string { // of the VPC that nobody changes
		return on(t, "h1", "ovn-nbctl", "--columns=_uuid,cidr,options", "find", "DHCP_Options", `external_ids:"ovn.ectobase.dev/vpc"=b`)
	}

	w.apply()
	untouched := rows()
	if strings.Contains(untouched, "dns_server") || !strings.Contains(untouched, "10.0.1.0/24") {
		t.Fatalf("the rows of the other VPC:\n%s", untouched)
	}
	for _, g := range all {
		ask(g)
	}
	four.v4, four.v6 = "10.0.1.54 10.0.1.53 192.0.2.53 192.0.2.52", no
	six.v4, six.v6 = no, "fd00:0:0:2::54 fd00:0:0:2::53 2001:db8::53 2001:db8::52"
	both.v4, both.v6 = four.v4, six.v6
	learns("at first")

	v.DNSServers = []string{"fd00:0:0:2::55", "10.0.1.55"}
	w.vpcs["a"] = v
	w.apply()
	learns("before they renew")
	for _, g := range all {
		g.renew()
	}
	four.v4, both.v4 = "10.0.1.55", "10.0.1.55"
	learns("after they renewed")
	time.Sleep(3 * time.Second) // OVN had time to answer over DHCPv6
	learns("after they renewed, a little later")
	for _, g := range []*guest{six, both} {
		if log, _ := os.ReadFile(g.log); !strings.Contains(string(log), "multicasting RENEW6") {
			t.Errorf("%s did not renew its IPv6 lease:\n%s", g.name, log)
		}
		ask(g)
	}
	six.v6, both.v6 = "fd00:0:0:2::55", "fd00:0:0:2::55"
	learns("after they asked anew")

	// None any more.
	v.DNSServers = nil
	w.vpcs["a"] = v
	w.apply()
	for _, g := range []*guest{four, six, both} {
		ask(g)
	}
	four.v4, six.v6, both.v4, both.v6 = "", "", "", ""
	learns("without servers")
	if now := rows(); now != untouched {
		t.Errorf("the rows of the other VPC were\n%s\nand are\n%s", untouched, now)
	}
	noErrors(t, began)
}
