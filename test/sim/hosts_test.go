// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/eri/fake"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"
	"github.com/ectobase/ectobase/eri/socket"
	"github.com/ectobase/ectobase/eri/subject"
	"github.com/ectobase/ectobase/pkg/sim"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// wire is the network between the hosts: whose port is open where. An interface has to be in one place.
type wire struct {
	w        *world
	mu       sync.Mutex
	hosts    map[string]*host
	targets  map[string]bool // the attachments that were made for a live move
	ill      map[string]bool // the interfaces that do not answer health checks
	needs    map[string]int  // how many connections to one destination an interface has, if it is more than one
	mistakes []string
	asking   sync.WaitGroup
	cells    atomic.Bool // whether a cell that is cut off has no way to us either
}

func newWire(w *world) *wire {
	x := &wire{w: w, hosts: map[string]*host{}, targets: map[string]bool{}, ill: map[string]bool{}, needs: map[string]int{}}
	ctx, cancel := context.WithCancel(context.Background())
	var all sync.WaitGroup
	all.Go(func() { x.power(ctx) })
	all.Go(func() { x.silence(ctx) })
	all.Go(func() { x.traffic(ctx) })
	w.t.Cleanup(func() {
		cancel()
		all.Wait()
		for _, h := range x.hosts {
			h.off()
		}
		x.asking.Wait()
		for _, m := range x.mistakes {
			w.t.Error(m)
		}
	})
	return x
}

func (x *wire) wrong(format string, args ...any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.mistakes = append(x.mistakes, fmt.Sprintf(format, args...))
}

// power ends the agent of a host that lost its power, with its OVN and its taps, and starts it with the host.
func (x *wire) power(ctx context.Context) {
	every(ctx, 50*time.Millisecond, func() {
		for _, h := range x.all() {
			boot, err := h.sim.BootID()
			if err != nil || boot == h.boot() {
				continue
			}
			h.off()
			if boot != "" {
				if h.ports != nil {
					h.ports.On()
				}
				if err := h.start(boot); err != nil {
					x.wrong("the agent of %s does not start: %v", h.name, err)
				}
			}
		}
	})
}

// silence cuts a host off from us while it is silent, as if it had lost its network. Its VMs run on. A cell
// that is cut off from central still has us, as core's simulator has it: only TestCutOff takes that away too.
func (x *wire) silence(ctx context.Context) {
	every(ctx, 100*time.Millisecond, func() {
		all, err := x.w.env.Silences(ctx)
		if err != nil {
			return
		}
		silent := map[string]bool{}
		for _, s := range all {
			if s.Until.IsZero() && s.Name != "" {
				silent[s.Name] = true
			}
		}
		for _, h := range x.all() {
			h.link.set(h.apart.Load() || silent[h.sim.Name()] || x.cells.Load() && silent[h.cell])
		}
	})
}

func every(ctx context.Context, d time.Duration, f func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(d):
			f()
		}
	}
}

func (x *wire) all() []*host {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Collect(maps.Values(x.hosts))
}

// add gives a host of the simulator its agent.
func (x *wire) add(w *world, c *sim.Cell, h *sim.Host) {
	cert, err := h.Config()
	w.ok(err)
	l := &link{conns: map[net.Conn]bool{}}
	scheme := runtime.NewScheme()
	w.ok(errors.Join(dataplanev1alpha1.AddToScheme(scheme), recordv1alpha1.AddToScheme(scheme)))
	cfg := &rest.Config{Host: w.apiURL(), Dial: l.dial, TLSClientConfig: rest.TLSClientConfig{CAData: w.own.PEM,
		CertFile: cert.CertFile, KeyFile: cert.KeyFile, CertData: cert.CertData, KeyData: cert.KeyData}}
	api, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme, Mapper: node.Mapper()})
	w.ok(err)
	name := dataplane.HostName(c.Name(), h.Name())
	log, err := os.OpenFile(filepath.Join(w.dir, "node-"+h.Name()+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	w.ok(err)
	w.t.Cleanup(func() { _ = log.Close() })
	x.mu.Lock()
	defer x.mu.Unlock()
	s := &host{wire: x, name: name, cell: c.Name(), sim: h, link: l, state: filepath.Join(w.dir, "state-"+h.Name())}
	s.rest = cfg
	s.empty()
	s.ways = newWays(s, len(x.hosts)+1)
	s.cfg = node.Config{
		Host: name, TunnelAddress: fmt.Sprintf("192.0.2.%d", len(x.hosts)+1), StateDir: s.state, API: api, Taps: s,
		Connect: func(context.Context) (node.Local, error) { return s, nil },
		Renew:   time.Second, Repair: 10 * time.Second, Patience: 5 * time.Second,
		BootID: func() (string, error) { return s.boot(), nil },
		Log:    logr.FromSlogHandler(slog.NewTextHandler(log, nil)),
		NAT:    natConfig(fewBlocks), Translator: s.ways,
	}
	x.hosts[name] = s
}

// ready says whether each host may get a VM, but for those that are apart.
func (x *wire) ready(ctx context.Context) error {
	for _, h := range x.all() {
		if h.apart.Load() {
			continue
		}
		hs, th := &dataplanev1alpha1.HostState{}, &dataplanev1alpha1.TunnelHost{}
		if err := errors.Join(x.w.ours.Get(ctx, client.ObjectKey{Name: h.name}, hs), x.w.ours.Get(ctx, client.ObjectKey{Name: h.name}, th)); err != nil {
			return err
		}
		if !hs.Status.Ready || len(th.Spec.DroppedFor) > 0 {
			return fmt.Errorf("%s: %+v, dropped for %v", h.name, hs.Status, th.Spec.DroppedFor)
		}
	}
	return nil
}

// connected says whether the port of the VM is open where it runs, and whether each host with a VM in its VPC
// sends to it there, and only there. Those that are apart do not count.
func (x *wire) connected(ctx context.Context, m *computev1alpha1.Machine) error {
	nic := &ovnv1alpha1.NetworkInterface{}
	if err := x.w.central.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: nicOf(m)}, nic); err != nil {
		return err
	}
	says := meta.IsStatusConditionTrue(nic.Status.Conditions, ovnv1alpha1.ConditionNoWayOut)
	gateway := gateway(m.Namespace)
	err := x.w.central.Get(ctx, client.ObjectKeyFromObject(gateway), gateway)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	isolated := err != nil
	lacks, err := x.lacks(ctx, m.Status.Host, string(nic.Status.ID))
	if err != nil {
		return err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	open := ""
	for _, h := range x.hosts {
		if id := h.open[string(nic.Status.ID)]; id != "" && !h.apart.Load() {
			if h.sim.Name() != m.Status.Host {
				return fmt.Errorf("the port of %s is open on %s, and it runs on %s", m.Name, h.name, m.Status.Host)
			}
			open = h.name
		}
	}
	if open == "" {
		return fmt.Errorf("the port of %s is closed", m.Name)
	}
	for _, h := range x.hosts {
		if h.apart.Load() {
			continue
		}
		for _, vpc := range h.sees.VPCs {
			if e, there := vpc.Endpoints[string(nic.Status.ID)]; there && (e.Place == nil || e.Place.Host != open) {
				return fmt.Errorf("%s takes %s to be at %v, and it is on %s", h.name, m.Name, e.Place, open)
			}
		}
		if th, there := h.sees.Hosts[open]; !there || len(th.DroppedFor) > 0 {
			return fmt.Errorf("%s does not talk to %s", h.name, open)
		}
	}
	// Its host has a block for it, or says that it has none, and then the interface says so too. That an isolated one has
	// none is no fault, and nobody says so.
	err = x.hosts[open].ways.getsOutLocked(string(nic.Status.ID))
	if isolated && (err == nil || lacks || says) {
		return fmt.Errorf("%s is isolated. It gets out: %v. The host says that it does not: %v, the interface: %v", m.Name, err == nil, lacks, says)
	}
	// One that needs many ports may lack some, and gets out all the same.
	more := err == nil && lacks == says && x.needs[string(nic.Status.ID)] > 1
	if !isolated && !more && (err != nil) != (lacks && says) {
		return fmt.Errorf("the way out of %s: %w. The host says that there is none: %v, the interface: %v", m.Name, err, lacks, says)
	}
	_, err = x.placeLocked(string(nic.Status.ID), !x.ill[string(nic.Status.ID)])
	return err
}

// placeLocked is the place of an interface in the load balancer of its network, which is the same on all hosts, or -1. It
// is an error if a host does not say of its health what it should.
func (x *wire) placeLocked(name string, healthy bool) (int, error) {
	place := -2
	for _, h := range x.hosts {
		if h.apart.Load() {
			continue
		}
		for _, vpc := range h.sees.VPCs {
			e, there := vpc.Endpoints[name]
			if !there {
				continue
			}
			for _, b := range vpc.Balancers {
				at := slices.IndexFunc(b.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return string(t.Endpoint) == name })
				if place != -2 && at != place {
					return at, fmt.Errorf("a host has %s at the place %d, and %s at %d", name, place, h.name, at)
				}
				if place = at; at >= 0 && (len(b.Targets[at].Healthy) == len(b.ChecksOf(e.Addresses))) != healthy {
					return at, fmt.Errorf("%s takes %s to be %+v, and healthy is %v", h.name, name, b.Targets[at], healthy)
				}
			}
		}
	}
	if place == -2 {
		return place, fmt.Errorf("no host has a load balancer for %s", name)
	}
	return place, nil
}

// link is a host's way to our API server.
type link struct {
	mu    sync.Mutex
	cut   bool
	conns map[net.Conn]bool
}

type conn struct {
	net.Conn
	l *link
}

func (c conn) Close() error {
	c.l.mu.Lock()
	delete(c.l.conns, c)
	c.l.mu.Unlock()
	return c.Conn.Close()
}

func (l *link) dial(ctx context.Context, network, address string) (net.Conn, error) {
	made, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut {
		_ = made.Close()
		return nil, errors.New("the host is cut off")
	}
	c := conn{made, l}
	l.conns[c] = true
	return c, nil
}

func (l *link) set(cut bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cut = cut; cut {
		for c := range l.conns {
			_ = c.(conn).Conn.Close()
		}
		clear(l.conns)
	}
}

// host is the agent of a host, and what outlives the agent but not the host: OVN and the taps.
type host struct {
	wire       *wire
	name, cell string
	sim        *sim.Host
	link       *link
	apart      atomic.Bool // its agent has no way to us, and core does not know: nobody lets go of its VMs
	ways       *ways
	state      string
	cfg        node.Config

	power sync.Mutex // of start and off
	stop  func()     // of the agent

	mu       sync.Mutex
	booted   string
	taps     map[string]bool
	attached map[string]bool // what the computelet attached, and did not detach
	detached map[string]bool // the taps whose attachment the computelet gave back

	ports *porttest.Host // in the tests of dedicated NAT, with api as its way to us
	api   client.Client
	rest  *rest.Config // of the agent: with its certificate, and cut off when it is

	open map[string]string // the attachments whose port is open, by interface. wire.mu
	sees ovnlocal.State    // what the OVN of the host was told last. wire.mu
}

func (h *host) boot() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.booted
}

func (h *host) empty() {
	h.taps, h.attached, h.detached, h.open, h.sees = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]string{}, ovnlocal.State{}
}

func (h *host) start(boot string) error {
	h.mu.Lock()
	h.booted = boot
	h.mu.Unlock()
	return h.run()
}

// run starts the agent, on a host that has power.
func (h *host) run() error {
	h.power.Lock()
	defer h.power.Unlock()
	boot := h.boot()
	if boot == "" || h.stop != nil {
		return nil
	}
	n, err := node.New(h.cfg)
	if err != nil {
		return err
	}
	l, err := socket.Listen("unix://" + filepath.Join(h.sim.PluginDir(), "ovn.sock"))
	if err != nil {
		return err
	}
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		// A new boot is noticed a moment after the simulator began it.
		if now, err := h.sim.BootID(); err != nil || now != boot {
			return nil, status.Error(codes.Unavailable, "the host rebooted")
		}
		if attach, ok := req.(*networkpluginv1alpha1.AttachRequest); ok && attach.GetMode() == corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET {
			h.wire.mu.Lock()
			h.wire.targets[attach.GetAttachmentId()] = true
			h.wire.mu.Unlock()
		}
		detach, _ := req.(*networkpluginv1alpha1.DetachRequest)
		if detach != nil {
			h.mu.Lock()
			h.detached[node.TapName(detach.GetAttachmentId())] = true
			h.mu.Unlock()
		}
		answer, err := next(ctx, req)
		if err != nil {
			return nil, err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if attach, ok := req.(*networkpluginv1alpha1.AttachRequest); ok {
			h.attached[attach.GetAttachmentId()] = true
		} else if detach != nil {
			delete(h.attached, detach.GetAttachmentId())
		}
		return answer, nil
	}))
	n.Register(srv)
	ctx, cancel := context.WithCancel(context.Background())
	var all sync.WaitGroup
	all.Go(func() { n.Run(ctx) })
	all.Go(func() { _ = srv.Serve(l) })
	h.stop = func() { srv.Stop(); cancel(); all.Wait() }
	return nil
}

// kill ends the agent alone.
func (h *host) kill() {
	h.power.Lock()
	defer h.power.Unlock()
	if h.stop != nil {
		h.stop()
		h.stop = nil
	}
}

func (h *host) off() {
	h.kill()
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.booted = ""
	h.empty()
	h.ways.offLocked()
	if h.ports != nil {
		h.ports.Off()
	}
}

func (h *host) Apply(ctx context.Context, want ovnlocal.State) (ovnlocal.Mistakes, error) {
	open := map[string]string{}
	for _, vpc := range want.VPCs {
		for name, e := range vpc.Endpoints {
			if e.Place != nil && want.Taps[e.Place.Attachment] != "" {
				open[name] = e.Place.Attachment
			}
		}
	}
	x := h.wire
	x.mu.Lock()
	h.open = open
	x.mu.Unlock()
	if h.ports != nil { // before the agent says that it is up to date
		if err := h.stepPorts(ctx); err != nil {
			return ovnlocal.Mistakes{}, err
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	h.sees = want
	for name, mine := range open {
		addresses := h.addressesLocked(name)
		for _, other := range x.hosts {
			if other == h {
				continue
			}
			if theirs := other.open[name]; theirs != "" {
				x.asking.Go(func() { x.contested(name, h, other, mine, theirs) })
			}
			for name2, theirs := range other.open {
				if name2 != name && slices.ContainsFunc(other.addressesLocked(name2), func(a string) bool { return slices.Contains(addresses, a) }) {
					x.asking.Go(func() { x.shared(h, other, name, name2, mine, theirs) })
				}
			}
		}
	}
	return ovnlocal.Mistakes{}, nil
}

// addressesLocked are those of an interface whose port is open here, with their VPC.
func (h *host) addressesLocked(name string) (all []string) {
	for id, vpc := range h.sees.VPCs {
		for _, a := range vpc.Endpoints[name].Addresses {
			all = append(all, string(id)+" "+a)
		}
	}
	return all
}

// Health is what the checks of OVN find: a VM whose port is open passes them all, but for one that is ill.
func (h *host) Health(context.Context) ([]dataplanev1alpha1.Checked, error) {
	x := h.wire
	x.mu.Lock()
	defer x.mu.Unlock()
	all := map[string]*dataplanev1alpha1.Checked{}
	for _, vpc := range h.sees.VPCs {
		for _, b := range vpc.Balancers {
			for _, t := range b.Targets {
				name := string(t.Endpoint)
				e := vpc.Endpoints[name]
				if e.Place == nil || h.open[name] != e.Place.Attachment {
					continue
				}
				c := all[name]
				if c == nil {
					c = &dataplanev1alpha1.Checked{Endpoint: t.Endpoint, Attachment: e.Place.Attachment}
					all[name] = c
				}
				for _, k := range b.ChecksOf(e.Addresses) {
					if !x.ill[name] && !slices.Contains(c.Healthy, k) {
						c.Healthy = append(c.Healthy, k)
					}
				}
			}
		}
	}
	var out []dataplanev1alpha1.Checked
	for _, name := range slices.Sorted(maps.Keys(all)) {
		slices.SortFunc(all[name].Healthy, func(a, b dataplanev1alpha1.Check) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		out = append(out, *all[name])
	}
	return out, nil
}

// contested looks into an interface that is open on two hosts: one of them has to be dropped. It is on
// record before the other one opens, and it stays until the host closed everything.
//
// Only a live move is different. The guest on the old host has ended by then, so one write names the new
// host and orders the old one to close, and that may take the old one a moment longer.
func (x *wire) contested(name string, a, b *host, mine, theirs string) {
	for end := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		ha, hb, ep := &dataplanev1alpha1.TunnelHost{}, &dataplanev1alpha1.TunnelHost{}, &dataplanev1alpha1.Endpoint{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := errors.Join(x.w.ours.Get(ctx, client.ObjectKey{Name: a.name}, ha), x.w.ours.Get(ctx, client.ObjectKey{Name: b.name}, hb),
			client.IgnoreNotFound(x.w.ours.Get(ctx, client.ObjectKey{Name: name}, ep)))
		cancel()
		if apierrors.IsNotFound(err) {
			return // after a restore, one of the two does not take part yet
		}
		late := time.Now().After(end)
		if err != nil {
			if late {
				return
			}
			continue // our API server is away
		}
		if len(ha.Spec.DroppedFor)+len(hb.Spec.DroppedFor) > 0 {
			return
		}
		x.mu.Lock()
		both := a.open[name] == mine && b.open[name] == theirs
		live := ep.Spec.Place != nil && x.targets[ep.Spec.Place.Attachment]
		x.mu.Unlock()
		if both && live && !late {
			continue
		}
		if both {
			x.wrong("the interface %s is open on two hosts, and neither is dropped: %s on %s, and %s on %s", name, mine, a.name, theirs, b.name)
		}
		return
	}
}

// shared looks into two interfaces that have the same address, and are open on two hosts: as in contested,
// one of the hosts has to be dropped, or it does not take part at all.
func (x *wire) shared(a, b *host, name, name2, mine, theirs string) {
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		apart := false
		var errs []error
		for _, h := range []*host{a, b} {
			th := &dataplanev1alpha1.TunnelHost{}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := x.w.ours.Get(ctx, client.ObjectKey{Name: h.name}, th)
			cancel()
			errs = append(errs, client.IgnoreNotFound(err))
			apart = apart || apierrors.IsNotFound(err) || len(th.Spec.DroppedFor) > 0
		}
		if apart {
			return
		}
		if errors.Join(errs...) != nil {
			continue // our API server is away
		}
		x.mu.Lock()
		both := a.open[name] == mine && b.open[name2] == theirs
		x.mu.Unlock()
		if both {
			x.wrong("two interfaces with the same address are open, and neither host is dropped: %s on %s, and %s on %s", mine, a.name, theirs, b.name)
		}
		return
	}
}

func (h *host) Answers(context.Context) error             { return nil }
func (h *host) Filled(context.Context) error              { return nil }
func (h *host) Settled(context.Context) error             { return nil }
func (h *host) Unlimited(context.Context) (string, error) { return "", nil }

func (h *host) Close(_ context.Context, attachment, _ string) error {
	h.wire.mu.Lock()
	defer h.wire.mu.Unlock()
	maps.DeleteFunc(h.open, func(_, id string) bool { return id == attachment })
	return nil
}

func (h *host) Ensure(name string, _ int32) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.taps[name] = true
	return nil
}

// Delete: the computelet may give an interface back that its VM still has, as core does not unplug one from a
// VM that runs. By itself the agent must not take one away.
func (h *host) Delete(name string) error {
	used, err := h.InUse(name)
	h.mu.Lock()
	ordered := h.detached[name]
	h.mu.Unlock()
	if err == nil && used && !ordered {
		h.wire.wrong("%s deletes the tap %s, which a VM has and nobody gave back", h.name, name)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.taps, name)
	return nil
}

func (h *host) List() ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Collect(maps.Keys(h.taps)), nil
}

func (h *host) InUse(name string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	has, err := h.sim.Devices(ctx)
	return slices.ContainsFunc(has, func(id string) bool { return node.TapName(id) == name }), err
}

// holdings are what the provider keeps because of Machines, at both of its halves.
func (x *wire) holdings(ctx context.Context, _ *sim.Env) ([]sim.Holdings, error) {
	backend := sim.Holdings{Part: "the OVN provider's backend"}
	records, hosts, tunnels := &recordv1alpha1.InterfaceRecordList{}, &dataplanev1alpha1.HostStateList{}, &dataplanev1alpha1.TunnelHostList{}
	for _, l := range []client.ObjectList{records, hosts, tunnels} {
		// Our API server may be starting again.
		if err := within(ctx, 30*time.Second, "what our backend has", func(ctx context.Context) error { return x.w.ours.List(ctx, l) }); err != nil {
			return nil, err
		}
	}
	// A run that ends is off the network once its host closed the port, or is dropped. The record says so a
	// moment later.
	away := func(r recordv1alpha1.Run) bool {
		return r.State == recordv1alpha1.RunClosing &&
			(slices.ContainsFunc(hosts.Items, func(hs dataplanev1alpha1.HostState) bool {
				return hs.Name == r.Host && slices.Contains(hs.Status.Closed, r.Attachment)
			}) || slices.ContainsFunc(tunnels.Items, func(th dataplanev1alpha1.TunnelHost) bool {
				return th.Name == r.Host && slices.Contains(th.Spec.DroppedFor, r.Attachment)
			}))
	}
	for _, r := range records.Items {
		for _, run := range r.Spec.Runs {
			if !away(run) {
				backend.Attachments = append(backend.Attachments, run.Attachment)
			}
		}
		if r.Spec.Subject == nil {
			continue
		}
		st := &subject.SubjectState{}
		if err := json.Unmarshal(r.Spec.Subject.Raw, st); err != nil {
			return nil, err
		}
		for _, d := range []*subject.DelegationState{st.Delegation, st.Prepared} {
			if d != nil && !d.Ended {
				backend.Delegations = append(backend.Delegations, fmt.Sprintf("%s/%s for cell %s up to epoch %d", r.Spec.MachineID, r.Spec.Interface, d.CellUID, d.UpToEpoch))
			}
		}
	}
	for _, th := range tunnels.Items {
		for _, id := range th.Spec.DroppedFor {
			if !isNew(hosts.Items, id) {
				backend.Blocks = append(backend.Blocks, fmt.Sprintf("host %s for %s%s", th.Name, id, fake.BlockOfFence))
			}
		}
	}
	backend.Blocked = x.w.dropped.count()
	all := []sim.Holdings{backend}
	for _, h := range x.all() {
		h.mu.Lock()
		half := sim.Holdings{Part: "the OVN plugin of " + h.sim.Name(), Attachments: slices.Sorted(maps.Keys(h.attached))}
		for tap := range h.taps {
			if !slices.ContainsFunc(half.Attachments, func(id string) bool { return node.TapName(id) == tap }) {
				half.Attachments = append(half.Attachments, "the tap "+tap)
			}
		}
		h.mu.Unlock()
		all = append(all, half)
	}
	return all, nil
}

// isNew: a new host begins as dropped, for the UID of its HostState. That is no block.
func isNew(hosts []dataplanev1alpha1.HostState, id string) bool {
	return slices.ContainsFunc(hosts, func(hs dataplanev1alpha1.HostState) bool { return string(hs.UID) == id })
}

// nothing says what is left of the VMs once all of them are gone. Core does not see it.
func (x *wire) nothing(ctx context.Context) error {
	var left []string
	balancers := &dataplanev1alpha1.BalancerStateList{}
	hosts, records, endpoints, vpcs, claims := &dataplanev1alpha1.HostStateList{}, &recordv1alpha1.InterfaceRecordList{}, &dataplanev1alpha1.EndpointList{}, &dataplanev1alpha1.VPCStateList{}, &recordv1alpha1.ClaimList{}
	for _, l := range []client.ObjectList{records, endpoints, vpcs, claims, balancers} {
		if err := x.w.ours.List(ctx, l); err != nil {
			return err
		}
		if l == client.ObjectList(claims) { // each host and forwarder keeps its number
			claims.Items = slices.DeleteFunc(claims.Items, func(c recordv1alpha1.Claim) bool { return c.Spec.Scope == record.ScopePorts })
		}
		if n := meta.LenList(l); n > 0 && l != client.ObjectList(records) {
			left = append(left, fmt.Sprintf("%d of %T", n, l))
		}
	}
	// A record stays for a while, so that nobody takes an old epoch for a new one.
	for _, r := range records.Items {
		if len(r.Spec.Runs) > 0 {
			left = append(left, fmt.Sprintf("%s has %v", r.Name, r.Spec.Runs))
		}
	}
	if err := x.w.ours.List(ctx, hosts); err != nil {
		return err
	}
	for _, hs := range hosts.Items {
		if len(hs.Spec.Close)+len(hs.Spec.VPCs)+len(hs.Status.Closed) > 0 {
			left = append(left, fmt.Sprintf("%s: %+v, %+v", hs.Name, hs.Spec, hs.Status))
		}
	}
	left = append(left, x.unused(hosts.Items)...)
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, h := range x.hosts {
		if len(h.open) > 0 {
			left = append(left, fmt.Sprintf("open ports on %s: %v", h.name, h.open))
		}
	}
	if len(left) > 0 {
		return errors.New(strings.Join(left, "; "))
	}
	return nil
}

// dropped counts how often a host was dropped for an attachment.
type dropped struct {
	mu   sync.Mutex
	made int
	now  map[string][]string
}

func (d *dropped) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.made
}

func follow(w *world) *dropped {
	d := &dropped{now: map[string][]string{}}
	note := func(ctx context.Context, th *dataplanev1alpha1.TunnelHost) {
		hosts := &dataplanev1alpha1.HostStateList{}
		_ = within(ctx, time.Minute, "", func(ctx context.Context) error { return w.ours.List(ctx, hosts) })
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, id := range th.Spec.DroppedFor {
			if !slices.Contains(d.now[th.Name], id) && !isNew(hosts.Items, id) {
				d.made++
			}
		}
		d.now[th.Name] = th.Spec.DroppedFor
	}
	ctx, cancel := context.WithCancel(context.Background())
	var all sync.WaitGroup
	all.Go(func() {
		every(ctx, 200*time.Millisecond, func() {
			l := &dataplanev1alpha1.TunnelHostList{}
			if err := w.ours.List(ctx, l); err != nil {
				return
			}
			for i := range l.Items {
				note(ctx, &l.Items[i])
			}
			events, err := w.ours.Watch(ctx, &dataplanev1alpha1.TunnelHostList{}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: l.ResourceVersion}})
			if err != nil {
				return
			}
			defer events.Stop()
			for e := range events.ResultChan() {
				if th, ok := e.Object.(*dataplanev1alpha1.TunnelHost); ok {
					note(ctx, th)
				}
			}
		})
	})
	w.t.Cleanup(func() { cancel(); all.Wait() })
	return d
}
