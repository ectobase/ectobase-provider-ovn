// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package controller is ectobase-ovn-controller: the part of the provider that decides. It gives
// VPCs, Subnets, NetworkInterfaces and IPAddresses what they need, answers core for the VMs
// (pkg/fabric, and the hooks of core's networkprovider), tells the hosts what concerns them, and
// gets the state right after a restore.
//
// It reaches three kinds of API servers. The provider's own has all of its state, and the Lease of
// its leader. Central has the Machines, their grants and the cells. Each cell has the grants of its
// VMs, with the host of each. While central or a cell is away, what is known of it stays: nothing
// is taken from a VM for that.
//
// Only the leader works. No write relies on that: each is on the version that was read, or makes an
// object whose name nobody else can have.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/uuid"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	networkingv1alpha1 "github.com/ectobase/ectobase/api/networking/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	"github.com/ectobase/ectobase/pkg/networkprovider"
	"github.com/ectobase/ectobase/pkg/providercell"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/fabric"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The defaults.
const (
	DefaultNamespace = "ectobase-ovn-system"
	// DefaultMTU fits hosts whose network has 1500: Geneve takes 58 bytes, and 78 over IPv6.
	DefaultMTU = 1422
)

// DefaultNAT is how dedicated NAT gives out ports.
var DefaultNAT = nat.Config{StartPorts: nat.DefaultConfig.StartPorts, MaxPorts: nat.DefaultConfig.MaxPorts, Wait: nat.DefaultConfig.Wait}

// LeaderElectionID is the name of the Lease of the leader, in the provider's own API.
const LeaderElectionID = "ectobase-ovn-controller"

// Options configure the controller.
type Options struct {
	// Config reaches the provider's own API, and Central central. Required.
	Config, Central *rest.Config
	// Cells says how the cells are found and reached.
	Cells providercell.Config
	// Plugin is the name of the NetworkPlugin. Default ovn.GroupName.
	Plugin string
	// MTU is that of the VPCs. Default DefaultMTU.
	MTU int32
	// DefaultDNSServers are those of the VPCs that name none. Empty: their VMs learn of none.
	DefaultDNSServers []string
	// CloseTimeout and ContactTimeout are those of fabric.Config.
	CloseTimeout, ContactTimeout time.Duration
	// NAT is how dedicated NAT, and shared NAT from a pool, gives out ports: StartPorts, MaxPorts and Wait. The rest of it is for the hosts.
	NAT nat.Config
	// SharedPool is the AddressPool whose addresses shared NAT uses. Empty: each host uses its own.
	SharedPool string
	// ResyncInterval is that of core's networkprovider.
	ResyncInterval time.Duration
	// ProviderLeaseNamespace is where core looks for the Lease of the provider, in central.
	ProviderLeaseNamespace string
	// Namespace is that of the leader's Lease, in the provider's own API.
	Namespace             string
	DisableLeaderElection bool
	// MetricsBindAddress and HealthProbeBindAddress; "0" turns them off.
	MetricsBindAddress, HealthProbeBindAddress string
	Log                                        *slog.Logger
}

func (o *Options) complete() error {
	if o.Config == nil || o.Central == nil {
		return errors.New("controller: Config and Central are required")
	}
	if err := o.Cells.Check(); err != nil {
		return fmt.Errorf("controller: Cells: %w", err)
	}
	if o.Plugin == "" {
		o.Plugin = ovn.GroupName
	}
	if o.MTU == 0 {
		o.MTU = DefaultMTU
	}
	if o.NAT.StartPorts == 0 {
		o.NAT = DefaultNAT
	}
	for s, def := range map[*string]string{&o.Namespace: DefaultNamespace, &o.MetricsBindAddress: "0", &o.HealthProbeBindAddress: "0"} {
		if *s == "" {
			*s = def
		}
	}
	// client-go lets through 20 requests a second, which a few VMs that start at once use up. Our API server
	// has only this client and the hosts. For central it is as many as for a controller of core.
	o.Config, o.Central = rest.CopyConfig(o.Config), rest.CopyConfig(o.Central)
	if o.Config.QPS == 0 {
		o.Config.QPS = -1
	}
	if o.Central.QPS == 0 {
		o.Central.QPS, o.Central.Burst = 50, 100
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return nil
}

// Scheme has the types of the provider, of core and of Kubernetes.
func Scheme() *runtime.Scheme {
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, computev1alpha1.AddToScheme, networkingv1alpha1.AddToScheme, runtimev1alpha1.AddToScheme,
		ovnv1alpha1.AddToScheme, dataplanev1alpha1.AddToScheme, recordv1alpha1.AddToScheme} {
		utilruntime.Must(add(s))
	}
	return s
}

// leader is what the leader runs.
type leader struct {
	Options
	scheme  *runtime.Scheme
	m       manager.Manager
	network *network
	hosts   *hosts
	cells   *providercell.Cells
	there   *centralCells
	backend *fabric.Backend
	restore *restore
}

// Run runs the controller until ctx is done, or it lost its Lease: then the process has to end.
func Run(ctx context.Context, o Options) error {
	if err := o.complete(); err != nil {
		return err
	}
	ctrl.SetLogger(logr.FromSlogHandler(o.Log.Handler()))
	scheme := Scheme()
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	identity, lease := host+"_"+string(uuid.NewUUID()), client.ObjectKey{Namespace: o.Namespace, Name: LeaderElectionID}
	elect := rest.AddUserAgent(o.Config, "leader-election")
	elect.Timeout = 5 * time.Second // half the time in which it has to renew the Lease, as controller-runtime has it
	leases, err := coordinationv1client.NewForConfig(elect)
	if err != nil {
		return err
	}
	m, err := ctrl.NewManager(o.Config, ctrl.Options{
		Scheme: scheme, MapperProvider: kinds, Metrics: metricsserver.Options{BindAddress: o.MetricsBindAddress}, HealthProbeBindAddress: o.HealthProbeBindAddress,
		LeaderElection: !o.DisableLeaderElection, LeaderElectionReleaseOnCancel: true,
		// Our own, as the network has to know whether it still has it (leads).
		LeaderElectionResourceLockInterface: &resourcelock.LeaseLock{LeaseMeta: metav1.ObjectMeta{Namespace: lease.Namespace, Name: lease.Name}, Client: leases, LockConfig: resourcelock.ResourceLockConfig{Identity: identity}},
		Controller:                          config.Controller{SkipNameValidation: ptr.To(true)}, // tests run more than one
	})
	if err != nil {
		return err
	}
	fromCentral, err := client.New(o.Central, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	l := &leader{Options: o, scheme: scheme, m: m, cells: providercell.New(o.Cells), there: &centralCells{}}
	c, live := m.GetClient(), m.GetAPIReader()
	l.hosts = &hosts{c: c, central: fromCentral, grants: newGrants(), cells: l.cells, log: o.Log}
	l.network = &network{c: c, live: live, central: fromCentral, grants: l.hosts.grants, machines: &machines{}, namespaces: &namespaces{}, plugin: o.Plugin, shared: o.SharedPool, mtu: o.MTU, dns: o.DefaultDNSServers, log: o.Log,
		book: newBook(c, live), tables: &tables{log: o.Log}, ports: o.NAT}
	l.network.book.whose, l.network.book.log = l.network.whose, o.Log
	l.backend, err = fabric.New(fabric.Config{Client: c, Live: live, Groups: l.network.groupsOf, CloseTimeout: o.CloseTimeout, ContactTimeout: o.ContactTimeout, Wait: 2 * time.Second, Log: o.Log.With("component", "backend"),
		CellName: func(uid string) (string, bool) { name := l.hosts.cellName(types.UID(uid)); return name, name != "" },
		Machines: func(ctx context.Context) (map[string]bool, error) { return machineUIDs(ctx, fromCentral) },
		Number:   l.network.hostNumber,
	})
	if err != nil {
		return err
	}
	l.hosts.forget, l.network.backend = l.backend.ForgetHost, l.backend
	if !o.DisableLeaderElection {
		l.network.lease, l.network.identity = lease, identity
	}
	l.network.claims = claims.New(claims.Config{Client: c, Live: live, Used: l.network.claimUsed, Applied: l.backend.Applied, CatchUp: l.hosts.catchUp})
	l.restore = &restore{network: l.network, c: c, live: live, central: fromCentral, backend: l.backend.Restore, plugin: o.Plugin, log: o.Log}
	i := m.GetFieldIndexer()
	if err := errors.Join(index(ctx, i), claims.Index(ctx, i), l.backend.SetupWithManager(ctx, m),
		m.AddHealthzCheck("ping", healthz.Ping), m.AddReadyzCheck("ping", healthz.Ping), m.Add(l)); err != nil {
		return err
	}
	return m.Start(ctx)
}

// Start is the leader's part. After a restore nothing is told to core or to a cell before what
// central says is on record, and to the hosts not before the VMs have their places again.
func (l *leader) Start(ctx context.Context) error {
	placed, served, err := l.restore.run(ctx)
	if err != nil {
		return nil // ctx is done
	}
	if err := errors.Join(l.network.book.load(ctx), l.network.tables.load(ctx, l.network.live)); err != nil {
		return err
	}
	l.network.served.Store(served)
	if err := l.network.controllers(l.m, l.hosts, l.there); err != nil {
		return err
	}
	conn, stop, err := serve(l.backend)
	if err != nil {
		return err
	}
	defer stop()
	var all sync.WaitGroup
	defer all.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	all.Go(func() {
		if !served {
			l.restore.open(ctx, placed)
			l.network.served.Store(ctx.Err() == nil)
		}
		l.network.tables.end(ctx) // a forwarder too reads nothing before it is served
		l.network.book.news.tell([]string{everything})
	})
	g, plugin := l.network.grants, l.Plugin
	all.Go(func() {
		follow(ctx, l.Log, "central", l.scheme, []func() watched{
			func() watched { return grantsOf(g, central, "", plugin) },
			func() watched { return machinesOf(l.network.machines) },
			func() watched { return cellsOf(l.there) },
			func() watched { return namespacesOf(l.network.namespaces) }, // last: only the pools need it
		}, func(context.Context) (*rest.Config, error) { return l.Central, nil })
	})
	all.Go(func() { followCells(ctx, l.Log, l.cells, l.there, l.scheme, g, plugin) })
	all.Go(func() {
		every(ctx, 5*time.Second, func() {
			if _, err := l.network.claims.Collect(ctx); err != nil && ctx.Err() == nil {
				l.Log.Error("giving back addresses and numbers", "error", err)
			}
		})
	})
	all.Go(func() {
		every(ctx, 30*time.Second, func() {
			if err := l.hosts.frontProxy(ctx); err != nil && ctx.Err() == nil {
				l.Log.Error("no user gets in without the CA of central's front proxy", "error", err)
			}
		})
	})
	return networkprovider.Run(ctx, networkprovider.Options{
		Plugin: plugin, Hooks: l.network, Config: l.Central, NetworkRuntime: conn, ResyncInterval: l.ResyncInterval,
		DisableLeaderElection: true, ProviderLeaseNamespace: l.ProviderLeaseNamespace, Cells: l.cells,
	})
}

// every calls f now and then, until ctx is done.
func every(ctx context.Context, d time.Duration, f func()) {
	for {
		f()
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
		}
	}
}

// serve serves the backend to the networkprovider in this process.
func serve(b *fabric.Backend) (*grpc.ClientConn, func(), error) {
	l, s := bufconn.Listen(1<<20), grpc.NewServer()
	b.Register(s)
	go func() { _ = s.Serve(l) }()
	conn, err := grpc.NewClient("passthrough:///backend", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }))
	if err != nil {
		s.Stop()
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close(); s.Stop() }, nil
}
