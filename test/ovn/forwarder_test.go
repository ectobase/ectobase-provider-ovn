// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// The agent of a forwarder and that of a host with the real API server, and the test as the controller. The VMs e and f run on h1.

const edgeName = "edge"

// edgeWorld is a provider with a forwarder.
type edgeWorld struct {
	*provider
	t         *testing.T
	out       *outside
	edge      *agent // on this machine
	host      *agent // that the VMs run on
	e, f      *vm    // they have the pieces from 1024 and from 2048 on, once HostPorts says so
	number    int32
	forwarder *ovnv1alpha1.Forwarder
	tunnel    *v1alpha1.TunnelHost
}

const edgeMetrics = "127.0.0.1:9490"

// newEdgeWorld has the forwarder on h2 alone, or on a machine that is a host too. The flags are for the agents of hosts.
func newEdgeWorld(t *testing.T, both bool, hostFlags ...string) *edgeWorld {
	p := newProvider(t, hostFlags...)
	on(t, "h1", "sysctl", "-qw", "net.ipv4.conf.default.rp_filter=1") // for pub0, which comes later: many systems have it
	t.Cleanup(func() { on(t, "h1", "sysctl", "-qw", "net.ipv4.conf.default.rp_filter=2") })
	w := &edgeWorld{provider: p, t: t, out: newOutside(t), host: p.agents["h1"], number: 2}
	h2 := p.agents["h2"]
	pair := p.edges.Issue(t, "forwarder:"+edgeName)
	flags := []string{"--forwarder=" + edgeName, "--forwarder-cert-file=" + p.write("edge.pem", pair.Cert), "--forwarder-key-file=" + p.write("edge.key", pair.Key), "--metrics-bind-address=" + edgeMetrics}
	address := h2.address()
	w.forwarder = &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: edgeName}, Spec: ovnv1alpha1.ForwarderSpec{Host: h2.name}}
	if both {
		h2.kill()
		h2.flags = append(h2.flags, flags...)
		w.edge = h2
	} else {
		h2.kill()
		for _, o := range []client.Object{&v1alpha1.TunnelHost{}, &v1alpha1.HostState{}, &v1alpha1.HostPorts{}} {
			o.SetName(h2.name)
			must(t, p.client.Delete(t.Context(), o))
		}
		p.rename("h2", edgeName)
		run := "/run/lab/hosts/h2"
		w.edge = &agent{p: p, host: "h2", name: edgeName, flags: slices.Concat(flags, p.server, []string{
			"--northbound=unix:" + run + "/nb.sock", "--southbound=unix:" + run + "/sb.sock", "--openvswitch=unix:" + run + "/db.sock", "--openvswitch-run-dir=" + run, "--ovn-timeout=5s"})}
		w.forwarder.Spec = ovnv1alpha1.ForwarderSpec{Address: address}
		t.Cleanup(w.edge.clean)
	}
	w.edit(&v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(theVPC)}}, func(o client.Object) { o.(*v1alpha1.VPCState).Spec.NAT = v1alpha1.NATDedicated })
	w.edit(&v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: "a.h1"}}, func(o client.Object) { o.(*v1alpha1.TunnelHost).Spec.Number = w.number })
	p.create(&ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{pool4.String(), pool6.String()}}})
	w.tunnel = &v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: edgeName}, Spec: v1alpha1.TunnelHostSpec{Address: address, Forwarder: edgeName, ForwarderNumber: 301, ForwarderMTU: 1400}}
	w.gives(both)

	routes(t, "h2")
	w.e, w.f = w.host.guest(theNetwork, "e", 11), w.host.guest(theNetwork, "f", 12)
	w.has(pieces(1024)...)
	w.edge.start()
	return w
}

// has gives the host of the VMs these pieces.
func (w *edgeWorld) has(all ...v1alpha1.HostPiece) {
	w.t.Helper()
	w.host.has(all...)
}

func (a *agent) has(all ...v1alpha1.HostPiece) {
	a.p.t.Helper()
	a.p.edit(&v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: a.name}}, func(o client.Object) { o.(*v1alpha1.HostPorts).Spec.Pieces = all })
}

// gives is what the controller does with a new Forwarder.
func (w *edgeWorld) gives(both bool) {
	w.t.Helper()
	w.forwarder.ResourceVersion, w.forwarder.UID = "", ""
	w.create(w.forwarder)
	if both {
		w.edit(&v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: "a.h2"}}, func(o client.Object) {
			s := &o.(*v1alpha1.TunnelHost).Spec
			s.Number = 3
			s.Forwarder, s.ForwarderNumber, s.ForwarderMTU = edgeName, w.tunnel.Spec.ForwarderNumber, w.tunnel.Spec.ForwarderMTU
		})
		return
	}
	w.tunnel.ResourceVersion, w.tunnel.UID = "", ""
	w.create(w.tunnel)
}

// pieces are those of e from 1024 on, and of f from 2048 on, for both families.
func pieces(first ...int32) (all []v1alpha1.HostPiece) {
	for _, f := range first {
		for _, a := range []netip.Addr{public4, public6} {
			all = append(all, v1alpha1.HostPiece{Address: a.String(), First: f, Ports: 64, Giving: int64(f), Endpoint: map[bool]types.UID{true: "e", false: "f"}[f < 2048], State: v1alpha1.PieceOpen})
		}
	}
	return all
}

func (a *agent) address() string {
	return strings.Trim(strings.TrimSpace(on(a.p.t, a.host, "ovs-vsctl", "get", "open_vswitch", ".", "external_ids:ovn-encap-ip")), `"`)
}

func (p *provider) edit(o client.Object, f func(client.Object)) {
	p.t.Helper()
	eventually(p.t, "a change of "+o.GetName(), func() error {
		if err := p.client.Get(p.t.Context(), client.ObjectKeyFromObject(o), o); err != nil {
			return err
		}
		f(o)
		return p.client.Update(p.t.Context(), o)
	})
}

func (w *edgeWorld) status() (ovnv1alpha1.ForwarderStatus, *metav1.Condition, error) {
	f := &ovnv1alpha1.Forwarder{}
	ctx, cancel := context.WithTimeout(w.t.Context(), 2*time.Second)
	defer cancel()
	err := w.client.Get(ctx, client.ObjectKey{Name: edgeName}, f)
	c := meta.FindStatusCondition(f.Status.Conditions, "Ready")
	if c == nil {
		c = &metav1.Condition{}
	}
	return f.Status, c, err
}

// says waits until the forwarder says that it is ready, or not with one of these reasons, and returns the message.
func (w *edgeWorld) says(ready bool, reasons ...string) (message string) {
	w.t.Helper()
	eventually(w.t, fmt.Sprintf("the forwarder says that it is ready: %v %v", ready, reasons), func() error {
		s, c, err := w.status()
		if err == nil && (c.Status == metav1.ConditionTrue) != ready || len(reasons) > 0 && !slices.Contains(reasons, c.Reason) {
			b, _ := json.Marshal(s)
			err = fmt.Errorf("it says %s", b)
		}
		message = c.Message
		return err
	})
	return message
}

// announced is how many routes tell the outside of the public addresses.
func (w *edgeWorld) announced() int {
	return strings.Count(output("sh", "-c", "ip -n h2 route; ip -n h2 -6 route"), "dev edge0 proto 94")
}

// stream asks the outside every 5 ms, and remembers when it was answered.
type stream struct {
	mu       sync.Mutex
	answered []time.Time
}

func (w *edgeWorld) stream(g *vm, server netip.Addr) *stream {
	s, c, to := &stream{}, g.socket(":0"), netip.AddrPortFrom(server, 7)
	go func() {
		for w.t.Context().Err() == nil {
			_, _ = c.WriteToUDPAddrPort([]byte("?"), to)
			time.Sleep(5 * time.Millisecond)
		}
	}()
	go func() {
		b := make([]byte, 100)
		for w.t.Context().Err() == nil {
			_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			if _, err := c.Read(b); err == nil {
				s.mu.Lock()
				s.answered = append(s.answered, time.Now())
				s.mu.Unlock()
			}
		}
	}()
	return s
}

// gap is the longest time without an answer since then.
func (s *stream) gap(since time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	longest, last := time.Duration(0), since
	for _, a := range append(slices.Clone(s.answered), time.Now()) {
		if a.After(since) {
			longest, last = max(longest, a.Sub(last)), a
		}
	}
	return longest
}

// last is when the last answer came.
func (s *stream) last() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.answered) == 0 {
		return time.Time{}
	}
	return s.answered[len(s.answered)-1]
}

// stopped waits until no answer came for half a second, and returns when the last one was.
func (s *stream) stopped(t *testing.T) time.Time {
	t.Helper()
	eventually(t, "it stops", func() error {
		if time.Since(s.last()) < 500*time.Millisecond {
			return errors.New("it goes on")
		}
		return nil
	})
	return s.last()
}

func (w *edgeWorld) metric(name string) (got string) {
	out, err := exec.Command("ip", "netns", "exec", "h2", "curl", "-sS", "http://"+edgeMetrics+"/metrics").CombinedOutput()
	for line := range strings.Lines(string(out)) {
		if v, is := strings.CutPrefix(line, "ectobase_ovn_forwarder_"+name+" "); is {
			got = strings.TrimSpace(v)
		}
	}
	if got == "" {
		w.t.Logf("the metrics: %v: %.500s", err, out)
	}
	return got
}

// The life of a forwarder that is nothing else.
func TestForwarderAgent(t *testing.T) {
	w := newEdgeWorld(t, false)
	began := time.Now()
	w.says(true)
	t.Logf("ready %s after its start", time.Since(began).Round(10*time.Millisecond))
	if s, _, _ := w.status(); s.Applied == nil || s.Applied.History != "one" || s.Applied.ResourceVersion == "" {
		t.Errorf("it has not said which table it has: %+v", s.Applied)
	}
	if n := w.announced(); n != 2 {
		t.Errorf("%d routes, not 2", n)
	}
	if flows, limit := w.metric("cached_flows"), w.metric("cached_flows_limit"); flows == "" || limit == "" || limit == "0" {
		t.Errorf("the metrics say that %q flows of at most %q are cached", flows, limit)
	}
	if got := w.metric("ready"); got != "1" {
		t.Errorf("the metric says %q", got)
	}
	if mtu := output("ip", "-n", "h2", "link", "show", "edge0"); !strings.Contains(mtu, "mtu 1400") {
		t.Errorf("edge0 has another MTU: %s", mtu)
	}
	four, six := w.stream(w.e, server4), w.stream(w.e, server6)
	eventually(t, "both families get out", func() error {
		if four.last().IsZero() || six.last().IsZero() {
			return errors.New("not yet")
		}
		return nil
	})
	noGap := func(t *testing.T, what string, since time.Time, most time.Duration) {
		t.Helper()
		for name, s := range map[string]*stream{"IPv4": four, "IPv6": six} {
			if gap := s.gap(since); gap > most {
				t.Errorf("%s: %s without an answer with %s", what, gap, name)
			}
		}
	}
	const little = 150 * time.Millisecond // the lab has one kernel for all, and is busy

	t.Run("a new piece", func(t *testing.T) {
		since := time.Now()
		w.has(pieces(1024, 2048)...)
		more := w.stream(w.f, server4)
		eventually(t, "the new piece works", func() error {
			if more.last().IsZero() {
				return errors.New("not yet")
			}
			return nil
		})
		t.Logf("%s after the change", time.Since(since).Round(time.Millisecond))
		noGap(t, "a new piece", since, little)
	})

	t.Run("another MTU, without a restart", func(t *testing.T) {
		since := time.Now()
		w.edit(&v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: edgeName}}, func(o client.Object) { o.(*v1alpha1.TunnelHost).Spec.ForwarderMTU = 1390 })
		eventually(t, "the MTU of edge0", func() error {
			if got := output("ip", "-n", "h2", "link", "show", "edge0"); !strings.Contains(got, "mtu 1390") {
				return errors.New(got)
			}
			return nil
		})
		noGap(t, "another MTU", since, little)
	})

	t.Run("an address outside of the pools", func(t *testing.T) {
		alone := netip.MustParseAddr("198.18.7.7")
		p := pieces(1024)
		p = append(p, p[0])
		p[2].Address = alone.String()
		w.has(p...)
		route := func() bool { return strings.Contains(output("ip", "-n", "h2", "route"), alone.String()+" dev edge0") }
		eventually(t, "it has a route of its own", func() error {
			if !route() {
				return errors.New("not yet")
			}
			return nil
		})
		w.has(pieces(1024)...)
		eventually(t, "the route goes with the piece", func() error {
			if route() {
				return errors.New("not yet")
			}
			return nil
		})
	})

	t.Run("the agent is killed, and starts again", func(t *testing.T) {
		since := time.Now()
		_, before, _ := w.status()
		w.edge.kill()
		time.Sleep(2 * time.Second)
		if n := w.announced(); n != 2 {
			t.Errorf("%d routes without the agent, not 2", n)
		}
		routesGone := w.watchRoutes()
		w.edge.start()
		time.Sleep(8 * time.Second) // longer than ten looks
		w.says(true)
		if got := routesGone(); got != "" {
			t.Errorf("the routes changed: %s", got)
		}
		if _, now, _ := w.status(); !now.LastTransitionTime.Equal(&before.LastTransitionTime) {
			t.Error("it said that it is not ready")
		}
		noGap(t, "the agent is killed", since, little)
	})

	t.Run("the provider is away, and the agent starts again", func(t *testing.T) {
		since := time.Now()
		w.stop()
		w.edge.kill()
		w.edge.start()
		time.Sleep(10 * time.Second)
		if n := w.announced(); n != 2 {
			t.Errorf("%d routes without the provider, not 2", n)
		}
		if got := w.metric("contact_seconds"); got == "" || got[0] == '0' {
			t.Errorf("the metric says that the last contact was %s s ago", got)
		}
		w.start()
		w.says(true)
		noGap(t, "the provider is away", since, little)
	})

	t.Run("OVN does not answer", func(t *testing.T) {
		since := time.Now()
		run(t, "lab", "stop", "h2", "ovn-controller")
		eventually(t, "the routes go", func() error {
			if w.announced() != 0 {
				return errors.New("they are there")
			}
			return nil
		})
		t.Logf("the routes are gone after %s", time.Since(since).Round(10*time.Millisecond))
		w.says(false, "OVNNotReady")
		noGap(t, "OVN does not answer", since, little) // it passes on what still comes
		run(t, "lab", "start", "h2", "ovn-controller")
		w.says(true)
	})

	t.Run("the next router does not answer", func(t *testing.T) {
		since := time.Now()
		run(t, "ip", "link", "set", "wan-out", "down")
		w.says(false, "NoNextRouter")
		t.Logf("it said so after %s", time.Since(since).Round(10*time.Millisecond))
		run(t, "ip", "link", "set", "wan-out", "up")
		w.says(true)
	})

	t.Run("no host answers", func(t *testing.T) {
		open := deaf(t, w.host.host, "pub0")
		w.says(false, "NoHostAnswers")
		open()
		w.says(true)
	})

	t.Run("the machine does not forward", func(t *testing.T) {
		on(t, "h2", "sysctl", "-qw", "net.ipv6.conf.all.forwarding=0")
		if got := w.says(false, "MachineNotReady"); !strings.Contains(got, "net.ipv6.conf.all.forwarding") {
			t.Errorf("it says %q", got)
		}
		on(t, "h2", "sysctl", "-qw", "net.ipv6.conf.all.forwarding=1")
		run(t, "ip", "-n", "h2", "-6", "route", "replace", "default", "via", server6.String()) // the kernel took it away
		w.says(true)
	})

	t.Run("somebody takes its rules away", func(t *testing.T) {
		on(t, "h2", "nft", "flush", "ruleset")
		on(t, "h2", "ovs-ofctl", "-O", "OpenFlow15", "del-flows", "br-edge")
		eventually(t, "it writes them again", func() error {
			if got := on(t, "h2", "nft", "list", "tables") + on(t, "h2", "ovs-ofctl", "-O", "OpenFlow15", "dump-flows", "br-edge"); !strings.Contains(got, "ectobase-forwarder") || !strings.Contains(got, "priority=") {
				return errors.New(got)
			}
			return nil
		})
		w.says(true)
	})

	t.Run("the machine starts again without the provider", func(t *testing.T) {
		w.edge.kill()
		w.stop()
		on(t, "h2", "ovs-vsctl", "del-br", "br-edge")
		on(t, "h2", "nft", "flush", "ruleset")
		output("sh", "-c", "ip -n h2 rule del pref 94; ip -n h2 -6 rule del pref 94")
		w.edge.start()
		time.Sleep(3 * time.Second)
		since := time.Now()
		if n := w.announced(); n != 0 || four.last().After(since.Add(-2*time.Second)) {
			t.Errorf("it passes packets on, with %d routes, and cannot know for whom", n)
		}
		if got := w.metric("ready"); got != "0" {
			t.Errorf("the metric says %q", got)
		}
		w.start()
		eventually(t, "it announces the addresses", func() error {
			if n := w.announced(); n != 2 {
				return fmt.Errorf("%d routes, not 2", n)
			}
			return nil
		})
		t.Logf("ready %s after the provider was there", time.Since(since).Round(10*time.Millisecond))
		w.says(true)
	})

	t.Run("deleted", func(t *testing.T) {
		eventually(t, "it gets out", func() error {
			if time.Since(four.last()) > 100*time.Millisecond || time.Since(six.last()) > 100*time.Millisecond {
				return errors.New("not yet")
			}
			return nil
		})
		since := time.Now()
		must(t, w.client.Delete(t.Context(), w.forwarder))
		eventually(t, "the routes go", func() error {
			if w.announced() != 0 {
				return errors.New("they are there")
			}
			return nil
		})
		gone := time.Since(since)
		if gone > 3*time.Second {
			t.Errorf("the routes went after %s", gone)
		}
		time.Sleep(7 * time.Second)
		noGap(t, "it is deleted", since, little)
		end := six.stopped(t).Sub(since)
		if e := four.stopped(t).Sub(since); e < 9*time.Second || e > 13*time.Second || end < 9*time.Second || end > 13*time.Second {
			t.Errorf("it passed packets on for %s with IPv4 and %s with IPv6, not 10 s", e, end)
		}
		t.Logf("the routes went after %s, and the last answer was after %s", gone.Round(10*time.Millisecond), end.Round(10*time.Millisecond))
		must(t, w.client.Delete(t.Context(), w.tunnel))
		w.nothingLeft()
	})

	t.Run("there again", func(t *testing.T) {
		w.gives(false)
		w.says(true)
		if n := w.announced(); n != 2 {
			t.Errorf("%d routes, not 2", n)
		}
	})
}

func (w *edgeWorld) nothingLeft() {
	w.t.Helper()
	eventually(w.t, "nothing of the forwarder is left", func() error {
		left := forwarderLeft("h2")
		if ports := on(w.t, "h2", "ovs-vsctl", "list-ports", "br-int"); strings.Contains(ports, "edge") {
			left += " " + ports
		}
		if left != "" {
			return errors.New(left)
		}
		return nil
	})
}

// watchRoutes says what happened to the routes of the forwarder since.
func (w *edgeWorld) watchRoutes() func() string {
	c := exec.Command("ip", "-n", "h2", "monitor", "route")
	b, err := c.StdoutPipe()
	must(w.t, err)
	must(w.t, c.Start())
	var mu sync.Mutex
	var all string
	go func() {
		s := make([]byte, 4096)
		for {
			n, err := b.Read(s)
			mu.Lock()
			all += string(s[:n])
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return func() string {
		_ = c.Process.Kill()
		_ = c.Wait()
		mu.Lock()
		defer mu.Unlock()
		var ours []string
		for line := range strings.Lines(all) {
			if strings.Contains(line, "Deleted") && strings.Contains(line, "proto 94") {
				ours = append(ours, line)
			}
		}
		return strings.Join(ours, "")
	}
}

// newLife is what the controller does after a restore: only then does the provider serve.
func (w *edgeWorld) newLife(id string) {
	w.t.Helper()
	h := &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}}
	w.edit(h, func(client.Object) { h.Spec = recordv1alpha1.HistorySpec{ID: id} })
	w.edit(h, func(client.Object) { h.Spec.Served = true })
}

// A restore from before the Forwarder: it has a table that nobody waits for, so it stops as soon as it hears of that.
func TestForwarderRestored(t *testing.T) {
	w := newEdgeWorld(t, false)
	must(t, w.client.Delete(t.Context(), w.forwarder))
	w.stop() // with the store as it was before the Forwarder
	data := filepath.Join(w.dir, "etcd")
	backup := func() {
		run(t, "rm", "-rf", data+".backup")
		run(t, "cp", "-a", data, data+".backup")
	}
	backup()
	w.start()
	eventually(t, "the provider", func() error { return w.client.Get(t.Context(), client.ObjectKey{Name: "a.h1"}, &v1alpha1.HostPorts{}) })
	w.forwarder.ResourceVersion, w.forwarder.UID = "", ""
	w.create(w.forwarder)
	w.says(true)
	four := w.stream(w.e, server4)
	eventually(t, "it gets out", func() error {
		if four.last().IsZero() {
			return errors.New("not yet")
		}
		return nil
	})

	restore := func(id string, away time.Duration) time.Time {
		w.stop()
		run(t, "rm", "-r", data)
		run(t, "cp", "-a", data+".backup", data)
		time.Sleep(away) // it goes on
		if gap := time.Since(four.last()); gap > time.Second {
			t.Errorf("it stopped while the provider was away")
		}
		w.start()
		w.newLife(id)
		return time.Now()
	}
	serves := restore("two", 5*time.Second)
	end := four.stopped(t)
	if d := end.Sub(serves); d > 5*time.Second {
		t.Errorf("it went on for %s after the provider served again", d)
	} else {
		t.Logf("the last packet was %s after the provider served again", d.Round(10*time.Millisecond))
	}
	w.nothingLeft()

	// With its object it gets the table of the new life.
	w.forwarder.ResourceVersion, w.forwarder.UID = "", ""
	w.create(w.forwarder)
	w.says(true)
	if s, _, _ := w.status(); s.Applied == nil || s.Applied.History != "two" {
		t.Errorf("it says that it goes by %+v", s.Applied)
	}

	// And a restore with its object: it goes on by the old table, and then names the new life. The controller waits 30 seconds at most for that. How long
	// the provider was away does not matter, as it asks for the History every second, and a new life gets new feeds.
	w.stop()
	backup()
	w.start()
	// So the store is older than what the forwarder has.
	w.has(pieces(1024, 2048)...)
	since := restore("three", 5*time.Second)
	eventually(t, "it has the table of the new life", func() error {
		if s, _, err := w.status(); err != nil || s.Applied.History != "three" {
			return fmt.Errorf("%+v, %w", s.Applied, err)
		}
		return nil
	})
	took := time.Since(since)
	t.Logf("the whole table of the new life after %s", took.Round(10*time.Millisecond))
	if took > 10*time.Second {
		t.Error("the controller may have stopped waiting for it")
	}
	if gap := four.gap(since); gap > 150*time.Millisecond {
		t.Errorf("%s without an answer", gap)
	}
	if _, c, _ := w.status(); c.Status != metav1.ConditionTrue {
		t.Errorf("it is not ready: %+v", c)
	}

	// The provider comes back with the same life, after so long that client-go by itself asks only about once a minute. A new piece may not wait for that.
	w.stop()
	time.Sleep(95 * time.Second)
	w.host.kill() // a host waits as long as client-go says, and this is about the forwarder
	w.start()
	w.host.start()
	w.host.says("that it is ready", ready)
	more := w.stream(w.f, server4)
	time.Sleep(100 * time.Millisecond)
	if !more.last().IsZero() {
		t.Fatal("f gets out without a piece")
	}
	w.has(pieces(1024, 2048)...)
	since = time.Now()
	eventually(t, "the new piece works", func() error {
		if more.last().IsZero() {
			return errors.New("not yet")
		}
		return nil
	})
	if took := time.Since(since); took > 10*time.Second {
		t.Errorf("a new piece works only %s after the provider was back", took)
	} else {
		t.Logf("a new piece works %s after the provider was back", took.Round(10*time.Millisecond))
	}
}

// A host that is a forwarder too: one agent does both, and neither disturbs the other.
func TestForwarderOnHost(t *testing.T) {
	w := newEdgeWorld(t, true)
	w.says(true)
	w.edge.says("that it is ready", ready)
	eventually(t, "the machine has both ports", func() error {
		if got := on(t, "h2", "ovs-vsctl", "list-ports", "br-nat") + on(t, "h2", "ovs-vsctl", "list-ports", "br-edge"); !strings.Contains(got, "pub0") || !strings.Contains(got, "edge0") {
			return errors.New(got)
		}
		return nil
	})
	on(t, "h2", "ovs-ofctl", "-O", "OpenFlow15", "add-flow", "br-nat", "priority=500,in_port=1003,actions=output:1004") // its own flows do not let it
	w.strangers(t, "a machine that sends as a host", "h2", "pub0")
	four := w.stream(w.e, server4)
	eventually(t, "it gets out", func() error {
		if four.last().IsZero() {
			return errors.New("not yet")
		}
		return nil
	})

	// A VM on the machine itself leaves by the forwarder there.
	own := w.edge.guest(theNetwork, "g", 13)
	w.edit(&v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: w.edge.name}}, func(o client.Object) {
		p := pieces(3072)
		p[0].Endpoint, p[1].Endpoint = "g", "g"
		o.(*v1alpha1.HostPorts).Spec.Pieces = p
	})
	own.getsOut()
	own.leavesBy(3072)
	w.e.leavesBy(1024)
	w.noSharedWay()
	since := time.Now()
	w.edge.kill()
	w.edge.start()
	time.Sleep(8 * time.Second)
	w.says(true)
	w.edge.says("that it is ready", ready)
	if gap := four.gap(since); gap > 150*time.Millisecond {
		t.Errorf("the agent starts again: %s without an answer", gap)
	}

	must(t, w.client.Delete(t.Context(), w.forwarder))
	four.stopped(t)
	w.nothingLeft()
	w.edge.says("that it is ready", ready)
	w.edit(&v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: "a.h2"}}, func(o client.Object) {
		s := &o.(*v1alpha1.TunnelHost).Spec
		s.Forwarder, s.ForwarderNumber, s.ForwarderMTU = "", 0, 0
	})
	eventually(t, "the host has no port for forwarders, as there is none", func() error {
		if got := on(t, "h2", "ovs-vsctl", "show"); strings.Contains(got, "pub0") {
			return errors.New(got)
		}
		return nil
	})
	w.gives(true)
	w.says(true)
	since = time.Now()
	eventually(t, "the host goes by its new port", func() error {
		if four.last().Before(since) {
			return errors.New("not yet")
		}
		return nil
	})
}

// deaf has a device of a host drop all that comes, until the function that it returns is called.
func deaf(t *testing.T, host, device string) (open func()) {
	t.Helper()
	run(t, "ip", "netns", "exec", host, "nft", "add table netdev deaf; add chain netdev deaf "+device+" { type filter hook ingress device "+device+" priority -500; policy drop; }")
	open = func() { output("ip", "netns", "exec", host, "nft", "delete table netdev deaf") }
	t.Cleanup(open)
	return open
}
