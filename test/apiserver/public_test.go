// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// Nobody gets a public address of a VM's own from this version.
func TestPublicAddressesAreNotOffered(t *testing.T) {
	c := env.controller(t)
	nic := &v1alpha1.NetworkInterface{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "not-offered"}, Spec: v1alpha1.NetworkInterfaceSpec{
		SubnetRef: v1alpha1.LocalReference{Name: "front"}, PublicAddresses: []string{"web-v4"}}}
	const why = "spec.publicAddresses: Forbidden: this version does not offer"
	if err := c.Create(t.Context(), nic.DeepCopy()); !saysNo(err, why) {
		t.Errorf("a new interface: %v", err)
	}
	nic.Spec.PublicAddresses = nil
	create(t, nic)
	nic.Spec.PublicAddresses = []string{"web-v4"}
	if err := c.Update(t.Context(), nic); !saysNo(err, why) {
		t.Errorf("one that is there: %v", err)
	}
}

// A replica that offers them, as the next versions do.
func TestPublicAddresses(t *testing.T) {
	offers := *env
	offers.binary = filepath.Join(t.TempDir(), "apiserver")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", offers.binary, "../../internal/porttest/apiserver").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	offers.server = offers.serve(t, env.etcd.URL.String(), "central.kubeconfig")
	t.Cleanup(offers.server.stop)
	c := offers.controller(t)
	in := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "default", Name: name} }
	for name, family := range map[string]v1alpha1.IPFamily{"own-v4": v1alpha1.IPv4, "own-v4-b": v1alpha1.IPv4, "own-v6": v1alpha1.IPv6} {
		create(t, &v1alpha1.IPAddress{ObjectMeta: in(name), Spec: v1alpha1.IPAddressSpec{PoolRef: v1alpha1.LocalReference{Name: "internet"}, Family: family}})
	}
	nic := func(name string, public ...string) *v1alpha1.NetworkInterface {
		return &v1alpha1.NetworkInterface{ObjectMeta: in(name), Spec: v1alpha1.NetworkInterfaceSpec{SubnetRef: v1alpha1.LocalReference{Name: "front"}, PublicAddresses: public}}
	}
	web := nic("own-web", "own-v4", "own-v6")
	if err := c.Create(t.Context(), web); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.controller(t).Delete(context.Background(), web) })
	const both = "own-v4 and own-v4-b are both IPv4"
	if err := c.Create(t.Context(), nic("own-two", "own-v4", "own-v4-b")); !saysNo(err, both) {
		t.Errorf("two of one family: %v", err)
	}
	change := func(public ...string) error {
		web.Spec.PublicAddresses = public
		now := web.DeepCopy()
		err := c.Update(t.Context(), now)
		if err == nil {
			web = now
		}
		return err
	}
	if err := change("own-v4", "own-v4-b"); !saysNo(err, both) {
		t.Errorf("two of one family, later: %v", err)
	}
	for _, public := range [][]string{{"own-v4-b", "own-v6"}, {"own-v4"}, nil, {"own-v4", "not-there-yet"}} {
		if err := change(public...); err != nil {
			t.Errorf("changed to %v: %v", public, err)
		}
	}
	// A second interface may name the same one, and waits until the first has gone: usedBy has one user, whoever is first.
	other := nic("own-other", "own-v4")
	if err := c.Create(t.Context(), other); err != nil {
		t.Errorf("a second one that waits: %v", err)
	}
	t.Cleanup(func() { _ = env.controller(t).Delete(context.Background(), other) })
	a := &v1alpha1.IPAddress{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "own-v4"}, a); err != nil {
		t.Fatal(err)
	}
	late := a.DeepCopy()
	a.Status.UsedBy = &v1alpha1.AddressUser{Kind: v1alpha1.KindNetworkInterface, Name: web.Name, UID: web.UID}
	if err := c.Status().Update(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	late.Status.UsedBy = &v1alpha1.AddressUser{Kind: v1alpha1.KindNetworkInterface, Name: other.Name, UID: other.UID}
	if err := c.Status().Update(t.Context(), late); !apierrors.IsConflict(err) {
		t.Errorf("a second user, by what was before: %v", err)
	}
}
