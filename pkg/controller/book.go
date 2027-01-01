// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// book has every AddressPorts as it is stored, and what the leader knows of its pieces beside that. Only the leader writes
// them, so after it read them once, its own copy is the newest one: a watch would be behind its own writes. That no other leader wrote
// one meanwhile is for the store to say: each write is on the version that is here.
//
// All times begin anew with a new leader. So each wait is longer then, and never shorter, and no clocks have to agree.
type book struct {
	c    client.Client
	live client.Reader
	// log has a line for each piece that somebody gets and for each that is closed: an operator has to be able to say who had an address and a port at some
	// time. whose says in words who an interface is. Nil: nobody wants to know.
	log   *slog.Logger
	whose func(context.Context, types.UID) whose
	// news are the keys of what changed: hostKey for the pieces of a host, objectKey for the numbers of a NATGateway or a pool, that after lookAt if
	// somebody has to look at its addresses again, addressKey, or everything. For an address of an interface or a load balancer it is publicKey, and that after
	// lookAt if somebody has to look at it again.
	news topic

	mu sync.Mutex
	of map[string]*page // by address
	// with are those of an object, by its objectKey, and those that a host has a piece of, by its hostKey.
	with map[string]map[string]*page
	// where is the interface of an own address, by the address, once this leader looked. Before, nobody can say what state a piece is in.
	where map[string]spot
	// short is how many times a NATGateway had no ports for one of its VMs, at the last look, by its objectKey.
	short map[string]int
}

const everything, lookAt = "everything", "look/"

// addressKey is for an address that has no AddressPorts any more.
func addressKey(address string) string { return "address/" + address }

// publicKey is for all that is said of an own address.
func publicKey(address string) string { return "public/" + address }

// spot is where an interface is on the network. Without a host it is nowhere.
type spot struct {
	endpoint types.UID
	host     string
}

// page is one address.
type page struct {
	// stored is what the store has. Nobody changes it: put has a new one.
	stored *recordv1alpha1.AddressPorts
	// since is when this leader heard that a piece waits, and closing are those that their host closes. Both by the giving.
	since   map[int64]time.Time
	closing sets.Set[int64]
	// left is since when it serves its NATGateway no more. Zero: it does.
	left time.Time
	// opens is for a whole one that has not to be closed: since when this leader knows of it, or zero once its host has opened it.
	opens map[int64]time.Time
	// who is whose the pieces are that do not wait. When one is closed, its interface may be gone.
	who map[int64]whose
}

// whose is an interface and its VPC, or a load balancer, each as <namespace>/<name>. They are empty if that is not known.
type whose struct{ vpc, iface, balancer string }

// isOwn says whether an address is that of an interface alone, and isWhole whether it is that or one of a load balancer.
func isOwn(o *recordv1alpha1.AddressPorts) bool   { return strings.HasPrefix(o.Spec.Object, kindVPC+"/") }
func isWhole(o *recordv1alpha1.AddressPorts) bool { return isOwn(o) || isBalancers(o) }

// topics are the keys for what is said of an address, and of whom it serves.
func topics(o *recordv1alpha1.AddressPorts) []string {
	if isOwn(o) { // and a VM that has one needs no ports of a NATGateway
		return []string{publicKey(o.Spec.Address), lookAt + o.Spec.Object}
	}
	if isBalancers(o) {
		return []string{publicKey(o.Spec.Address)}
	}
	return []string{o.Spec.Object}
}

func newBook(c client.Client, live client.Reader) *book {
	return &book{c: c, live: live, of: map[string]*page{}, with: map[string]map[string]*page{}, where: map[string]spot{}, short: map[string]int{}}
}

// load reads them all, before anybody asks.
func (b *book) load(ctx context.Context) error {
	l := &recordv1alpha1.AddressPortsList{}
	if err := b.live.List(ctx, l); err != nil {
		return err
	}
	for i := range l.Items {
		b.enter(&l.Items[i], time.Now())
		b.learn(ctx, l.Items[i].Spec.Address)
	}
	return nil
}

// enter notes what the store has.
func (b *book) enter(o *recordv1alpha1.AddressPorts, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.of[o.Spec.Address]
	b.forget(o.Spec.Address)
	if p == nil || p.stored.UID != o.UID {
		p = &page{since: map[int64]time.Time{}, closing: sets.New[int64](), opens: map[int64]time.Time{}, who: map[int64]whose{}}
	}
	p.stored, b.of[o.Spec.Address] = o, p
	for k := range p.keys() {
		if b.with[k] == nil {
			b.with[k] = map[string]*page{}
		}
		b.with[k][o.Spec.Address] = p
	}
	there := map[int64]bool{}
	for _, x := range o.Spec.Pieces {
		there[x.Giving] = true
		if _, known := p.since[x.Giving]; x.Waits && !known {
			p.since[x.Giving] = now
		}
		if _, known := p.opens[x.Giving]; x.Ports == dataplane.AllPorts && !x.Waits && !known {
			p.opens[x.Giving] = now
		}
	}
	maps.DeleteFunc(p.opens, func(g int64, _ time.Time) bool { return !there[g] })
	maps.DeleteFunc(p.who, func(g int64, _ whose) bool { return !there[g] })
	maps.DeleteFunc(p.since, func(g int64, _ time.Time) bool { return !there[g] })
	for g := range p.closing {
		if !there[g] {
			p.closing.Delete(g)
		}
	}
}

// keys are those that the page is found by.
func (p *page) keys() sets.Set[string] {
	all := sets.New(p.stored.Spec.Object)
	for _, x := range p.stored.Spec.Pieces {
		all.Insert(hostKey(x.Host))
	}
	return all
}

// forget takes an address out. mu is held.
func (b *book) forget(address string) {
	p := b.of[address]
	if p == nil {
		return
	}
	delete(b.of, address)
	for k := range p.keys() {
		if delete(b.with[k], address); len(b.with[k]) == 0 {
			delete(b.with, k)
		}
	}
}

// put writes one, and tells the hosts whose pieces changed. now is a copy of what is here, or a new one.
func (b *book) put(ctx context.Context, o *recordv1alpha1.AddressPorts) error {
	was := b.pieces(o.Spec.Address)
	var err error
	if o.ResourceVersion == "" {
		err = b.c.Create(ctx, o)
	} else {
		err = b.c.Update(ctx, o)
	}
	if err != nil {
		return b.again(ctx, o, err)
	}
	b.enter(o, time.Now())
	b.learn(ctx, o.Spec.Address)
	b.note(o, was)
	b.tell(o, was)
	return nil
}

// learn notes whose the pieces of an address are.
func (b *book) learn(ctx context.Context, address string) {
	if b.whose == nil {
		return
	}
	unknown, of := map[int64]types.UID{}, map[types.UID]whose{}
	b.mu.Lock()
	if p := b.of[address]; p != nil {
		for _, x := range p.stored.Spec.Pieces {
			if _, known := p.who[x.Giving]; !known && !x.Waits {
				unknown[x.Giving] = x.Endpoint
			}
		}
	}
	b.mu.Unlock()
	for _, id := range unknown {
		if _, known := of[id]; !known {
			of[id] = b.whose(ctx, id)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.of[address]; p != nil {
		for g, id := range unknown {
			p.who[g] = of[id]
		}
	}
}

// note writes a line for each piece that is new, and for each that is closed.
func (b *book) note(o *recordv1alpha1.AddressPorts, was []recordv1alpha1.AddressPiece) {
	if b.log == nil {
		return
	}
	waited := map[int64]bool{}
	for _, x := range was {
		waited[x.Giving] = x.Waits
	}
	b.mu.Lock()
	who := map[int64]whose{}
	if p := b.of[o.Spec.Address]; p != nil {
		who = maps.Clone(p.who)
	}
	b.mu.Unlock()
	for _, x := range o.Spec.Pieces {
		did := ""
		switch before, there := waited[x.Giving]; {
		case !there && !x.Waits:
			did = "ports given"
		case there && x.Waits && !before:
			did = "ports closed"
		default:
			continue
		}
		w := []any{"vpc", who[x.Giving].vpc, "interface", who[x.Giving].iface}
		if isBalancers(o) {
			w = []any{"vpc", who[x.Giving].vpc, "loadbalancer", who[x.Giving].balancer}
		}
		b.log.With("address", o.Spec.Address, "ports", fmt.Sprintf("%d-%d", x.First, x.First+x.Ports-1)).With(w...).
			Info(did, "host", x.Host, "id", x.Endpoint, "giving", x.Giving)
	}
}

// tell tells the hosts whose pieces changed.
func (b *book) tell(o *recordv1alpha1.AddressPorts, was []recordv1alpha1.AddressPiece) {
	changed := topics(o)
	for x := range sets.New(was...).SymmetricDifference(sets.New(o.Spec.Pieces...)) {
		changed = append(changed, hostKey(x.Host))
	}
	b.news.tell(changed)
}

// pieces are those of an address.
func (b *book) pieces(address string) []recordv1alpha1.AddressPiece {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.of[address]; p != nil {
		return p.stored.Spec.Pieces
	}
	return nil
}

// drop deletes one that nobody has a piece of.
func (b *book) drop(ctx context.Context, o *recordv1alpha1.AddressPorts) error {
	if err := b.c.Delete(ctx, o.DeepCopy(), client.Preconditions{UID: &o.UID, ResourceVersion: &o.ResourceVersion}); err != nil {
		return b.again(ctx, o, err)
	}
	b.mu.Lock()
	b.forget(o.Spec.Address)
	delete(b.where, o.Spec.Address)
	b.mu.Unlock()
	b.news.tell(append(topics(o), addressKey(o.Spec.Address)))
	return nil
}

// again reads one anew if the store has another one than this. Whoever wrote it, what follows starts from that.
func (b *book) again(ctx context.Context, o *recordv1alpha1.AddressPorts, err error) error {
	if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return b.reread(ctx, o.Spec.Address)
}

func (b *book) reread(ctx context.Context, address string) error {
	is, there, err := get(ctx, b.live, "", record.AddressPortsName(address), &recordv1alpha1.AddressPorts{})
	switch {
	case err != nil:
		return err
	case there:
		was := b.pieces(address)
		b.enter(is, time.Now())
		b.learn(ctx, address)
		b.tell(is, was) // another leader wrote that, just before its end
	default:
		b.mu.Lock()
		b.forget(address)
		b.mu.Unlock()
	}
	return errNotYet
}

// entry is a copy of a page.
type entry struct {
	*recordv1alpha1.AddressPorts
	since   map[int64]time.Time
	closing sets.Set[int64]
	left    time.Time
	opens   map[int64]time.Time
}

func (p *page) copy() entry {
	return entry{p.stored, maps.Clone(p.since), p.closing.Clone(), p.left, maps.Clone(p.opens)}
}

// one is that of an address, if there is one.
func (b *book) one(address string) []entry {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p := b.of[address]; p != nil {
		return []entry{p.copy()}
	}
	return nil
}

// about are those of an object, by address.
func (b *book) about(object string) (all []entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range b.with[object] {
		all = append(all, p.copy())
	}
	slices.SortFunc(all, func(x, y entry) int { return cmp.Compare(x.Spec.Address, y.Spec.Address) })
	return all
}

// objects are all that have one.
func (b *book) objects() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := sets.New[string]()
	for _, p := range b.of {
		all.Insert(p.stored.Spec.Object)
	}
	return sets.List(all)
}

// on are the objects of which a host has a piece.
func (b *book) on(host string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	all := sets.New[string]()
	for _, p := range b.with[hostKey(host)] {
		all.Insert(p.stored.Spec.Object)
	}
	return sets.List(all)
}

// closed are the objects of these pieces.
func (b *book) closed(all []dataplanev1alpha1.ClosedPiece) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	objects := sets.New[string]()
	for _, x := range all {
		if p := b.of[x.Address]; p != nil {
			objects.Insert(p.stored.Spec.Object)
		}
	}
	return sets.List(objects)
}

// close has the host of these pieces of an address close them. That is never taken back. It says whether that is new.
func (b *book) close(address string, givings ...int64) bool {
	b.mu.Lock()
	var changed []string
	if p := b.of[address]; p != nil {
		for _, x := range p.stored.Spec.Pieces {
			if !x.Waits && slices.Contains(givings, x.Giving) && !p.closing.Has(x.Giving) {
				p.closing.Insert(x.Giving)
				changed = append(append(changed, hostKey(x.Host)), topics(p.stored)...)
			}
		}
	}
	b.mu.Unlock()
	b.news.tell(changed)
	return len(changed) > 0
}

// leave notes whether an address serves its NATGateway, and returns since when it does not.
func (b *book) leave(address string, leaves bool, now time.Time) time.Time {
	b.mu.Lock()
	p := b.of[address]
	if p == nil || leaves == !p.left.IsZero() {
		defer b.mu.Unlock()
		if p == nil {
			return time.Time{}
		}
		return p.left
	}
	if p.left = (time.Time{}); leaves {
		p.left = now
	}
	at := p.left
	changed := []string{p.stored.Spec.Object}
	for _, x := range p.stored.Spec.Pieces {
		changed = append(changed, hostKey(x.Host))
	}
	b.mu.Unlock()
	b.news.tell(changed)
	return at
}

// looked says whether this leader knows where the interface of an own address is.
func (b *book) looked(address string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, known := b.where[address]
	return known
}

// place notes where the interface of an own address is, and which pieces its host has opened, and tells the hosts that have it.
func (b *book) place(address string, o *own, open ...int64) {
	b.mu.Lock()
	was, known := b.where[address]
	p, is := b.of[address], spot{}
	if o != nil {
		is = spot{o.endpoint, o.place}
	}
	if b.where[address] = is; p == nil && o == nil {
		delete(b.where, address)
	}
	changed := []string{publicKey(address)}
	if same := known && was == is; p != nil {
		if !same {
			changed = append(p.keys().UnsortedList(), topics(p.stored)...)
			for _, x := range p.stored.Spec.Pieces {
				if _, pending := p.opens[x.Giving]; pending && x.Endpoint == is.endpoint && x.Host == is.host {
					p.opens[x.Giving] = time.Now() // at the switch of a live move
				}
			}
		}
		for _, g := range open {
			if since, pending := p.opens[g]; pending && !since.IsZero() {
				p.opens[g], same = time.Time{}, false
			}
		}
		if same {
			changed = nil
		}
	} else if same {
		changed = nil
	}
	b.mu.Unlock()
	b.news.tell(changed)
}

// own are all addresses of interfaces and load balancers on record, and ownAt those that a host has or had.
func (b *book) own() []string { return b.owned(func() map[string]*page { return b.of }) }
func (b *book) ownAt(host string) []string {
	return b.owned(func() map[string]*page { return b.with[hostKey(host)] })
}

func (b *book) owned(of func() map[string]*page) (all []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for a, p := range of() {
		if isWhole(p.stored) {
			all = append(all, a)
		}
	}
	return all
}

// unopened are those that a host did not open yet, as far as this leader knows.
func (b *book) unopened(host string) (all []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for a, p := range b.with[hostKey(host)] {
		if slices.ContainsFunc(p.stored.Spec.Pieces, func(x recordv1alpha1.AddressPiece) bool { return x.Host == host && !p.opens[x.Giving].IsZero() }) {
			all = append(all, a)
		}
	}
	return all
}

// outlet is an interface on a host, and one of the two families.
type outlet struct {
	spot
	v4 bool
}

// whole are the interfaces of a VPC that have an own address, each where it has it.
func (b *book) whole(object string) sets.Set[outlet] {
	all := sets.New[outlet]()
	for _, e := range b.about(object) {
		for _, x := range e.Spec.Pieces {
			if !x.Waits && !e.closing.Has(x.Giving) {
				all.Insert(outlet{spot{x.Endpoint, x.Host}, is4(e.Spec.Address)})
			}
		}
	}
	return all
}

func is4(address string) bool {
	a, err := netip.ParseAddr(address)
	return err == nil && a.Is4()
}

// at are the pieces of a host, of which it has these by now. Those that wait are not among them. It is not known while this leader did not look at
// an own address yet, and the host neither has it: then only the next look can say whether its interface is there.
func (b *book) at(host string, has []dataplanev1alpha1.HostPiece) (all []dataplanev1alpha1.HostPiece, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	known = true
	own := sets.New[outlet]()
	for a, p := range b.with[hostKey(host)] {
		for _, x := range p.stored.Spec.Pieces {
			if x.Waits || x.Host != host {
				continue
			}
			piece := dataplanev1alpha1.HostPiece{Address: a, First: x.First, Ports: x.Ports, Giving: x.Giving, Endpoint: x.Endpoint}
			if isBalancers(p.stored) {
				piece.Endpoint, piece.Balancer = "", x.Endpoint // its BalancerState has that name
			}
			state := dataplanev1alpha1.PieceOpen
			switch {
			case p.closing.Has(x.Giving):
				state = dataplanev1alpha1.PieceClosing
			case !p.left.IsZero():
				state = dataplanev1alpha1.PieceResting
			case isOwn(p.stored):
				if at, looked := b.where[a]; !looked {
					i := slices.IndexFunc(has, func(h dataplanev1alpha1.HostPiece) bool { return h.Address == a && h.Giving == x.Giving })
					if i < 0 {
						known = false
						continue
					}
					state = has[i].State
				} else if at != (spot{x.Endpoint, host}) { // the target of a live move, until the switch
					state = dataplanev1alpha1.PieceResting
				}
				if state == dataplanev1alpha1.PieceOpen {
					own.Insert(outlet{spot{x.Endpoint, host}, is4(a)})
				}
			}
			piece.State = state
			all = append(all, piece)
		}
	}
	for i, x := range all { // who has an own address uses no ports of a NATGateway for what is new
		if x.State == dataplanev1alpha1.PieceOpen && x.Ports < dataplane.AllPorts && own.Has(outlet{spot{x.Endpoint, host}, is4(x.Address)}) {
			all[i].State = dataplanev1alpha1.PieceResting
		}
	}
	slices.SortFunc(all, func(x, y dataplanev1alpha1.HostPiece) int {
		return cmp.Or(cmp.Compare(x.Address, y.Address), cmp.Compare(x.First, y.First), cmp.Compare(x.Giving, y.Giving))
	})
	return all, known
}

// lacks notes how many times a NATGateway had no ports for one of its VMs, and lacking returns it.
func (b *book) lacks(object string, n int) {
	b.mu.Lock()
	was := b.short[object]
	if b.short[object] = n; n == 0 {
		delete(b.short, object)
	}
	b.mu.Unlock()
	if (was == 0) != (n == 0) {
		b.news.tell([]string{object})
	}
}

func (b *book) lacking(object string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.short[object]
}
