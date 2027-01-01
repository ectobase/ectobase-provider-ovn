// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// pool is one for the namespaces with the label public: "yes".
func pool(name string, ranges ...string) *ovnv1alpha1.AddressPool {
	return &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: ranges, Namespaces: &metav1.LabelSelector{MatchLabels: map[string]string{"public": "yes"}}}}
}

func publicAddress(ns, name, pool, wish string, f ovnv1alpha1.IPFamily) *ovnv1alpha1.IPAddress {
	return &ovnv1alpha1.IPAddress{ObjectMeta: at(ns, name), Spec: ovnv1alpha1.IPAddressSpec{PoolRef: ovnv1alpha1.LocalReference{Name: pool}, Address: wish, Family: f}}
}

// label gives a namespace of central the label public, or takes it away with "".
func (w *world) label(ns, public string) {
	w.Helper()
	value := "null"
	if public != "" {
		value = fmt.Sprintf("%q", public)
	}
	must(w, w.central.Patch(w.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"public":`+value+`}}}`))))
}

// withPools has the controller lead, and the namespace tenant may take public addresses.
func withPools(t *testing.T, pools ...*ovnv1alpha1.AddressPool) *world {
	w := newWorld(t)
	w.label("tenant", "yes")
	w.label("other", "")
	for _, p := range pools {
		w.create(p)
	}
	w.lead()
	return w
}

// soon fails the test if what comes next is only seen when whoever waits is looked at again, for want of an event.
func (w *world) soon(what string) (end func()) {
	start := time.Now()
	return func() {
		if d := time.Since(start); d > unready/2 {
			w.Errorf("%s was noticed after %v", what, d)
		}
	}
}

// change writes the spec of a pool.
func (w *world) change(p *ovnv1alpha1.AddressPool, f func(*ovnv1alpha1.AddressPoolSpec)) {
	w.Helper()
	eventually(w, "the pool is changed", func() error {
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(p), p); err != nil {
			return err
		}
		f(&p.Spec)
		return w.own.Update(w.Context(), p)
	})
}

func (w *world) remove(os ...client.Object) {
	w.Helper()
	for _, o := range os {
		must(w, w.own.Delete(w.Context(), o))
	}
}

// uses waits until a pool says how full it is: "2/256 of IPv4, 0/2 of IPv6". The metrics say the same.
func (w *world) uses(p *ovnv1alpha1.AddressPool, want string) {
	w.Helper()
	eventually(w, "the pool says how full it is", func() error {
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(p), p); err != nil {
			return err
		}
		var says []string
		for f, u := range map[ovnv1alpha1.IPFamily]*ovnv1alpha1.AddressPoolUsage{ovnv1alpha1.IPv4: p.Status.IPv4, ovnv1alpha1.IPv6: p.Status.IPv6} {
			if u != nil {
				says = append(says, fmt.Sprintf("%d/%s of %s", u.InUse, u.Total, f))
			}
		}
		if got := strings.Join(sets.List(sets.New(says...)), ", "); got != want {
			return fmt.Errorf("it says %s", got)
		}
		return nil
	})
}

// gauges are the metrics of a pool.
func gauges(t *testing.T, pool string) map[string]float64 {
	all, err := metrics.Registry.Gather()
	must(t, err)
	got := map[string]float64{}
	for _, f := range all {
		short, ours := strings.CutPrefix(f.GetName(), "ectobase_ovn_address_pool_")
		for _, m := range f.GetMetric() {
			by := map[string]string{}
			for _, l := range m.GetLabel() {
				by[l.GetName()] = l.GetValue()
			}
			if ours && by["pool"] == pool {
				got[short+" "+by["family"]] = m.GetGauge().GetValue()
			}
		}
	}
	return got
}

func (w *world) has(o client.Object, conditions *[]metav1.Condition, condition, word string) {
	w.Helper()
	eventually(w, fmt.Sprintf("%s says %s", o.GetName(), condition), func() error {
		if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(o), o); err != nil {
			return err
		}
		c := meta.FindStatusCondition(*conditions, condition)
		if (c != nil) != (word != "") || c != nil && (c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, word)) {
			return fmt.Errorf("it says %+v", c)
		}
		return nil
	})
}

// An address is reserved, stays, and somebody else gets it once it was given back. Nobody reads who has it.
func TestPool(t *testing.T) {
	p := pool("internet", "198.51.100.0/31", "2001:db8:a::/64")
	w := withPools(t, p)
	w.label("other", "yes")
	w.ready(reasonAvailable, p)
	w.uses(p, "0/18446744073709551616 of IPv6, 0/2 of IPv4")
	mine, six := publicAddress("tenant", "mine", "internet", "198.51.100.1", ""), publicAddress("tenant", "six", "internet", "", ovnv1alpha1.IPv6)
	w.create(mine, six)
	w.ready(reasonAvailable, mine, six)
	if mine.Status.Address != "198.51.100.1" || mine.Status.UsedBy != nil || !strings.HasPrefix(six.Status.Address, "2001:db8:a::") {
		t.Fatalf("%+v, %+v", mine.Status, six.Status)
	}
	last := publicAddress("tenant", "last", "internet", "", ovnv1alpha1.IPv4) // the first address of the range
	w.create(last)
	w.ready(reasonAvailable, last)
	w.uses(p, "1/18446744073709551616 of IPv6, 2/2 of IPv4")
	if g := gauges(t, "internet"); g["addresses IPv4"] != 2 || g["addresses_in_use IPv4"] != 2 || g["addresses IPv6"] != 1<<64 || g["addresses_in_use IPv6"] != 1 {
		t.Errorf("%v", g)
	}

	same, late, outside := publicAddress("other", "same", "internet", "198.51.100.1", ""), publicAddress("other", "late", "internet", "", ovnv1alpha1.IPv4), publicAddress("other", "outside", "internet", "203.0.113.1", "")
	w.create(same, late, outside)
	w.ready(reasonTaken, same)
	w.ready(reasonFull, late)
	w.ready(reasonWrong, outside)
	for _, a := range []*ovnv1alpha1.IPAddress{same, late} {
		if m := w.message(a); strings.Contains(m, "tenant") || strings.Contains(m, "mine") {
			t.Errorf("it tells who has it: %s", m)
		}
	}
	soon := w.soon("the free address")
	w.remove(mine)
	w.gone(mine)
	eventually(t, "one of the two that wait gets it", func() error {
		for _, a := range []*ovnv1alpha1.IPAddress{same, late} {
			if err := w.own.Get(t.Context(), client.ObjectKeyFromObject(a), a); err != nil {
				return err
			}
		}
		if (same.Status.Address == "") == (late.Status.Address == "") {
			return fmt.Errorf("%+v, %+v", same.Status, late.Status)
		}
		return nil
	})
	soon()
	w.remove(six, last, same, late, outside)
	w.uses(p, "0/18446744073709551616 of IPv6, 0/2 of IPv4")
	w.change(p, func(s *ovnv1alpha1.AddressPoolSpec) { s.Ranges = s.Ranges[:1] })
	w.uses(p, "0/2 of IPv4")
	four := publicAddress("tenant", "four", "internet", "", ovnv1alpha1.IPv6)
	w.create(four)
	w.ready(reasonWrong, four)
	w.remove(four, p)
	w.nothing()
	if g := gauges(t, "internet"); len(g) > 0 {
		t.Errorf("a pool that is gone has %v", g)
	}
}

// Who may take one is asked when it is given, and never again.
func TestPoolNamespaces(t *testing.T) {
	p, nobodys, all := pool("internet", "198.51.100.0/24"), pool("nobodys", "203.0.113.0/25"), pool("all", "203.0.113.128/25")
	nobodys.Spec.Namespaces, all.Spec.Namespaces = nil, &metav1.LabelSelector{}
	w := withPools(t, p, nobodys, all)
	one, hidden, none, free := publicAddress("other", "one", "internet", "", ovnv1alpha1.IPv4), publicAddress("tenant", "hidden", "nobodys", "", ovnv1alpha1.IPv4), publicAddress("other", "none", "missing", "", ovnv1alpha1.IPv4), publicAddress("other", "free", "all", "", ovnv1alpha1.IPv4)
	w.create(one, hidden, none, free)
	w.ready(reasonAvailable, free)
	w.ready(reasonMissing, one, hidden, none)
	// One that is not for them is as one that is not there.
	if a, b := strings.ReplaceAll(w.message(one), "internet", "x"), strings.ReplaceAll(w.message(none), "missing", "x"); a != b {
		t.Errorf("%q, and of one that is not there: %q", a, b)
	}

	soon := w.soon("the label")
	w.label("other", "yes")
	w.ready(reasonAvailable, one)
	soon()
	had := one.Status.Address
	w.label("other", "")
	later := publicAddress("other", "later", "internet", "", ovnv1alpha1.IPv4)
	eventually(t, "the label is gone for the controller too", func() error {
		_ = w.own.Delete(t.Context(), later)
		later = publicAddress("other", "later", "internet", "", ovnv1alpha1.IPv4)
		if err := w.own.Create(t.Context(), later); err != nil {
			return err
		}
		time.Sleep(200 * time.Millisecond)
		if err := w.own.Get(t.Context(), client.ObjectKeyFromObject(later), later); err != nil {
			return err
		}
		if r := shown(later).reason; r != reasonMissing {
			return errors.New(r)
		}
		return nil
	})
	w.change(p, func(s *ovnv1alpha1.AddressPoolSpec) { s.Namespaces = nil })
	w.lead() // it looks at all of them again
	w.uses(p, "1/256 of IPv4")
	w.ready(reasonAvailable, one)
	if one.Status.Address != had || meta.FindStatusCondition(one.Status.Conditions, ovnv1alpha1.ConditionNoRange) != nil {
		t.Errorf("it had %s, and now %+v", had, one.Status)
	}
	w.change(p, func(s *ovnv1alpha1.AddressPoolSpec) { s.Namespaces = &metav1.LabelSelector{} })
	w.ready(reasonAvailable, later)
}

// Of two pools with the same addresses the younger one says so. No address has two owners.
func TestPoolsOverlap(t *testing.T) {
	first := pool("first", "198.51.100.0/29")
	w := withPools(t, first)
	time.Sleep(1100 * time.Millisecond) // the age is in seconds
	second := pool("second", "203.0.113.0/30", "198.51.100.4/30")
	w.create(second)
	w.has(second, &second.Status.Conditions, ovnv1alpha1.ConditionOverlaps, "198.51.100.4/30 overlaps with 198.51.100.0/29 of the AddressPool first")
	w.ready(reasonAvailable, first, second)
	w.has(first, &first.Status.Conditions, ovnv1alpha1.ConditionOverlaps, "")

	var all []*ovnv1alpha1.IPAddress
	for i := range 6 {
		all = append(all, publicAddress("tenant", fmt.Sprint("a", i), "first", "", ovnv1alpha1.IPv4), publicAddress("tenant", fmt.Sprint("b", i), "second", "", ovnv1alpha1.IPv4))
	}
	for _, a := range all {
		w.create(a)
	}
	seen := map[string]string{}
	for _, a := range all { // 12 addresses in all: each gets one, or its own pool is full
		eventually(t, a.Name+" has one, or none is free", func() error {
			if err := w.own.Get(t.Context(), client.ObjectKeyFromObject(a), a); err != nil {
				return err
			}
			if r := shown(a).reason; r != reasonAvailable && r != reasonFull {
				return errors.New(r + w.message(a))
			}
			return nil
		})
		if v := a.Status.Address; v != "" {
			if seen[v] != "" {
				t.Errorf("%s has two owners: %s and %s", v, seen[v], a.Name)
			}
			seen[v] = a.Name
		}
	}
	if len(seen) < 10 {
		t.Errorf("%d have an address", len(seen))
	}
	var taken string
	for v := range seen {
		if strings.HasPrefix(v, "198.51.100.") && inRanges(rangesOf(second, ovnv1alpha1.IPv4), v) {
			taken = v
		}
	}
	for _, p := range []string{"first", "second"} {
		wish := publicAddress("tenant", "wish-"+p, p, taken, "")
		w.create(wish)
		w.ready(reasonTaken, wish)
	}
	w.change(first, func(s *ovnv1alpha1.AddressPoolSpec) { s.Ranges = []string{"198.51.100.0/30"} })
	w.has(second, &second.Status.Conditions, ovnv1alpha1.ConditionOverlaps, "")
}

// A new range helps those that wait, and nothing more comes from one that was taken away. What came from it stays.
func TestPoolRanges(t *testing.T) {
	p := pool("internet", "198.51.100.0/32")
	w := withPools(t, p)
	one, two := publicAddress("tenant", "one", "internet", "", ovnv1alpha1.IPv4), publicAddress("tenant", "two", "internet", "", ovnv1alpha1.IPv4)
	w.create(one)
	w.ready(reasonAvailable, one)
	w.create(two)
	w.ready(reasonFull, two)
	w.says(two, "none is free")
	soon := w.soon("the range")
	w.change(p, func(s *ovnv1alpha1.AddressPoolSpec) { s.Ranges = []string{"203.0.113.0/31"} })
	w.ready(reasonAvailable, two)
	soon()
	w.has(one, &one.Status.Conditions, ovnv1alpha1.ConditionNoRange, "does not have 198.51.100.0 any more")
	w.ready(reasonAvailable, one)
	w.uses(p, "1/2 of IPv4")
	old, three, four := publicAddress("tenant", "old", "internet", "198.51.100.0", ""), publicAddress("tenant", "three", "internet", "", ovnv1alpha1.IPv4), publicAddress("tenant", "four", "internet", "", ovnv1alpha1.IPv4)
	w.create(old, three)
	w.ready(reasonAvailable, three)
	w.create(four)
	w.ready(reasonWrong, old)
	w.ready(reasonFull, four)
	w.change(p, func(s *ovnv1alpha1.AddressPoolSpec) { s.Ranges = append(s.Ranges, "198.51.100.0/32") })
	w.has(one, &one.Status.Conditions, ovnv1alpha1.ConditionNoRange, "")
	w.ready(reasonTaken, old)
}

// A pool stays until the last address was given back, gives out nothing more, and names nobody.
func TestPoolGoes(t *testing.T) {
	p := pool("internet", "198.51.100.0/24", "2001:db8:a::/64")
	w := withPools(t, p)
	one, two := publicAddress("tenant", "one", "internet", "", ovnv1alpha1.IPv4), publicAddress("tenant", "two", "internet", "", ovnv1alpha1.IPv6)
	w.create(one, two)
	w.ready(reasonAvailable, one, two)
	w.remove(p)
	w.ready(reasonDeleting, p)
	w.says(p, "2 of its addresses are still somebody's")
	if m := w.message(p); strings.Contains(m, "tenant") || strings.Contains(m, "one") {
		t.Errorf("it names what a customer has: %s", m)
	}
	late, stranger := publicAddress("tenant", "late", "internet", "", ovnv1alpha1.IPv4), publicAddress("other", "stranger", "internet", "", ovnv1alpha1.IPv4)
	w.create(late, stranger)
	w.ready(reasonMissing, late, stranger)
	w.says(late, "is being deleted")
	w.says(stranger, "there is no AddressPool internet for this namespace")
	w.ready(reasonAvailable, one, two)
	w.remove(one)
	w.gone(one)
	w.says(p, "1 of its addresses are still somebody's")
	w.remove(two)
	w.gone(two, p)
	w.says(late, "there is no AddressPool internet")
	again := pool("internet", "203.0.113.0/24")
	w.create(again)
	w.ready(reasonAvailable, late)
}

// Nothing uses a public address yet: what names one says so, and leaves it alone.
func TestPoolAddressInTheVPC(t *testing.T) {
	w, _, _ := tenant(t)
	w.label("tenant", "yes")
	w.create(pool("internet", "10.0.0.128/25")) // also one that looks as if it were of the Subnet
	a := publicAddress("tenant", "shop", "internet", "", ovnv1alpha1.IPv4)
	w.create(a)
	w.ready(reasonAvailable, a)
	i, b := nic("tenant", "nic", "web", "shop"), balancer("web", "web", "shop")
	w.create(i, b)
	w.ready(reasonWrong, i, b)
	w.says(i, "the IPAddress shop is of an AddressPool")
	w.says(b, "the IPAddress shop is of an AddressPool")
	w.ready(reasonAvailable, a)
	if a.Status.UsedBy != nil {
		t.Errorf("%+v", a.Status.UsedBy)
	}
}

// The claim is there, and the controller dies before the status has it. Then the label goes. It was given all the same.
func TestPoolClaimWithoutStatus(t *testing.T) {
	w := withPools(t, pool("internet", "198.51.100.0/24"))
	dies := func(_ int64, r *http.Request) error {
		if strings.HasSuffix(r.URL.Path, "/ipaddresses/one/status") {
			return errors.New("the controller was killed")
		}
		return nil
	}
	w.write.Store(&dies)
	one := publicAddress("tenant", "one", "internet", "", ovnv1alpha1.IPv4)
	w.create(one)
	claims := &recordv1alpha1.ClaimList{}
	eventually(t, "it has a claim", func() error {
		err := w.own.List(t.Context(), claims)
		claims.Items = slices.DeleteFunc(claims.Items, func(c recordv1alpha1.Claim) bool { return c.Spec.Scope != record.ScopePublic }) // the hosts have some too
		if err != nil || len(claims.Items) != 1 {
			return fmt.Errorf("%d claims, %w", len(claims.Items), err)
		}
		return nil
	})
	w.stop()
	// Another leader had claimed one for it at the same time.
	second := &recordv1alpha1.Claim{ObjectMeta: metav1.ObjectMeta{Name: record.ClaimName(record.ScopePublic, "198.51.100.9")}, Spec: *claims.Items[0].Spec.DeepCopy()}
	second.Spec.Value = "198.51.100.9"
	time.Sleep(1100 * time.Millisecond) // the age is in seconds
	w.create(second)
	w.label("tenant", "")
	w.write.Store(nil)
	w.lead()
	w.ready(reasonAvailable, one)
	if one.Status.Address != claims.Items[0].Spec.Value {
		t.Errorf("it has %s, and its first claim was %s", one.Status.Address, claims.Items[0].Spec.Value)
	}
	w.gone(second)
}

// The controller is killed again and again while addresses come and go.
func TestPoolInSteps(t *testing.T) {
	w := newWorld(t)
	w.label("tenant", "yes")
	p, one := pool("internet", "198.51.100.0/31"), publicAddress("tenant", "one", "internet", "", ovnv1alpha1.IPv4)
	w.create(p, one)
	for w.life(1) {
	}
	w.ready(reasonAvailable, p, one)
	w.uses(p, "1/2 of IPv4")
	w.remove(p, one)
	for w.life(1) {
	}
	w.nothing()
}

// The backup is the truth. A kept address is in it. One that was reserved later is lost, and its owner gets it back by
// asking for it, if nobody was faster.
func TestPoolRestore(t *testing.T) {
	p := pool("internet", "198.51.100.0/24")
	w := withPools(t, p)
	kept := publicAddress("tenant", "kept", "internet", "", ovnv1alpha1.IPv4)
	w.create(kept)
	w.ready(reasonAvailable, kept)
	had := kept.Status.Address
	b := w.backup()
	later := publicAddress("tenant", "later", "internet", "", ovnv1alpha1.IPv4)
	w.create(later)
	w.ready(reasonAvailable, later)
	lost := later.Status.Address
	w.restore(b)
	w.lead()
	w.served()
	w.ready(reasonAvailable, p, kept)
	if kept.Status.Address != had {
		t.Errorf("it had %s, and now %s", had, kept.Status.Address)
	}
	w.gone(later)
	again := publicAddress("tenant", "later", "internet", lost, "")
	w.create(again)
	w.ready(reasonAvailable, again)
	w.uses(p, "2/256 of IPv4")
}
