// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

// portsWait is how long nobody else gets ports that were closed in this test, instead of 10 minutes, and late is how late an answer may come.
const portsWait, late = 12 * time.Second, 10 * time.Second

// edge has what dedicated NAT needs beside the simulator: forwarders with certificates of their own CA, and an outside that answers.
// The agents do not know of it yet, so the hosts of porttest open and close the pieces, when the agent applies something and in
// between while it runs.
type edge struct {
	*fleet
	net        *porttest.Net
	forwarders map[string]*forwarder
}

type forwarder struct {
	*porttest.Forwarder
	cut atomic.Bool
}

// mapper has the kinds that hosts and forwarders read.
func mapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	for _, k := range []string{"HostState", "TunnelHost", "HostPorts"} {
		plural := map[string]string{"HostState": "hoststates", "TunnelHost": "tunnelhosts", "HostPorts": "hostports"}[k]
		gv := dataplanev1alpha1.SchemeGroupVersion
		m.AddSpecific(gv.WithKind(k), gv.WithResource(plural), gv.WithResource(plural), meta.RESTScopeRoot)
	}
	m.AddSpecific(recordv1alpha1.SchemeGroupVersion.WithKind("History"), recordv1alpha1.SchemeGroupVersion.WithResource("histories"), recordv1alpha1.SchemeGroupVersion.WithResource("history"), meta.RESTScopeRoot)
	m.AddSpecific(ovnv1alpha1.SchemeGroupVersion.WithKind("Forwarder"), ovnv1alpha1.SchemeGroupVersion.WithResource("forwarders"), ovnv1alpha1.SchemeGroupVersion.WithResource("forwarder"), meta.RESTScopeRoot)
	return m
}

func (w *world) withEdge(prefix string, names ...string) *edge {
	w.t.Helper()
	e := &edge{fleet: w.fleet(prefix), net: porttest.New(late), forwarders: map[string]*forwarder{}}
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
		// With the certificate of the host, and cut off when it is.
		cfg := rest.CopyConfig(h.rest)
		api, err := client.New(cfg, client.Options{Scheme: controller.Scheme(), Mapper: mapper()})
		w.ok(err)
		h.kill()
		h.api, h.ports = api, e.net.Host(h.name, h.cfg.TunnelAddress)
		w.ok(h.run())
		all.Go(func() {
			every(ctx, 50*time.Millisecond, func() {
				if h.runs() {
					_ = h.stepPorts(ctx)
				}
			})
		})
	}
	for i, name := range names {
		address := fmt.Sprintf("192.0.2.%d", 200+i)
		w.ok(w.central.Create(w.t.Context(), &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: ovnv1alpha1.ForwarderSpec{Address: address}}))
		cert := w.edge.Issue(w.t, "forwarder:"+name)
		api, err := client.New(&rest.Config{Host: w.apiURL(), QPS: -1, TLSClientConfig: rest.TLSClientConfig{CAData: w.own.PEM, CertData: cert.Cert, KeyData: cert.Key}}, client.Options{Scheme: controller.Scheme(), Mapper: mapper()})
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
	all.Go(func() { every(ctx, 50*time.Millisecond, func() { e.net.Talk(time.Now()) }) })
	return e
}

// stepPorts is one look of the host at its ports.
func (h *host) stepPorts(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	here := map[types.UID]bool{}
	h.wire.mu.Lock()
	for name := range h.open {
		here[types.UID(name)] = true
	}
	h.wire.mu.Unlock()
	return h.ports.Step(ctx, h.api, here)
}

// runs says whether the agent does.
func (h *host) runs() bool {
	h.power.Lock()
	defer h.power.Unlock()
	return h.stop != nil
}

// dedicated gives the network its way out by so many addresses.
func (e *edge) dedicated(addresses int) *ovnv1alpha1.NATGateway {
	e.w.t.Helper()
	g := gateway(e.ns.Name)
	g.Name, g.Spec.Type = "dedicated", ovnv1alpha1.NATGatewayDedicated
	for i := range addresses {
		name := fmt.Sprintf("out-%d", i)
		e.w.reserve(e.ns, name, "")
		g.Spec.Addresses = append(g.Spec.Addresses, name)
	}
	e.w.ok(e.w.central.Create(e.w.t.Context(), g))
	return g
}

// out waits until these VMs get out by the hosts where they run, and nothing on record contradicts itself.
func (e *edge) out(names ...string) {
	e.w.t.Helper()
	e.w.until(fmt.Sprintf("%v get out", names), func(ctx context.Context) error {
		for _, name := range names {
			m := e.machines[name]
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
			if !e.net.Passes(hosts[at].ports, nic.Status.ID, true) {
				return fmt.Errorf("%s does not get out by %s, which has %+v", name, m.Status.Host, hosts[at].ports.Held())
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
	w := startWith(t, "../../internal/porttest/apiserver", sim.Options{HostsPerCell: 3}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	pool := &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"198.51.100.0/28"}, Namespaces: &metav1.LabelSelector{}}}
	w.ok(w.central.Create(t.Context(), pool))
	e := w.withEdge("ports-", "e1", "e2", "deaf")
	g := e.dedicated(2)
	names := []string{"one", "two", "three", "four", "five", "six"}
	e.start(names...)
	e.connected(names...)
	e.out(names...)
	e.forwarders["deaf"].cut.Store(true)

	// Normal operation, while something of us dies every few seconds.
	calm := w.unrest()
	for _, name := range []string{"one", "two"} {
		w.wire.hungry(e, name, true)
	}
	for began := time.Now(); ; {
		e.moves("one")
		e.again("two")
		e.moveOffline("three")
		if time.Since(began) > time.Minute { // if little dies, all of that is over in a few seconds
			break
		}
	}
	e.gone(e.machines["six"])
	delete(e.machines, "six")
	names = names[:5]
	e.start("seven")
	names = append(names, "seven")
	e.connected(names...)
	e.out(names...)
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
	lost := e.hostOf("four")
	w.ok(lost.sim.Pause(t.Context()))
	lost.apart.Store(true)
	w.until("another host has the VM of the one that is lost", func(ctx context.Context) error {
		m := e.machines["four"]
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.Host == lost.sim.Name() || m.Status.State != computev1alpha1.MachineStateRunning {
			return fmt.Errorf("it is %s on %s: %w", m.Status.State, m.Status.Host, err)
		}
		return nil
	})
	e.out("four")
	held := lost.ports.Held()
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
			e.connected(names...)
			e.out(names...)
		}
		backup := w.backup()
		w.apiReady()
		extra := fmt.Sprintf("extra%d", i)
		e.start(extra)
		e.connected(extra)
		e.out(extra)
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
		e.start(first)
		e.connected(first)
		e.out(first)
		at := func(what string) time.Duration {
			return times.first[what].Sub(began).Round(100 * time.Millisecond)
		}
		if d := at("closed") - at("told"); d > 20*time.Second {
			t.Errorf("the hosts with contact needed %v to close what the backup does not give them, and others get it after 30 s", d)
		}
		t.Logf("restore %d: the API server was back after %v, the first host was told its ports after %v, the hosts with contact had closed after %v, and a new VM got out after %v, with a forwarder away: %v",
			i, at("life"), at("told"), at("closed"), time.Since(began).Round(100*time.Millisecond), away != "")
		e.connected(names...)
		e.out(append(slices.Clone(names), first)...)
		e.gone(e.machines[extra])
		e.gone(e.machines[first])
		delete(e.machines, extra)
		delete(e.machines, first)
		if away != "" {
			e.forwarders[away].cut.Store(false)
		}
	}

	for _, m := range e.machines {
		e.gone(m)
	}
	e.w.until("all ports are free", func(ctx context.Context) error {
		all, err := e.records(ctx)
		for _, r := range all {
			if len(r.Pieces) > 0 {
				return fmt.Errorf("%+v", r)
			}
		}
		return err
	})
	e.gone(g)
	e.machines = nil
	e.end()
	for name := range e.forwarders {
		e.gone(&ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: name}})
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
	e.gone(pool)
}

// TestRestoreTimes measures how long the hosts with contact need after a restore to close what the backup does not give them. The controller waits
// 30 s for the forwarders (tablesWait), and then others may get what such a host still has. OVN_RESTORES says how many times, and no other run
// does this.
func TestRestoreTimes(t *testing.T) {
	rounds, err := strconv.Atoi(os.Getenv("OVN_RESTORES"))
	if err != nil {
		t.Skip("OVN_RESTORES is not set")
	}
	w := startWith(t, "../../internal/porttest/apiserver", sim.Options{}, 1, "--leader-elect=false", "--nat-wait="+portsWait.String())
	w.ok(w.central.Create(t.Context(), &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"198.51.100.0/28"}, Namespaces: &metav1.LabelSelector{}}}))
	e := w.withEdge("times-", "e1", "e2")
	e.dedicated(1)
	names := []string{"one", "two", "three"}
	e.start(names...)
	e.connected(names...)
	e.out(names...)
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
			e.connected(names...)
			e.out(names...)
		}
	}
}

// hungry has a VM need more ports all the time, wherever it is.
func (x *wire) hungry(e *edge, name string, needs bool) {
	id := e.w.interfaceOf(e.machines[name]).Status.ID
	for _, h := range x.all() {
		h.ports.Hungry(id, needs)
	}
}
