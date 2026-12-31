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

// The way out. The record has who has which block, and is on the disk before anything goes by it. A block goes this
// way: it is taken, it is on the disk, it is translated. And back: it is not translated any more, no connection of it is
// left, it waits, and that is on the disk.
//
// No error here keeps the host from being ready: its VMs run, and reach each other. The HostState says what is wrong.

// leaver is an interface that runs here, of a VPC that has a way out.
type leaver struct {
	vpc, endpoint types.UID
	attachment    string
	addresses     []netip.Addr
	lacks         map[string]v1alpha1.WayOutReason // by family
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
			l := &leaver{vpc: uid, endpoint: types.UID(name), attachment: e.Place.Attachment, lacks: map[string]v1alpha1.WayOutReason{}}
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
// translated.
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
	t, on := n.cfg.Translator, n.cfg.NAT.On()
	n.mu.Lock()
	r := n.rec.NAT
	n.mu.Unlock()
	w := &ways{leavers: n.leavers(*want)}
	if t == nil || !on && r == nil {
		return w
	}
	w.err = n.giveWays(ctx, *want, w, on)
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
	for _, v4 := range []bool{true, false} {
		blocks := n.cfg.NAT.Blocks(w.host.Out, v4)
		for _, l := range w.leavers {
			a, has := l.address(v4)
			if !has {
				continue
			}
			if slices.Contains(w.host.Own, a) {
				l.lacks[nat.Family(v4)] = v1alpha1.WayOutHostAddress
				continue
			}
			if _, has := r.Of(l.attachment, v4); has || len(blocks) == 0 {
				continue
			}
			if w.why != "" || !r.Number(l.vpc) || !r.Give(blocks, nat.Owner{VPC: l.vpc, Interface: l.endpoint, Attachment: l.attachment}) {
				l.lacks[nat.Family(v4)] = v1alpha1.WayOutNoBlock
			}
		}
	}
	return n.keepWays(r)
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
	// An address of a VPC has one VM. If the provider ever gives it to two, only the first one counts: with two blocks for one
	// address, the connections of each would be wrong for the other.
	type key struct {
		vpc   int
		inner netip.Addr
	}
	seen := map[key]bool{}
	for _, l := range r.Taken() {
		vpc := r.Numbers[l.VPC]
		if i := of[l.Attachment]; i != nil {
			if a, ok := i.address(l.Address.Is4()); ok && !seen[key{vpc, a}] {
				has[vpc], seen[key{vpc, a}] = true, true
				s.Mappings = append(s.Mappings, nat.Mapping{VPC: vpc, Inner: a, Block: l.Block})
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
	var full []nat.Mapping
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
		if w.err == nil {
			full, w.err = n.cfg.Translator.Full(ctx)
		}
	}
	var says *v1alpha1.WayOutStatus
	if on {
		says = n.sayWays(r, w, full)
	} else if w.err != nil || len(w.leavers) > 0 {
		says = &v1alpha1.WayOutStatus{Message: "it is switched off"}
		if w.err != nil {
			says.Message += ", and what is left of it does not go: " + w.err.Error()
		}
		w.lack(true, v1alpha1.WayOutNotOffered)
		w.lack(false, v1alpha1.WayOutNotOffered)
		says.Without = w.without()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !equality.Semantic.DeepEqual(n.wayOut, says) {
		if says != nil && (n.wayOut == nil || n.wayOut.Message != says.Message) {
			n.cfg.Log.Info("the way out of VPCs", "message", cmp.Or(says.Message, "all is well"))
		}
		n.wayOut = says
		n.news.ring()
	}
}

func (n *Node) sayWays(r *nat.Record, w *ways, full []nat.Mapping) *v1alpha1.WayOutStatus {
	says := &v1alpha1.WayOutStatus{}
	message := slices.Clone(w.host.Missing)
	if w.why != "" {
		message = append(message, w.why)
	}
	if w.err != nil {
		message = append(message, w.err.Error())
	}
	says.Message = strings.Join(message, "; ")
	if r == nil {
		return says
	}
	for _, v4 := range []bool{true, false} {
		blocks := n.cfg.NAT.Blocks(w.host.Out, v4)
		if len(blocks) == 0 {
			if w.asked { // else the host may have an address for them
				w.lack(v4, v1alpha1.WayOutNotOffered)
			}
			continue
		}
		says.Blocks = append(says.Blocks, v1alpha1.WayOutBlocks{Family: nat.Family(v4), Total: int32(len(blocks)), Free: int32(r.Free(blocks))}) //nolint:gosec // few
		for _, l := range w.leavers {                                                                                                            // also if an error came before they could get one
			if _, has := l.address(v4); has && l.lacks[nat.Family(v4)] == "" {
				if _, has := r.Of(l.attachment, v4); !has {
					l.lacks[nat.Family(v4)] = v1alpha1.WayOutNoBlock
				}
			}
		}
	}
	for _, m := range full {
		for _, l := range w.leavers {
			if r.Numbers[l.vpc] == m.VPC && slices.Contains(l.addresses, m.Inner) {
				l.lacks[nat.Family(m.Inner.Is4())] = v1alpha1.WayOutNoPort
			}
		}
	}
	says.Without = w.without()
	return says
}

// lack notes why the interfaces with an address of a family have no way out there. What was noted before stays.
func (w *ways) lack(v4 bool, why v1alpha1.WayOutReason) {
	for _, l := range w.leavers {
		if _, has := l.address(v4); has && l.lacks[nat.Family(v4)] == "" {
			l.lacks[nat.Family(v4)] = why
		}
	}
}

func (w *ways) without() (all []v1alpha1.WithoutWayOut) {
	for _, l := range w.leavers {
		for _, family := range slices.Sorted(maps.Keys(l.lacks)) {
			all = append(all, v1alpha1.WithoutWayOut{Endpoint: l.endpoint, Family: family, Attachment: l.attachment, Reason: l.lacks[family]})
		}
	}
	return all
}
