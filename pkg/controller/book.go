// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	// news are the keys of what changed: hostKey for the pieces of a host, objectKey for the numbers of a NATGateway, that after lookAt if
	// somebody has to look at its addresses again, addressKey, or everything.
	news topic

	mu sync.Mutex
	of map[string]*page // by address
	// with are those of an object, by its objectKey, and those that a host has a piece of, by its hostKey.
	with map[string]map[string]*page
	// short is how many times a NATGateway had no ports for one of its VMs, at the last look, by its objectKey.
	short map[string]int
}

const everything, lookAt = "everything", "look/"

// addressKey is for an address that has no AddressPorts any more.
func addressKey(address string) string { return "address/" + address }

// page is one address.
type page struct {
	// stored is what the store has. Nobody changes it: put has a new one.
	stored *recordv1alpha1.AddressPorts
	// since is when this leader heard that a piece waits, and closing are those that their host closes. Both by the giving.
	since   map[int64]time.Time
	closing sets.Set[int64]
	// left is since when it serves its NATGateway no more. Zero: it does.
	left time.Time
}

func newBook(c client.Client, live client.Reader) *book {
	return &book{c: c, live: live, of: map[string]*page{}, with: map[string]map[string]*page{}, short: map[string]int{}}
}

// load reads them all, before anybody asks.
func (b *book) load(ctx context.Context) error {
	l := &recordv1alpha1.AddressPortsList{}
	if err := b.live.List(ctx, l); err != nil {
		return err
	}
	for i := range l.Items {
		b.enter(&l.Items[i], time.Now())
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
		p = &page{since: map[int64]time.Time{}, closing: sets.New[int64]()}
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
	}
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
	b.tell(o.Spec.Object, was, o.Spec.Pieces)
	return nil
}

// tell tells the hosts whose pieces changed.
func (b *book) tell(object string, was, is []recordv1alpha1.AddressPiece) {
	changed := []string{object}
	for x := range sets.New(was...).SymmetricDifference(sets.New(is...)) {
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
	b.mu.Unlock()
	b.news.tell([]string{o.Spec.Object, addressKey(o.Spec.Address)})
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
		b.tell(is.Spec.Object, was, is.Spec.Pieces) // another leader wrote that, just before its end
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
}

func (p *page) copy() entry { return entry{p.stored, maps.Clone(p.since), p.closing.Clone(), p.left} }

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
				changed = append(changed, hostKey(x.Host), p.stored.Spec.Object)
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

// at are the pieces of a host. Those that wait are not among them.
func (b *book) at(host string) (all []dataplanev1alpha1.HostPiece) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for a, p := range b.with[hostKey(host)] {
		for _, x := range p.stored.Spec.Pieces {
			if x.Waits || x.Host != host {
				continue
			}
			state := dataplanev1alpha1.PieceOpen
			switch {
			case p.closing.Has(x.Giving):
				state = dataplanev1alpha1.PieceClosing
			case !p.left.IsZero():
				state = dataplanev1alpha1.PieceResting
			}
			all = append(all, dataplanev1alpha1.HostPiece{Address: a, First: x.First, Ports: x.Ports, Giving: x.Giving, Endpoint: x.Endpoint, State: state})
		}
	}
	slices.SortFunc(all, func(x, y dataplanev1alpha1.HostPiece) int {
		return cmp.Or(cmp.Compare(x.Address, y.Address), cmp.Compare(x.First, y.First))
	})
	return all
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
