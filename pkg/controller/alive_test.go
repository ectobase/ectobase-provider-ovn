// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
)

// The controller says that it is alive while its API server is not there yet, and works once it is. A restart
// would not help: it would only wait anew.
func TestAliveWithoutAPI(t *testing.T) {
	for name, listens := range map[string]bool{"nobody answers": true, "refused": false} {
		t.Run(name, func(t *testing.T) {
			lease := &coordinationv1.Lease{ObjectMeta: at(DefaultNamespace, LeaderElectionID)}
			storetest.Empty(t)
			direct, err := client.New(storetest.Config, client.Options{Scheme: Scheme()})
			must(t, err)
			must(t, client.IgnoreNotFound(direct.Delete(t.Context(), lease)))
			api, there := lateAPI(t, listens)
			own := rest.CopyConfig(storetest.Config)
			own.Host = "https://" + api
			probes, err := net.Listen("tcp", "127.0.0.1:0")
			must(t, err)
			_ = probes.Close()
			o := Options{Config: own, Central: rest.CopyConfig(servers["central"].Config), HealthProbeBindAddress: probes.Addr().String()}
			o.Cells.BindFlags(flag.NewFlagSet("", flag.PanicOnError)) // its limits have no other name
			o.Cells.CertificateDir, o.Cells.KnownCells, o.Cells.ConfigMap = t.TempDir(), t.TempDir(), types.NamespacedName{Namespace: "ectobase-system", Name: "known-cells"}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan error, 1)
			go func() { ended <- Run(ctx, o) }()
			c := &http.Client{Timeout: time.Second} // as the kubelet
			alive := func() error {
				select {
				case err := <-ended:
					t.Fatal("it ended:", err)
				default:
				}
				r, err := c.Get("http://" + probes.Addr().String() + "/healthz")
				if err != nil {
					return err
				}
				_ = r.Body.Close()
				if r.StatusCode != http.StatusOK {
					return fmt.Errorf("it says %s", r.Status)
				}
				return nil
			}
			eventually(t, "it is alive", alive)
			for range 6 {
				time.Sleep(500 * time.Millisecond)
				must(t, alive())
			}
			there()
			eventually(t, "it leads", func() error {
				must(t, alive())
				return direct.Get(t.Context(), client.ObjectKeyFromObject(lease), lease)
			})
			cancel()
			must(t, <-ended)
		})
	}
}

// lateAPI is an address of the API server, which is there only once there is called. Until then nobody listens,
// or a connection is taken and gets no answer.
func lateAPI(t *testing.T, listens bool) (address string, there func()) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	address = l.Addr().String()
	come := make(chan struct{})
	serve := func(l net.Listener) {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				<-come
				s, err := net.Dial("tcp", strings.TrimPrefix(storetest.Config.Host, "https://"))
				if err != nil {
					return
				}
				defer func() { _ = s.Close() }()
				go func() { _, _ = io.Copy(s, c); _ = s.Close() }()
				_, _ = io.Copy(c, s)
			}()
		}
	}
	if listens {
		t.Cleanup(func() { _ = l.Close() })
		go serve(l)
		return address, func() { close(come) }
	}
	_ = l.Close()
	return address, func() {
		l, err := net.Listen("tcp", address)
		must(t, err)
		t.Cleanup(func() { _ = l.Close() })
		close(come)
		go serve(l)
	}
}

// What the controller knows of its API is what the API server says.
func TestKinds(t *testing.T) {
	d, err := discovery.NewDiscoveryClientForConfig(storetest.Config)
	must(t, err)
	_, all, err := d.ServerGroupsAndResources()
	must(t, err)
	m, err := kinds(nil, nil)
	must(t, err)
	n := 0
	for _, l := range all {
		gv, err := schema.ParseGroupVersion(l.GroupVersion)
		must(t, err)
		for _, r := range l.APIResources {
			if strings.Contains(r.Name, "/") {
				continue
			}
			n++
			got, err := m.RESTMapping(gv.WithKind(r.Kind).GroupKind(), gv.Version)
			if err != nil {
				t.Error(err)
			} else if got.Resource != gv.WithResource(r.Name) || (got.Scope.Name() == meta.RESTScopeNameNamespace) != r.Namespaced {
				t.Errorf("%s is %s here, scope %s, and the server has %+v", r.Kind, got.Resource, got.Scope.Name(), r)
			}
		}
	}
	if n < 13 {
		t.Errorf("the server says only %d kinds", n)
	}
}
