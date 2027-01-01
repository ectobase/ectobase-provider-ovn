// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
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

// Tunnels keeps the tunnels out of that table. Geneve sends each connection of a VM from another port, so each would take two places more, one for each direction, which no limit of a VM counts. Linux
// remembers connections only if somebody on the host needs it, such as our NAT, kube-proxy or Docker, but then those of everybody. The zero value is ready.
type Tunnels struct {
	listed     string // our rules, as nft says them
	generation uint32 // the one of the kernel's rules then
}

const tunnelTable = "ectobase-tunnels"

const tunnelRules = `table inet ` + tunnelTable + `
delete table inet ` + tunnelTable + `
table inet ` + tunnelTable + ` {
	chain in { type filter hook prerouting priority raw; policy accept;
		udp dport 6081 fib daddr type local notrack
	}
	chain out { type filter hook output priority raw; policy accept;
		udp dport 6081 notrack
	}
}
`

// Forget writes the rules, if they are not there.
func (t *Tunnels) Forget() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	generation, err := nft.Generation()
	if err != nil || t.listed != "" && generation == t.generation {
		return err
	}
	if t.listed != "" {
		if now, err := nft.Run(ctx, "", "list", "table", "inet", tunnelTable); err == nil && now == t.listed {
			t.generation = generation
			return nil
		}
	}
	t.listed = ""
	if _, err := nft.Run(ctx, tunnelRules, "-f", "-"); err != nil {
		return err
	}
	if generation, err = nft.Generation(); err != nil {
		return err
	}
	listed, err := nft.Run(ctx, "", "list", "table", "inet", tunnelTable)
	if err != nil {
		return err
	}
	t.listed, t.generation = listed, generation
	return nil
}
