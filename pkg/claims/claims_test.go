// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package claims

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
)

func TestMain(m *testing.M) { os.Exit(storetest.Main(m)) }

// old is a client whose lists are those of an earlier moment, as a cache's are.
type old struct {
	client.Client
	mu    sync.Mutex
	items []recordv1alpha1.Claim
	live  bool
}

func (o *old) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.live {
		o.see(ctx)
	}
	is := indexed(opts)
	for i := range o.items {
		if is(&o.items[i]) {
			l.(*recordv1alpha1.ClaimList).Items = append(l.(*recordv1alpha1.ClaimList).Items, *o.items[i].DeepCopy())
		}
	}
	return nil
}

// indexed says what the index of a list finds.
func indexed(opts []client.ListOption) func(client.Object) bool {
	by := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector.Requirements()[0]
	of := map[string]client.IndexerFunc{ByScope: scopeOf, byFreed: freedOf, byOwner: ownerOf}[by.Field]
	return func(o client.Object) bool { return of(o)[0] == by.Value }
}

func (o *old) Get(ctx context.Context, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.live {
		o.see(ctx)
	}
	for i := range o.items {
		if o.items[i].Name == k.Name {
			o.items[i].DeepCopyInto(obj.(*recordv1alpha1.Claim))
			return nil
		}
	}
	return apierrors.NewNotFound(recordv1alpha1.SchemeGroupVersion.WithResource("claims").GroupResource(), k.Name)
}

func (o *old) see(ctx context.Context) {
	all := &recordv1alpha1.ClaimList{}
	if err := o.Client.List(ctx, all); err != nil {
		panic(err)
	}
	o.items = all.Items
}

// world has the owners that are there, and what each host applied.
type world struct {
	c       client.Client
	life    string // what the hosts say that they applied is of this one
	mu      sync.Mutex
	owners  map[string]bool
	applied map[string]int // the hosts with contact
	away    map[string]int
	catchUp map[string]dataplanev1alpha1.Version
}

func newWorld(t testing.TB) *world {
	w := &world{life: "h", c: storetest.Empty(t), owners: map[string]bool{}, applied: map[string]int{}, away: map[string]int{}, catchUp: map[string]dataplanev1alpha1.Version{}}
	must(t, w.c.Create(t.Context(), &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: "h"}}))
	return w
}

func (w *world) lead(live bool) (*Claims, *old) {
	cache := &old{Client: w.c, live: live}
	cache.see(context.Background())
	return New(Config{Client: cache, Live: w.c,
		Used: func(_ context.Context, o *recordv1alpha1.Claim) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.owners[o.Spec.Owner], nil
		},
		Applied: func(_ context.Context, v dataplanev1alpha1.Version) (*dataplanev1alpha1.Version, []string, error) {
			all := number(v.ResourceVersion)
			for _, at := range w.applied {
				all = min(all, at)
			}
			return &dataplanev1alpha1.Version{History: w.life, ResourceVersion: fmt.Sprint(all)}, slices.Collect(maps.Keys(w.away)), nil
		},
		CatchUp: func(_ context.Context, h string, v dataplanev1alpha1.Version) error { w.catchUp[h] = v; return nil },
	}), cache
}

func number(s string) (n int) {
	if _, err := fmt.Sscan(s, &n); err != nil {
		panic(err)
	}
	return n
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

const scope, object = "addresses-s", "IPAddress/shop/x"

func TestTake(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	r := Addresses(netip.MustParsePrefix("10.0.1.0/29"))
	take := func(owner, wanted, want string, is error) {
		t.Helper()
		w.owners[owner] = true
		if got, err := c.Take(t.Context(), scope, owner, object, wanted, r); got != want || !errors.Is(err, is) {
			t.Errorf("%s wants %q: got %q, %v", owner, wanted, got, err)
		}
	}
	take("gw", "10.0.1.1", "10.0.1.1", nil)
	take("a", "", "10.0.1.2", nil)
	take("a", "", "10.0.1.2", nil) // the same again
	take("a", "10.0.1.2", "10.0.1.2", nil)
	take("b", "10.0.1.2", "", ErrTaken)
	take("b", "10.0.1.4", "10.0.1.4", nil)
	take("c", "", "10.0.1.3", nil)
	take("d", "", "10.0.1.5", nil)
	take("e", "", "10.0.1.6", nil) // .7 is for all
	take("f", "", "", ErrFull)

	// One that is given back is nobody's until the host with contact applied that, and the one that
	// is away was told.
	w.applied["h1"], w.away["h2"] = 0, 0
	delete(w.owners, "c")
	name := scope + ".10.0.1.3"
	must(t, c.Look(t.Context(), scope+".10.0.1.4"))
	must(t, c.Look(t.Context(), name))
	left := func(want int) {
		t.Helper()
		if n, err := c.Collect(t.Context()); n != want || err != nil {
			t.Fatalf("%d are left, %v", n, err)
		}
	}
	left(1)
	take("f", "", "", ErrFull)
	take("f", "10.0.1.3", "", ErrTaken)
	take("c", "", "", ErrFull) // not even the one who had it
	delete(w.owners, "c")
	if _, err := c.Take(t.Context(), scope, "f", object, "", r); !strings.Contains(err.Error(), "given back") {
		t.Error(err)
	}
	o := &recordv1alpha1.Claim{}
	must(t, w.c.Get(t.Context(), client.ObjectKey{Name: name}, o))
	if got := w.catchUp["h2"]; got != *o.Spec.FreedAt {
		t.Errorf("the host that is away has to reach %v", got)
	}
	w.applied["h1"] = number(o.Spec.FreedAt.ResourceVersion)
	left(0)
	take("f", "", "10.0.1.3", nil)
}

// The one that was freed comes last, also for the next leader.
func TestWalksRound(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	r := Numbers(2, 5)
	for i, want := range []string{"2", "3", "4", "5", "2"} {
		owner := fmt.Sprint("o", i)
		w.owners[owner] = true
		if got, err := c.Take(t.Context(), "ports-s", owner, object, "", r); got != want || err != nil {
			t.Fatalf("%s: %q, %v", owner, got, err)
		}
		if i == 2 {
			c, _ = w.lead(true)
		}
		if i == 0 {
			delete(w.owners, owner)
			must(t, c.Look(t.Context(), "ports-s.2"))
			if n, err := c.Collect(t.Context()); n != 0 || err != nil {
				t.Fatal(n, err)
			}
		}
	}
}

func TestAddresses(t *testing.T) {
	for r, want := range map[string]string{"10.0.0.0/29": "10.0.0.2 10.0.0.3 10.0.0.4 10.0.0.5 10.0.0.6", "10.0.0.248/29": "10.0.0.250 10.0.0.251 10.0.0.252 10.0.0.253 10.0.0.254"} {
		a := Addresses(netip.MustParsePrefix(r))
		all := []string{a.first}
		for v := a.next(a.first); v != ""; v = a.next(v) {
			all = append(all, v)
		}
		if got := strings.Join(all, " "); got != want {
			t.Errorf("%s has %s", r, got)
		}
	}
	if a := Addresses(netip.MustParsePrefix("fd00:1::/64")); a.first != "fd00:1::2" || a.next("fd00:1::ff") != "fd00:1::100" || a.next("10.0.0.1") != "" {
		t.Error("the range of IPv6", a.first)
	}
}

// All addresses of all ranges, one range after the other.
func TestPool(t *testing.T) {
	of := func(ranges ...string) (ps []netip.Prefix) {
		for _, r := range ranges {
			ps = append(ps, netip.MustParsePrefix(r))
		}
		return ps
	}
	p := Pool(of("198.51.100.0/30", "203.0.113.7/32", "255.255.255.254/31"))
	all := []string{p.first}
	for v := p.next(p.first); v != ""; v = p.next(v) {
		all = append(all, v)
	}
	if got, want := strings.Join(all, " "), "198.51.100.0 198.51.100.1 198.51.100.2 198.51.100.3 203.0.113.7 255.255.255.254 255.255.255.255"; got != want {
		t.Errorf("it has %s", got)
	}
	for v, want := range map[string]bool{"198.51.100.0": true, "203.0.113.7": true, "198.51.100.4": false, "2001:db8::1": false, "": false} {
		if p.has(v) != want {
			t.Errorf("%q is in it: %v", v, !want)
		}
	}
	if p := Pool(of("2001:db8:a::/64")); p.first != "2001:db8:a::" || p.next("2001:db8:a::ff") != "2001:db8:a::100" || p.next("2001:db8:a:0:ffff:ffff:ffff:ffff") != "" {
		t.Error("a range of IPv6")
	}
}

// Two pools have some of the same addresses, in one scope: none of them has two owners, and each pool goes round by
// itself.
func TestPoolsOverlap(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	one, two := Pool([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/30")}), Pool([]netip.Prefix{netip.MustParsePrefix("198.51.100.2/31"), netip.MustParsePrefix("203.0.113.0/31")})
	take := func(owner string, r Range, wanted, want string, is error) {
		t.Helper()
		w.owners[owner] = true
		if got, err := c.Take(t.Context(), record.ScopePublic, owner, object, wanted, r); got != want || !errors.Is(err, is) {
			t.Errorf("%s: %q, %v", owner, got, err)
		}
	}
	take("a", one, "", "198.51.100.0", nil)
	take("b", two, "", "198.51.100.2", nil)
	take("c", one, "", "198.51.100.1", nil)
	take("d", one, "198.51.100.2", "", ErrTaken)
	take("e", one, "", "198.51.100.3", nil)
	take("f", one, "", "", ErrFull)
	take("g", two, "", "203.0.113.0", nil)
	delete(w.owners, "a")
	must(t, c.Look(t.Context(), record.ClaimName(record.ScopePublic, "198.51.100.0")))
	if n, err := c.Collect(t.Context()); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	c, _ = w.lead(true) // the last one of all is of the other pool
	take("h", two, "", "203.0.113.1", nil)
	take("f", one, "", "198.51.100.0", nil)
}

// Each range of a scope goes round by itself: what others gave out meanwhile does not bring back an address that was
// just freed, also with the next leader.
func TestRangesGoRound(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	one, two := Pool([]netip.Prefix{netip.MustParsePrefix("198.51.100.0/29")}), Pool([]netip.Prefix{netip.MustParsePrefix("2001:db8:a::/64")})
	take := func(owner string, r Range, want string) {
		t.Helper()
		w.owners[owner] = true
		if got, err := c.Take(t.Context(), record.ScopePublic, owner, object, "", r); got != want || err != nil {
			t.Errorf("%s: %q, %v", owner, got, err)
		}
	}
	take("a", one, "198.51.100.0")
	take("b", one, "198.51.100.1")
	take("c", two, "2001:db8:a::")
	delete(w.owners, "a")
	must(t, c.Look(t.Context(), record.ClaimName(record.ScopePublic, "198.51.100.0")))
	if n, err := c.Collect(t.Context()); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	take("d", one, "198.51.100.2")
	take("e", two, "2001:db8:a::1")
	c, _ = w.lead(true)
	take("f", one, "198.51.100.3")
}

// A pool with as many claims as a /16 has addresses. To keep an address does not read them all, and to find a free one
// passes only those that are taken.
func BenchmarkPool(b *testing.B) {
	const many = 65536
	cache := &fixed{all: map[string]*recordv1alpha1.Claim{}}
	c := New(Config{Client: cache})
	r := Pool([]netip.Prefix{netip.MustParsePrefix("2001:db8:a::/64")})
	for i, v := 0, r.first; i < many; i, v = i+1, r.next(v) {
		o := claim(record.ScopePublic, fmt.Sprint("o", i), object, v)
		o.ResourceVersion = fmt.Sprint(i + 1)
		cache.all[o.Name] = o
	}
	take := func(b *testing.B, owner, wanted string, r Range, is error) {
		if _, err := c.Take(b.Context(), record.ScopePublic, owner, object, wanted, r); !errors.Is(err, is) {
			b.Fatal(err)
		}
	}
	b.Run("keep", func(b *testing.B) {
		for b.Loop() {
			take(b, "o7", "2001:db8:a::7", r, nil)
		}
	})
	b.Run("again", func(b *testing.B) {
		for b.Loop() {
			take(b, "o7", "", r, nil)
		}
	})
	b.Run("new", func(b *testing.B) {
		for i := 0; b.Loop(); i++ {
			take(b, fmt.Sprint("new", i), "", r, nil)
		}
	})
	b.Run("full", func(b *testing.B) {
		full := Pool([]netip.Prefix{netip.MustParsePrefix("2001:db8:a::/112")})
		for b.Loop() {
			take(b, "late", "", full, ErrFull)
		}
	})
}

// fixed is a cache of claims.
type fixed struct {
	client.Client
	all map[string]*recordv1alpha1.Claim
}

func (f *fixed) Get(_ context.Context, k client.ObjectKey, o client.Object, _ ...client.GetOption) error {
	if c := f.all[k.Name]; c != nil {
		c.DeepCopyInto(o.(*recordv1alpha1.Claim))
		return nil
	}
	return apierrors.NewNotFound(recordv1alpha1.SchemeGroupVersion.WithResource("claims").GroupResource(), k.Name)
}

func (f *fixed) List(_ context.Context, l client.ObjectList, opts ...client.ListOption) error {
	items, is := make([]recordv1alpha1.Claim, 0, len(f.all)), indexed(opts)
	for _, c := range f.all {
		if is(c) {
			items = append(items, *c)
		}
	}
	l.(*recordv1alpha1.ClaimList).Items = items
	return nil
}

func (f *fixed) Create(context.Context, client.Object, ...client.CreateOption) error { return nil }

// Two leaders at once, with old caches: no value has two owners, and each owner one value at most
// for each leader.
func TestTwoAllocators(t *testing.T) {
	w := newWorld(t)
	var all sync.WaitGroup
	var mu sync.Mutex
	has := map[string]string{}
	for l := range 2 {
		c, _ := w.lead(false)
		all.Go(func() {
			for i := range 60 {
				owner := fmt.Sprintf("%d-%d", l, i)
				for {
					v, err := c.Take(t.Context(), "ports-s", owner, object, "", Numbers(2, 200))
					if errors.Is(err, ErrTaken) {
						continue
					}
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					if o := has[v]; o != "" {
						t.Errorf("%s has %s and %s", v, o, owner)
					}
					has[v] = owner
					mu.Unlock()
					break
				}
			}
		})
	}
	all.Wait()
}

// Claims are given back while others are made, and the cache has none of them yet: with -race, both look at the same ones.
func TestLookWhileTaking(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(false)
	r := Numbers(2, 200)
	var all sync.WaitGroup
	for i := range 20 {
		v, err := c.Take(t.Context(), "ports-s", fmt.Sprint("gone", i), object, "", r)
		must(t, err)
		all.Go(func() {
			if err := c.Look(t.Context(), "ports-s."+v); err != nil {
				t.Error(err)
			}
		})
	}
	all.Go(func() {
		for i := range 40 {
			if _, err := c.Take(t.Context(), "ports-s", fmt.Sprint("new", i), object, "", r); err != nil {
				t.Error(err)
			}
		}
	})
	all.Wait()
	// It is known here that one was given back, though the cache does not have it.
	if _, err := c.Take(t.Context(), "ports-s", "gone0", object, "2", r); !errors.Is(err, ErrTaken) {
		t.Errorf("2 was given back, and is given out: %v", err)
	}
}

// Owners come and go, caches are behind, leaders die between any two writes, hosts are away and
// come back. Nobody ever has a value that a host with contact still knows as somebody else's.
func TestRandom(t *testing.T) {
	w := newWorld(t)
	seed := rand.Uint64()
	t.Logf("seed %d", seed)
	rnd := rand.New(rand.NewPCG(seed, 1))
	c, cache := w.lead(false)
	r := Numbers(2, 9)
	type had struct {
		owner string
		until int // the version from which on the owner had it no more; 0: it has it
	}
	values := map[string][]had{}
	hosts := []string{"h1", "h2", "h3"}
	for _, h := range hosts {
		w.applied[h] = 0
	}
	now := func() int {
		v, err := c.Now(t.Context())
		must(t, err)
		return number(v.ResourceVersion)
	}
	seen := func(h string) int { return max(w.applied[h], w.away[h]) }
	given := 0
	for i := range 10000 {
		h := hosts[rnd.IntN(len(hosts))]
		switch rnd.IntN(12) {
		case 0, 1, 2:
			owner := fmt.Sprint("o", i)
			w.owners[owner] = true
			v, err := c.Take(t.Context(), "ports-s", owner, object, "", r)
			if err != nil {
				if !errors.Is(err, ErrTaken) && !errors.Is(err, ErrFull) {
					t.Fatal(err)
				}
				delete(w.owners, owner)
				continue
			}
			given++
			for _, p := range values[v] {
				if p.until == 0 {
					t.Fatalf("step %d: %s has %s and %s", i, v, p.owner, owner)
				}
				for h, at := range w.applied {
					if w.catchUp[h] != (dataplanev1alpha1.Version{}) && at < number(w.catchUp[h].ResourceVersion) {
						continue // it is not counted until it caught up
					}
					if at < p.until {
						t.Fatalf("step %d: %s goes to %s, and host %s still knows %s", i, v, owner, h, p.owner)
					}
				}
			}
			values[v] = append(values[v], had{owner: owner})
		case 3, 4:
			for v, l := range values {
				if p := &l[len(l)-1]; p.until == 0 {
					delete(w.owners, p.owner)
					must(t, w.c.Create(t.Context(), &recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint("ports-x.", i+100)},
						Spec: recordv1alpha1.ClaimSpec{Scope: "ports-x", Value: fmt.Sprint(i + 100), Owner: "tick", Object: object}})) // the write that takes it away
					w.owners["tick"] = true
					p.until = now()
					must(t, w.c.Delete(t.Context(), &recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprint("ports-x.", i+100)}}))
					_ = v
					break
				}
			}
		case 5, 6:
			for v := range values {
				if err := c.Look(t.Context(), "ports-s."+v); err != nil {
					t.Fatal(err)
				}
			}
		case 7, 8:
			_, _ = c.Collect(t.Context()) // a conflict is tried again
		case 9:
			cache.see(t.Context())
			if at, ok := w.applied[h]; ok {
				w.applied[h] = max(at, now())
			}
		case 10:
			if at, ok := w.applied[h]; ok {
				delete(w.applied, h)
				w.away[h] = at
			} else {
				w.applied[h] = seen(h)
				delete(w.away, h)
			}
		case 11:
			c, cache = w.lead(false)
		}
	}
	if given < 100 {
		t.Errorf("only %d were given out", given)
	}
}

// An owner may have several values, and gives each back by itself: then nobody gets that before each host knows, and the owner is the same as anybody else.
func TestAnother(t *testing.T) {
	for _, live := range []bool{true, false} { // the cache may know nothing of it yet
		w := newWorld(t)
		w.owners["pool"] = true
		w.applied["h"] = 0
		c, _ := w.lead(live)
		r := Pool([]netip.Prefix{netip.MustParsePrefix("192.0.2.0/31")})
		scope := record.ScopePublic
		var got []string
		for range 2 {
			a, err := c.Another(t.Context(), scope, "pool", "AddressPool//nat", r)
			must(t, err)
			got = append(got, a)
		}
		if _, err := c.Another(t.Context(), scope, "pool", "AddressPool//nat", r); !errors.Is(err, ErrFull) {
			t.Errorf("there is one more: %v", err)
		}
		if all, err := c.Of(t.Context(), scope, "pool"); err != nil || !slices.Equal(all, []string{"192.0.2.0", "192.0.2.1"}) {
			t.Errorf("it has %v, %v", all, err)
		}
		must(t, c.GiveBack(t.Context(), scope, "somebody", got[0]))
		if has, err := c.Has(t.Context(), scope, "pool", got[0]); err != nil || !has {
			t.Errorf("somebody else gave it back: %v", err)
		}
		must(t, c.GiveBack(t.Context(), scope, "pool", got[0]))
		must(t, c.GiveBack(t.Context(), scope, "pool", got[0]))
		if has, err := c.Has(t.Context(), scope, "pool", got[0]); err != nil || has {
			t.Errorf("it still has it: %v", err)
		}
		if all, err := c.Of(t.Context(), scope, "pool"); err != nil || live && !slices.Equal(all, got[1:]) {
			t.Errorf("it has %v, %v", all, err)
		}
		if a, err := c.Another(t.Context(), scope, "pool", "AddressPool//nat", r); err == nil {
			t.Errorf("it gets %s before all hosts know that it was given back", a)
		}
	}
}

// Interfaces come and go all the time in a subnet that is full, and the hosts say late what they applied. Each address is free again once they
// applied its own version: if all waited for the newest one, none would ever be.
func TestCollectWhileMoreAreFreed(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	r := Addresses(netip.MustParsePrefix("10.0.1.0/29"))
	const late = 3 // so many steps
	w.applied["h1"], w.applied["h2"] = 0, 0
	var has []string // the owners that have an address, the oldest one first
	take := func(owner string) error {
		w.owners[owner] = true
		_, err := c.Take(t.Context(), scope, owner, object, "", r)
		if err == nil {
			has = append(has, owner)
		}
		return err
	}
	for i := range 5 {
		must(t, take(fmt.Sprint("first", i)))
	}
	said, got := make([]int, late), 0
	for i := range 20 {
		if len(has) > 0 {
			values, err := c.Of(t.Context(), scope, has[0])
			must(t, err)
			delete(w.owners, has[0])
			has = has[1:]
			must(t, c.Look(t.Context(), record.ClaimName(scope, values[0])))
		}
		now, err := c.Now(t.Context())
		must(t, err)
		said = append(said, number(now.ResourceVersion))
		w.applied["h1"], w.applied["h2"] = said[len(said)-1-late], said[len(said)-late]
		left, err := c.Collect(t.Context())
		must(t, err)
		if left > late {
			t.Fatalf("step %d: %d addresses were given back, and none of them is free", i, left)
		}
		if err := take(fmt.Sprint("new", i)); err == nil {
			got++
		} else if !errors.Is(err, ErrFull) {
			t.Fatal(err)
		}
	}
	if got < 20-late {
		t.Errorf("of 20 new ones, %d got an address", got)
	}
}

// After a restore the versions begin again: what a host applied before says nothing of a claim, however high it is.
func TestCollectAfterRestore(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	w.applied["h1"] = 0
	w.owners["a"] = true
	v, err := c.Take(t.Context(), "ports-s", "a", object, "", Numbers(2, 9))
	must(t, err)
	delete(w.owners, "a")
	must(t, c.Look(t.Context(), "ports-s."+v))
	h := &recordv1alpha1.History{}
	must(t, w.c.Get(t.Context(), client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	h.Spec.ID = "after"
	must(t, w.c.Update(t.Context(), h))
	w.applied["h1"] = 1 << 30
	for range 2 {
		if left, err := c.Collect(t.Context()); left != 1 || err != nil {
			t.Fatalf("%d are left, %v", left, err)
		}
	}
	w.life = "after"
	if left, err := c.Collect(t.Context()); left != 0 || err != nil {
		t.Fatalf("%d are left, %v", left, err)
	}
}

// One that cannot be deleted does not keep the others.
func TestCollectPassesOne(t *testing.T) {
	w := newWorld(t)
	c, cache := w.lead(true)
	for i := range 5 {
		v, err := c.Take(t.Context(), "ports-s", fmt.Sprint("gone", i), object, "", Numbers(2, 9))
		must(t, err)
		must(t, c.Look(t.Context(), "ports-s."+v))
	}
	cache.see(t.Context())
	cache.live = false
	first := cache.items[0].DeepCopy() // it changes, and the cache did not hear of that
	first.Annotations = map[string]string{"changed": "yes"}
	must(t, w.c.Update(t.Context(), first))
	if left, err := c.Collect(t.Context()); left != 1 || !apierrors.IsConflict(err) {
		t.Errorf("%d are left, %v", left, err)
	}
	cache.see(t.Context())
	if left, err := c.Collect(t.Context()); left != 0 || err != nil {
		t.Errorf("%d are left, %v", left, err)
	}
}
