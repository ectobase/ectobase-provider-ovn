// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package ovn has the tests against a real OVN and Open vSwitch. They run in the VM of nix/lab only:
// make test-ovn, or ovn.test in the shell of make dev-sh. Anywhere else they are skipped.
package ovn

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// hosts returns the hosts of the lab, and skips the test where there is no lab.
func hosts(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir("/run/lab/hosts")
	if err != nil {
		t.Skip("not in the VM of nix/lab: make test-ovn")
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func run(t *testing.T, command ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), command[0], command[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(command, " "), err, out)
	}
	return string(out)
}

func on(t *testing.T, host string, command ...string) string {
	t.Helper()
	return run(t, append([]string{"lab", "on", host}, command...)...)
}

// settle waits until the OVN of each host has applied what its northbound database says.
func settle(t *testing.T, hosts []string) {
	t.Helper()
	for _, h := range hosts {
		on(t, h, "ovn-nbctl", "--timeout=10", "--wait=hv", "sync")
	}
}

func TestPrograms(t *testing.T) {
	settle(t, hosts(t))
	for line := range strings.Lines(run(t, "lab", "status")) {
		if f := strings.Fields(line); len(f) != 2 || f[1] != "active" {
			t.Errorf("not running: %s", line)
		}
	}
}

// Two guests on two hosts, in one subnet, over the tunnel between the hosts.
func TestPing(t *testing.T) {
	all := hosts(t)
	if len(all) < 2 {
		t.Skip("needs two hosts")
	}
	all = all[:2]
	guests := []struct{ name, mac, v4, v6, key string }{
		{"ping1", "0a:00:00:00:00:01", "10.0.0.1", "fd00::1", "11"},
		{"ping2", "0a:00:00:00:00:02", "10.0.0.2", "fd00::2", "12"},
	}
	for i, h := range all {
		other := all[1-i]
		ip := strings.Fields(on(t, other, "ovs-vsctl", "get", "open_vswitch", ".", "external_ids:ovn-encap-ip"))[0]
		on(t, h, "ovn-sbctl", "chassis-add", other, "geneve", strings.Trim(ip, `"`),
			"--", "set", "chassis", other, "other_config:is-remote=true")
		t.Cleanup(func() { cleanup(t, h, "ovn-sbctl", "--if-exists", "chassis-del", other) })
		args := []string{"ovn-nbctl", "ls-add", "ping", "--", "set", "logical_switch", "ping", "other_config:requested-tnl-key=1000001"}
		for j, g := range guests {
			args = append(args, "--", "lsp-add", "ping", g.name,
				"--", "lsp-set-addresses", g.name, g.mac+" "+g.v4+" "+g.v6,
				"--", "lsp-set-options", g.name, "requested-tnl-key="+g.key, "requested-chassis="+all[j])
			if j != i {
				args = append(args, "--", "lsp-set-type", g.name, "remote")
			}
		}
		on(t, h, args...)
		t.Cleanup(func() { cleanup(t, h, "ovn-nbctl", "--if-exists", "ls-del", "ping") })
		run(t, "lab", "guest", h, guests[i].name, guests[i].mac, guests[i].v4+"/24", guests[i].v6+"/64")
		t.Cleanup(func() { cleanup(t, "", "lab", "guest-del", h, guests[i].name) })
	}
	settle(t, all)

	ping := func(address string) bool {
		return exec.CommandContext(t.Context(), "lab", "on", guests[0].name, "ping", "-c3", "-i0.2", "-W1", address).Run() == nil
	}
	for _, address := range []string{guests[1].v4, guests[1].v6} {
		if !ping(address) {
			t.Errorf("no answer from %s on %s", address, all[1])
		}
	}
	// This ping can fail: h1 without h2 in its list of hosts has no way there.
	on(t, all[0], "ovn-sbctl", "chassis-del", all[1])
	settle(t, all)
	if ping(guests[1].v4) {
		t.Errorf("%s answers, but %s knows no way to %s", guests[1].v4, all[0], all[1])
	}
}

// cleanup is run without the context of the test, which has ended by then.
func cleanup(t *testing.T, host string, command ...string) {
	if host != "" {
		command = append([]string{"lab", "on", host}, command...)
	}
	if out, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
		t.Logf("%s: %v\n%s", strings.Join(command, " "), err, out)
	}
}
