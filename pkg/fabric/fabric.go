// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package fabric is the backend of the OVN provider (ERI NetworkRuntime): who has a network
// interface, on which host, and when an earlier one is off the network. The rules are those of
// models/tla/CutOff.tla, and the names of its actions are in the comments.
//
// What is true is in the store alone:
//   - an InterfaceRecord has the epochs of a Machine's interface (eri/subject), and its runs;
//   - an Endpoint is a network interface, with one holder and one place;
//   - a TunnelHost says which runs its host is dropped for by all others.
//
// A run is out of the way (away) once its host said that it closed the port, or once a drop of
// the host for it is on record. Both stay true: a port that was closed is never opened again,
// and a drop is taken back only once the port is closed. So an answer can rely on what a cache
// has, and it does not matter which leader, or which step after a crash, goes on. Every write
// is on the version that was read, so nobody writes over what they do not know: there is no
// token of a leader, and no lock for each host.
//
// An interface that passes to another Machine is decided at the Endpoint, whose epochs say
// nothing about each other: one write there changes the holder, once every run of the holder
// before is away.
package fabric

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"google.golang.org/grpc"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/ectobase/ectobase/eri/capability"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	networkruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkruntime/v1alpha1"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/identity"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// The indexes that Client has to have (Index).
const (
	// byHost finds the InterfaceRecords with a run on a TunnelHost.
	byHost = "runs.host"
	// byHolder finds the Endpoints of a holder.
	byHolder = "holder"
)

func hostsOf(o client.Object) []string {
	var hosts []string
	for _, r := range o.(*recordv1alpha1.InterfaceRecord).Spec.Runs {
		hosts = append(hosts, r.Host)
	}
	return hosts
}

func holderOf(o client.Object) []string {
	return []string{o.(*dataplanev1alpha1.Endpoint).Spec.Holder}
}

// Index adds the indexes that Config.Client needs.
func Index(ctx context.Context, x client.FieldIndexer) error {
	return errors.Join(
		x.IndexField(ctx, &recordv1alpha1.InterfaceRecord{}, byHost, hostsOf),
		x.IndexField(ctx, &dataplanev1alpha1.Endpoint{}, byHolder, holderOf))
}

// Config configures a Backend.
type Config struct {
	// Client writes, and reads from a cache with the indexes of Index.
	Client client.Client
	// Live reads from the store: what a write is based on.
	Live client.Reader
	// CellName is the name of the cell with a UID. TunnelHosts have it in their name.
	CellName func(uid string) (string, bool)
	// Machines returns the UIDs of every Machine that exists, read live. The record of one
	// that is gone, and that holds nothing, is deleted every GCInterval (5 min). As it is gone
	// then, central is asked before a delegation that is new to a record is accepted, and
	// before a cell is told NOT_DELEGATED. Without it no record is deleted.
	Machines   func(ctx context.Context) (map[string]bool, error)
	GCInterval time.Duration
	// Groups are the security groups that a network interface has now, for its new Endpoint. Without it
	// there are none.
	Groups func(ctx context.Context, network ovncontext.Context) ([]string, error)
	// Number is the number of a host's port in the switch public (TunnelHost.spec.number). It is the same each time while the host has
	// its HostState or its TunnelHost. Without it a host has none.
	Number func(ctx context.Context, hs *dataplanev1alpha1.HostState) (int32, error)
	// CloseTimeout is how long a host has to close the port of a run that was fenced. Then it
	// is dropped. Default 30 s.
	CloseTimeout time.Duration
	// ContactTimeout is after how long without a sign of life a host is not waited for.
	// Default 10 s.
	ContactTimeout time.Duration
	// Wait is how long a call waits for the word of a host, before it says Unavailable and is
	// made again. A host needs some milliseconds. 0: it does not wait.
	Wait time.Duration
	// Leading, when set, says whether this process may still act as the leader.
	Leading func() error
	Clock   clock.Clock
	Log     *slog.Logger
}

// Backend is the NetworkRuntime server.
type Backend struct {
	networkruntimev1alpha1.UnimplementedNetworkRuntimeServer
	identity identity.Server
	cfg      Config

	// addresses is held from the look whether somebody has a tunnel address until it is written: hosts and forwarders get theirs from
	// two controllers.
	addresses sync.Mutex

	// mu guards what follows. A new leader begins without it: it gives every host the whole
	// of both limits again.
	mu sync.Mutex
	// assessed are the hosts of the last AssessHosts for each cell, by its cell_uid: the UID
	// of each by its name. One cell's never stand for another's.
	assessed map[string]map[string]string
	// signs are the last signs of life, by TunnelHost.
	signs map[string]sign
	// closing is since when a run has to be closed, by TunnelHost and attachment.
	closing map[string]map[string]time.Time
	// asking counts the calls on a record that wait for central's word on its Machine.
	asking map[string]int
	// unreadable are the InterfaceRecords that cannot be decoded: what they fence is unknown.
	unreadable map[string]bool
}

// New returns a backend. Its calls work at once; what is late or was left half done is seen to
// by the controllers of SetupWithManager.
func New(cfg Config) (*Backend, error) {
	if cfg.Client == nil || cfg.Live == nil || cfg.CellName == nil {
		return nil, errors.New("fabric: Client, Live and CellName are required")
	}
	for d, def := range map[*time.Duration]time.Duration{&cfg.CloseTimeout: 30 * time.Second, &cfg.ContactTimeout: 10 * time.Second, &cfg.GCInterval: 5 * time.Minute} {
		if *d <= 0 {
			*d = def
		}
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.RealClock{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Backend{
		cfg:        cfg,
		assessed:   map[string]map[string]string{},
		signs:      map[string]sign{},
		closing:    map[string]map[string]time.Time{},
		asking:     map[string]int{},
		unreadable: map[string]bool{},
		identity: identity.Server{
			Services:     []string{networkruntimev1alpha1.NetworkRuntime_ServiceDesc.ServiceName},
			Capabilities: map[string]string{capability.SubjectFencing: "true", capability.Delegation: "true"},
		},
	}, nil
}

// Register installs the backend and its Identity on s.
func (b *Backend) Register(s *grpc.Server) {
	identityv1alpha1.RegisterIdentityServer(s, &b.identity)
	networkruntimev1alpha1.RegisterNetworkRuntimeServer(s, b)
}

// SetupWithManager adds the indexes and the controllers. One worker does all hosts, so that two
// of them do not get the same address at once.
func (b *Backend) SetupWithManager(ctx context.Context, m manager.Manager) error {
	if err := Index(ctx, m.GetFieldIndexer()); err != nil {
		return err
	}
	requests := func(names []string) []reconcile.Request {
		var rs []reconcile.Request
		for _, n := range names {
			rs = append(rs, reconcile.Request{NamespacedName: client.ObjectKey{Name: n}})
		}
		return rs
	}
	hosts := ctrl.NewControllerManagedBy(m).Named("fabric-hosts").For(&dataplanev1alpha1.HostState{}).
		Watches(&dataplanev1alpha1.TunnelHost{}, &handler.EnqueueRequestForObject{}).
		Watches(&recordv1alpha1.InterfaceRecord{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request { return requests(hostsOf(o)) })).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(reconcile.Func(func(ctx context.Context, r reconcile.Request) (reconcile.Result, error) {
			after, err := b.ReconcileHost(ctx, r.Name)
			return reconcile.Result{RequeueAfter: after}, err
		}))
	interfaces := ctrl.NewControllerManagedBy(m).Named("fabric-interfaces").For(&recordv1alpha1.InterfaceRecord{}).
		Watches(&dataplanev1alpha1.Endpoint{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request { return requests(holderOf(o)) })).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4}).
		Complete(reconcile.Func(func(ctx context.Context, r reconcile.Request) (reconcile.Result, error) {
			return reconcile.Result{}, b.ReconcileInterface(ctx, r.Name)
		}))
	return errors.Join(hosts, interfaces, m.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-b.cfg.Clock.After(b.cfg.GCInterval):
				if err := b.Collect(ctx); err != nil {
					b.cfg.Log.Error("deleting the records of Machines that are gone", "error", err)
				}
			}
		}
	})))
}

// leading says whether the process may still act as the leader.
func (b *Backend) leading() error {
	if b.cfg.Leading == nil {
		return nil
	}
	if err := b.cfg.Leading(); err != nil {
		return fmt.Errorf("not the leader: %w", err)
	}
	return nil
}
