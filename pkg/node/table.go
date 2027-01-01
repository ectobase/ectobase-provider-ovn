// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The kernel has one table of connections, for all VMs of the host. A closed TCP connection keeps its place for
// a while, in Linux for 120 seconds: so 32,000 places would be some 270 short connections a second.
const (
	tableSize   = 1_000_000 // at least
	closedStays = 30        // seconds, at most
)

// Connections is how many places of that table are taken, and how many there are.
func Connections(sysctls string) (taken, all int, err error) {
	read := func(name string) int {
		b, e := os.ReadFile(filepath.Join(sysctls, "netfilter", name))
		n, e2 := strconv.Atoi(strings.TrimSpace(string(b)))
		err = errors.Join(err, cmp.Or(e, e2))
		return n
	}
	taken, all = read("nf_conntrack_count"), read("nf_conntrack_max")
	return taken, all, err
}

// ConnectionTable makes the table large enough, and lets closed connections go sooner. What is better already
// stays. sysctls is /proc/sys/net, or where a container has the host's.
func ConnectionTable(sysctls string) error {
	set := func(name string, want int, enough func(has int) bool) error {
		f := filepath.Join(sysctls, "netfilter", name)
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if has, err := strconv.Atoi(strings.TrimSpace(string(b))); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		} else if enough(has) {
			return nil
		}
		return os.WriteFile(f, []byte(strconv.Itoa(want)), 0)
	}
	return errors.Join(
		set("nf_conntrack_max", tableSize, func(has int) bool { return has >= tableSize }),
		set("nf_conntrack_tcp_timeout_time_wait", closedStays, func(has int) bool { return has <= closedStays }),
	)
}
