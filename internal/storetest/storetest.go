// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package storetest runs the provider's API server for tests: with our types and rules, on a real
// etcd, both in the process of the test. A fake client would not do: "up to date" compares the
// versions of several kinds, which count together in etcd only, and it knows nothing of
// ValidateUpdate. Who may do what is not asked, and neither is what needs a look at other
// objects (registry.Checks): the controller has to hold without it.
package storetest

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"go.etcd.io/etcd/server/v3/embed"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.opendefense.cloud/kit/apiserver"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplaneinstall "github.com/ectobase/ectobase-provider-ovn/api/dataplane/install"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovninstall "github.com/ectobase/ectobase-provider-ovn/api/ovn/install"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordinstall "github.com/ectobase/ectobase-provider-ovn/api/record/install"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/registry"
	"github.com/ectobase/ectobase-provider-ovn/internal/openapi"
)

// Config reaches the server as somebody who may do everything, and Etcd is the address of its
// etcd, both once Main runs. Scheme has all of our types.
var (
	Config *rest.Config
	Etcd   string
	Scheme = runtime.NewScheme()
)

// Main runs the tests of a package with the server: the TestMain of the package calls it.
func Main(m *testing.M) int {
	if err := registry.AddLeases(Scheme); err != nil {
		panic(err)
	}
	ovninstall.Install(Scheme)
	dataplaneinstall.Install(Scheme)
	recordinstall.Install(Scheme)
	metav1.AddToGroupVersion(Scheme, schema.GroupVersion{Version: "v1"})
	ctrl.SetLogger(logr.Discard())
	klog.SetOutput(io.Discard)
	klog.LogToStderr(false)
	dir, err := os.MkdirTemp("", "storetest")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.Chdir(dir); err != nil { // the server writes a certificate to where it runs
		panic(err)
	}

	cfg := embed.NewConfig()
	cfg.Dir, cfg.UnsafeNoFsync, cfg.LogLevel = dir+"/etcd", true, "fatal"
	cfg.WatchProgressNotifyInterval = 5 * time.Second // as where it is installed
	Etcd = "http://" + freePort()
	peer := "http://" + freePort()
	for to, from := range map[*[]url.URL]string{&cfg.ListenClientUrls: Etcd, &cfg.AdvertiseClientUrls: Etcd, &cfg.ListenPeerUrls: peer, &cfg.AdvertisePeerUrls: peer} {
		u, err := url.Parse(from)
		if err != nil {
			panic(err)
		}
		*to = []url.URL{*u}
	}
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
	e, err := embed.StartEtcd(cfg)
	if err != nil {
		panic(err)
	}
	defer e.Close()
	<-e.Server.ReadyNotify()

	// The server's own client is let in before any of our rules for who may do what.
	loopback := make(chan *rest.Config, 1)
	_, port, _ := net.SplitHostPort(freePort())
	args := os.Args
	os.Args = []string{args[0], "--etcd-servers=" + Etcd, "--bind-address=127.0.0.1", "--secure-port=" + port, "--cert-dir=" + dir,
		"--watch-cache=false"} // with it each list waits until the cache has caught up
	ended := make(chan int, 1)
	go func() {
		ended <- apiserver.NewBuilder(Scheme).WithComponentName("storetest").
			WithOpenAPIDefinitions("storetest", "v0", openapi.GetOpenAPIDefinitions).
			With(apiserver.Resource(&ovn.VPC{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.Subnet{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.IPAddress{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.NetworkInterface{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.SecurityGroup{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.LoadBalancer{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.NATGateway{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.AddressPool{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&ovn.Forwarder{}, ovnv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.VPCState{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.Endpoint{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.GroupState{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.BalancerState{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.TunnelHost{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.HostState{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.HostPorts{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.InterfaceRecord{}, recordv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.Claim{}, recordv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.AddressPorts{}, recordv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.History{}, recordv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.ClientCA{}, recordv1alpha1.SchemeGroupVersion)).
			WithAPIGroupFn(registry.Leases).
			WithGroupVersions(coordinationv1.SchemeGroupVersion).
			WithStandalone(apiserver.Standalone{
				Authentication: func(c *genericapiserver.RecommendedConfig) (authenticator.Request, error) {
					loopback <- rest.CopyConfig(c.LoopbackClientConfig)
					return authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) { return nil, false, nil }), nil
				},
				Authorization: func(*genericapiserver.RecommendedConfig) (authorizer.Authorizer, authorizer.RuleResolver, error) {
					return authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
						if slices.Contains(a.GetUser().GetGroups(), user.SystemPrivilegedGroup) {
							return authorizer.DecisionAllow, "", nil
						}
						return authorizer.DecisionDeny, "", nil
					}), nil, nil
				},
			}).Execute()
	}()
	select {
	case Config = <-loopback:
	case code := <-ended:
		fmt.Fprintln(os.Stderr, "the API server ended with", code)
		return 1
	}
	Config.QPS, Config.Burst = -1, 0
	c, err := client.New(Config, client.Options{Scheme: Scheme})
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		if err == nil {
			err = c.List(context.Background(), &recordv1alpha1.HistoryList{})
		}
		if err == nil {
			break
		}
		select {
		case code := <-ended:
			fmt.Fprintln(os.Stderr, "the API server ended with", code)
			return 1
		default:
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "the API server does not serve:", err)
			return 1
		}
		c, err = client.New(Config, client.Options{Scheme: Scheme})
	}
	os.Args = args
	return m.Run()
}

func freePort() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// Empty deletes all there is, and returns a client.
func Empty(t testing.TB) client.Client {
	t.Helper()
	c, err := client.New(Config, client.Options{Scheme: Scheme})
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []client.ObjectList{
		&ovnv1alpha1.NetworkInterfaceList{}, &ovnv1alpha1.IPAddressList{}, &ovnv1alpha1.SubnetList{}, &ovnv1alpha1.SecurityGroupList{}, &ovnv1alpha1.LoadBalancerList{}, &ovnv1alpha1.NATGatewayList{}, &ovnv1alpha1.VPCList{}, &ovnv1alpha1.AddressPoolList{}, &ovnv1alpha1.ForwarderList{},
		&dataplanev1alpha1.EndpointList{}, &dataplanev1alpha1.GroupStateList{}, &dataplanev1alpha1.BalancerStateList{}, &dataplanev1alpha1.VPCStateList{}, &dataplanev1alpha1.TunnelHostList{}, &dataplanev1alpha1.HostStateList{}, &dataplanev1alpha1.HostPortsList{},
		&recordv1alpha1.InterfaceRecordList{}, &recordv1alpha1.ClaimList{}, &recordv1alpha1.AddressPortsList{}, &recordv1alpha1.HistoryList{}, &recordv1alpha1.ClientCAList{},
	} {
		if err := c.List(t.Context(), l); err != nil {
			t.Fatal(err)
		}
		if err := meta.EachListItem(l, func(o runtime.Object) error {
			obj := o.(client.Object)
			if len(obj.GetFinalizers()) > 0 {
				obj.SetFinalizers(nil)
				if err := c.Update(t.Context(), obj); err != nil {
					return err
				}
				if obj.GetDeletionTimestamp() != nil {
					return nil
				}
			}
			return client.IgnoreNotFound(c.Delete(t.Context(), obj))
		}); err != nil {
			t.Fatal(err)
		}
	}
	return c
}
