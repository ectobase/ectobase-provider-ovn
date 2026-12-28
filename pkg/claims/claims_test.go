// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package claims

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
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
	by := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector.Requirements()[0]
	of := map[string]client.IndexerFunc{byScope: scopeOf, byFreed: freedOf}[by.Field]
	for i := range o.items {
		if of(&o.items[i])[0] == by.Value {
			l.(*recordv1alpha1.ClaimList).Items = append(l.(*recordv1alpha1.ClaimList).Items, *o.items[i].DeepCopy())
		}
	}
	return nil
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
	mu      sync.Mutex
	owners  map[string]bool
	applied map[string]int // the hosts with contact
	away    map[string]int
	catchUp map[string]dataplanev1alpha1.Version
}

func newWorld(t testing.TB) *world {
	w := &world{c: storetest.Empty(t), owners: map[string]bool{}, applied: map[string]int{}, away: map[string]int{}, catchUp: map[string]dataplanev1alpha1.Version{}}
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
		Waiting: func(_ context.Context, v dataplanev1alpha1.Version) (waiting, notAsked []string, err error) {
			for h, at := range w.applied {
				if at < number(v.ResourceVersion) {
					waiting = append(waiting, h)
				}
			}
			for h := range w.away {
				notAsked = append(notAsked, h)
			}
			return waiting, notAsked, nil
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

func TestPut(t *testing.T) {
	w := newWorld(t)
	c, _ := w.lead(true)
	owner := func() string {
		o := &recordv1alpha1.Claim{}
		must(t, w.c.Get(t.Context(), client.ObjectKey{Name: "numbers.1000000"}, o))
		return fmt.Sprint(o.Spec.Owner, o.Spec.FreedAt != nil)
	}
	for _, who := range []string{"a", "a", "b"} {
		must(t, c.Put(t.Context(), "numbers", who, object, "1000000"))
		if got := owner(); got != who+"false" {
			t.Errorf("it is that of %s", got)
		}
	}
	must(t, c.Look(t.Context(), "numbers.1000000"))
	if got := owner(); got != "btrue" {
		t.Error(got)
	}
	must(t, c.Put(t.Context(), "numbers", "b", object, "1000000"))
	if got := owner(); got != "bfalse" {
		t.Error(got)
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
