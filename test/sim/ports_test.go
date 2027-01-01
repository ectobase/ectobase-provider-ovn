// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
)

// portsWait is how long nobody else gets ports that were closed in this test, instead of 10 minutes, and late is how late an answer may come.
const portsWait, late = 12 * time.Second, 10 * time.Second

// edge has what dedicated NAT needs beside the simulator: forwarders with certificates of their own CA, and an outside that answers.
type edge struct {
	w          *world
	net        *porttest.Net
	hosts      map[*host]*porttest.Host // what each has in its kernel and its OVN
	shares     map[*host]*shares        // and for public load balancers
	forwarders map[string]*forwarder
}

type forwarder struct {
	*porttest.Forwarder
	cut atomic.Bool
}

func (w *world) withEdge(names ...string) *edge {
	w.t.Helper()
	e := &edge{w: w, net: porttest.New(late), hosts: map[*host]*porttest.Host{}, shares: map[*host]*shares{}, forwarders: map[string]*forwarder{}}
	ctx, cancel := context.WithCancel(context.Background())
	var all sync.WaitGroup
	w.t.Cleanup(func() {
		cancel()
		all.Wait()
		for _, wrong := range e.net.Wrong() {
			w.t.Error(wrong)
		}
	})
	for _, h := range w.wire.all() {
		e.hosts[h] = e.net.Host(h.name, h.cfg.TunnelAddress)
		x := &shares{h: h}
		e.shares[h] = x
		all.Go(func() { every(ctx, 50*time.Millisecond, func() { x.step(ctx, w.ours) }) })
	}
	for i, name := range names {
		address := fmt.Sprintf("192.0.2.%d", 200+i)
		w.ok(w.central.Create(w.t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: ovnv1alpha1.ForwarderSpec{Address: address}}))
		cert := w.edge.Issue(w.t, "forwarder:"+name)
		api, err := client.New(&rest.Config{Host: w.apiURL(), QPS: -1, TLSClientConfig: rest.TLSClientConfig{CAData: w.own.PEM, CertData: cert.Cert, KeyData: cert.Key}}, client.Options{Scheme: controller.Scheme(), Mapper: node.Mapper()})
		w.ok(err)
		f := &forwarder{Forwarder: e.net.Forwarder(name, address)}
		e.forwarders[name] = f
		all.Go(func() {
			every(ctx, 50*time.Millisecond, func() {
				if !f.cut.Load() {
					_ = f.Step(ctx, api)
				}
			})
		})
	}
	all.Go(func() { every(ctx, 50*time.Millisecond, func() { e.look(); e.net.Talk(time.Now()) }) })
	return e
}

// look takes over what the hosts have now.
func (e *edge) look() {
	for h, n := range e.hosts {
		h.wire.mu.Lock()
		number, known, pieces := h.publicLocked()
		here := map[types.UID]bool{}
		for name := range h.open {
			here[types.UID(name)] = true
		}
		held, lists := e.shares[h].now()
		if number == 0 && len(held) > 0 { // so far the agent has a port for forwarders only if a VPC here has a NATGateway with addresses of its own
			number = h.sees.Hosts[h.name].Number
		}
		h.wire.mu.Unlock()
		n.Has(number, known, append(pieces, held...))
		n.Balances(lists, here)
	}
}

// publicLocked is what a host has of dedicated NAT: its number, the forwarders, and the pieces that a VM sends by or has connections of.
func (h *host) publicLocked() (number int32, known map[string]int32, pieces []dataplanev1alpha1.HostPiece) {
	known, number = map[string]int32{}, h.sees.Public.Host.Number
	for _, th := range h.sees.Hosts {
		if th.ForwarderNumber != 0 && len(th.DroppedFor) == 0 {
			known[th.Address] = th.ForwarderNumber
		}
	}
	who, in := map[nat.Block]string{}, map[nat.Block]bool{}
	for uid, vpc := range h.sees.VPCs {
		for name, e := range vpc.Endpoints {
			for _, a := range e.Addresses {
				for _, m := range h.ways.rulesLocked(uid, netip.MustParseAddr(a)) {
					if h.open[name] != "" && m.Public {
						who[m.Block], in[m.Block] = name, m.In
					}
				}
			}
		}
	}
	for b, t := range h.ways.open {
		if t.public {
			who[b] = t.who
		}
	}
	for b, name := range who {
		state := dataplanev1alpha1.PieceResting
		if in[b] {
			state = dataplanev1alpha1.PieceOpen
		}
		pieces = append(pieces, dataplanev1alpha1.HostPiece{Address: b.Address.String(), First: int32(b.First), Ports: int32(b.Size()), Endpoint: types.UID(name), State: state}) //nolint:gosec // few
	}
	return number, known, pieces
}

// pieces are those that the agent of a host has on record as open.
func (h *host) pieces(t *testing.T) []dataplanev1alpha1.HostPiece {
	t.Helper()
	var r struct {
		Ports struct{ Open []dataplanev1alpha1.HostPiece }
	}
	b, err := os.ReadFile(filepath.Join(h.state, "node.json"))
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if err != nil {
		t.Fatal(err)
	}
	return r.Ports.Open
}

// open gives the VPC of a namespace its way out by so many addresses of IPv4, and one of IPv6.
func (e *edge) open(ctx context.Context, namespace string, addresses int) (*ovnv1alpha1.NATGateway, error) {
	g := gateway(namespace)
	g.Spec.Type = ovnv1alpha1.NATGatewayDedicated
	for i := range addresses + 1 {
		a := &ovnv1alpha1.IPAddress{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fmt.Sprintf("out-%d", i)},
			Spec: ovnv1alpha1.IPAddressSpec{PoolRef: ovnv1alpha1.LocalReference{Name: "internet"}, Family: ovnv1alpha1.IPv4}}
		if i == addresses {
			a.Spec.Family = ovnv1alpha1.IPv6
		}
		if err := within(ctx, time.Minute, "reserving a public address", func(ctx context.Context) error { return client.IgnoreAlreadyExists(e.w.central.Create(ctx, a)) }); err != nil {
			return nil, err
		}
		g.Spec.Addresses = append(g.Spec.Addresses, a.Name)
	}
	return g, within(ctx, time.Minute, "making the NATGateway", func(ctx context.Context) error { return client.IgnoreAlreadyExists(e.w.central.Create(ctx, g)) })
}

// pool is where all public addresses come from.
func (w *world) pool() *ovnv1alpha1.AddressPool {
	w.t.Helper()
	p := &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"198.51.100.0/24", "2001:db8:f::/120"}, Namespaces: &metav1.LabelSelector{}}}
	w.ok(w.central.Create(w.t.Context(), p))
	return p
}

// out waits until these VMs get out by the hosts where they run, and nothing on record contradicts itself.
func (e *edge) out(f *fleet, names ...string) {
	e.w.t.Helper()
	e.w.until(fmt.Sprintf("%v get out", names), func(ctx context.Context) error {
		for _, name := range names {
			m := f.machines[name]
			if err := e.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
				return err
			}
			nic := &ovnv1alpha1.NetworkInterface{}
			if err := e.w.central.Get(ctx, client.ObjectKey{Namespace: m.Namespace, Name: nicOf(m)}, nic); err != nil {
				return err
			}
			hosts := e.w.wire.all()
			at := slices.IndexFunc(hosts, func(h *host) bool { return h.sim.Name() == m.Status.Host })
			if at < 0 {
				return fmt.Errorf("%s runs nowhere", name)
			}
			e.look()
			e.w.wire.mu.Lock()
			to := len(hosts[at].ways.to)
			e.w.wire.mu.Unlock()
			if to == 0 {
				return fmt.Errorf("%s has no route to a forwarder", m.Status.Host)
			}
			for _, v4 := range []bool{true, false} {
				if n := e.hosts[hosts[at]]; !e.net.Passes(n, nic.Status.ID, v4) {
					return fmt.Errorf("%s does not get out by %s, with IPv4 %v, which has %+v", name, m.Status.Host, v4, n.Held())
				}
			}
		}
		return porttest.Check(ctx, e.w.ours)
	})
}

func (e *edge) records(ctx context.Context) (all []recordv1alpha1.AddressPortsSpec, err error) {
	l := &recordv1alpha1.AddressPortsList{}
	err = e.w.ours.List(ctx, l)
	for _, o := range l.Items {
		all = append(all, o.Spec)
	}
	return all, err
}

// restored is when something was true for the first time after a restore.
type restored struct {
	first map[string]time.Time
	done  chan struct{}
}

// watchRestore notes when the store has its new life, when the first host is told its ports, and when each host with contact did what it
// says. The controller waits for the forwarders from the second one on.
func (e *edge) watchRestore() *restored {
	e.w.t.Helper()
	ctx, h := e.w.t.Context(), &recordv1alpha1.History{}
	e.w.ok(e.w.ours.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	r, was := &restored{first: map[string]time.Time{}, done: make(chan struct{})}, h.Spec.ID
	go func() {
		defer close(r.done)
		for end := time.Now().Add(5 * time.Minute); time.Now().Before(end) && r.first["closed"].IsZero(); time.Sleep(20 * time.Millisecond) {
			h, ports, all := &recordv1alpha1.History{}, &dataplanev1alpha1.HostPortsList{}, &dataplanev1alpha1.HostStateList{}
			if e.w.ours.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h) != nil || h.Spec.ID == was || e.w.ours.List(ctx, ports) != nil || e.w.ours.List(ctx, all) != nil {
				continue
			}
			closed := true
			for _, x := range e.w.wire.all() {
				if i := slices.IndexFunc(all.Items, func(hs dataplanev1alpha1.HostState) bool { return hs.Name == x.name }); !x.apart.Load() {
					if i < 0 || all.Items[i].Status.Applied == nil || all.Items[i].Status.Applied.History != h.Spec.ID {
						closed = false
					} else if r.first[x.name].IsZero() {
						r.first[x.name] = time.Now()
					}
				}
			}
			for what, is := range map[string]bool{"life": true, "told": len(ports.Items) > 0, "closed": closed} {
				if is && r.first[what].IsZero() {
					r.first[what] = time.Now()
				}
			}
		}
	}()
	return r
}

// TestDedicated is dedicated NAT without packets: core's simulator moves, loses and restarts VMs and hosts, and at each moment an answer from outside
// reaches the VM that it is for, or nobody. One forwarder never hears of anything after the first minute.
func TestDedicated(t *testing.T) {
	// Three hosts in a cell, each with room for 4 VMs: so the VMs of a drained one fit on the others, wherever the six started.
	w := start(t, sim.Options{HostsPerCell: 3}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	pool, e, f := w.pool(), w.withEdge("e1", "e2", "deaf"), w.fleet("ports-")
	g, err := e.open(t.Context(), f.ns.Name, 2)
	w.ok(err)
	names := []string{"one", "two", "three", "four", "five", "six"}
	f.start(names...)
	f.connected(names...)
	e.out(f, names...)
	e.forwarders["deaf"].cut.Store(true)

	// Normal operation, while something of us dies every few seconds.
	calm := w.unrest()
	for _, name := range []string{"one", "two"} {
		w.wire.hungry(f, name)
	}
	for began := time.Now(); ; {
		f.moves("one")
		f.again("two")
		f.moveOffline("three")
		if time.Since(began) > time.Minute { // if little dies, all of that is over in a few seconds
			break
		}
	}
	f.gone(f.machines["six"])
	delete(f.machines, "six")
	names = names[:5]
	f.start("seven")
	names = append(names, "seven")
	f.connected(names...)
	e.out(f, names...)
	died := calm()
	if t.Logf("something died %d times", died); died < 5 {
		t.Error("so this shows little")
	}
	e.w.until("the forwarders that hear of it let all of them out, and the old ports are free again", func(ctx context.Context) error {
		all, err := e.records(ctx)
		for _, r := range all {
			for _, x := range r.Pieces {
				if x.Waits {
					return fmt.Errorf("%+v waits", x)
				}
			}
		}
		return err
	})

	// A host that is lost keeps its ports for as long as nobody hears of it, and goes on with them.
	lost := f.hostOf("four")
	w.ok(lost.sim.Pause(t.Context()))
	lost.apart.Store(true)
	w.until("another host has the VM of the one that is lost", func(ctx context.Context) error {
		m := f.machines["four"]
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.Host == lost.sim.Name() || m.Status.State != computev1alpha1.MachineStateRunning {
			return fmt.Errorf("it is %s on %s: %w", m.Status.State, m.Status.Host, err)
		}
		return nil
	})
	e.out(f, "four")
	held := lost.pieces(t)
	time.Sleep(portsWait + 2*time.Second)
	all, err := e.records(t.Context())
	w.ok(err)
	for _, x := range held {
		if !slices.ContainsFunc(all, func(r recordv1alpha1.AddressPortsSpec) bool {
			return r.Address == x.Address && slices.ContainsFunc(r.Pieces, func(p recordv1alpha1.AddressPiece) bool { return p.Giving == x.Giving && !p.Waits })
		}) {
			t.Errorf("%+v is open on a host that nobody hears of, and on record is %+v", x, all)
		}
	}
	if len(held) == 0 {
		t.Error("the lost host has nothing open, so this shows nothing")
	}

	// The restore, twice. The lost host is still away, and so is a forwarder: e2 the first time. What is new after the backup is lost with its ports.
	// The second time nobody has an API server for a while before, as it is when somebody restores it by hand.
	for i, away := range []string{"e2", ""} {
		w.until("all forwarders but one say that they have a table", func(ctx context.Context) error {
			for name := range e.forwarders {
				f := &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}}
				if err := w.central.Get(ctx, client.ObjectKeyFromObject(f), f); err != nil || f.Status.Applied == nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
			return nil
		})
		if i == 1 { // else the wait runs out again
			w.ok(w.central.Delete(t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "deaf"}}))
			e.forwarders["deaf"].cut.Store(false)
			delete(e.forwarders, "deaf")
			w.ok(lost.sim.Resume(t.Context()))
			lost.apart.Store(false)
			w.until("each host may get a VM", w.wire.ready)
			f.connected(names...)
			e.out(f, names...)
		}
		// What a VM opens by ports that it gets after the backup ends with the restore. So those that need many have them before.
		for _, name := range []string{"one", "two"} {
			w.until(name+" has as many ports as one VM can get, and uses them", func(context.Context) error {
				h, id := f.hostOf(name), string(w.interfaceOf(f.machines[name]).Status.ID)
				w.wire.mu.Lock()
				defer w.wire.mu.Unlock()
				if _, open := h.ways.blocksOfLocked(id); open < 2*4096 { // with IPv4 and with IPv6, each the default of --nat-max-ports
					return fmt.Errorf("it has %d", open)
				}
				return nil
			})
		}
		backup := w.backup()
		w.apiReady()
		extra := fmt.Sprintf("extra%d", i)
		f.start(extra)
		f.connected(extra)
		e.out(f, extra)
		if away != "" {
			e.forwarders[away].cut.Store(true)
		}
		times := e.watchRestore()
		if away == "" {
			w.api.kill()
			time.Sleep(90 * time.Second)
		}
		began := time.Now()
		w.restore(backup)
		<-times.done
		e.net.Late(late) // an answer for the new one that comes later than this is the accepted case
		first := fmt.Sprintf("after%d", i)
		f.start(first)
		e.out(f, first) // before others reach it, which takes longer after a restore
		at := func(what string) time.Duration {
			return times.first[what].Sub(began).Round(100 * time.Millisecond)
		}
		if d := at("closed") - at("told"); d > 20*time.Second {
			t.Errorf("the hosts with contact needed %v to close what the backup does not give them, and others get it after 30 s", d)
		}
		t.Logf("restore %d: the API server was back after %v, the first host was told its ports after %v, the hosts with contact had closed after %v, and a new VM got out after %v, with a forwarder away: %v",
			i, at("life"), at("told"), at("closed"), time.Since(began).Round(100*time.Millisecond), away != "")
		f.connected(append(slices.Clone(names), first)...)
		e.out(f, append(slices.Clone(names), first)...)
		f.gone(f.machines[extra])
		f.gone(f.machines[first])
		delete(f.machines, extra)
		delete(f.machines, first)
		if away != "" {
			e.forwarders[away].cut.Store(false)
		}
	}

	for _, m := range f.machines {
		f.gone(m)
	}
	e.free()
	f.gone(g)
	f.machines = nil
	f.end()
	for name := range e.forwarders {
		f.gone(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	w.until("nobody knows a forwarder any more", func(ctx context.Context) error {
		l := &dataplanev1alpha1.TunnelHostList{}
		if err := w.ours.List(ctx, l); err != nil {
			return err
		}
		for _, th := range l.Items {
			if th.Spec.Forwarder != "" {
				return fmt.Errorf("%+v", th.Spec)
			}
		}
		return nil
	})
	f.gone(pool)
}

// TestRestoreTimes measures how long the hosts with contact need after a restore to close what the backup does not give them. The controller waits
// 30 s for the forwarders (tablesWait), and then others may get what such a host still has. OVN_RESTORES says how many times, and no other run
// does this.
func TestRestoreTimes(t *testing.T) {
	rounds, err := strconv.Atoi(os.Getenv("OVN_RESTORES"))
	if err != nil {
		t.Skip("OVN_RESTORES is not set")
	}
	w := start(t, sim.Options{}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	w.pool()
	e, f := w.withEdge("e1", "e2"), w.fleet("times-")
	_, err = e.open(t.Context(), f.ns.Name, 1)
	w.ok(err)
	names := []string{"one", "two", "three"}
	f.start(names...)
	f.connected(names...)
	e.out(f, names...)
	nothing := func() {}
	cut := w.wire.all()[0]
	for range rounds {
		for _, c := range []struct {
			name         string
			before, away func()
		}{
			{"the API server was away for a moment", nothing, nothing},
			{"the same, and " + cut.name + " had no network for 90 s before", func() {
				cut.apart.Store(true)
				time.Sleep(90 * time.Second)
				cut.apart.Store(false)
				w.until("each host may get a VM", w.wire.ready)
			}, nothing},
			{"the API server was away for 2 minutes", nothing, func() {
				w.api.kill()
				time.Sleep(2 * time.Minute)
			}},
		} {
			c.before()
			backup := w.backup()
			w.apiReady()
			times := e.watchRestore()
			c.away()
			w.restore(backup)
			<-times.done
			var all []string
			for _, h := range w.wire.all() {
				all = append(all, fmt.Sprintf("%s %v", h.name, times.first[h.name].Sub(times.first["told"]).Round(100*time.Millisecond)))
			}
			t.Logf("%s: after the first host was told its ports, they had closed after: %s", c.name, strings.Join(all, ", "))
			f.connected(names...)
			e.out(f, names...)
		}
	}
}

// hungry has a VM need more ports all the time, wherever it is.
func (x *wire) hungry(f *fleet, name string) {
	id := string(x.w.interfaceOf(f.machines[name]).Status.ID)
	x.mu.Lock()
	defer x.mu.Unlock()
	x.needs[id] = 100_000
}

// TestDedicatedScenarios are those of core's scenarios in which VMs leave their hosts, and hosts leave too. Half of their VPCs have dedicated NAT, and
// something of the provider dies every few seconds.
func TestDedicatedScenarios(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		names []string
		o     sim.Options
	}{
		{"hosts", []string{"silent-host", "host-loss", "host-return", "host-reboot", "two-tenants", "cells-live", "cell-loss"}, sim.Options{}},
		{"hosts that are deleted", []string{"silent-host-by-address", "remove-host"}, sim.Options{BlockByAddress: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			names := chosen(t, c.names)
			w := start(t, c.o, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
			w.pool()
			w.public = w.withEdge("e1", "e2")
			calm := w.unrest()
			w.run(t, names)
			t.Logf("something died %d times", calm())
			w.public.free()
		})
	}
}

// TestDedicatedLeaders: a controller stands still in the middle of its work, until another one leads. Then it goes on with what it was about to write, and
// does not know yet that it leads no more.
func TestDedicatedLeaders(t *testing.T) { leaders(t, false) }

// TestSharedLeaders is the same with shared NAT from a pool. At the end, no address is left that one of them took and nobody knows of.
func TestSharedLeaders(t *testing.T) { leaders(t, true) }

func leaders(t *testing.T, shared bool) {
	flags := []string{"--nat-wait=" + portsWait.String()}
	if shared {
		flags = append(flags, sharedPool, "--nat-max-ports=32768")
	}
	w := start(t, sim.Options{HostsPerCell: 2}, 1, flags...)
	e, f := w.withEdge("e1", "e2"), w.fleet("leaders-")
	if shared {
		w.natPool("203.0.113.0/29", "2001:db8:e::/120")
		f.open()
	} else {
		w.pool()
		_, err := e.open(t.Context(), f.ns.Name, 1)
		w.ok(err)
	}
	w.controllers = append(w.controllers, w.controller(1, flags...))
	f.start("one", "two")
	f.connected("one", "two")
	e.out(f, "one", "two")
	w.wire.hungry(f, "one")
	if shared { // so that one address is never enough
		w.wire.hungry(f, "two")
	}
	lease := func() (holder string) {
		t.Helper()
		l := &coordinationv1.Lease{}
		w.ok(w.ours.Get(t.Context(), client.ObjectKey{Namespace: controller.DefaultNamespace, Name: controller.LeaderElectionID}, l))
		return ptr.Deref(l.Spec.HolderIdentity, "")
	}
	for i := range 6 {
		old, was := w.controllers[i%2], lease()
		name := fmt.Sprint("new", i)
		f.start(name)
		w.ok(w.central.Delete(t.Context(), f.machines["two"]))
		time.Sleep(rand.N(3 * time.Second))
		w.ok(old.signal(syscall.SIGSTOP))
		w.until("another one leads", func(context.Context) error {
			if now := lease(); now == was || now == "" {
				return fmt.Errorf("%q leads", now)
			}
			return nil
		})
		time.Sleep(rand.N(5 * time.Second))
		w.ok(old.signal(syscall.SIGCONT))
		f.connected("one", name)
		e.out(f, "one", name)
		f.gone(f.machines["two"])
		f.machines["two"] = f.machines[name]
		delete(f.machines, name)
		if shared {
			w.wire.hungry(f, "two")
		}
		w.until("the old one learns it, and ends", func(context.Context) error { return old.over() })
		old.kill()
		w.ok(old.start())
	}
	f.end()
	e.free()
	if shared {
		e.takes("no address is left", 0)
	}
}

// free waits until nobody has a public port any more.
func (e *edge) free() {
	e.w.t.Helper()
	e.w.until("all ports are free", func(ctx context.Context) error {
		all, err := e.records(ctx)
		for _, r := range all {
			if len(r.Pieces) > 0 {
				return fmt.Errorf("%+v", r)
			}
		}
		return err
	})
}
