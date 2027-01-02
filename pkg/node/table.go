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

	"github.com/go-logr/logr"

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

// Buckets has enough of them for that table. Else a packet has to look at many entries once it is full: with 800,000 connections, one CPU of a host did
// 360,000 packets a second with enough, 250,000 with the 262,144 that Linux takes above 4 GB of memory, and 95,000 with the 65,536 of a smaller machine. A
// bucket is 8 bytes.
type Buckets struct {
	Sysctls string // as for ConnectionTable
	Log     logr.Logger
	done    bool
}

// Raise makes as many as the table has places, if there are fewer. Call it again and again: it does that once, as soon as the kernel has the table. All packets wait while the kernel moves the entries, so it must not happen
// later, when the table is fuller, because somebody changed it. All works without, only slower: so if it may not write, it says that and goes on.
func (b *Buckets) Raise() {
	f := filepath.Join(b.Sysctls, "netfilter/nf_conntrack_buckets")
	s, err := os.ReadFile(f)
	if b.done || errors.Is(err, os.ErrNotExist) {
		return
	}
	b.done = true
	has, err2 := strconv.Atoi(strings.TrimSpace(string(s)))
	began := time.Now()
	if err = cmp.Or(err, err2); err == nil && has < tableSize {
		err = os.WriteFile(f, []byte(strconv.Itoa(tableSize)), 0)
	}
	if err != nil {
		b.Log.Info("The table of connections may have too few buckets, and is slow then when it is full. Set net.netfilter.nf_conntrack_buckets on the machine.", "error", err.Error(), "want", tableSize)
	} else if has < tableSize {
		b.Log.Info("The table of connections has more buckets now.", "before", has, "now", tableSize, "megabytes", tableSize*8/1_000_000, "took", time.Since(began))
	}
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
