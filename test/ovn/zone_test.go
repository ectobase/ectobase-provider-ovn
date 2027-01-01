// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

// zoneOf is the zone of a port in the kernel's table of connections, or "".
func zoneOf(t *testing.T, host, port string) string {
	t.Helper()
	return strings.Trim(strings.TrimSpace(on(t, host, "ovs-vsctl", "--if-exists", "get", "bridge", "br-int", "external_ids:ct-zone-"+port)), `"`)
}

// hasLimit waits until the kernel has a limit for a zone, or none with 0, and fails if Open vSwitch's database does
// not come to rest with it.
func hasLimit(t *testing.T, host, zone string, limit int) {
	t.Helper()
	is := func() error {
		if got := on(t, host, "ovs-appctl", "dpctl/ct-get-limits", "system@ovs-system", "zone="+zone); !strings.Contains(got, fmt.Sprintf("zone=%s,limit=%d,", zone, limit)) {
			return fmt.Errorf("not %d: %s", limit, got)
		}
		return nil
	}
	eventually(t, "the limit of zone "+zone, is)
	seen := output("lab", "on", host, "timeout", "1", "ovsdb-client", "--format=json", "monitor", "unix:/run/lab/hosts/"+host+"/db.sock", "Datapath", "ct_zones")
	if n := strings.Count(seen, "\n"); n == 0 || n > 20 {
		t.Fatalf("the limits of zones changed %d times in a second: %.300s", n, seen)
	}
	must(t, is())
}

// handsOver says whether change makes ovn-controller take a zone from old and give it to now in one transaction.
func handsOver(t *testing.T, host, old, now string, change func()) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	c := exec.CommandContext(ctx, "ovsdb-client", "--format=json", "monitor", "unix:/run/lab/hosts/"+host+"/db.sock", "Bridge", "external_ids")
	out, err := c.StdoutPipe()
	must(t, err)
	must(t, c.Start())
	defer func() { cancel(); _ = c.Wait() }()
	zone := func(s, port string) string {
		_, s, _ = strings.Cut(s, `["ct-zone-`+port+`","`)
		s, _, _ = strings.Cut(s, `"`)
		return s
	}
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, 1<<20)
	for first := true; lines.Scan(); first = false { // first what there is, and then a line for each transaction
		if first {
			change()
			continue
		}
		before, after, _ := strings.Cut(lines.Text(), `"new"`)
		if z := zone(after, now); z != "" {
			return z == zone(before, old) && zone(after, old) == ""
		}
	}
	t.Fatalf("%s got no zone: %v", now, lines.Err())
	return false
}

// A port gets the zone of one that goes at the same moment. That needs our patch of OVN (nix/ovn-zone-limit.patch):
// without it, ovn-controller sets the limit of the zone and removes it again, without an end.
func TestZoneOfAnother(t *testing.T) {
	const host = "h1"
	hosts(t)
	names := []string{"zone-a", "zone-b"}
	on(t, host, "ovn-nbctl", "ls-add", "zones", "--", "lsp-add", "zones", "zone-stays")
	t.Cleanup(func() { on(t, host, "ovn-nbctl", "--if-exists", "ls-del", "zones") })
	for _, n := range append(names, "zone-stays") {
		on(t, host, "ovs-vsctl", "add-port", "br-int", n, "--", "set", "interface", n, "type=internal", "external_ids:iface-id="+n)
		t.Cleanup(func() { on(t, host, "ovs-vsctl", "--if-exists", "del-port", "br-int", n) })
	}
	zone := func(port string) (z string) {
		eventually(t, "the zone of "+port, func() error {
			if z = zoneOf(t, host, port); z == "" {
				return fmt.Errorf("there is none")
			}
			return nil
		})
		return z
	}
	zone("zone-stays")
	add := func(port string, limit int) []string {
		c := []string{"--", "lsp-add", "zones", port}
		if limit > 0 {
			c = append(c, "--", "set", "logical_switch_port", port, fmt.Sprintf("options:ct-zone-limit=%d", limit))
		}
		return c
	}
	for _, limits := range [][2]int{{8000, 8000}, {8000, 4000}, {8000, 0}, {0, 8000}} { // 0 is none
		t.Run(fmt.Sprintf("%d to %d", limits[0], limits[1]), func(t *testing.T) {
			// ovn-controller takes the two ports in an order that depends on their names. If the new one comes
			// first, it gets a zone that was free before, and that shows nothing. So try both ways.
			const tries = 6
			for i := range tries {
				old, now := names[i%2], names[(i+1)%2]
				on(t, host, append([]string{"ovn-nbctl", "--if-exists", "lsp-del", old, "--", "--if-exists", "lsp-del", now}, add(old, limits[0])...)...)
				was := zone(old)
				hasLimit(t, host, was, limits[0])

				handed := handsOver(t, host, old, now, func() {
					on(t, host, append([]string{"ovn-nbctl", "lsp-del", old}, add(now, limits[1])...)...)
				})
				is := zone(now)
				hasLimit(t, host, is, limits[1])
				if is != was {
					hasLimit(t, host, was, 0)
				}

				on(t, host, "ovn-nbctl", "lsp-del", now) // nobody gets it
				hasLimit(t, host, is, 0)
				if handed {
					t.Logf("zone %s went from %s to %s in one transaction", was, old, now)
					return
				}
			}
			t.Errorf("no zone went from one port to the other in one transaction in %d tries, so this tests nothing", tries)
		})
	}
}
