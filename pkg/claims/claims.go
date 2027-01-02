// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package claims gives out addresses and numbers, each to one owner at a time. A claim has the
// name of its value, so the store itself refuses a second one.
//
// A value goes to somebody else only after every host with contact applied the state without the
// old owner: until then a host may send to the new one what was meant for the old one
// (AddressReuse in the models). That is done in the background, and only a full subnet waits.
package claims

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// ErrTaken: somebody else has the value that was wanted. ErrFull: there is no free one. Both may
// change once a claim goes.
var (
	ErrTaken = errors.New("somebody else has it")
	ErrFull  = errors.New("none is free")
)

// The indexes that Config.Client needs. ByScope has the claims of a scope.
const (
	ByScope = "spec.scope"
	byFreed = "freed"
	byOwner = "scope/owner"
)

// Index adds the indexes of the claims to a cache.
func Index(ctx context.Context, i client.FieldIndexer) error {
	return errors.Join(i.IndexField(ctx, &recordv1alpha1.Claim{}, ByScope, scopeOf), i.IndexField(ctx, &recordv1alpha1.Claim{}, byFreed, freedOf),
		i.IndexField(ctx, &recordv1alpha1.Claim{}, byOwner, ownerOf))
}

func scopeOf(o client.Object) []string { return []string{o.(*recordv1alpha1.Claim).Spec.Scope} }

func ownerOf(o client.Object) []string {
	c := o.(*recordv1alpha1.Claim).Spec
	return []string{c.Scope + "/" + c.Owner}
}

func freedOf(o client.Object) []string {
	return []string{strconv.FormatBool(o.(*recordv1alpha1.Claim).Spec.FreedAt != nil)}
}

// Config is what the claims need.
type Config struct {
	// Client writes, and may read from a cache with Index. Live reads what is stored now.
	Client client.Client
	Live   client.Reader
	// Used says whether the owner of a claim is there, or its value is still in use, by what is
	// stored now. Once it said no, it never says yes again for that owner.
	Used func(context.Context, *recordv1alpha1.Claim) (bool, error)
	// Applied is the newest version up to this one that every host with contact applied, nil if there is none, and the hosts that are not asked
	// and did not reach this one.
	Applied func(context.Context, dataplanev1alpha1.Version) (all *dataplanev1alpha1.Version, notAsked []string, err error)
	// CatchUp tells a host that it counts again only once it applied a version.
	CatchUp func(context.Context, string, dataplanev1alpha1.Version) error
}

// Claims gives values out and takes them back.
type Claims struct {
	cfg Config

	mu sync.Mutex
	// given are the claims made by this process that the cache may not have yet, by their name.
	given map[string]*recordv1alpha1.Claim
	// last is the value that was given out last, by scope and range: the next is the one after it, so
	// that one that was just freed comes last.
	last map[string]string
}

// New returns claims.
func New(cfg Config) *Claims {
	return &Claims{cfg: cfg, given: map[string]*recordv1alpha1.Claim{}, last: map[string]string{}}
}

// Range has the values that can be given out in a scope.
type Range struct {
	first string
	next  func(string) string // "" after the last one
	has   func(string) bool
}

// Numbers are those from first to last.
func Numbers(first, last int32) Range {
	has := func(s string) (int64, bool) {
		n, err := strconv.ParseInt(s, 10, 32)
		return n, err == nil && int32(n) >= first && int32(n) <= last
	}
	return Range{strconv.Itoa(int(first)), func(s string) string {
		n, ok := has(s)
		if !ok || int32(n) == last {
			return ""
		}
		return strconv.FormatInt(n+1, 10)
	}, func(s string) bool { _, ok := has(s); return ok }}
}

// The numbers of routers and switches, and those of the interfaces of a subnet.
var (
	RouterNumbers = Numbers(dataplane.FirstNumber, dataplane.LastNumber)
	PortNumbers   = Numbers(dataplane.FirstPort, dataplane.LastPort)
)

// Addresses are those of a subnet's range after the gateway's. In IPv4 the last one is for all.
func Addresses(r netip.Prefix) Range {
	return Range{ovn.Gateway(r).Next().String(), func(s string) string {
		a, err := netip.ParseAddr(s)
		if err != nil || !r.Contains(a) || !r.Contains(a.Next()) || a.Is4() && !r.Contains(a.Next().Next()) {
			return ""
		}
		return a.Next().String()
	}, func(s string) bool { a, err := netip.ParseAddr(s); return err == nil && r.Contains(a) }}
}

// Pool has all addresses of some ranges, one range after the other.
func Pool(ranges []netip.Prefix) Range {
	first := func(i int) string {
		if i == len(ranges) {
			return ""
		}
		return ranges[i].Addr().String()
	}
	in := func(s string) (netip.Addr, int) {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return a, -1
		}
		return a, slices.IndexFunc(ranges, func(r netip.Prefix) bool { return r.Contains(a) })
	}
	return Range{first(0), func(s string) string {
		a, i := in(s)
		switch {
		case i < 0:
			return ""
		case ranges[i].Contains(a.Next()):
			return a.Next().String()
		}
		return first(i + 1)
	}, func(s string) bool { _, i := in(s); return i >= 0 }}
}

// Take gives a value of a scope to an owner, who is at object: wanted if it is set, and else a
// free one of r. An owner has one value in a scope: it gets the same again.
func (c *Claims) Take(ctx context.Context, scope, owner, object, wanted string, r Range) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if wanted != "" {
		switch o, err := c.claim(ctx, record.ClaimName(scope, wanted)); {
		case err != nil:
			return "", err
		case o == nil:
			return wanted, c.create(ctx, scope, owner, object, wanted)
		case o.Spec.FreedAt != nil:
			return "", fmt.Errorf("%s: %w until every host knows that it was given back", wanted, ErrTaken)
		case o.Spec.Owner != owner:
			return "", fmt.Errorf("%s: %w: %s", wanted, ErrTaken, o.Spec.Object)
		}
		return wanted, nil
	}
	// Most ask for what they have already, and a scope may have thousands.
	its, err := c.list(ctx, func(o *recordv1alpha1.Claim) bool { return o.Spec.Scope == scope && o.Spec.Owner == owner }, client.MatchingFields{byOwner: scope + "/" + owner})
	if err != nil {
		return "", err
	}
	// Two leaders at once may have given it two: the older one is the one that is used.
	var mine *recordv1alpha1.Claim
	for _, o := range its {
		if o.Spec.FreedAt == nil && (mine == nil || o.CreationTimestamp.Before(&mine.CreationTimestamp) || o.CreationTimestamp.Equal(&mine.CreationTimestamp) && o.Name < mine.Name) {
			mine = o
		}
	}
	if mine != nil {
		return mine.Spec.Value, nil
	}
	return c.another(ctx, scope, owner, object, r)
}

// Another gives an owner one more free value of r, whatever it has. Such an owner gives its values back by itself (GiveBack).
func (c *Claims) Another(ctx context.Context, scope, owner, object string, r Range) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.another(ctx, scope, owner, object, r)
}

// Of are the values of a scope that an owner has.
func (c *Claims) Of(ctx context.Context, scope, owner string) (values []string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	its, err := c.list(ctx, func(o *recordv1alpha1.Claim) bool { return o.Spec.Scope == scope && o.Spec.Owner == owner }, client.MatchingFields{byOwner: scope + "/" + owner})
	for _, o := range its {
		if o.Spec.FreedAt == nil {
			values = append(values, o.Spec.Value)
		}
	}
	slices.Sort(values)
	return values, err
}

// Has says whether an owner has a value, by what is stored now.
func (c *Claims) Has(ctx context.Context, scope, owner, value string) (bool, error) {
	o := &recordv1alpha1.Claim{}
	if err := c.cfg.Live.Get(ctx, client.ObjectKey{Name: record.ClaimName(scope, value)}, o); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	c.seen(o)
	return o.Spec.FreedAt == nil && o.Spec.Owner == owner, nil
}

// GiveBack gives back a value that an owner has. It goes later, with Collect.
func (c *Claims) GiveBack(ctx context.Context, scope, owner, value string) error {
	o := &recordv1alpha1.Claim{}
	if err := c.cfg.Live.Get(ctx, client.ObjectKey{Name: record.ClaimName(scope, value)}, o); err != nil {
		return client.IgnoreNotFound(err)
	}
	c.seen(o)
	if o.Spec.FreedAt != nil || o.Spec.Owner != owner {
		return nil
	}
	return c.free(ctx, o)
}

// another finds a free value and claims it. mu is held.
func (c *Claims) another(ctx context.Context, scope, owner, object string, r Range) (string, error) {
	taken, err := c.list(ctx, func(o *recordv1alpha1.Claim) bool { return o.Spec.Scope == scope }, client.MatchingFields{ByScope: scope})
	if err != nil {
		return "", err
	}
	at := scope + "/" + r.first
	last := c.last[at]
	if last == "" { // the newest one that another leader gave out
		var newest *recordv1alpha1.Claim
		for _, o := range taken {
			if (newest == nil || later(o.ResourceVersion, newest.ResourceVersion)) && r.has(o.Spec.Value) {
				newest = o
			}
		}
		if newest != nil {
			last = newest.Spec.Value
		}
	}
	value, freed := r.next(last), false
	// Each one that is taken is passed once at most, so one of so many is free.
	for range len(taken) + 1 {
		if value == "" {
			value = r.first
		}
		if o := taken[record.ClaimName(scope, value)]; o != nil {
			freed = freed || o.Spec.FreedAt != nil
			value = r.next(value)
			continue
		}
		// Whatever comes of it, the next call goes on after it: it may be taken, and not yet seen.
		c.last[at] = value
		if err := c.create(ctx, scope, owner, object, value); err != nil {
			return "", err
		}
		return value, nil
	}
	if freed {
		return "", fmt.Errorf("%w: some were given back, and are free once every host knows it", ErrFull)
	}
	return "", ErrFull
}

// claim is the one with a name, nil if there is none.
func (c *Claims) claim(ctx context.Context, name string) (*recordv1alpha1.Claim, error) {
	o := &recordv1alpha1.Claim{}
	if err := c.cfg.Client.Get(ctx, client.ObjectKey{Name: name}, o); apierrors.IsNotFound(err) {
		return c.given[name], nil
	} else if err != nil {
		return nil, err
	}
	delete(c.given, name)
	return o, nil
}

// list has the claims that an index finds, by name, and those of them that the cache may not have yet.
func (c *Claims) list(ctx context.Context, of func(*recordv1alpha1.Claim) bool, by client.MatchingFields) (map[string]*recordv1alpha1.Claim, error) {
	l := &recordv1alpha1.ClaimList{}
	if err := c.cfg.Client.List(ctx, l, by, client.UnsafeDisableDeepCopy); err != nil {
		return nil, err
	}
	all := make(map[string]*recordv1alpha1.Claim, len(l.Items)+1)
	for i := range l.Items {
		o := &l.Items[i]
		all[o.Name] = o
		delete(c.given, o.Name)
	}
	for name, o := range c.given {
		if of(o) {
			all[name] = o
		}
	}
	return all, nil
}

func (c *Claims) create(ctx context.Context, scope, owner, object, value string) error {
	o := claim(scope, owner, object, value)
	if err := c.cfg.Client.Create(ctx, o); apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("%s: %w", value, ErrTaken)
	} else if err != nil {
		return err
	}
	c.given[o.Name] = o
	return nil
}

func claim(scope, owner, object, value string) *recordv1alpha1.Claim {
	return &recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: record.ClaimName(scope, value)},
		Spec: recordv1alpha1.ClaimSpec{Scope: scope, Value: value, Owner: owner, Object: object}}
}

func later(a, b string) bool {
	n, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && n > 0
}

// Now is the version of the store: it has all that was written before the call.
func (c *Claims) Now(ctx context.Context) (dataplanev1alpha1.Version, error) {
	l := &recordv1alpha1.HistoryList{}
	if err := c.cfg.Live.List(ctx, l); err != nil {
		return dataplanev1alpha1.Version{}, err
	}
	if len(l.Items) == 0 {
		return dataplanev1alpha1.Version{}, errors.New("there is no History")
	}
	return dataplanev1alpha1.Version{History: l.Items[0].Spec.ID, ResourceVersion: l.ResourceVersion}, nil
}

// Look gives a claim back if nobody uses it. It goes later, with Collect.
func (c *Claims) Look(ctx context.Context, name string) error {
	o := &recordv1alpha1.Claim{}
	if err := c.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, o); err != nil {
		return client.IgnoreNotFound(err)
	}
	c.seen(o)
	if o.Spec.FreedAt != nil {
		return nil
	}
	if used, err := c.cfg.Used(ctx, o); err != nil || used {
		return err
	}
	return c.free(ctx, o)
}

// seen updates what this process still has of a claim that the cache may not have yet. It keeps a copy, as the
// caller goes on with its own.
func (c *Claims) seen(o *recordv1alpha1.Claim) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.given[o.Name] != nil {
		c.given[o.Name] = o.DeepCopy()
	}
}

// free notes the version from which on nobody has it. It is read after that was seen.
func (c *Claims) free(ctx context.Context, o *recordv1alpha1.Claim) error {
	v, err := c.Now(ctx)
	if err != nil {
		return err
	}
	o.Spec.FreedAt = &v
	if err := c.cfg.Client.Update(ctx, o); err != nil {
		return err
	}
	c.seen(o)
	return nil
}

// Collect deletes the claims that were given back, each once every host with contact applied the state
// without it. The others are told to catch up first. It returns how many are left, and has to be
// called again for these. No host holds one for long: it applies its version, or loses contact. If a
// claim waited for the newest one too, none would ever go while more are given back.
func (c *Claims) Collect(ctx context.Context) (left int, err error) {
	l := &recordv1alpha1.ClaimList{}
	if err := c.cfg.Client.List(ctx, l, client.MatchingFields{byFreed: "true"}); err != nil || len(l.Items) == 0 {
		return 0, err
	}
	left = len(l.Items)
	now, err := c.Now(ctx)
	if err != nil {
		return left, err
	}
	// The hosts are asked for the newest one only, so that one that is away gets one note, and not one for each.
	var newest *dataplanev1alpha1.Version
	for i := range l.Items {
		o := &l.Items[i]
		if o.Spec.FreedAt.History != now.History { // from before a restore: no host will ever say it
			if err := c.free(ctx, o); err != nil {
				return left, client.IgnoreNotFound(err)
			}
		}
		if v := o.Spec.FreedAt; newest == nil || later(v.ResourceVersion, newest.ResourceVersion) {
			newest = v
		}
	}
	all, notAsked, err := c.cfg.Applied(ctx, *newest)
	if err != nil {
		return left, err
	}
	for _, h := range notAsked {
		if err := c.cfg.CatchUp(ctx, h, *newest); err != nil {
			return left, err
		}
	}
	var failed error
	for i := range l.Items {
		o := &l.Items[i]
		if all == nil || !applied(*o.Spec.FreedAt, *all) {
			continue
		}
		err := c.cfg.Client.Delete(ctx, o, client.Preconditions{UID: &o.UID, ResourceVersion: &o.ResourceVersion})
		switch {
		case client.IgnoreNotFound(err) == nil:
		case apierrors.ReasonForError(err) == metav1.StatusReasonUnknown: // not the word of the API server about this one
			return left, err
		default:
			failed = cmp.Or(failed, fmt.Errorf("claim %s: %w", o.Name, err))
			continue
		}
		c.mu.Lock()
		delete(c.given, o.Name)
		c.mu.Unlock()
		left--
	}
	return left, failed
}

// applied says whether who applied has has v too. Versions of two histories say nothing about each other.
func applied(v, has dataplanev1alpha1.Version) bool {
	n, err := resourceversion.CompareResourceVersion(v.ResourceVersion, has.ResourceVersion)
	return v.History == has.History && err == nil && n <= 0
}
