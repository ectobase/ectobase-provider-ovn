// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"go.etcd.io/etcd/server/v3/embed"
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
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordinstall "github.com/ectobase/ectobase-provider-ovn/api/record/install"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/openapi"
)

// The tests run against a real API server with our types and rules, on a real etcd, both in
// this process. A fake client would not do: "up to date" compares the versions of several
// kinds, which count together in etcd only, and it knows nothing of ValidateUpdate.
var (
	server *rest.Config
	scheme = runtime.NewScheme()
)

func TestMain(m *testing.M) { os.Exit(serve(m)) }

func serve(m *testing.M) int {
	dataplaneinstall.Install(scheme)
	recordinstall.Install(scheme)
	metav1.AddToGroupVersion(scheme, schema.GroupVersion{Version: "v1"})
	ctrl.SetLogger(logr.Discard())
	klog.SetOutput(io.Discard)
	klog.LogToStderr(false)
	dir, err := os.MkdirTemp("", "fabric")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.Chdir(dir); err != nil { // the server writes a certificate to where it runs
		panic(err)
	}

	cfg := embed.NewConfig()
	cfg.Dir, cfg.UnsafeNoFsync, cfg.LogLevel = dir+"/etcd", true, "fatal"
	etcd, peer := "http://"+freePort(), "http://"+freePort()
	for to, from := range map[*[]url.URL]string{&cfg.ListenClientUrls: etcd, &cfg.AdvertiseClientUrls: etcd, &cfg.ListenPeerUrls: peer, &cfg.AdvertisePeerUrls: peer} {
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
	os.Args = []string{args[0], "--etcd-servers=" + etcd, "--bind-address=127.0.0.1", "--secure-port=" + port, "--cert-dir=" + dir,
		"--watch-cache=false"} // with it each list waits until the cache has caught up
	ended := make(chan int, 1)
	go func() {
		ended <- apiserver.NewBuilder(scheme).WithComponentName("fabric-test").
			WithOpenAPIDefinitions("fabric-test", "v0", openapi.GetOpenAPIDefinitions).
			With(apiserver.Resource(&dataplane.Endpoint{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.TunnelHost{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&dataplane.HostState{}, dataplanev1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.InterfaceRecord{}, recordv1alpha1.SchemeGroupVersion)).
			With(apiserver.Resource(&record.History{}, recordv1alpha1.SchemeGroupVersion)).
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
	case server = <-loopback:
	case code := <-ended:
		fmt.Fprintln(os.Stderr, "the API server ended with", code)
		return 1
	}
	server.QPS, server.Burst = -1, 0
	c, err := client.New(server, client.Options{Scheme: scheme})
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
		c, err = client.New(server, client.Options{Scheme: scheme})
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

// store is an empty store.
func store(t testing.TB) client.Client {
	t.Helper()
	c, err := client.New(server, client.Options{Scheme: scheme})
	must(t, err)
	for _, l := range []client.ObjectList{&dataplanev1alpha1.EndpointList{}, &dataplanev1alpha1.TunnelHostList{}, &dataplanev1alpha1.HostStateList{}, &recordv1alpha1.InterfaceRecordList{}, &recordv1alpha1.HistoryList{}} {
		must(t, c.List(t.Context(), l))
		must(t, meta.EachListItem(l, func(o runtime.Object) error { return c.Delete(t.Context(), o.(client.Object)) }))
	}
	return c
}

// direct reads all from the store, so that a test knows what the backend sees. It does what
// the indexes of the cache do.
type direct struct{ client.Client }

func (d direct) List(ctx context.Context, l client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if o.FieldSelector == nil {
		return d.Client.List(ctx, l, opts...)
	}
	if err := d.Client.List(ctx, l); err != nil {
		return err
	}
	of, keep := map[string]client.IndexerFunc{byHost: hostsOf, byHolder: holderOf}, []runtime.Object(nil)
	for _, r := range o.FieldSelector.Requirements() {
		if err := meta.EachListItem(l, func(i runtime.Object) error {
			if slices.Contains(of[r.Field](i.(client.Object)), r.Value) {
				keep = append(keep, i.DeepCopyObject())
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return meta.SetList(l, keep)
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func number(version string) int {
	n, err := strconv.Atoi(version)
	if err != nil {
		panic(err)
	}
	return n
}
