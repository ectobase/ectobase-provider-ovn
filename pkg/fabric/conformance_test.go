// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ectobase/ectobase/eri/conformance"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkruntime/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// TestNetworkRuntimeConformance runs core's suite against the backend as the controller runs
// it: with a cache, its controllers, the real clock, and a restart that is another process. The
// binding of this provider is empty.
func TestNetworkRuntimeConformance(t *testing.T) {
	c := store(t)
	must(t, c.Create(t.Context(), &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: "first", Served: true}}))
	stop := func() {}
	conn := &hosted{t: t, c: c, known: map[string]bool{}}
	go conn.agents(t.Context())
	start := func() {
		stop()
		ctx, cancel := context.WithCancel(context.Background())
		conn.ClientConnInterface = serveBackend(t, ctx, c)
		stop = cancel
	}
	start()
	t.Cleanup(func() { stop() })
	conformance.NetworkRuntime(t, conformance.NetworkRuntimeFixture{
		Dial: func(*testing.T) grpc.ClientConnInterface { return conn },
		NewContext: func(t *testing.T, s *corev1alpha1.NetworkSubject) []byte {
			sum := sha256.Sum256([]byte(s.GetMachineId() + "/" + s.GetInterface()))
			b, err := ovncontext.Context{
				Namespace: "default",
				VPC:       ovncontext.Numbered{UID: "vpc", Number: 1000000, Name: "main"},
				Subnet:    ovncontext.Subnet{Numbered: ovncontext.Numbered{UID: "subnet", Number: 1000001, Name: "web"}, IPv4: "10.0.0.0/16"},
				Interface: ovncontext.Numbered{UID: types.UID(fmt.Sprintf("%x", sum[:8])), Number: 2 + int32(sum[9]), Name: "n"},
				Addresses: []ovncontext.Address{{Name: "n", Address: fmt.Sprintf("10.0.%d.%d", sum[10], sum[11])}},
			}.Encode()
			must(t, err)
			return b
		},
		Restart:     func(*testing.T) { start() },
		CallTimeout: 30 * time.Second,
	})
}

// serveBackend is one process of the controller, until ctx is done.
func serveBackend(t *testing.T, ctx context.Context, live client.Client) grpc.ClientConnInterface {
	t.Helper()
	unique := true
	m, err := ctrl.NewManager(storetest.Config, ctrl.Options{Scheme: storetest.Scheme, Metrics: metricsserver.Options{BindAddress: "0"}, Controller: config.Controller{SkipNameValidation: &unique}})
	must(t, err)
	b, err := New(Config{Client: m.GetClient(), Live: live, Wait: 5 * time.Second, CellName: func(uid string) (string, bool) { return cellName(uid), true }})
	must(t, err)
	must(t, b.SetupWithManager(ctx, m))
	go func() { _ = m.Start(ctx) }()
	if !m.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("no cache")
	}
	srv := grpc.NewServer()
	b.Register(srv)
	dir, err := os.MkdirTemp("/tmp", "eri") // the path of a unix socket is short
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint := "unix://" + filepath.Join(dir, "s")
	lis, err := socket.Listen(endpoint)
	must(t, err)
	go func() { _ = srv.Serve(lis) }()
	context.AfterFunc(ctx, srv.Stop)
	conn, err := socket.Dial(endpoint)
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func cellName(uid string) string { return fmt.Sprintf("c%x", sha256.Sum256([]byte(uid)))[:20] }

// hosted is the connection to the backend. The suite makes hosts up as it goes, so each that a
// cell asks about gets a HostState and an agent, before the backend hears of it.
type hosted struct {
	grpc.ClientConnInterface
	t     *testing.T
	c     client.Client
	mu    sync.Mutex
	known map[string]bool
}

func (h *hosted) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	if req, ok := args.(*networkruntimev1alpha1.AssessHostsRequest); ok && req.GetCellUid() != "" {
		for _, host := range req.GetHosts() {
			h.join(dataplane.HostName(cellName(req.GetCellUid()), host.GetHost().GetName()))
		}
	}
	return h.ClientConnInterface.Invoke(ctx, method, args, reply, opts...)
}

// join makes a host, and waits until it takes part.
func (h *hosted) join(name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.known[name] {
		return
	}
	h.known[name] = true
	must(h.t, h.c.Create(h.t.Context(), &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: name}}))
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		th := &dataplanev1alpha1.TunnelHost{}
		if h.c.Get(h.t.Context(), client.ObjectKey{Name: name}, th) == nil && len(th.Spec.DroppedFor) == 0 {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("host %s does not take part: %+v", name, th.Spec)
		}
	}
}

// agents is the agent of every host. It writes at once when there is something to close, and
// else as a sign of life.
func (h *hosted) agents(ctx context.Context) {
	addresses := map[string]string{}
	for ; ctx.Err() == nil; time.Sleep(20 * time.Millisecond) {
		states, hosts := &dataplanev1alpha1.HostStateList{}, &dataplanev1alpha1.TunnelHostList{}
		if h.c.List(ctx, states) != nil || h.c.List(ctx, hosts) != nil {
			continue
		}
		in := map[string]bool{}
		for _, th := range hosts.Items {
			in[th.Name] = len(th.Spec.DroppedFor) == 0
		}
		for _, hs := range states.Items {
			if in[hs.Name] && slices.Equal(hs.Spec.Close, hs.Status.Closed) && time.Since(hs.Status.RenewTime.Time) < 2*time.Second {
				continue
			}
			if addresses[hs.Name] == "" {
				addresses[hs.Name] = fmt.Sprintf("10.9.%d.%d", len(addresses)/250, 1+len(addresses)%250)
			}
			hs.Status = dataplanev1alpha1.HostStateStatus{RenewTime: metav1.NowMicro(), TunnelAddress: addresses[hs.Name], Closed: hs.Spec.Close, Ready: true,
				Applied: &dataplanev1alpha1.Version{History: "first", ResourceVersion: hosts.ResourceVersion}}
			_ = h.c.Status().Update(ctx, &hs)
		}
	}
}
