// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// The TunnelHost of a host is no news for an interface that waits for a forwarder: with 1,000 hosts and 10,000 interfaces a new leader had 10 million looks.
func TestOnlyForwardersAreNews(t *testing.T) {
	of := func(forwarder string) *dataplanev1alpha1.TunnelHost {
		return &dataplanev1alpha1.TunnelHost{Spec: dataplanev1alpha1.TunnelHostSpec{Forwarder: forwarder}}
	}
	p := onlyForwarders()
	for _, c := range []struct {
		what string
		got  bool
		want bool
	}{
		{"a host comes", p.Create(event.CreateEvent{Object: of("")}), false},
		{"a host goes", p.Delete(event.DeleteEvent{Object: of("")}), false},
		{"a host changes", p.Update(event.UpdateEvent{ObjectOld: of(""), ObjectNew: of("")}), false},
		{"a forwarder comes", p.Create(event.CreateEvent{Object: of("e1")}), true},
		{"a forwarder goes", p.Delete(event.DeleteEvent{Object: of("e1")}), true},
		{"a host becomes one", p.Update(event.UpdateEvent{ObjectOld: of(""), ObjectNew: of("e1")}), true},
		{"it is a host only", p.Update(event.UpdateEvent{ObjectOld: of("e1"), ObjectNew: of("")}), true},
	} {
		if c.got != c.want {
			t.Errorf("%s: %v", c.what, c.got)
		}
	}
}

// A host that is a forwarder too is told so again when its TunnelHost is made anew, as after a restore.
func TestHostIsForwarderAgain(t *testing.T) {
	n := dedicated(t)
	h2 := n.cells["a"].hosts["h2"].name
	n.create(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "at-h2"}, Spec: ovnv1alpha1.ForwarderSpec{Host: h2}})
	var was types.UID
	for range 2 {
		th := &dataplanev1alpha1.TunnelHost{}
		eventually(n.world, "the host is a forwarder", func() error {
			if err := n.own.Get(t.Context(), client.ObjectKey{Name: h2}, th); err != nil {
				return err
			}
			if th.UID == was || th.Spec.Forwarder != "at-h2" || th.Spec.Number == 0 {
				return fmt.Errorf("it is %+v", th.Spec)
			}
			return nil
		})
		was = th.UID
		must(t, n.own.Delete(t.Context(), th))
	}
}
