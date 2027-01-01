// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	networkingv1alpha1 "github.com/ectobase/ectobase/api/networking/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

// The controller as a program, with our API server as a program: it lets the users in, what they make
// is ready, a VM gets its network, and all of it is there after `restored`. What the controller does
// in detail is in the tests of pkg/controller. Here it has to get by with its rights, and with what
// the API server refuses.
func TestController(t *testing.T) {
	s := &site{scheme: controller.Scheme()}
	t.Cleanup(s.stop)
	s.start()
	s.controllerProgram(t)
	ctx := t.Context()
	c, err := client.New(s.admin, client.Options{Scheme: s.scheme})
	ok(t, err)
	ok(t, client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: runtimev1alpha1.ProviderNamespace}})))
	ok(t, client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: runtimev1alpha1.DefaultProviderLeaseNamespace}})))
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: runtimev1alpha1.ProviderNamespace, Name: "ovn"}}
	ok(t, c.Create(ctx, account))
	s.run(t, "register", "--service-account=ovn", "--kubeconfig="+filepath.Join(s.dir, "central.kubeconfig"))
	plugin := &networkingv1alpha1.NetworkPlugin{}
	ok(t, c.Get(ctx, client.ObjectKey{Name: "ovn.ectobase.dev"}, plugin))
	if plugin.Spec.IdentityRef.UID != account.UID {
		t.Fatalf("%+v", plugin.Spec)
	}

	stop := s.leader(t)
	s.register(ctx) // it waits until a user gets in: the controller made the History, and the CA
	user, err := client.New(s.user(t, "alice", "dev"), client.Options{Scheme: s.scheme})
	ok(t, err)
	v := &ovnv1alpha1.VPC{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "main"}}
	n := &ovnv1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"},
		Spec: ovnv1alpha1.SubnetSpec{VPCRef: ovnv1alpha1.LocalReference{Name: "main"}, IPv4: "10.0.0.0/24", IPv6: "fd00:0:0:1::/64"}}
	ok(t, user.Create(ctx, v))
	ok(t, user.Create(ctx, n))
	ready := func() error {
		if err := user.Get(ctx, client.ObjectKeyFromObject(n), n); err != nil || !meta.IsStatusConditionTrue(n.Status.Conditions, ovnv1alpha1.ConditionReady) {
			return fmt.Errorf("%+v %w", n.Status, err)
		}
		return nil
	}
	poll(t, "the Subnet is ready", ready)

	// The grant of a VM, as core makes it.
	m := &computev1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm"}, Spec: computev1alpha1.MachineSpec{Interfaces: []computev1alpha1.MachineInterface{
		{Name: "eth0", Attachment: computev1alpha1.NetworkAttachmentSource{ClassName: "ovn", Ref: &computev1alpha1.TypedObjectReference{APIGroup: "ovn.ectobase.dev", Kind: ovnv1alpha1.KindSubnet, Name: "web"}}}}}}
	ok(t, c.Create(ctx, m))
	g := &runtimev1alpha1.NetworkAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "vm.e1.eth0", Labels: map[string]string{
		runtimev1alpha1.LabelProvider: plugin.Name, runtimev1alpha1.LabelMachine: "vm", runtimev1alpha1.LabelMachineUID: string(m.UID), runtimev1alpha1.LabelEpoch: "1"}},
		Spec: runtimev1alpha1.NetworkAttachmentSpec{ClassName: "ovn", PluginRef: &runtimev1alpha1.NetworkPluginReference{Name: plugin.Name, UID: plugin.UID}, InstanceName: "vm.e1", InstanceUID: "assignment",
			Interface: "eth0", CellRef: &runtimev1alpha1.CellObjectReference{Name: "a", UID: "a-uid"}, Epoch: 1, Mode: runtimev1alpha1.GrantModeActive, Delegation: &runtimev1alpha1.EpochDelegation{UpToEpoch: 1000},
			BackendRef: &runtimev1alpha1.TypedObjectReference{APIGroup: "ovn.ectobase.dev", Kind: ovnv1alpha1.KindSubnet, Name: "web"}}}
	ok(t, c.Create(ctx, g))
	delegated := func() error {
		if err := c.Get(ctx, client.ObjectKeyFromObject(g), g); err != nil || !meta.IsStatusConditionTrue(g.Status.Conditions, runtimev1alpha1.ConditionDelegated) {
			return fmt.Errorf("%+v %w", g.Status, err)
		}
		return nil
	}
	poll(t, "the VM has its network", delegated)

	// A restore, with the etcd as it is.
	ours := s.controller(t)
	h := &recordv1alpha1.History{}
	ok(t, ours.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	first := h.Spec.ID
	stop()
	s.server.stop()
	s.run(t, "restored", "--etcd-servers="+s.etcd.URL.String())
	s.server = s.serveAt(t, s.server.port, s.etcd.URL.String(), "central.kubeconfig")
	ok(t, ours.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	if h.Spec.ID == first || h.Spec.Served {
		t.Fatalf("%+v", h.Spec)
	}
	if err := user.Get(ctx, client.ObjectKeyFromObject(n), n); !apierrors.IsServiceUnavailable(err) {
		t.Fatalf("a user is let in before the restore is done: %v", err)
	}
	stop = s.leader(t)
	defer stop()
	poll(t, "the Subnet is ready", ready)

	// All of it goes.
	ok(t, user.Delete(ctx, v))
	ok(t, user.Delete(ctx, n))
	ok(t, c.Delete(ctx, g))
	ok(t, c.Delete(ctx, m))
	for _, o := range []client.Object{g, n, v} {
		poll(t, o.GetName()+" goes", func() error {
			if err := c.Get(ctx, client.ObjectKeyFromObject(o), o); !apierrors.IsNotFound(err) {
				return fmt.Errorf("it is there: %w", err)
			}
			return nil
		})
	}
}

// controllerProgram builds the controller, and makes what it is given: core's kinds in central, and
// its files.
func (s *site) controllerProgram(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(s.dir, "controller"), "../../cmd/ectobase-ovn-controller").CombinedOutput()
	if err != nil {
		t.Fatal(string(out))
	}
	var kinds []*apiextensionsv1.CustomResourceDefinition
	for _, k := range []struct {
		schema.GroupVersion
		kind, plural string
		scope        apiextensionsv1.ResourceScope
	}{
		{runtimev1alpha1.SchemeGroupVersion, "NetworkAttachment", "networkattachments", apiextensionsv1.NamespaceScoped},
		{runtimev1alpha1.SchemeGroupVersion, "Fence", "fences", apiextensionsv1.NamespaceScoped},
		{runtimev1alpha1.SchemeGroupVersion, "HostProviderStatus", "hostproviderstatuses", apiextensionsv1.ClusterScoped},
		{computev1alpha1.SchemeGroupVersion, "Machine", "machines", apiextensionsv1.NamespaceScoped},
		{computev1alpha1.SchemeGroupVersion, "ComputeCell", "computecells", apiextensionsv1.ClusterScoped},
		{networkingv1alpha1.SchemeGroupVersion, "NetworkPlugin", "networkplugins", apiextensionsv1.ClusterScoped},
	} {
		kinds = append(kinds, &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: k.plural + "." + k.Group},
			Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: k.Group, Scope: k.scope,
				Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: k.kind, ListKind: k.kind + "List", Plural: k.plural, Singular: strings.ToLower(k.kind)},
				Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: k.Version, Served: true, Storage: true,
					Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
					Schema:       &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object", XPreserveUnknownFields: ptr.To(true)}}}}}})
	}
	_, err = envtest.InstallCRDs(s.admin, envtest.CRDInstallOptions{CRDs: kinds})
	ok(t, err)
	ok(t, os.MkdirAll(filepath.Join(s.dir, "cells"), 0o700))
	p := s.controllerPair(t)
	s.write("tls.crt", p.Cert)
	s.write("tls.key", p.Key)
	k := clientcmdapi.NewConfig()
	k.Clusters["own"] = &clientcmdapi.Cluster{Server: s.server.url, CertificateAuthorityData: s.own.PEM}
	k.AuthInfos["own"] = &clientcmdapi.AuthInfo{ClientCertificateData: p.Cert, ClientKeyData: p.Key}
	k.Contexts["own"] = &clientcmdapi.Context{Cluster: "own", AuthInfo: "own"}
	k.CurrentContext = "own"
	ok(t, clientcmd.WriteToFile(*k, filepath.Join(s.dir, "own.kubeconfig")))
}

func (s *site) run(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.CommandContext(t.Context(), filepath.Join(s.dir, "controller"), args...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
}

// leader runs the controller, until stop.
func (s *site) leader(t *testing.T, flags ...string) (stop func()) {
	log, err := os.OpenFile(filepath.Join(s.dir, "controller.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	ok(t, err)
	cmd := exec.CommandContext(t.Context(), filepath.Join(s.dir, "controller"), "--kubeconfig="+filepath.Join(s.dir, "central.kubeconfig"), "--api-kubeconfig="+filepath.Join(s.dir, "own.kubeconfig"),
		"--cell-certificate-dir="+s.dir, "--known-cells="+filepath.Join(s.dir, "cells"), "--known-cells-configmap="+runtimev1alpha1.DefaultProviderLeaseNamespace+"/known-cells", "--health-probe-bind-address=0")
	cmd.Args = append(cmd.Args, flags...)
	cmd.Stdout, cmd.Stderr = log, log
	ok(t, cmd.Start())
	s.controllerPID = cmd.Process.Pid
	ended := false
	stop = func() {
		if !ended {
			ended = true
			_ = cmd.Process.Signal(os.Interrupt) // it gives the Lease back
			_ = cmd.Wait()
			_ = log.Close()
		}
	}
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			b, _ := os.ReadFile(log.Name())
			t.Logf("the controller:\n%s", tail(b))
		}
	})
	return stop
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
