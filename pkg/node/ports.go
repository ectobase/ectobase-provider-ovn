// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Dedicated NAT: VMs leave by pieces of public addresses, which the provider gives (HostPorts). A piece goes the way of a block of shared NAT: it is
// on the disk, and then it is translated. And back: it is not translated any more, no connection of it is left, that is on the disk, and then the
// host says so. But the provider waits before somebody else gets it, and not the host.

// ports are the pieces that this host has. There are none in the record until this boot of the host has seen what the provider says: all that
// this names then is of the time before, and nobody knows what of it was open.
type ports struct {
	Open []piece `json:"open,omitempty"`
	// Closed are the pieces that were closed, or never open, and that the provider still names. They never open again.
	Closed []v1alpha1.ClosedPiece `json:"closed,omitempty"`
}

// piece is one that a VM has.
type piece struct {
	v1alpha1.HostPiece
	// Attachment is the run of the interface that has it. Another one gets others.
	Attachment string `json:"attachment"`
	// Idle: the interface did not need it for some time. So it takes no new connections, and is closed once it has none.
	Idle bool `json:"idle,omitempty"`
	// Coming: the interface is still on another host, and is about to come with a live move. Until then nobody new gets in by it.
	Coming bool `json:"coming,omitempty"`
}

func same(a, b v1alpha1.HostPiece) bool {
	return a.Address == b.Address && a.First == b.First && a.Ports == b.Ports && a.Giving == b.Giving && a.Endpoint == b.Endpoint
}

// whole says whether a piece is an address that an interface has for itself. It never runs out of ports, and while the interface has it, it needs no others of
// that family.
func whole(x v1alpha1.HostPiece) bool { return x.Ports == dataplane.AllPorts }

// rests: no new connection goes by it. By a whole one the VM goes in any case: it has the state Resting while the VM comes with a live move, and the VM
// may be here already. Once it is, new ones get in from outside too: what comes here at all is up to the forwarders, and they send to open ones only.
func (p piece) rests() bool {
	return !whole(p.HostPiece) && (p.Idle || p.State != v1alpha1.PieceOpen)
}

func (p piece) is() v1alpha1.ClosedPiece {
	return v1alpha1.ClosedPiece{Address: p.Address, First: p.First, Giving: p.Giving}
}

// lease is the piece as grow sees it.
func (p piece) lease() (l nat.Lease, ok bool) {
	a, err := netip.ParseAddr(p.Address)
	l.Block = nat.Block{Address: a, First: uint16(p.First), Last: uint16(p.First + p.Ports - 1)} //nolint:gosec // the API has checked it
	l.Interface, l.Attachment, l.Rests = p.Endpoint, p.Attachment, p.rests()
	return l, err == nil
}

// follow is what the host has to have after this word of the provider. here says which attachment of those that run here may have a piece, or "", and
// whether that is still on another host. What is open in p, and not in the result, has to close before the result counts.
func (p *ports) follow(says *v1alpha1.HostPortsSpec, here func(v1alpha1.HostPiece) (string, bool)) *ports {
	next := &ports{}
	for _, x := range says.Pieces {
		attachment, coming := here(x)
		now := piece{HostPiece: x, Attachment: attachment, Coming: coming}
		closes := p == nil || x.State == v1alpha1.PieceClosing || slices.Contains(p.Closed, now.is())
		if !closes {
			i := slices.IndexFunc(p.Open, func(had piece) bool { return had.is() == now.is() })
			if i < 0 {
				if now.Attachment != "" && !says.Restored && (x.State == v1alpha1.PieceOpen || whole(x)) {
					next.Open = append(next.Open, now)
				}
				continue
			}
			had := p.Open[i]
			now.Idle = had.Idle
			closes = had.Attachment != now.Attachment || !same(had.HostPiece, x) || coming && !had.Coming // it was here, and has left
		}
		if closes {
			next.Closed = append(next.Closed, now.is())
		} else {
			next.Open = append(next.Open, now)
		}
	}
	return next
}

// arrived is p without a word of the provider: only those that are not on another host any more have come.
func (p *ports) arrived(here func(v1alpha1.HostPiece) (string, bool)) *ports {
	p = p.clone()
	for i, x := range p.open() {
		if attachment, coming := here(x.HostPiece); attachment == x.Attachment && !coming {
			p.Open[i].Coming = false
		}
	}
	return p
}

// both are the pieces that are open here and in next.
func (p *ports) both(next *ports) (all []piece) {
	if p == nil {
		return nil
	}
	for _, x := range next.Open {
		if slices.ContainsFunc(p.Open, func(had piece) bool { return same(had.HostPiece, x.HostPiece) && had.Attachment == x.Attachment }) {
			all = append(all, x)
		}
	}
	return all
}

func (p *ports) clone() *ports {
	if p == nil {
		return nil
	}
	return &ports{Open: slices.Clone(p.Open), Closed: slices.Clone(p.Closed)}
}

// close is for pieces that are not translated any more.
func (p *ports) close(these func(piece) bool) {
	var open []piece
	for _, x := range p.Open {
		if these(x) {
			p.Closed = append(p.Closed, x.is())
		} else {
			open = append(open, x)
		}
	}
	p.Open = open
}

// needs are the interfaces that need more, as the provider wants to hear it.
func (n *Node) needs(w *ways) (all []v1alpha1.PortsNeed) {
	for _, l := range w.leavers {
		for _, v4 := range []bool{true, false} {
			if has := n.looked[side{l.attachment, v4}].asks; has > 0 {
				all = append(all, v1alpha1.PortsNeed{Endpoint: l.endpoint, Family: nat.Family(v4), Has: has})
			}
		}
	}
	slices.SortFunc(all, func(a, b v1alpha1.PortsNeed) int {
		return cmp.Or(cmp.Compare(a.Endpoint, b.Endpoint), cmp.Compare(a.Family, b.Family))
	})
	return all
}

func (p *ports) open() []piece {
	if p == nil {
		return nil
	}
	return p.Open
}

// has says whether an interface has a piece.
func (p *ports) has(l *leaver) bool {
	return slices.ContainsFunc(p.open(), func(x piece) bool { return x.Attachment == l.attachment })
}

// owns are the sides with a whole address.
func (p *ports) owns() map[side]bool {
	all := map[side]bool{}
	for _, x := range p.open() {
		if l, ok := x.lease(); ok && whole(x.HostPiece) {
			all[side{l.Attachment, l.Address.Is4()}] = true
		}
	}
	return all
}

// ownersOf are the interfaces that have a whole address here, or get one.
func ownersOf(says *v1alpha1.HostPortsSpec, p *ports) map[types.UID]bool {
	all := map[types.UID]bool{}
	add := func(x v1alpha1.HostPiece) {
		if whole(x) {
			all[x.Endpoint] = true
		}
	}
	if says != nil {
		for _, x := range says.Pieces {
			add(x)
		}
	}
	for _, x := range p.open() {
		add(x.HostPiece)
	}
	return all
}

// byForwarder are the interfaces with something of a public address open here, and the owners: also those of a VPC that leaves by the host again, until it is closed.
func byForwarder(says *v1alpha1.HostPortsSpec, p *ports) map[types.UID]bool {
	all := ownersOf(says, p)
	for _, x := range p.open() {
		all[x.Endpoint] = true
	}
	return all
}

// bySide are the pieces of each that the provider does not have rest. Those that do are on their way out, and nobody counts on them. Nor are whole
// addresses here: they never grow.
func (p *ports) bySide() map[side][]nat.Lease {
	all := map[side][]nat.Lease{}
	for _, x := range p.open() {
		if l, ok := x.lease(); ok && x.State == v1alpha1.PieceOpen && !whole(x.HostPiece) {
			s := side{l.Attachment, l.Address.Is4()}
			all[s] = append(all[s], l)
		}
	}
	return all
}

// here says which attachment may have a piece: of a public address with ports only one of a VPC that leaves by it, and a whole address any. One that leaves by the host
// again keeps what is open in p, for its last connections. coming: it is still on another host, so it has a whole one only while that rests.
func (w *ways) here(p *ports) func(v1alpha1.HostPiece) (attachment string, coming bool) {
	all := map[types.UID]*leaver{}
	for _, l := range w.leavers {
		all[l.endpoint] = l
	}
	return func(x v1alpha1.HostPiece) (string, bool) {
		l := all[x.Endpoint]
		if l == nil || !whole(x) && l.coming {
			return "", false
		}
		if !whole(x) && !l.dedicated && (l.isolated || !slices.ContainsFunc(p.open(), func(had piece) bool { return same(had.HostPiece, x) && had.Attachment == l.attachment })) {
			return "", false
		}
		return l.attachment, l.coming
	}
}

// reach notes what this host sends to the forwarders by, and which there are.
func (w *ways) reach(want ovnlocal.State) {
	if want.Public.Host.Number == 0 {
		return
	}
	w.public = nat.Public{Device: ovnlocal.PublicHost, Address: dataplane.PublicAddress(want.Public.Host.Number)}
	w.names = map[int32]string{}
	for _, h := range want.Hosts {
		if h.ForwarderNumber != 0 && len(h.DroppedFor) == 0 {
			w.names[h.ForwarderNumber] = h.Forwarder
			w.forwarders = append(w.forwarders, h.ForwarderNumber)
		}
	}
	slices.Sort(w.forwarders)
}

// lacks is what only the operator can change.
func (w *ways) lacks() (all []string) {
	dedicated, v6 := false, false
	for _, l := range w.leavers {
		if l.dedicated || l.owns {
			_, has := l.address(false)
			dedicated, v6 = true, v6 || has
		} else if !w.shared && !slices.Contains(all, switchedOff) {
			all = append(all, switchedOff)
		}
	}
	if v6 && w.asked && !w.host.Forwards6 && !w.shared { // else shared NAT says it
		all = append(all, "the host does not forward IPv6: net.ipv6.conf.all.forwarding is 0")
	}
	if dedicated && w.byOne() {
		all = append(all, "all connections from one address to another go by the same forwarder: net.ipv4.fib_multipath_hash_policy and net.ipv6.fib_multipath_hash_policy are not both 1")
	}
	return all
}

// byOne: this host does not spread the connections of a VM to one destination over the forwarders.
func (w *ways) byOne() bool { return w.asked && !w.host.ByPort && len(w.forwarders) > 1 }

// leavesBy is for the metrics.
func (n *Node) leavesBy(w *ways) *wayForwarders {
	if len(w.forwarders) == 0 {
		return nil
	}
	by := &wayForwarders{answers: map[string]bool{}, byOne: w.byOne()}
	for _, f := range w.forwarders {
		s := n.answers[f]
		by.answers[w.names[f]] = s != nil && s.ready
	}
	return by
}

// A forwarder is as well as its answers. One that answers gets connections after a while, and one that does not loses them soon. If none answers,
// all of them get some: then it is more likely that the looks are wrong.

// ways are the forwarders that get what leaves.
func (n *Node) ways(all []int32) (to []nat.Forwarder) {
	for _, answers := range []bool{true, false} {
		for _, f := range all {
			if s := n.answers[f]; !answers || s != nil && s.ready {
				to = append(to, nat.Forwarder{Address: dataplane.PublicAddress(f), MAC: dataplane.PublicMAC(f)})
			}
		}
		if len(to) > 0 {
			return to
		}
	}
	return nil
}

// look asks the forwarders, and says whether others get what leaves now. The first time it goes by the one answer.
func (n *Node) look(ctx context.Context, all []int32) (changed bool) {
	if n.cfg.Look == nil {
		return false
	}
	return n.hear(all, n.ask(ctx, all))
}

func (n *Node) ask(ctx context.Context, all []int32) []int32 {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Probes.Timeout)
	defer cancel()
	answer, err := n.cfg.Look(ctx, all, n.cfg.Probes.Retry)
	if err != nil {
		return nil // the device is not there, for example
	}
	return answer
}

func (n *Node) hear(all, answer []int32) (changed bool) {
	was, first := n.ways(all), n.answers == nil
	now := map[int32]*steady{}
	for _, f := range all {
		s := n.answers[f]
		if s == nil {
			s = &steady{ready: first && slices.Contains(answer, f)}
		}
		s.look(slices.Contains(answer, f), n.cfg.Probes)
		now[f] = s
	}
	n.answers = now
	return !slices.Equal(was, n.ways(all))
}

// lookAlways looks at the forwarders, and sends nothing more to one that does not answer.
func (n *Node) lookAlways(ctx context.Context) {
	if n.cfg.Translator == nil || n.cfg.Look == nil {
		return
	}
	tick := time.NewTicker(n.cfg.Probes.Period) // the time for the answers is a part of it
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		n.blocks.Lock()
		var all []int32
		if n.way != nil {
			all = n.way.forwarders
		}
		n.blocks.Unlock()
		if len(all) == 0 {
			continue
		}
		n.turnTo(ctx, n.ask(ctx, all)) // nobody waits for that: blocks is free
	}
}

// turnTo goes by what the forwarders answered.
func (n *Node) turnTo(ctx context.Context, answer []int32) {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience/3)
	defer cancel()
	n.blocks.Lock()
	defer n.blocks.Unlock()
	w := n.way
	if w == nil || len(w.forwarders) == 0 {
		return
	}
	if changed := n.hear(w.forwarders, answer); !changed || n.unsure {
		return // a pass of apply comes first
	}
	n.cfg.Log.Info("which forwarders get what VMs send changed", "forwarders", n.ways(w.forwarders), "of", w.forwarders)
	r, p := n.held()
	if err := n.cfg.Translator.Apply(ctx, n.translation(r, p.open(), w)); err != nil && !errors.Is(err, nat.ErrNoPort) {
		n.unsure = true
		n.compare()
		n.work.ring()
	}
}

// reportPorts says which pieces are closed and who needs more, if the provider has not got that yet.
func (n *Node) reportPorts(ctx context.Context) error {
	o := n.follow.hostPorts()
	if o == nil || n.cfg.Translator == nil {
		return nil
	}
	n.mu.Lock()
	p, status := n.rec.Ports.clone(), v1alpha1.HostPortsStatus{Needs: slices.Clone(n.asked)}
	n.mu.Unlock()
	if p == nil {
		return nil // it has not looked at them yet
	}
	status.Closed = p.Closed
	if equality.Semantic.DeepEqual(o.Status, status) {
		return nil
	}
	// Only if it is still the same one: another one begins anew. A null takes away what was said before.
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": o.UID}, "status": map[string]any{"needs": status.Needs, "closed": status.Closed}})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Renew)
	defer cancel()
	to := &v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: o.Name}}
	return n.cfg.API.Status().Patch(ctx, to, client.RawPatch(types.MergePatchType, patch))
}
