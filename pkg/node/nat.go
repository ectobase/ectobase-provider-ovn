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

// leaver is an interface that runs here, of a VPC that has a way out, or with a public address of its own.
type leaver struct {
	vpc, endpoint types.UID
	attachment    string
	addresses     []netip.Addr
	dedicated     bool // it leaves by pieces of public addresses
	isolated      bool // its VPC has no way out, so only what has an address of its own gets out
	owns          bool // it has a whole address here, or gets one
	coming        bool // it is still on another host, and only its whole address can be here before it
}

// getsOut says whether the provider lets a VPC out this way. Any other one is isolated: it has no block, and no port to the
// host.
func getsOut(v ovnlocal.VPC) bool {
	return v.NAT == v1alpha1.NATShared || v.NAT == v1alpha1.NATDedicated
}

// leavers are the interfaces of such VPCs whose ports are open here, and all owners. Of these also one that is about to come with a live move: with all in
// place before the switch, its connections go on at once.
func (n *Node) leavers(want ovnlocal.State, owners map[types.UID]bool) (all []*leaver) {
	comes := n.coming(want)
	for uid, v := range want.VPCs {
		for name, e := range v.Endpoints {
			owns := owners[types.UID(name)]
			if !getsOut(v) && !owns {
				continue
			}
			if e.Place == nil {
				continue
			}
			attachment, coming := e.Place.Attachment, false
			if owns && e.Place.Host != n.cfg.Host {
				attachment, coming = comes[types.UID(name)], true
			} else if e.Place.Host != n.cfg.Host {
				continue
			}
			if want.Taps[attachment] == "" {
				continue
			}
			l := &leaver{vpc: uid, endpoint: types.UID(name), attachment: attachment, coming: coming, dedicated: v.NAT == v1alpha1.NATDedicated, isolated: !getsOut(v), owns: owns}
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
	// on: something is translated here. shared: also by blocks of the host.
	on, shared bool
	// public is the device for dedicated NAT, without the forwarders, and forwarders are the numbers of all that are behind it.
	public     nat.Public
	forwarders []int32
	names      map[int32]string
	// own are the sides with a whole address. They need no blocks.
	own map[side]bool
	// ports: the host has the pieces that the provider says, and no others.
	ports bool
}

// coming are the attachments here of each interface that came with a live move, or comes. Of several it is the last one: the others are about to go.
func (n *Node) coming(want ovnlocal.State) map[types.UID]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	all := map[types.UID]string{}
	for id, a := range n.rec.Attachments {
		uid := a.Context.Interface.UID
		if last, there := all[uid]; a.Moved && want.Taps[id] != "" && (!there || a.Epoch > n.rec.Attachments[last].Epoch) {
			all[uid] = id
		}
	}
	return all
}

// held is what the record has.
func (n *Node) held() (*nat.Record, *ports) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.rec.NAT.Clone(), n.rec.Ports.clone()
}

// beginWays decides who has a way out, and with which block. It says in want which VPCs have one. says are the pieces that the provider gives, or
// nil if it says nothing of them.
func (n *Node) beginWays(ctx context.Context, want *ovnlocal.State, says *v1alpha1.HostPortsSpec) *ways {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience/3) // of its own: OVN has all of its time also if this hangs
	defer cancel()
	n.blocks.Lock()
	defer n.blocks.Unlock()
	_, had := n.held()
	w := &ways{leavers: n.leavers(*want, ownersOf(says, had)), shared: n.cfg.NAT.On()}
	if n.cfg.Translator == nil {
		w.ports = says != nil
		return w
	}
	w.reach(*want)
	w.on = w.shared || w.public.Device != "" || len(had.open()) > 0 || slices.ContainsFunc(w.leavers, func(l *leaver) bool { return l.dedicated || l.owns })
	if w.err = n.giveWays(ctx, *want, says, w); w.err != nil {
		n.unsure = true
	} else if w.on {
		n.way = w
	}
	// Also after an error: what was given out goes on, but not for a VPC that is isolated by now.
	r, p := n.held()
	if !w.on || r == nil {
		return w
	}
	want.VPCs = maps.Clone(want.VPCs)
	leaves := func(vpc types.UID) {
		if v, there := want.VPCs[vpc]; there {
			v.WayOut = r.Numbers[vpc]
			want.VPCs[vpc] = v
		}
	}
	for _, l := range r.Taken() {
		if getsOut(want.VPCs[l.VPC]) {
			leaves(l.VPC)
		}
	}
	for _, l := range w.leavers {
		if p.has(l) {
			leaves(l.vpc)
		}
	}
	return w
}

func (n *Node) giveWays(ctx context.Context, want ovnlocal.State, says *v1alpha1.HostPortsSpec, w *ways) error {
	t := n.cfg.Translator
	now, err := uptime()
	if err != nil {
		return err
	}
	r, p := n.held()
	next := p.arrived(w.here(p)) // without a word of the provider, the host keeps what it has
	if says != nil {
		next = p.follow(says, w.here(p))
	}
	w.own = next.owns()
	if !w.on && r == nil { // it never was
		err := n.keepWays(nil, next)
		w.ports = err == nil && says != nil
		return err
	}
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
		// Its pieces are on record elsewhere. Each connection of them would be one more block here.
		mine := func(b nat.Block) bool {
			return slices.ContainsFunc(p.open(), func(x piece) bool {
				l, ok := x.lease()
				return ok && l.Address == b.Address && l.First <= b.First && b.Last <= l.Last
			})
		}
		r.Found(slices.DeleteFunc(found, mine), now)
		if err := n.keepWays(r, p); err != nil {
			return err
		}
	}
	if r == nil { // the last dedicated VPC had left, and another one is here now
		r = &nat.Record{}
	}
	if !w.on {
		if first || n.way != nil {
			if err := t.Remove(ctx); err != nil {
				return err
			}
			r.Release(now, func(nat.Lease) bool { return false })
			r.Forget(func(types.UID) bool { return false })
			n.waysKnown, n.way = true, nil
		}
		if r.Expire(now, n.cfg.NAT.Wait); r.Empty() {
			r = nil
		}
		err := n.keepWays(r, next)
		w.ports = err == nil && says != nil
		return err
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

	// First what goes: those that have no port here any more, or whose block or own address is one that the host lost or got, and the pieces that
	// the provider took.
	mine := map[string]*leaver{}
	for _, l := range w.leavers {
		mine[l.attachment] = l
	}
	// Those of a VPC that leaves by public addresses now stay as well: they rest once there is a piece (turn), and go when they are empty (grow).
	stays := func(l nat.Lease) bool {
		of := mine[l.Attachment]
		if of == nil || of.isolated || of.coming || !w.shared || !slices.Contains(w.host.Own, l.Address) {
			return false
		}
		a, has := of.address(l.Address.Is4())
		return has && !slices.Contains(w.host.Own, a)
	}
	kept := p.both(next)
	if first || p != nil && len(kept) < len(p.Open) || slices.ContainsFunc(r.Taken(), func(l nat.Lease) bool { return !stays(l) }) {
		less := r.Clone()
		less.Release(now, stays)
		// The ports are as they were, or not there yet, and then nothing comes from them.
		if err := t.Apply(ctx, n.translation(less, kept, w)); err != nil && !errors.Is(err, nat.ErrNoPort) {
			return err
		}
		if now, err = uptime(); err != nil { // the wait begins now, not before that
			return err
		}
		r.Release(now, stays)
		if err := n.keepWays(r, next); err != nil {
			return err
		}
		n.waysKnown = true
	}

	r.Expire(now, n.cfg.NAT.Wait)
	if w.shared {
		if err := n.cfg.NAT.Fits(w.host.Out); err != nil {
			w.why = "no VM gets a way out: " + err.Error()
		}
		n.firstBlocks(r, w)
	}
	n.turn(r, next, w)
	n.wake(r, next, w)
	for _, l := range w.leavers {
		if next.has(l) {
			r.Number(l.vpc)
		}
	}
	err = n.keepWays(r, next)
	if opened := slices.ContainsFunc(next.open(), func(x piece) bool { return !slices.Contains(p.open(), x) }); err == nil && opened && n.way != nil {
		// OVN needs about a second to confirm a pass, and a VM that is here already does not wait for that. From one that is new to OVN nothing comes yet.
		if err = t.Apply(ctx, n.translation(r, next.open(), w)); errors.Is(err, nat.ErrNoPort) {
			err = nil
		}
	}
	w.ports = err == nil && says != nil
	return err
}

// turn has the blocks of the host rest of each side that has a piece of a public address: from now on its new connections go by that, and never by the host again.
func (n *Node) turn(r *nat.Record, p *ports, w *ways) {
	pieces, by := p.bySide(), w.byPieces()
	r.Rest(func(l nat.Lease) bool {
		return l.Rests || by[l.Attachment] && len(pieces[side{l.Attachment, l.Address.Is4()}]) > 0
	})
}

// byPieces are the attachments that leave by pieces of public addresses. The others may still have some, if they did before.
func (w *ways) byPieces() map[string]bool {
	all := map[string]bool{}
	for _, l := range w.leavers {
		all[l.attachment] = l.dedicated
	}
	return all
}

// wake has the blocks of a side take new connections again that all rest: it had a whole address, or it leaves by the host again.
func (n *Node) wake(r *nat.Record, p *ports, w *ways) {
	by := w.byPieces()
	for pieces, sides := range map[bool]map[side][]nat.Lease{false: bySide(r), true: p.bySide()} {
		for s, has := range sides {
			if !w.own[s] && by[s.attachment] == pieces && !slices.ContainsFunc(has, func(l nat.Lease) bool { return !l.Rests }) {
				n.rest(r, p, has, nil)
			}
		}
	}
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
			if !has || l.dedicated || l.isolated || l.coming || w.own[side{l.attachment, v4}] || slices.Contains(w.host.Own, a) || len(sides[side{l.attachment, v4}]) > 0 || len(room) == 0 || !r.Number(l.vpc) {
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

// translation is what the record says, with these pieces, for the Translator.
func (n *Node) translation(r *nat.Record, open []piece, w *ways) nat.State {
	s := nat.State{Never: w.never, Public: w.public}
	s.Public.Forwarders = n.ways(w.forwarders)
	of := map[string]*leaver{}
	for _, l := range w.leavers {
		of[l.attachment] = l
	}
	has := map[int]bool{} // and whether nothing of it leaves by the host
	// An address of a VPC has one VM. If the provider ever gives it to two, only the first one counts: with blocks of both for one
	// address, the connections of each would be wrong for the other.
	whose := map[nat.From]string{}
	// Nor does an address that is whole have two. The provider never says so, and what comes from outside would have to go to one of them.
	twice := map[netip.Addr]bool{}
	add := func(l nat.Lease, public, in bool) {
		i := of[l.Attachment]
		if i == nil || r.Numbers[i.vpc] == 0 {
			return
		}
		vpc := r.Numbers[i.vpc]
		a, ok := i.address(l.Address.Is4())
		if from := (nat.From{VPC: vpc, Inner: a}); ok && cmp.Or(whose[from], l.Attachment) == l.Attachment {
			if twice[l.Address] {
				return
			}
			twice[l.Address] = l.Whole()
			never, seen := has[vpc]
			has[vpc], whose[from] = (i.dedicated || i.isolated) && (never || !seen) && public, l.Attachment
			rests := l.Rests || public && !l.Whole() && !i.dedicated // the last connections of before
			s.Mappings = append(s.Mappings, nat.Mapping{VPC: vpc, Inner: a, Block: l.Block, Rests: rests, Share: n.shares[l.Block], Public: public, In: in})
		}
	}
	for _, l := range r.Taken() {
		add(l, false, false)
	}
	// Whole ones first: if they are two, or there are ports of the same address, the first one counts.
	slices.SortStableFunc(open, func(a, b piece) int { return cmp.Compare(b.Ports, a.Ports) })
	for _, p := range open {
		// A VM with an address of the host keeps its pieces, and does not get out while the host has that address.
		if l, ok := p.lease(); ok && !w.hosts(of[l.Attachment], l.Address.Is4()) {
			add(l, true, l.Whole() && !p.Coming)
		}
	}
	s.VPCs = slices.Sorted(maps.Keys(has))
	for _, v := range s.VPCs {
		if has[v] {
			s.Dedicated = append(s.Dedicated, v)
		}
	}
	return s
}

// hosts says whether the address of an interface is also one of the host.
func (w *ways) hosts(l *leaver, v4 bool) bool {
	if l == nil {
		return false
	}
	a, has := l.address(v4)
	return has && slices.Contains(w.host.Own, a)
}

// keepWays writes the record. It keeps copies: the caller goes on with r and p, and what it changes then has to be written too.
func (n *Node) keepWays(r *nat.Record, p *ports) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	next := n.rec.clone()
	next.NAT, next.Ports = r.Clone(), p.clone()
	return n.commitLocked(next)
}

// finishWays has the blocks translated, once the VPCs have their ports, and notes what there is to say.
func (n *Node) finishWays(ctx context.Context, w *ways) {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience/3)
	defer cancel()
	n.blocks.Lock()
	defer n.blocks.Unlock()
	r, p := n.held()
	if w.err == nil && w.on {
		if n.answers == nil && len(w.forwarders) > 0 {
			n.look(ctx, w.forwarders) // else one that does not answer would get connections until the first look
		}
		s := n.translation(r, p.open(), w)
		w.err = n.cfg.Translator.Apply(ctx, s)
		if w.err == nil {
			// The numbers of VPCs that have no port any more.
			r.Forget(func(uid types.UID) bool { return slices.Contains(s.VPCs, r.Numbers[uid]) })
			w.err = n.keepWays(r, p)
		}
		n.unsure = w.err != nil
	}
	var says *v1alpha1.WayOutStatus
	var counts []wayCounts
	if w.on {
		says, counts = n.sayWays(r, p, w)
	} else if w.err != nil || len(w.leavers) > 0 {
		says = &v1alpha1.WayOutStatus{Message: switchedOff}
		if w.err != nil {
			says.Message += ", and what is left of it does not go: " + w.err.Error()
		}
		says.Without = w.without(func(*leaver, bool) v1alpha1.WayOutReason { return v1alpha1.WayOutNotOffered })
	}
	n.tellWays(says, counts, n.needs(w), n.leavesBy(w))
}

const switchedOff = "it is switched off"

// tellWays has the host say it, if it is new.
func (n *Node) tellWays(says *v1alpha1.WayOutStatus, counts []wayCounts, needs []v1alpha1.PortsNeed, by *wayForwarders) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.counts, n.by = counts, by
	if !slices.Equal(n.asked, needs) {
		n.asked = needs
		n.news.ring()
	}
	if !equality.Semantic.DeepEqual(n.wayOut, says) {
		if says != nil && (n.wayOut == nil || n.wayOut.Message != says.Message) {
			n.cfg.Log.Info("the way out of VPCs", "message", cmp.Or(says.Message, "all is well"))
		}
		n.wayOut = says
		n.news.ring()
	}
}

func (n *Node) sayWays(r *nat.Record, p *ports, w *ways) (says *v1alpha1.WayOutStatus, counts []wayCounts) {
	says = &v1alpha1.WayOutStatus{}
	message := slices.Concat(w.host.Missing, w.lacks())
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
	c, has, pieces := n.cfg.NAT, bySide(r), p.bySide()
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
		s := side{l.attachment, v4}
		byForwarder := l.dedicated || w.own[s]
		switch {
		case l.coming, l.isolated && !byForwarder:
			return "" // it is meant to have none
		case !w.asked && len(has[s]) == 0:
			return "" // nobody knows what the host has
		case w.hosts(l, v4):
			return v1alpha1.WayOutHostAddress
		case l.dedicated && !w.own[s] && slices.ContainsFunc(has[s], func(l nat.Lease) bool { return !l.Rests }):
			return n.looked[s].lacks // it has no piece yet, and goes on by the host until then
		case byForwarder && !v4 && !w.host.Forwards6:
			return v1alpha1.WayOutNotOffered
		case byForwarder && len(w.forwarders) == 0:
			return v1alpha1.WayOutNoForwarder
		case w.own[s]:
			return ""
		case l.dedicated && !slices.ContainsFunc(pieces[s], func(l nat.Lease) bool { return !l.Rests }):
			return v1alpha1.WayOutNoBlock
		case l.dedicated:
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
