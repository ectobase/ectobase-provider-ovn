// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

func clientOf(t *testing.T, cfg *rest.Config) client.Client {
	t.Helper()
	c, err := client.New(cfg, client.Options{Scheme: env.scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func namespace(t *testing.T, name string) {
	t.Helper()
	if err := clientOf(t, env.admin).Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
}

// refused checks that err is a refusal that says why.
func refused(t *testing.T, what string, err error, why string) {
	t.Helper()
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), why) {
		t.Errorf("%s: want %q, got %v", what, why, err)
	}
}

func object[T any, P interface {
	*T
	client.Object
}](name string) P {
	o := P(new(T))
	o.SetNamespace("shop")
	o.SetName(name)
	return o
}

// A user makes a network through central's API, sees it, and takes it away again.
func TestUserThroughCentral(t *testing.T) {
	ctx := context.Background()
	namespace(t, "shop")
	cfg := env.user(t, "alice", "dev")
	alice, controller := clientOf(t, cfg), env.controller(t)
	b, err := os.ReadFile("../../api/testdata/web.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for doc := range bytes.SplitSeq(b, []byte("\n---\n")) {
		var kind metav1.TypeMeta
		if err := yaml.Unmarshal(doc, &kind); err != nil {
			t.Fatal(err)
		}
		o, err := env.scheme.New(kind.GroupVersionKind())
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.UnmarshalStrict(doc, o); err != nil {
			t.Fatal(err)
		}
		if kind.Kind != "AddressPool" { // it is in none
			o.(client.Object).SetNamespace("shop")
		}
		if err := alice.Create(ctx, o.(client.Object)); err != nil {
			t.Fatalf("%v\n%s", err, doc)
		}
	}
	if err := clientOf(t, env.user(t, "bob", "sales")).List(ctx, &v1alpha1.VPCList{}); !apierrors.IsForbidden(err) {
		t.Errorf("a user without rights in central: %v", err)
	}

	// Only the provider says what an address is.
	address := object[v1alpha1.IPAddress]("web-1")
	if err := alice.Get(ctx, client.ObjectKeyFromObject(address), address); err != nil {
		t.Fatal(err)
	}
	address.Status.Address = "10.0.1.99"
	if err := alice.Status().Update(ctx, address.DeepCopy()); !apierrors.IsForbidden(err) {
		t.Errorf("a user wrote a status: %v", err)
	}
	address.Status.Address = "10.0.1.10"
	address.Status.UsedBy = &v1alpha1.AddressUser{Kind: v1alpha1.KindNetworkInterface, Name: "web-1", UID: "u"}
	if err := controller.Status().Update(ctx, address); err != nil {
		t.Fatal(err)
	}
	nic := object[v1alpha1.NetworkInterface]("web-1")
	if err := controller.Get(ctx, client.ObjectKeyFromObject(nic), nic); err != nil {
		t.Fatal(err)
	}
	nic.Status = v1alpha1.NetworkInterfaceStatus{Addresses: []string{"10.0.1.10"}, UsedBy: &v1alpha1.InterfaceUser{Kind: "Machine", Name: "vm-1", UID: "m", Interface: "eth0"},
		Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready", LastTransitionTime: metav1.Now()}}}
	if err := controller.Status().Update(ctx, nic); err != nil {
		t.Fatal(err)
	}

	// kubectl get
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	code, body := caller{hc}.do("GET", cfg.Host+users+"/namespaces/shop/networkinterfaces", "", map[string]string{"Accept": "application/json;as=Table;v=v1;g=meta.k8s.io"})
	var table metav1.Table
	if err := json.Unmarshal([]byte(body), &table); err != nil || code != 200 || len(table.Rows) != 1 {
		t.Fatalf("%d %v %s", code, err, body)
	}
	cells := table.Rows[0].Cells
	if cells[0] != "web-1" || cells[1] != "10.0.1.10" || cells[2] != "web" || cells[3] != "Machine/vm-1" || cells[4] != "True" {
		t.Errorf("kubectl get shows %v", cells)
	}

	// What does not fit the others.
	overlaps := object[v1alpha1.Subnet]("other")
	overlaps.Spec = v1alpha1.SubnetSpec{VPCRef: v1alpha1.LocalReference{Name: "shop"}, IPv4: "10.0.0.0/16"}
	refused(t, "a range that is taken", alice.Create(ctx, overlaps), "overlaps with 10.0.1.0/24 of the Subnet web")

	// Whoever deletes what is in use is not refused: it stays until the controller lets it go, as in
	// a namespace that is deleted.
	all := []client.Object{object[v1alpha1.VPC]("shop"), object[v1alpha1.Subnet]("web"), address, nic, object[v1alpha1.IPAddress]("shop"), &v1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}}}
	for _, o := range all {
		if err := alice.Delete(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, o := range all {
		if err := controller.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
			t.Fatal(err)
		}
		if o.GetDeletionTimestamp() == nil || !slices.Equal(o.GetFinalizers(), []string{v1alpha1.Finalizer}) {
			t.Errorf("%T %s: %v", o, o.GetName(), o.GetFinalizers())
		}
		o.SetFinalizers(nil)
		if err := controller.Update(ctx, o); err != nil {
			t.Fatal(err)
		}
		if err := controller.Get(ctx, client.ObjectKeyFromObject(o), o); !apierrors.IsNotFound(err) {
			t.Errorf("%T %s is still there: %v", o, o.GetName(), err)
		}
	}
}

// Nothing comes into a namespace that is not there or ends: nobody would take it away.
func TestNamespaces(t *testing.T) {
	ctx := context.Background()
	alice := clientOf(t, env.user(t, "carol", "dev"))
	vpc := func(ns string) *v1alpha1.VPC {
		return &v1alpha1.VPC{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "x"}}
	}
	refused(t, "no namespace", alice.Create(ctx, vpc("nowhere")), "is not there")
	namespace(t, "ending")
	if err := alice.Create(ctx, vpc("ending")); err != nil {
		t.Fatal(err)
	}
	if err := alice.Delete(ctx, vpc("ending")); err != nil {
		t.Fatal(err)
	}
	if err := clientOf(t, env.admin).Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ending"}}); err != nil {
		t.Fatal(err)
	}
	refused(t, "a namespace that ends", alice.Create(ctx, vpc("ending")), "being deleted")
}

// A customer whose rights are for a namespace takes a public address there, and neither makes nor reads a pool.
func TestPoolsAreTheOperators(t *testing.T) {
	ctx := context.Background()
	for _, ns := range []string{"customer", "neighbour"} {
		namespace(t, ns)
	}
	if err := clientOf(t, env.admin).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "customer", Name: "erin"},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "dev"}, Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "erin"}}}); err != nil {
		t.Fatal(err)
	}
	cfg := env.user(t, "erin")
	erin := clientOf(t, cfg)
	if err := erin.Create(ctx, &v1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "mine"}, Spec: v1alpha1.AddressPoolSpec{Ranges: []string{"203.0.113.0/24"}}}); !apierrors.IsForbidden(err) {
		t.Errorf("a customer makes a pool: %v", err)
	}
	if err := erin.List(ctx, &v1alpha1.AddressPoolList{}); !apierrors.IsForbidden(err) {
		t.Errorf("a customer reads the pools: %v", err)
	}
	address := func(ns string) *v1alpha1.IPAddress {
		return &v1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "x"}, Spec: v1alpha1.IPAddressSpec{PoolRef: v1alpha1.LocalReference{Name: "none"}, Family: v1alpha1.IPv4}}
	}
	if err := erin.Create(ctx, address("neighbour")); !apierrors.IsForbidden(err) {
		t.Errorf("a customer takes an address in the namespace of another: %v", err)
	}
	// It is not refused for the pool that is not there: that is for the controller to say. Server-side apply
	// owns only what was given.
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{"apiVersion": "ovn.ectobase.dev/v1alpha1", "kind": "IPAddress", "metadata": map[string]any{"name": "x"}, "spec": map[string]any{"poolRef": map[string]any{"name": "none"}, "family": "IPv4"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		code, body := caller{hc}.do("PATCH", cfg.Host+users+"/namespaces/customer/ipaddresses/x?fieldManager=erin", string(b), map[string]string{"Content-Type": "application/apply-patch+yaml"})
		if code/100 != 2 || strings.Contains(body, "ubnetRef") || !strings.Contains(body, "f:poolRef") {
			t.Fatalf("%d %s", code, body)
		}
	}
}

// Central knows the kinds and their fields, and server-side apply works.
func TestDiscoveryAndApply(t *testing.T) {
	ctx := context.Background()
	namespace(t, "apply")
	d, err := discovery.NewDiscoveryClientForConfig(env.admin)
	if err != nil {
		t.Fatal(err)
	}
	l, err := d.ServerResourcesForGroupVersion("ovn.ectobase.dev/v1alpha1")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range l.APIResources {
		names = append(names, r.Name+":"+r.SingularName)
	}
	for _, want := range []string{"vpcs:vpc", "subnets:subnet", "ipaddresses:ipaddress", "networkinterfaces:networkinterface", "networkinterfaces/status:", "securitygroups:securitygroup", "loadbalancers:loadbalancer", "loadbalancers/status:", "natgateways:natgateway", "natgateways/status:", "addresspools:addresspool", "addresspools/status:"} {
		if !strings.Contains(strings.Join(names, " ")+" ", want+" ") {
			t.Errorf("%s is missing in %v", want, names)
		}
	}
	poll(t, "central has the fields", func() error {
		_, err := d.OpenAPIV3().Paths()
		return err
	})
	hc, err := rest.HTTPClientFor(env.admin)
	if err != nil {
		t.Fatal(err)
	}
	url := env.admin.Host + users + "/namespaces/apply/networkinterfaces/web-2"
	apply := map[string]string{"Content-Type": "application/apply-patch+yaml"}
	const nic = "apiVersion: ovn.ectobase.dev/v1alpha1\nkind: NetworkInterface\nmetadata: {name: web-2}\nspec: {subnetRef: {name: web}}\n"
	if code, body := (caller{hc}).do("PATCH", url+"?fieldManager=a&fieldValidation=Strict", nic, apply); code != 201 {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := (caller{hc}).do("PATCH", url+"?fieldManager=b&fieldValidation=Strict", nic+"  adresses: [x]\n", apply); code == 200 {
		t.Errorf("a field that is not there: %s", body)
	}
	if err := clientOf(t, env.admin).Get(ctx, client.ObjectKey{Namespace: "apply", Name: "web-2"}, &v1alpha1.NetworkInterface{}); err != nil {
		t.Error(err)
	}
}

// The controller elects its leader here, so not even that needs central.
func TestLease(t *testing.T) {
	ctx := context.Background()
	c := env.controller(t)
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ectobase-system", Name: "ectobase-ovn-controller"},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("one"), LeaseDurationSeconds: ptr.To[int32](15), RenewTime: ptr.To(metav1.NewMicroTime(time.Now()))}}
	if err := c.Create(ctx, lease); err != nil {
		t.Fatal(err)
	}
	stale := lease.DeepCopy()
	lease.Spec.HolderIdentity = ptr.To("two")
	if err := c.Update(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, stale); !apierrors.IsConflict(err) {
		t.Errorf("two leaders: %v", err)
	}
	stale.ResourceVersion = ""
	if err := c.Update(ctx, stale); err == nil {
		t.Error("two leaders: an update without a version was taken")
	}
	lease.Spec.LeaseDurationSeconds = ptr.To[int32](0)
	if err := c.Update(ctx, lease); !apierrors.IsInvalid(err) {
		t.Errorf("a Lease of no time: %v", err)
	}
}

// A group without egress says nothing about sending, and one with an empty list forbids it. The store
// must not take one for the other.
func TestEmptyEgress(t *testing.T) {
	ctx := context.Background()
	namespace(t, "groups")
	hc, err := rest.HTTPClientFor(env.admin)
	if err != nil {
		t.Fatal(err)
	}
	url := env.admin.Host + users + "/namespaces/groups/securitygroups/db?fieldManager=a&fieldValidation=Strict"
	const group = "apiVersion: ovn.ectobase.dev/v1alpha1\nkind: SecurityGroup\nmetadata: {name: db}\nspec:\n  vpcRef: {name: main}\n"
	last := int64(0)
	for _, c := range []struct {
		egress string
		want   *[]v1alpha1.EgressRule
	}{{"", nil}, {"  egress: []\n", &[]v1alpha1.EgressRule{}}, {"", nil}} {
		if code, body := (caller{hc}).do("PATCH", url, group+c.egress, map[string]string{"Content-Type": "application/apply-patch+yaml"}); code != 200 && code != 201 {
			t.Fatalf("%d %s", code, body)
		}
		g := &v1alpha1.SecurityGroup{}
		if err := clientOf(t, env.admin).Get(ctx, client.ObjectKey{Namespace: "groups", Name: "db"}, g); err != nil {
			t.Fatal(err)
		}
		if (g.Spec.Egress == nil) != (c.want == nil) || g.Generation <= last {
			t.Errorf("with %q: egress %v, generation %d after %d", c.egress, g.Spec.Egress, g.Generation, last)
		}
		last = g.Generation
	}
}
