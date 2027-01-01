// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"cmp"
	"maps"
	"net/netip"
	"slices"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

// Table is what a forwarder goes by.
type Table struct {
	// History is the life of the provider's store that it is from.
	History string
	// Public are all addresses that this forwarder passes on. What comes for one of them and is in no grain, and not for a whole one, is dropped.
	Public []netip.Prefix
	// Grains say which host has a piece, by the number of its port at the switch public.
	Grains map[Grain]int32
	// Whole are the addresses that one interface has for itself. They are asked before the grains.
	Whole map[netip.Addr]Whole
}

// Whole says where such an address is, by the numbers of the hosts. In the moment of a live move several have it.
type Whole struct {
	// To is the one that gets what comes from outside. 0: nobody.
	To int32
	// From are those that may send as it, the lowest first.
	From []int32
}

// Grain is the smallest piece of an address: dataplane.SmallestPiece ports from First on. A flow
// finds all ports of one.
type Grain struct {
	Address netip.Addr
	First   uint16
}

func (t *Table) hosts() map[int32]bool {
	all := map[int32]bool{}
	for _, h := range t.Grains {
		all[h] = true
	}
	for _, w := range t.Whole {
		for _, h := range w.From {
			all[h] = true
		}
	}
	return all
}

// Hosts are the numbers of those that have something, the lowest first.
func (t *Table) Hosts() []int32 { return slices.Sorted(maps.Keys(t.hosts())) }

// Entries is how many pieces and addresses it says something about.
func (t *Table) Entries() int {
	n := len(t.Grains)
	for _, w := range t.Whole {
		n += len(w.From)
		if w.To != 0 {
			n++
		}
	}
	return n
}

// Why a packet was dropped.
const (
	// WrongSender: a host sent something from an address or a port that is not its own.
	WrongSender = "wrong_sender"
	// NoPiece: something came for a port that no host has.
	NoPiece = "no_piece"
	// Unsupported: it is neither TCP nor UDP nor a ping, nor an error about one of these.
	Unsupported = "unsupported"
	// TooManyPings and TooManyErrors: there were more than the agent looks at (Limits).
	TooManyPings, TooManyErrors = "too_many_pings", "too_many_icmp_errors"
)

// Reasons are all of them.
var Reasons = []string{WrongSender, NoPiece, Unsupported, TooManyPings, TooManyErrors}

// TableOf is the table of what the provider says. Ports that two hosts have are in no grain, and wrong names them: the
// provider never says so, and no packet may reach the wrong VM. Two hosts may have the same whole address, and then the one with the
// highest giving of those where it is open gets what comes. Two with the same giving, or ports of a whole address, are wrong too.
func TableOf(history string, pieces map[int32][]Piece, pools []netip.Prefix) (t *Table, wrong []Grain) {
	t = &Table{History: history, Grains: map[Grain]int32{}, Whole: map[netip.Addr]Whole{}}
	single, givings, twins := map[netip.Addr]bool{}, map[netip.Addr]int64{}, map[netip.Addr]bool{}
	for host, all := range pieces {
		for _, p := range all {
			if p.Ports == dataplane.AllPorts {
				w := t.Whole[p.Address]
				w.From = append(w.From, host)
				if g := givings[p.Address]; p.Open && (w.To == 0 || p.Giving > g) {
					w.To, givings[p.Address], twins[p.Address] = host, p.Giving, false
				} else if p.Open && p.Giving == g {
					twins[p.Address] = true
				}
				t.Whole[p.Address], single[p.Address] = w, true
				continue
			}
			for at := p.First; at < p.First+p.Ports; at += dataplane.SmallestPiece {
				g := Grain{p.Address, uint16(at)} //nolint:gosec // validated by the API server
				if _, twice := t.Grains[g]; twice {
					wrong = append(wrong, g)
				}
				t.Grains[g] = host
			}
			single[p.Address] = true
		}
	}
	for a, w := range t.Whole {
		slices.Sort(w.From)
		if w.From = slices.Compact(w.From); twins[a] {
			w.To, wrong = 0, append(wrong, Grain{Address: a})
		}
		t.Whole[a] = w
	}
	for g := range t.Grains {
		if _, whole := t.Whole[g.Address]; whole {
			wrong = append(wrong, g)
		}
	}
	for _, g := range wrong {
		delete(t.Grains, g)
	}
	t.Public = slices.Clone(pools)
	for a := range single {
		if !slices.ContainsFunc(pools, func(p netip.Prefix) bool { return p.Contains(a) }) {
			t.Public = append(t.Public, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	slices.SortFunc(t.Public, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	t.Public = slices.Compact(t.Public)
	return t, wrong
}

// Piece are some ports of a public address, or all of it.
type Piece struct {
	Address      netip.Addr
	First, Ports int32
	// Only for a whole one: what comes from outside goes to the host where it is Open, and of several to that with the highest Giving.
	Giving int64
	Open   bool
}
