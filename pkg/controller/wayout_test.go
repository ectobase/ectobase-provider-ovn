// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// The user reads on the interface that its VM does not get out, and why, for as long as its host says so of the attachment
// that is on the network.
func TestNoWayOut(t *testing.T) {
	w, _, _ := tenant(t)
	i := nic("tenant", "nic", "web")
	w.create(i)
	w.ready(reasonAvailable, i)
	m := w.up("tenant", "vm", kindInterface, "nic", "a", "h1")
	must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(i), i))
	ep := &dataplanev1alpha1.Endpoint{}
	must(t, w.own.Get(t.Context(), client.ObjectKey{Name: string(i.Status.ID)}, ep))
	h := w.cells["a"].hosts["h1"]
	says := func(attachment string, all ...dataplanev1alpha1.WithoutWayOut) {
		s := &dataplanev1alpha1.WayOutStatus{}
		for _, o := range all {
			o.Endpoint, o.Attachment = i.Status.ID, attachment
			s.Without = append(s.Without, o)
		}
		h.wayOut.Store(s)
	}
	is := func(reason string, words ...string) {
		t.Helper()
		eventually(t, "NoWayOut is "+reason, func() error {
			must(t, w.own.Get(t.Context(), client.ObjectKeyFromObject(i), i))
			c := meta.FindStatusCondition(i.Status.Conditions, ovnv1alpha1.ConditionNoWayOut)
			if c == nil && reason == "" {
				return nil
			}
			if c == nil || c.Reason != reason {
				return fmt.Errorf("%+v", i.Status.Conditions)
			}
			for _, word := range words {
				if !strings.Contains(c.Message, word) {
					return fmt.Errorf("%q is not in %q", word, c.Message)
				}
			}
			return nil
		})
	}
	here := ep.Spec.Place.Attachment
	says(here, dataplanev1alpha1.WithoutWayOut{Family: "IPv4", Reason: dataplanev1alpha1.WayOutNoBlock}, dataplanev1alpha1.WithoutWayOut{Family: "IPv6", Reason: dataplanev1alpha1.WayOutNoBlock})
	is("NoBlock", "IPv4", "IPv6", "no ports left")
	w.ready(reasonAvailable, i) // it is usable all the same
	says(here, dataplanev1alpha1.WithoutWayOut{Family: "IPv4", Reason: dataplanev1alpha1.WayOutNoPort})
	is("NoPort", "one destination")
	says(here, dataplanev1alpha1.WithoutWayOut{Family: "IPv4", Reason: dataplanev1alpha1.WayOutHostAddress})
	is("HostAddress")
	says(here, dataplanev1alpha1.WithoutWayOut{Family: "IPv4", Reason: dataplanev1alpha1.WayOutNotOffered}, dataplanev1alpha1.WithoutWayOut{Family: "IPv6", Reason: dataplanev1alpha1.WayOutNotOffered})
	is("NotOffered", "IPv4", "IPv6", "the operator")
	says("another", dataplanev1alpha1.WithoutWayOut{Family: "IPv4", Reason: dataplanev1alpha1.WayOutNoBlock}) // of a run that is over
	is("")
	says(here, dataplanev1alpha1.WithoutWayOut{Family: "IPv6", Reason: dataplanev1alpha1.WayOutNoBlock})
	is("NoBlock", "IPv6")
	m.down()
	is("") // nobody runs with it
}
