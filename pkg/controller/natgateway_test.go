// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

func gateway(name, vpc string) *ovnv1alpha1.NATGateway {
	return &ovnv1alpha1.NATGateway{ObjectMeta: at("tenant", name), Spec: ovnv1alpha1.NATGatewaySpec{VPCRef: ovnv1alpha1.LocalReference{Name: vpc}, Type: ovnv1alpha1.NATGatewayShared}}
}

// getsOut waits until the hosts are told this of the way out of a VPC.
func (w *world) getsOut(v *ovnv1alpha1.VPC, want dataplanev1alpha1.NATType) {
	w.Helper()
	eventually(w, fmt.Sprintf("the hosts are told %q of the way out of %s", want, v.Name), func() error {
		s := &dataplanev1alpha1.VPCState{}
		if err := w.own.Get(w.Context(), client.ObjectKey{Name: string(v.Status.ID)}, s); err != nil || s.Spec.NAT != want {
			return fmt.Errorf("they are told %q: %w", s.Spec.NAT, err)
		}
		return nil
	})
}

// A VPC is isolated until it has a NATGateway. Of several the oldest counts, and the next one takes over by itself.
func TestNATGateway(t *testing.T) {
	w, v, _ := tenant(t)
	alone := vpc("tenant", "alone")
	w.create(alone)
	w.ready(reasonAvailable, alone)
	w.getsOut(v, "")

	first := gateway("z", "main")
	w.create(first)
	w.ready(reasonAvailable, first)
	w.getsOut(v, dataplanev1alpha1.NATShared)
	time.Sleep(1100 * time.Millisecond) // their age is in seconds
	second := gateway("a", "main")
	w.create(second)
	w.ready(reasonTaken, second)
	w.says(second, "NATGateway z")
	w.ready(reasonAvailable, first)

	// The hosts are told nothing when another one counts, so no connection ends.
	before, after := &dataplanev1alpha1.VPCState{}, &dataplanev1alpha1.VPCState{}
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: string(v.Status.ID)}, before))
	must(t, w.own.Delete(t.Context(), first))
	w.gone(first)
	w.ready(reasonAvailable, second)
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: string(v.Status.ID)}, after))
	if after.ResourceVersion != before.ResourceVersion || after.Spec.NAT != dataplanev1alpha1.NATShared {
		t.Errorf("the hosts were told %+v, and are told %+v", before, after)
	}
	must(t, w.own.Delete(t.Context(), second))
	w.gone(second)
	w.getsOut(v, "")
	w.getsOut(alone, "") // all the time it was about the other one

	// It waits for its VPC, and does not hold it back.
	early := gateway("early", "later")
	w.create(early)
	w.ready(reasonMissing, early)
	later := vpc("tenant", "later")
	w.create(later)
	w.ready(reasonAvailable, early, later)
	w.getsOut(later, dataplanev1alpha1.NATShared)
	must(t, w.own.Delete(t.Context(), later))
	w.gone(later)
	w.ready(reasonMissing, early)
}

func TestWhichGatewayCounts(t *testing.T) {
	now := metav1.Now().Rfc3339Copy()
	one := func(uid types.UID, age time.Duration, gone bool) ovnv1alpha1.NATGateway {
		g := ovnv1alpha1.NATGateway{ObjectMeta: metav1.ObjectMeta{UID: uid, CreationTimestamp: metav1.NewTime(now.Add(-age))}}
		if gone {
			g.DeletionTimestamp = &now
		}
		return g
	}
	for name, c := range map[string]struct {
		all  []ovnv1alpha1.NATGateway
		want types.UID
	}{
		"none":            {nil, ""},
		"the oldest":      {[]ovnv1alpha1.NATGateway{one("a", 0, false), one("c", time.Minute, false), one("b", time.Second, false)}, "c"},
		"of the same age": {[]ovnv1alpha1.NATGateway{one("c", 0, false), one("a", 0, false), one("b", 0, false)}, "a"},
		"one that goes":   {[]ovnv1alpha1.NATGateway{one("a", time.Minute, true), one("b", 0, false)}, "b"},
		"only that":       {[]ovnv1alpha1.NATGateway{one("a", 0, true)}, ""},
	} {
		var got types.UID
		if g := oldest(c.all); g != nil {
			got = g.UID
		}
		if got != c.want {
			t.Errorf("%s: %q counts, not %q", name, got, c.want)
		}
	}
}

// After a restore a VPC gets out if its NATGateway is in the backup, and the hosts are never told anything else: they would
// end the connections. One that is not in the backup is not made again.
func TestNATGatewayAfterRestore(t *testing.T) {
	w, v, s := tenant(t)
	g := gateway("internet", "main")
	w.create(g)
	w.ready(reasonAvailable, g)
	m := w.up("tenant", "vm", kindSubnet, "web", "a", "h1")
	end := m.stays(2)
	b := w.backup()

	// The subnet has another number in the backup than its VM, so its VPCState is made anew.
	w.restore(b)
	state := &dataplanev1alpha1.VPCState{}
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: string(v.Status.ID)}, state))
	other := &dataplanev1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: state.Name}, Spec: *state.Spec.DeepCopy()}
	other.Spec.Subnets[0].Number += 1000
	must(t, w.own.Delete(t.Context(), state))
	w.create(other)
	var wrote atomic.Int32
	look := func(_ int64, r *http.Request) error {
		if !strings.Contains(r.URL.Path, "/vpcstates") || r.Method == http.MethodDelete {
			return nil
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if wrote.Add(1); !bytes.Contains(body, []byte(`"nat":"Shared"`)) {
			t.Errorf("the hosts are told %s", body)
		}
		return nil
	}
	w.write.Store(&look)
	w.lead()
	w.served()
	w.ready(reasonAvailable, v, s, g)
	w.getsOut(v, dataplanev1alpha1.NATShared)
	if wrote.Load() == 0 {
		t.Error("the VPCState was not made anew")
	}
	w.write.Store(nil)

	w.restore(b.without("natgateways"))
	w.lead()
	w.served()
	w.getsOut(v, "")
	w.ready(reasonAvailable, v, s)
	must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	w.gone(g)
	end()
	again := gateway("internet", "main")
	w.create(again)
	w.ready(reasonAvailable, again)
	w.getsOut(v, dataplanev1alpha1.NATShared)
	m.down()
	w.nothingBut(again, s, v)
}
