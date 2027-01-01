// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

const (
	// growEvery is how often the agent asks who needs more ports. A burst that needs more waits for that long.
	growEvery = 500 * time.Millisecond
	// growShare is which part of its time the agent may look at connections.
	growShare = 5
)

// side is one family of an attachment. Each has blocks of its own.
type side struct {
	attachment string
	v4         bool
}

// look is what the looks at the connections found of a side.
type look struct {
	lacks v1alpha1.WayOutReason // or ""
	// since is when it began to need less than it has, and most is how many ports it needed at most since then.
	since time.Time
	most  int
	// asks is how many ports it had when it needed more pieces of the provider, or 0.
	asks int32
}

// growAlways gives VMs more ports as they need them. It looks at those that are busy, and every now and then at all.
func (n *Node) growAlways(ctx context.Context) {
	if n.cfg.Translator == nil {
		return
	}
	var last time.Time
	for pause := growEvery; wait(ctx, pause); {
		began := time.Now()
		all := began.Sub(last) >= nat.Look
		if all {
			last = began
		}
		n.growWays(ctx, all, began)
		pause = max(growEvery, min(growShare*time.Since(began), nat.Look))
	}
}

// growWays is one look, and what follows from it.
func (n *Node) growWays(ctx context.Context, all bool, now time.Time) {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience/3)
	defer cancel()
	n.blocks.Lock()
	defer n.blocks.Unlock()
	w := n.way
	if w == nil || n.unsure {
		return // a pass of apply comes first
	}
	r, p := n.held()
	switch again, err := n.grow(ctx, r, p, w, all, now); {
	case err != nil:
		n.blind, n.unsure = err, true
		n.compare() // it may be that a step was not done
		n.work.ring()
	case again:
		n.blind = nil
		n.compare() // OVN has to know of a VPC that has a way out now
		n.work.ring()
	default:
		n.blind = nil
	}
	r, p = n.held()
	says, counts := n.sayWays(r, p, w)
	n.tellWays(says, counts, n.needs(w), n.leavesBy(w))
}

// grow says whether somebody got a first block.
func (n *Node) grow(ctx context.Context, r *nat.Record, p *ports, w *ways, all bool, now time.Time) (first bool, err error) {
	t, c := n.cfg.Translator, n.cfg.NAT
	var of []nat.From
	if !all {
		if of, err = t.Busy(ctx); err != nil || len(of) == 0 {
			return false, err
		}
	}
	use, err := t.Use(ctx, of)
	if err != nil {
		return false, err
	}
	up, err := uptime()
	if err != nil {
		return false, err
	}
	was := n.translation(r, p.open(), w)
	r.Expire(up, c.Wait)
	// Who has nothing comes first: else those that have some could take each one that gets free.
	first = n.firstBlocks(r, w)

	empty := map[nat.Block]bool{} // these go back
	if all {
		for _, b := range leftovers(r, p, w) {
			if use.Open[b] == 0 {
				empty[b] = true
			}
		}
	}
	looked, sides, shares := map[side]look{}, bySide(r), map[nat.Block]int{}
	by := w.byPieces()
	for s, has := range p.bySide() {
		if by[s.attachment] {
			sides[s] = has
		}
	}
	for _, l := range w.leavers {
		c := c
		if l.dedicated { // the provider knows the most, and here only what is too much matters
			c.StartPorts, c.MaxPorts = int(dataplane.SmallestPiece), int(dataplane.LargestPiece)
		}
		for _, v4 := range []bool{true, false} {
			a, _ := l.address(v4)
			s := side{l.attachment, v4}
			has, own := sides[s], w.own[s]
			if len(has) == 0 {
				continue
			}
			before, from := n.looked[s], nat.From{VPC: r.Numbers[l.vpc], Inner: a}
			if !all && !slices.Contains(of, from) {
				looked[s] = before
				for _, b := range has {
					if share := n.shares[b.Block]; share > 0 {
						shares[b.Block] = share
					}
				}
				continue
			}
			most, open, rests := use.Most[from], 0, false
			for _, b := range has {
				if b.Rests {
					rests = true
				} else {
					open += b.Size()
				}
			}
			if !own && rests && c.More(open, most) > 0 {
				n.rest(r, p, has, nil)
				rests, open = false, sizes(has)
			}
			is := look{since: before.since, most: max(before.most, most)}
			spare := c.Spare(has, is.most)
			if own { // new connections go by its own address, so all of these go back
				for _, b := range has {
					spare[b.Block] = true
				}
			} else if size := c.More(open, most); size > 0 && l.dedicated {
				if is.asks = int32(open); is.asks == before.asks { //nolint:gosec // few
					is.lacks = v1alpha1.WayOutNoMoreBlocks // it asked before, and got none
				}
			} else if size > 0 {
				given := false
				if w.why == "" {
					_, given = r.Give(c.Room(w.host.Out, v4), size, l.owner())
				}
				if !given {
					is.lacks = v1alpha1.WayOutNoMoreBlocks
				}
			} else if most >= open-open/16 {
				is.lacks = v1alpha1.WayOutNoPort
			}
			switch {
			case !all:
			case rests:
				for _, b := range has {
					// It rested before this look began, so nothing comes any more.
					if b.Rests && use.Open[b.Block] == 0 {
						empty[b.Block] = true
					}
				}
				fallthrough
			case is.since.IsZero(), len(spare) == 0:
				is.since, is.most = now, most
			case now.Sub(is.since) >= c.Idle:
				n.rest(r, p, has, spare)
				is.since, is.most = now, most
			}
			looked[s] = is
			// This look counted them, so it does not matter that the kernel forgets who is busy when their rules change.
			if !l.dedicated {
				has = r.Of(l.attachment, v4)
			}
			if len(has) > 1 {
				for _, b := range has {
					shares[b.Block] = b.Share(use.Full[b.Block])
				}
			}
		}
	}
	n.looked, n.shares = looked, shares

	if err := n.keepWays(r, p); err != nil {
		return false, err
	}
	less := r.Clone()
	stays := func(l nat.Lease) bool { return !empty[l.Block] }
	less.Release(up, stays)
	goes := func(x piece) bool { l, ok := x.lease(); return ok && empty[l.Block] }
	fewer := p.clone()
	if fewer != nil {
		fewer.close(goes)
	}
	is := n.translation(less, fewer.open(), w)
	if slices.Equal(was.Mappings, is.Mappings) {
		return first, nil
	}
	if err := t.Apply(ctx, is); err != nil && !errors.Is(err, nat.ErrNoPort) {
		return false, err
	}
	if len(empty) == 0 {
		return first, nil
	}
	if up, err = uptime(); err != nil { // the wait begins now, not before that
		return false, err
	}
	r.Release(up, stays)
	return first, n.keepWays(r, fewer)
}

// leftovers are the blocks by which nobody begins anything any more, and which nobody else counts: those of the host, of who leaves by public addresses now, and
// pieces that the provider has rest. Each is only for the connections that it has, however long these go on.
func leftovers(r *nat.Record, p *ports, w *ways) (all []nat.Block) {
	pieces, by := p.bySide(), w.byPieces()
	for _, l := range r.Taken() {
		if s := (side{l.Attachment, l.Address.Is4()}); l.Rests && by[l.Attachment] && len(pieces[s]) > 0 {
			all = append(all, l.Block)
		}
	}
	for _, x := range p.open() {
		if l, ok := x.lease(); ok && !whole(x.HostPiece) && (x.State == v1alpha1.PieceResting || !by[l.Attachment]) {
			all = append(all, l.Block)
		}
	}
	return all
}

// rest has these of the blocks of a side rest, and no others of them.
func (n *Node) rest(r *nat.Record, p *ports, has []nat.Lease, these map[nat.Block]bool) {
	is := map[nat.Block]bool{}
	for _, l := range has {
		is[l.Block] = true
	}
	r.Rest(func(l nat.Lease) bool {
		if !is[l.Block] {
			return l.Rests
		}
		return these[l.Block]
	})
	for i, x := range p.open() {
		if l, ok := x.lease(); ok && is[l.Block] {
			p.Open[i].Idle = these[l.Block]
		}
	}
}

// bySide are the blocks of each.
func bySide(r *nat.Record) map[side][]nat.Lease {
	all := map[side][]nat.Lease{}
	for _, l := range r.Taken() {
		s := side{l.Attachment, l.Address.Is4()}
		all[s] = append(all[s], l)
	}
	return all
}

func sizes(all []nat.Lease) (n int) {
	for _, l := range all {
		n += l.Size()
	}
	return n
}
