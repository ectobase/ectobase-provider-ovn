// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"math/bits"
	"math/rand/v2"
	"net/netip"
	"slices"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// What follows gives the ports of the public addresses of a NATGateway (type Dedicated) to the VMs of its VPC, and takes them back. The
// rules are those of models/tla/Translate.tla:
//
//   - A piece is on record (AddressPorts) before its host has it (HostPorts), and one interface has it at a time.
//   - It goes to somebody else once its host said that it is closed, or was deleted, and a time after that (Config.Wait). A host that
//     says nothing keeps it. No forwarder is asked.
//   - After a restore, nobody gets anything before the forwarders have the new table (tables).

// defaultDrain is NATGateway.spec.drainSeconds, if that is not set.
const defaultDrain = 300 * time.Second

// firstPiecePort is the first port that is given out. Those below are for servers.
const firstPiecePort = 1024

// reconcilePorts sees to all addresses of a NATGateway in one pass, so whoever asks at the same moment is one write. It is also for one
// that is gone, as long as a VM has or had ports of it. Without a namespace, it is an AddressPool (shared.go). It returns when to come again.
func (n *network) reconcilePorts(ctx context.Context, key client.ObjectKey) (time.Duration, error) {
	if !n.served.Load() {
		return 0, errNotYet // the VMs do not have their places again, so it would take from all
	}
	if err := n.leads(ctx); err != nil { // else what the cache says may be from long ago, and the address somebody else's by now
		return 0, err
	}
	if key.Namespace == "" {
		return n.reconcileShared(ctx, key.Name)
	}
	p := n.pass(objectKey(kindGateway, key))
	if err := p.read(ctx, key); err != nil {
		return 0, err
	}
	if err := p.takeBack(ctx); err != nil {
		return 0, err
	}
	if err := p.give(ctx); err != nil {
		return 0, err
	}
	return p.next, p.end(ctx)
}

func (n *network) pass(object string) *pass {
	return &pass{n: n, object: object, uses: sets.New[string](), vms: map[types.UID]dataplanev1alpha1.EndpointSpec{}, own: sets.New[outlet](), gone: map[string]bool{}, now: time.Now()}
}

// pass is one look at the addresses of a NATGateway or of a pool (shared.go), or at one address of an interface or a load balancer (own.go).
type pass struct {
	n      *network
	object string
	whole  string // that address, or empty
	now    time.Time
	next   time.Duration // when to come again

	user    *own                    // of that address. nil: there is none
	stored  **own                   // the same by what is stored now, once somebody asked
	gateway *ovnv1alpha1.NATGateway // nil: there is none that counts
	shared  *sharing                // of a pool, or nil
	gives   bool                    // it gives ports to those who ask
	uses    sets.Set[string]        // its addresses
	vms     map[types.UID]dataplanev1alpha1.EndpointSpec
	own     sets.Set[outlet] // those of them that have an own address, and need no ports
	hosts   sets.Set[string]
	says    map[string]dataplanev1alpha1.HostPortsStatus // by host
	gone    map[string]bool                              // what central said of a host that has no HostState
}

// entries are those that it is about.
func (p *pass) entries() []entry {
	if p.whole != "" {
		return p.n.book.one(p.whole)
	}
	return p.n.book.about(p.object)
}

// soon has it come again by then.
func (p *pass) soon(d time.Duration) {
	if d = max(d, time.Millisecond); p.next == 0 || d < p.next {
		p.next = d
	}
}

func (p *pass) read(ctx context.Context, key client.ObjectKey) error {
	n := p.n
	g, there, err := get(ctx, n.c, key.Namespace, key.Name, &ovnv1alpha1.NATGateway{})
	if err != nil {
		return err
	}
	if (!there || g.Spec.Type != ovnv1alpha1.NATGatewayDedicated) && len(n.book.about(p.object)) == 0 {
		return nil
	}
	var vpc types.UID
	if there && !gone(g) && g.Spec.Type == ovnv1alpha1.NATGatewayDedicated {
		counts, err := n.gatewayOf(ctx, g.Namespace, g.Spec.VPCRef.Name)
		if err != nil {
			return err
		}
		v, _, err := get(ctx, n.c, g.Namespace, g.Spec.VPCRef.Name, &ovnv1alpha1.VPC{})
		if err != nil {
			return err
		}
		if vpc = v.Status.ID; counts != nil && counts.UID == g.UID && vpc != "" {
			p.gateway, p.gives = g, true
		}
	}
	if err := p.readAllHosts(ctx); err != nil || p.gateway == nil {
		return err
	}
	if err := p.readVMs(ctx, vpc, client.ObjectKey{Namespace: g.Namespace, Name: g.Spec.VPCRef.Name}); err != nil {
		return err
	}
	return p.addresses(ctx)
}

// readAllHosts reads which hosts there are, and what they say of their pieces.
func (p *pass) readAllHosts(ctx context.Context) error {
	n, hosts, ports := p.n, &dataplanev1alpha1.HostStateList{}, &dataplanev1alpha1.HostPortsList{}
	if err := errors.Join(n.c.List(ctx, hosts, client.UnsafeDisableDeepCopy), n.c.List(ctx, ports, client.UnsafeDisableDeepCopy)); err != nil {
		return err
	}
	p.hosts, p.says = sets.New[string](), map[string]dataplanev1alpha1.HostPortsStatus{}
	for i := range hosts.Items {
		p.hosts.Insert(hosts.Items[i].Name)
	}
	for i := range ports.Items {
		p.says[ports.Items[i].Name] = ports.Items[i].Status
	}
	return nil
}

// readVMs adds the interfaces of a VPC that are on the network.
func (p *pass) readVMs(ctx context.Context, vpc types.UID, name client.ObjectKey) error {
	endpoints := &dataplanev1alpha1.EndpointList{}
	if err := p.n.c.List(ctx, endpoints, client.MatchingFields{inVPC: string(vpc)}, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	for i := range endpoints.Items {
		if e := &endpoints.Items[i]; e.Spec.Place != nil {
			p.vms[types.UID(e.Name)] = e.Spec
		}
	}
	for o := range p.n.book.whole(objectKey(kindVPC, name)) {
		p.own.Insert(o)
	}
	return nil
}

// addresses takes those that the NATGateway names. What is wrong with one is in its status (reconcileGateway), and holds only that one.
func (p *pass) addresses(ctx context.Context) error {
	n, g := p.n, p.gateway
	has := map[string]bool{} // whether it is on record for this NATGateway
	for _, e := range n.book.about(p.object) {
		has[e.Spec.Address] = e.Spec.Owner == string(g.UID)
	}
	for _, name := range g.Spec.Addresses {
		a, err := n.gatewayAddress(ctx, g, name)
		if errors.As(err, new(why)) {
			continue
		}
		if err != nil {
			return err
		}
		if a.Status.UsedBy == nil {
			a.Status.UsedBy = &ovnv1alpha1.AddressUser{Kind: kindGateway, Name: g.Name, UID: g.UID}
			if err := n.c.Status().Update(ctx, a); err != nil { // on the version that was read
				return err
			}
		}
		mine, known := has[a.Status.Address]
		if !known && len(n.book.one(a.Status.Address)) > 0 {
			continue // somebody had it alone. The end of that is news
		}
		if !known {
			if err := n.book.put(ctx, newRecord(a.Status.Address, g.UID, p.object)); err != nil {
				return err
			}
			mine = true
		}
		if mine { // else a NATGateway of this name had it before, and somebody may still have ports of that
			p.uses.Insert(a.Status.Address)
		}
	}
	return nil
}

// newRecord is the AddressPorts of an address that nobody has ports of. An older one may have been there: it has other numbers.
func newRecord(address string, owner types.UID, object string) *recordv1alpha1.AddressPorts {
	return &recordv1alpha1.AddressPorts{ObjectMeta: metav1.ObjectMeta{Name: record.AddressPortsName(address)},
		Spec: recordv1alpha1.AddressPortsSpec{Address: address, Owner: string(owner), Object: object, Given: 1 + rand.Int64N(1<<40)}} //nolint:gosec // no secret
}

// gatewayAddress is an IPAddress that a NATGateway names, or why it cannot have it.
func (n *network) gatewayAddress(ctx context.Context, g *ovnv1alpha1.NATGateway, name string) (*ovnv1alpha1.IPAddress, error) {
	a, there, err := get(ctx, n.c, g.Namespace, name, &ovnv1alpha1.IPAddress{})
	switch {
	case err != nil:
		return nil, err
	case !there:
		return nil, because(reasonMissing, "there is no IPAddress %s", name)
	case a.Spec.PoolRef.Name == "":
		return nil, because(reasonWrong, "the IPAddress %s is of a Subnet, and only addresses of an AddressPool can be here", name)
	}
	if u := a.Status.UsedBy; u != nil {
		if u.UID != g.UID {
			return nil, because(reasonTaken, "the %s %s has the IPAddress %s", u.Kind, u.Name, name)
		}
		if a.Status.Address != "" {
			return a, nil
		}
	}
	if why, ok := isReady(a.Status.Conditions, false); !ok {
		return nil, because(reasonNotReady, "the IPAddress %s: %s", name, why)
	}
	return a, nil
}

// takeBack notes what is closed, has closed what has to go, and lets go of what has waited.
func (p *pass) takeBack(ctx context.Context) error {
	for _, e := range p.entries() {
		if err := p.takeBackOf(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

func (p *pass) takeBackOf(ctx context.Context, e entry) error {
	serves, over := p.whole != "" || p.uses.Has(e.Spec.Address), false
	left := p.n.book.leave(e.Spec.Address, !serves, p.now)
	switch {
	case serves:
	case p.shared != nil: // it rests until it is empty
		over = p.shared.lost.Has(e.Spec.Address)
	default:
		drain := time.Duration(0) // with its NATGateway the connections end
		if p.gateway != nil && e.Spec.Owner == string(p.gateway.UID) {
			drain = defaultDrain
			if s := p.gateway.Spec.DrainSeconds; s != nil {
				drain = time.Duration(*s) * time.Second
			}
		}
		if left := left.Add(drain).Sub(p.now); left > 0 {
			p.soon(left)
		} else {
			over = true
		}
	}
	var closing []int64
	var pieces []recordv1alpha1.AddressPiece
	changed, wait := false, p.n.ports.Wait
	for _, x := range e.Spec.Pieces {
		if x.Waits {
			if left := e.since[x.Giving].Add(wait).Sub(p.now); left > 0 {
				p.soon(left)
				pieces = append(pieces, x)
			} else {
				changed = true
			}
			continue
		}
		closed := slices.Contains(p.says[x.Host].Closed, dataplanev1alpha1.ClosedPiece{Address: e.Spec.Address, First: x.First, Giving: x.Giving})
		if !closed && !p.hosts.Has(x.Host) {
			// Whoever deletes a host says that it is off.
			var err error
			if closed, err = p.hostGone(ctx, x.Host); err != nil {
				return err
			}
			if !closed {
				p.soon(again)
			}
		}
		if closed {
			x.Waits, changed = true, true
			p.soon(wait)
		} else if !e.closing.Has(x.Giving) {
			ends := over
			if !ends && !p.here(x) {
				var err error // it is never taken back, so not by what the cache has
				if ends, err = p.elsewhere(ctx, x); err != nil {
					return err
				}
			}
			if ends {
				closing = append(closing, x.Giving)
			}
		}
		pieces = append(pieces, x)
	}
	if changed {
		o := e.DeepCopy()
		o.Spec.Pieces = pieces
		if err := p.n.book.put(ctx, o); err != nil {
			return err
		}
	}
	p.n.book.close(e.Spec.Address, closing...)
	return nil
}

// here says whether a piece is where its interface is.
func (p *pass) here(x recordv1alpha1.AddressPiece) bool {
	if p.whole != "" {
		return p.user.has(x)
	}
	at := p.vms[x.Endpoint].Place
	return at != nil && at.Host == x.Host
}

// elsewhere says whether it is not, by what is stored now.
func (p *pass) elsewhere(ctx context.Context, x recordv1alpha1.AddressPiece) (bool, error) {
	if p.whole != "" {
		if p.stored == nil { // once for all pieces: a load balancer may have hundreds of targets
			o, err := p.n.ownerOf(ctx, p.n.live, p.whole)
			if err != nil {
				return false, err
			}
			p.stored = &o
		}
		return !(*p.stored).has(x), nil
	}
	if p.gateway == nil && p.shared == nil {
		return true, nil
	}
	e, there, err := get(ctx, p.n.live, "", string(x.Endpoint), &dataplanev1alpha1.Endpoint{})
	if err != nil {
		return false, err
	}
	if !there || e.Spec.Place == nil || e.Spec.Place.Host != x.Host {
		return true, nil
	}
	if p.shared == nil {
		return false, nil
	}
	in, err := p.n.inShared(ctx, e.Spec.VPC)
	return !in, err
}

// hostGone says whether central has no such host any more. Only it knows: after a restore, a HostState is missing for each of them at first.
func (p *pass) hostGone(ctx context.Context, name string) (bool, error) {
	if is, known := p.gone[name]; known {
		return is, nil
	}
	if _, there, err := get(ctx, p.n.live, "", name, &dataplanev1alpha1.HostState{}); err != nil || there {
		return false, err
	}
	cell, host, _ := dataplane.SplitHostName(name)
	c, there, err := get(ctx, p.n.central, "", cell, &computev1alpha1.ComputeCell{})
	if err != nil {
		return false, err
	}
	is := !there || find(c.Status.Hosts, func(h computev1alpha1.CellHost) bool { return h.Name == host }) == nil
	p.gone[name] = is
	return is, nil
}

// asks is an interface that gets more ports of a family.
type asks struct {
	endpoint  types.UID
	host      string
	v4        bool
	has, size int
}

// give gives each VM its first piece, and more to those that need more.
func (p *pass) give(ctx context.Context) error {
	if !p.gives || p.n.tables.wait() {
		return nil
	}
	c, short := p.n.ports, map[string]int{} // by whom it is that has none left
	all := map[string]entry{}
	for _, e := range p.n.book.about(p.object) {
		if p.uses.Has(e.Spec.Address) {
			all[e.Spec.Address] = e
		}
	}
	changed := map[string]*recordv1alpha1.AddressPorts{}
	for _, v4 := range []bool{true, false} {
		r, rooms := &nat.Record{}, []nat.Block{}
		type vm struct {
			endpoint types.UID
			host     string
		}
		has, places := map[vm]int{}, map[vm]map[netip.Addr]bool{}
		open := func(a netip.Addr) {
			// From 0 on, so that a piece begins at a multiple of its size.
			rooms = append(rooms, nat.Block{Address: a, First: 0, Last: 65535})
			r.Leases = append(r.Leases, nat.Lease{Block: nat.Block{Address: a, First: 0, Last: firstPiecePort - 1}, Owner: nat.Owner{Attachment: taken}})
		}
		for a, e := range all {
			at, err := netip.ParseAddr(a)
			if err != nil || at.Is4() != v4 {
				continue
			}
			open(at)
			for _, x := range e.Spec.Pieces {
				l := nat.Lease{Block: block(at, x), Owner: nat.Owner{Host: x.Host, Interface: x.Endpoint}}
				if !x.Waits {
					l.Attachment = taken
				}
				r.Leases = append(r.Leases, l)
				if m := (vm{x.Endpoint, x.Host}); !x.Waits && !e.closing.Has(x.Giving) {
					if has[m] += int(x.Ports); places[m] == nil {
						places[m] = map[netip.Addr]bool{}
					}
					places[m][at] = true
				}
			}
		}
		if len(rooms) == 0 && !p.shared.offers(v4) {
			continue
		}
		var ask []asks
		for id, e := range p.vms {
			if m := (vm{id, e.Place.Host}); has[m] == 0 && !p.own.Has(outlet{spot{id, m.host}, v4}) && p.hosts.Has(m.host) && slices.ContainsFunc(e.Addresses, func(s string) bool { a, err := netip.ParseAddr(s); return err == nil && a.Is4() == v4 }) {
				ask = append(ask, asks{endpoint: id, host: m.host, v4: v4, size: c.StartPorts})
			}
		}
		for host, s := range p.says {
			for _, need := range s.Needs {
				m := vm{need.Endpoint, host}
				// What it has now is not what it had when it asked: it got more since, or some of it has to be closed.
				if need.Family != nat.Family(v4) || has[m] == 0 || has[m] != int(need.Has) || p.own.Has(outlet{spot{need.Endpoint, host}, v4}) || p.whose(need.Endpoint) == "" {
					continue
				}
				if size := c.More(has[m], has[m]); size > 0 {
					ask = append(ask, asks{endpoint: m.endpoint, host: host, v4: v4, has: has[m], size: size})
				}
			}
		}
		// Who has nothing comes first: else those that have some could take each one that gets free.
		slices.SortFunc(ask, func(a, b asks) int { return cmp.Or(cmp.Compare(a.has, b.has), cmp.Compare(a.endpoint, b.endpoint)) })
		free := map[netip.Addr]int{}
		for _, room := range rooms {
			free[room.Address] = r.Count([]nat.Block{room}, int(dataplane.SmallestPiece)).Free
		}
		full := p.shared == nil // nothing is added by itself to a NATGateway
		for _, x := range ask {
			// The first piece is of the address with the most free ports, and more is of one that it has already, if there is some.
			mine := places[vm{x.endpoint, x.host}]
			slices.SortFunc(rooms, func(a, b nat.Block) int {
				if mine[a.Address] != mine[b.Address] {
					return map[bool]int{true: -1, false: 1}[mine[a.Address]]
				}
				return cmp.Or(cmp.Compare(free[b.Address], free[a.Address]), a.Address.Compare(b.Address))
			})
			who := nat.Owner{Host: x.host, Interface: x.endpoint, Attachment: taken}
			b, ok := r.Give(rooms, x.size, who)
			if !ok && !full {
				a, err := p.another(ctx, v4)
				if err != nil {
					return err
				}
				if full = a == ""; !full {
					at, err := netip.ParseAddr(a)
					if err != nil {
						return err
					}
					open(at)
					free[at] = 65536 - firstPiecePort
					all[a] = entry{AddressPorts: newRecord(a, p.shared.pool.UID, p.object)}
					p.uses.Insert(a)
					b, ok = r.Give(rooms, x.size, who)
				}
			}
			if !ok {
				short[p.whose(x.endpoint)]++
				continue
			}
			free[b.Address] -= b.Size()
			a := b.Address.String()
			if changed[a] == nil {
				changed[a] = all[a].DeepCopy()
			}
			add(&changed[a].Spec, b, x.host, x.endpoint)
		}
	}
	for _, a := range slices.Sorted(maps.Keys(changed)) {
		if err := p.n.book.put(ctx, changed[a]); err != nil {
			return err
		}
	}
	if p.shared == nil {
		p.n.book.lacks(p.object, short[p.object])
		return nil
	}
	sum := 0
	for _, object := range p.shared.vpcs {
		p.n.book.lacks(object, short[object])
		sum += short[object]
	}
	p.n.book.lacks(p.object, sum)
	return nil
}

// whose is the NATGateway by which an interface gets its ports, or "".
func (p *pass) whose(endpoint types.UID) string {
	if p.shared == nil {
		return p.object
	}
	return p.shared.vpcs[p.vms[endpoint].VPC]
}

// taken stands for the attachment of a piece that somebody has: which one that is, the hosts know.
const taken = "taken"

func block(a netip.Addr, x recordv1alpha1.AddressPiece) nat.Block {
	return nat.Block{Address: a, First: uint16(x.First), Last: uint16(x.First + x.Ports - 1)} //nolint:gosec // the API server checked it
}

// add puts a new piece on record. If it is some of one that waits for the same interface, the rest of that waits on.
func add(s *recordv1alpha1.AddressPortsSpec, b nat.Block, host string, endpoint types.UID) {
	first, end := int32(b.First), int32(b.Last)+1
	piece := func(first, ports int32, waits bool) recordv1alpha1.AddressPiece {
		s.Given++
		return recordv1alpha1.AddressPiece{First: first, Ports: ports, Giving: s.Given, Host: host, Endpoint: endpoint, Waits: waits}
	}
	var all []recordv1alpha1.AddressPiece
	for _, x := range s.Pieces {
		if x.First >= end || x.First+x.Ports <= first {
			all = append(all, x)
			continue
		}
		for _, rest := range [][2]int32{{x.First, first}, {end, x.First + x.Ports}} {
			for at := rest[0]; at < rest[1]; {
				// The largest one that may begin here.
				ports := min(at&-at, 1<<(bits.Len32(uint32(rest[1]-at))-1)) //nolint:gosec // above 0
				all = append(all, piece(at, ports, true))
				at += ports
			}
		}
	}
	s.Pieces = append(all, piece(first, end-first, false))
}

// end deletes the record of each address that does not serve the NATGateway any more and of which nobody has or had ports. Then its
// IPAddress is free (addressUser). That of an interface goes also while the interface has it, but is on no host: the next piece makes it anew. So does that of a pool.
func (p *pass) end(ctx context.Context) error {
	for _, e := range p.entries() {
		if len(e.Spec.Pieces) == 0 && (!p.uses.Has(e.Spec.Address) || p.shared != nil) {
			if err := p.n.book.drop(ctx, e.AddressPorts); err != nil {
				return err
			}
		}
	}
	return nil
}

// reconcileHostPorts tells a host its pieces. What is on record decides: this follows from it, and can be made anew.
func (n *network) reconcileHostPorts(ctx context.Context, host string) error {
	h, there, err := get(ctx, n.c, "", host, &dataplanev1alpha1.HostPorts{})
	if err != nil {
		return err
	}
	if _, is, err := get(ctx, n.live, "", host, &dataplanev1alpha1.HostState{}); err != nil {
		return err
	} else if !is {
		if !there {
			return nil
		}
		return client.IgnoreNotFound(n.c.Delete(ctx, h, client.Preconditions{UID: &h.UID}))
	}
	if !there {
		pieces, known := n.book.at(host, nil)
		if !known {
			return errNotYet
		}
		// After a restore, the host goes on with what the backup says, and opens nothing else until the forwarders have that too.
		o := &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: host}, Spec: dataplanev1alpha1.HostPortsSpec{Restored: n.tables.wait(), Pieces: pieces}}
		if err := n.leads(ctx); err != nil {
			return err
		}
		return n.c.Create(ctx, o)
	}
	// Another leader may have had it close some.
	closing := map[string][]int64{}
	for _, x := range h.Spec.Pieces {
		if x.State == dataplanev1alpha1.PieceClosing {
			closing[x.Address] = append(closing[x.Address], x.Giving)
		}
	}
	for a, givings := range closing {
		if n.book.close(a, givings...) { // so its VM may have none
			look := []string{lookAt + publicKey(a)}
			for _, object := range n.book.closed([]dataplanev1alpha1.ClosedPiece{{Address: a}}) {
				look = append(look, lookAt+object)
			}
			n.book.news.tell(look)
		}
	}
	pieces, known := n.book.at(host, h.Spec.Pieces)
	if !known {
		return errNotYet
	}
	want := dataplanev1alpha1.HostPortsSpec{Restored: h.Spec.Restored && n.tables.wait(), Pieces: pieces}
	if equality.Semantic.DeepEqual(h.Spec, want) {
		return nil
	}
	if err := n.leads(ctx); err != nil {
		return err
	}
	h.Spec = want
	return n.c.Update(ctx, h)
}

// leads refuses to change the ports of a host if another process leads and this one does not know it yet: then those that it gives may be
// somebody else's by now, and those that it does not know of are in use.
// The Lease is read after the HostPorts that is written on. So if this one still has it, all that it knows of the ports was true until then, and
// whoever takes some back after that writes that HostPorts first: then the write here is refused.
func (n *network) leads(ctx context.Context) error {
	if n.lease.Name == "" {
		return nil // whoever runs it without an election says that there is one
	}
	l := &coordinationv1.Lease{}
	if err := n.live.Get(ctx, n.lease, l); err != nil {
		return err
	}
	if ptr.Deref(l.Spec.HolderIdentity, "") != n.identity {
		return errors.New("another controller leads")
	}
	return nil
}
