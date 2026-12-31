// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// The way out. The record has who has which blocks, and is on the disk before anything goes by it. A block goes this
// way: it is taken, it is on the disk, it is translated. And back: it is not translated any more, no connection of it is
// left, it waits, and that is on the disk. grow.go gives VMs more blocks while they run, and takes back what they do not need.
//
// No error here keeps the host from being ready: its VMs run, and reach each other. The HostState says what is wrong.

// leaver is an interface that runs here, of a VPC that has a way out.
type leaver struct {
	vpc, endpoint types.UID
	attachment    string
	addresses     []netip.Addr
}

// getsOut says whether the provider lets a VPC out this way. Any other one is isolated: it has no block, and no port to the
// host.
func getsOut(v ovnlocal.VPC) bool { return v.NAT == v1alpha1.NATShared }

// leavers are the interfaces of such VPCs whose ports are open here.
func (n *Node) leavers(want ovnlocal.State) (all []*leaver) {
	for uid, v := range want.VPCs {
		if !getsOut(v) {
			continue
		}
		for name, e := range v.Endpoints {
			if e.Place == nil || e.Place.Host != n.cfg.Host || want.Taps[e.Place.Attachment] == "" {
				continue
			}
			l := &leaver{vpc: uid, endpoint: types.UID(name), attachment: e.Place.Attachment}
			for _, s := range e.Addresses {
				if a, err := netip.ParseAddr(s); err == nil {
					l.addresses = append(l.addresses, a)
				}
			}
			all = append(all, l)
		}
	}
	slices.SortFunc(all, func(a, b *leaver) int { return strings.Compare(a.attachment, b.attachment) })
	return all
}

// ways is one pass for the way out: begin gives out blocks, before OVN is told of the ports, and finish has them
// translated. In between VMs may get more (growWays).
type ways struct {
	leavers []*leaver
	host    nat.Host
	asked   bool // host is what it says
	never   []netip.Addr
	err     error
	why     string // no new blocks are given out
}

// beginWays decides who has a way out, and with which block. It says in want which VPCs have one.
func (n *Node) beginWays(ctx context.Context, want *ovnlocal.State) *ways {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience/3) // of its own: OVN has all of its time also if this hangs
	defer cancel()
	n.blocks.Lock()
	defer n.blocks.Unlock()
	t, on := n.cfg.Translator, n.cfg.NAT.On()
	n.mu.Lock()
	r := n.rec.NAT
	n.mu.Unlock()
	w := &ways{leavers: n.leavers(*want)}
	if t == nil || !on && r == nil {
		return w
	}
	if w.err = n.giveWays(ctx, *want, w, on); w.err != nil {
		n.unsure = true
	} else if on {
		n.way = w
	}
	// Also after an error: what was given out goes on, but not for a VPC that is isolated by now.
	n.mu.Lock()
	r = n.rec.NAT
	n.mu.Unlock()
	if !on || r == nil {
		return w
	}
	want.VPCs = maps.Clone(want.VPCs)
	for _, l := range r.Taken() {
		if v, there := want.VPCs[l.VPC]; there && getsOut(v) {
			v.WayOut = r.Numbers[l.VPC]
			want.VPCs[l.VPC] = v
		}
	}
	return w
}

func (n *Node) giveWays(ctx context.Context, want ovnlocal.State, w *ways, on bool) error {
	t := n.cfg.Translator
	now, err := uptime()
	if err != nil {
		return err
	}
	n.mu.Lock()
	r := n.rec.NAT.Clone()
	n.mu.Unlock()
	first := !n.waysKnown
	if first {
		found, before, err := t.Found(ctx)
		if err != nil {
			return err
		}
		if r == nil && before {
			r = nat.Lost(now)
		} else if r == nil {
			r = &nat.Record{}
		}
		r.Found(found, now)
		if err := n.keepWays(r); err != nil {
			return err
		}
	}
	if !on {
		if first {
			if err := t.Remove(ctx); err != nil {
				return err
			}
			r.Release(now, func(nat.Lease) bool { return false })
			r.Forget(func(types.UID) bool { return false })
			n.waysKnown = true
		}
		if r.Expire(now, n.cfg.NAT.Wait); r.Empty() {
			r = nil
		}
		return n.keepWays(r)
	}
	if w.host, err = t.Host(ctx); err != nil {
		return err
	}
	w.asked = true
	for _, h := range want.Hosts {
		if a, err := netip.ParseAddr(h.Address); err == nil {
			w.never = append(w.never, a)
		}
	}

	// First what goes: those that have no port here any more, or whose block or own address is one that the host lost or got.
	mine := map[string]*leaver{}
	for _, l := range w.leavers {
		mine[l.attachment] = l
	}
	stays := func(l nat.Lease) bool {
		of := mine[l.Attachment]
		if of == nil || !slices.Contains(w.host.Own, l.Address) {
			return false
		}
		a, has := of.address(l.Address.Is4())
		return has && !slices.Contains(w.host.Own, a)
	}
	if first || slices.ContainsFunc(r.Taken(), func(l nat.Lease) bool { return !stays(l) }) {
		less := r.Clone()
		less.Release(now, stays)
		// The ports are as they were, or not there yet, and then nothing comes from them.
		if err := t.Apply(ctx, n.translation(less, w)); err != nil && !errors.Is(err, nat.ErrNoPort) {
			return err
		}
		if now, err = uptime(); err != nil { // the wait begins now, not before that
			return err
		}
		r.Release(now, stays)
		if err := n.keepWays(r); err != nil {
			return err
		}
		n.waysKnown = true
	}

	r.Expire(now, n.cfg.NAT.Wait)
	if err := n.cfg.NAT.Fits(w.host.Out); err != nil {
		w.why = "no VM gets a way out: " + err.Error()
	}
	n.firstBlocks(r, w)
	return n.keepWays(r)
}

// firstBlocks gives one to each that has none. It says whether somebody got one.
func (n *Node) firstBlocks(r *nat.Record, w *ways) (got bool) {
	if w.why != "" {
		return false
	}
	sides := bySide(r)
	for _, v4 := range []bool{true, false} {
		room := n.cfg.NAT.Room(w.host.Out, v4)
		for _, l := range w.leavers {
			a, has := l.address(v4)
			if !has || slices.Contains(w.host.Own, a) || len(sides[side{l.attachment, v4}]) > 0 || len(room) == 0 || !r.Number(l.vpc) {
				continue
			}
			if _, ok := r.Give(room, n.cfg.NAT.StartPorts, l.owner()); ok {
				got = true
			}
		}
	}
	return got
}

func (l *leaver) owner() nat.Owner {
	return nat.Owner{VPC: l.vpc, Interface: l.endpoint, Attachment: l.attachment}
}

func (l *leaver) address(v4 bool) (netip.Addr, bool) {
	for _, a := range l.addresses {
		if a.Is4() == v4 {
			return a, true
		}
	}
	return netip.Addr{}, false
}

// translation is what the record says, for the Translator.
func (n *Node) translation(r *nat.Record, w *ways) nat.State {
	s := nat.State{Never: w.never}
	of := map[string]*leaver{}
	for _, l := range w.leavers {
		of[l.attachment] = l
	}
	has := map[int]bool{}
	// An address of a VPC has one VM. If the provider ever gives it to two, only the first one counts: with blocks of both for one
	// address, the connections of each would be wrong for the other.
	whose := map[nat.From]string{}
	for _, l := range r.Taken() {
		vpc := r.Numbers[l.VPC]
		if i := of[l.Attachment]; i != nil {
			if a, ok := i.address(l.Address.Is4()); ok && cmp.Or(whose[nat.From{VPC: vpc, Inner: a}], l.Attachment) == l.Attachment {
				has[vpc], whose[nat.From{VPC: vpc, Inner: a}] = true, l.Attachment
				s.Mappings = append(s.Mappings, nat.Mapping{VPC: vpc, Inner: a, Block: l.Block, Rests: l.Rests, Share: n.shares[l.Block]})
			}
		}
	}
	s.VPCs = slices.Sorted(maps.Keys(has))
	return s
}

// keepWays writes the record. It keeps a copy: the caller goes on with r, and what it changes then has to be written too.
func (n *Node) keepWays(r *nat.Record) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	next := n.rec.clone()
	next.NAT = r.Clone()
	return n.commitLocked(next)
}

// finishWays has the blocks translated, once the VPCs have their ports, and notes what there is to say.
func (n *Node) finishWays(ctx context.Context, w *ways) {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience/3)
	defer cancel()
	n.blocks.Lock()
	defer n.blocks.Unlock()
	n.mu.Lock()
	r := n.rec.NAT.Clone()
	n.mu.Unlock()
	on := n.cfg.Translator != nil && n.cfg.NAT.On()
	if w.err == nil && on {
		s := n.translation(r, w)
		w.err = n.cfg.Translator.Apply(ctx, s)
		if w.err == nil {
			// The numbers of VPCs that have no port any more.
			r.Forget(func(uid types.UID) bool { return slices.Contains(s.VPCs, r.Numbers[uid]) })
			w.err = n.keepWays(r)
		}
		n.unsure = w.err != nil
	}
	var says *v1alpha1.WayOutStatus
	var counts []wayCounts
	if on {
		says, counts = n.sayWays(r, w)
	} else if w.err != nil || len(w.leavers) > 0 {
		says = &v1alpha1.WayOutStatus{Message: "it is switched off"}
		if w.err != nil {
			says.Message += ", and what is left of it does not go: " + w.err.Error()
		}
		says.Without = w.without(func(*leaver, bool) v1alpha1.WayOutReason { return v1alpha1.WayOutNotOffered })
	}
	n.tellWays(says, counts)
}

// tellWays has the host say it, if it is new.
func (n *Node) tellWays(says *v1alpha1.WayOutStatus, counts []wayCounts) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.counts = counts
	if !equality.Semantic.DeepEqual(n.wayOut, says) {
		if says != nil && (n.wayOut == nil || n.wayOut.Message != says.Message) {
			n.cfg.Log.Info("the way out of VPCs", "message", cmp.Or(says.Message, "all is well"))
		}
		n.wayOut = says
		n.news.ring()
	}
}

func (n *Node) sayWays(r *nat.Record, w *ways) (says *v1alpha1.WayOutStatus, counts []wayCounts) {
	says = &v1alpha1.WayOutStatus{}
	message := slices.Clone(w.host.Missing)
	if w.why != "" {
		message = append(message, w.why)
	}
	if err := cmp.Or(w.err, n.blind); err != nil {
		message = append(message, err.Error())
	}
	says.Message = strings.Join(message, "; ")
	if r == nil {
		return says, nil
	}
	c, has := n.cfg.NAT, bySide(r)
	for _, v4 := range []bool{true, false} {
		if room := c.Room(w.host.Out, v4); len(room) > 0 {
			total := 0
			for _, b := range room {
				total += b.Size() / c.StartPorts
			}
			of := wayCounts{family: nat.Family(v4), ports: r.Count(room, c.StartPorts)}
			for s, blocks := range has {
				if s.v4 == v4 {
					of.interfaces++
					if sizes(blocks) >= c.MaxPorts {
						of.full++
					}
				}
			}
			counts = append(counts, of)
			says.Blocks = append(says.Blocks, v1alpha1.WayOutBlocks{Family: of.family, Total: int32(total), Free: int32(of.ports.Fits)}) //nolint:gosec // few
		}
	}
	says.Without = w.without(func(l *leaver, v4 bool) v1alpha1.WayOutReason {
		a, _ := l.address(v4)
		s := side{l.attachment, v4}
		switch {
		case !w.asked && len(has[s]) == 0:
			return "" // nobody knows what the host has
		case slices.Contains(w.host.Own, a):
			return v1alpha1.WayOutHostAddress
		case w.asked && len(c.Room(w.host.Out, v4)) == 0:
			return v1alpha1.WayOutNotOffered
		case len(has[s]) == 0: // also if an error came before it could get one
			return v1alpha1.WayOutNoBlock
		}
		return n.looked[s].lacks
	})
	return says, counts
}

// without are those with an address of a family for which there is a reason.
func (w *ways) without(why func(l *leaver, v4 bool) v1alpha1.WayOutReason) (all []v1alpha1.WithoutWayOut) {
	for _, l := range w.leavers {
		for _, v4 := range []bool{true, false} {
			if _, has := l.address(v4); has {
				if reason := why(l, v4); reason != "" {
					all = append(all, v1alpha1.WithoutWayOut{Endpoint: l.endpoint, Family: nat.Family(v4), Attachment: l.attachment, Reason: reason})
				}
			}
		}
	}
	return all
}
