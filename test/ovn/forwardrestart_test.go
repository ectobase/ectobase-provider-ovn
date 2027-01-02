// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// comes has the outside send to an address and port all the time, and remembers when the host got one.
func (w *forwarderWorld) comes(t *testing.T, to netip.AddrPort) *stream {
	t.Helper()
	server := map[bool]netip.Addr{true: server4, false: server6}[to.Addr().Is4()]
	s, in, out := &stream{}, from(t, w.host, to, netip.AddrPort{}), from(t, outNS, netip.AddrPortFrom(server, 0), netip.AddrPort{})
	go func() {
		for t.Context().Err() == nil {
			_, _ = out.WriteToUDPAddrPort([]byte("?"), to)
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		for b := make([]byte, 10); ; {
			if _, err := in.Read(b); err != nil {
				return
			}
			s.mu.Lock()
			s.answered = append(s.answered, time.Now())
			s.mu.Unlock()
		}
	}()
	eventually(t, "packets for "+to.String()+" come", func() error {
		if s.last().IsZero() {
			return errors.New("none")
		}
		return nil
	})
	return s
}

// ovs-vswitchd is killed, and a piece goes while it is away. It keeps the kernel's old flows for a while, until it has all rules again. The provider gives the piece to others once this
// forwarder says that it has the new table. So from then on nothing may come by the old one.
func TestForwarderVswitchdRestarts(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	routes(t, "h2")
	sends(t, w.host, portOf["h2"])
	all := map[forward.Grain]int32{}
	for i := range 50_000 {
		a := netip.AddrFrom4([4]byte{192, 0, 2, byte(10 + i/1000)})
		all[forward.Grain{Address: a, First: uint16(1024 + i%1000*64)}] = int32(1000 + i%500)
	}
	w.write(w.table(all, grains(w.number, 2048, public4, public6)))
	w.announce(true)
	goes, stays := w.comes(t, netip.AddrPortFrom(public4, 2050)), w.comes(t, netip.AddrPortFrom(public4, 1030))

	began := time.Now()
	run(t, "systemctl", "kill", "--signal=KILL", "h2-ovs-vswitchd")
	eventually(t, "it is away", func() error {
		if output("systemctl", "is-active", "h2-ovs-vswitchd") == "active\n" {
			return errors.New("it runs")
		}
		return nil
	})
	less := w.table(all)
	said := make(chan time.Time, 1)
	tries := 0
	var mu sync.Mutex
	go func() { // as the agent does
		for t.Context().Err() == nil {
			mu.Lock()
			tries++
			mu.Unlock()
			if in(w.edge, func() error {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				if _, err := w.linux[w.edge].Write(ctx, less); err != nil {
					return err
				}
				return w.linux[w.edge].Settled(ctx)
			}) == nil {
				said <- time.Now()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	time.Sleep(2 * time.Second)
	select {
	case <-said:
		t.Error("it says that the table is in effect, and Open vSwitch does not run")
	default:
	}
	run(t, "lab", "start", "h2", "ovs-vswitchd")
	var at time.Time
	select {
	case at = <-said:
	case <-time.After(time.Minute):
		t.Fatal("the table never gets into effect")
	}
	time.Sleep(time.Second)
	if last := goes.last(); last.After(at) {
		t.Errorf("a packet came by the old table %s after the forwarder said that it is gone", last.Sub(at))
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("in effect %s after the kill, at try %d. The last packet by the old table came %s before that. What stays had a gap of %s", at.Sub(began).Round(time.Millisecond), tries, at.Sub(goes.last()).Round(time.Millisecond), stays.gap(began).Round(time.Millisecond))
	if time.Since(stays.last()) > 200*time.Millisecond {
		t.Error("what did not change does not come any more")
	}
	if gap := stays.gap(began); gap > 500*time.Millisecond {
		t.Errorf("what did not change stood still for %s", gap)
	}
	if got := on(t, "h2", "ovs-appctl", "upcall/show"); !strings.Contains(got, "limit 200000") {
		t.Errorf("Open vSwitch has another limit of cached flows: %s", got)
	}
}

// A table that comes while Open vSwitch is away is the first one that it gets once it is back, and not the one of before.
func TestForwarderTableWhileVswitchdIsAway(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	routes(t, "h2")
	sends(t, w.host, portOf["h2"])
	w.write(w.table())
	w.announce(true)
	run(t, "lab", "stop", "h2", "ovs-vswitchd")
	eventually(t, "the agent says that it is away", func() error {
		return in(w.edge, func() error {
			if there, _ := w.linux[w.edge].There(t.Context()); there {
				return errors.New("its flows are there")
			}
			return nil
		})
	})
	err := in(w.edge, func() error {
		_, err := w.linux[w.edge].Write(w.ctx(), w.table(grains(w.number, 2048, public4, public6)))
		return err
	})
	if err == nil {
		t.Error("Open vSwitch does not run, and it says that the table is written")
	}
	run(t, "lab", "start", "h2", "ovs-vswitchd")
	w.comes(t, netip.AddrPortFrom(public4, 2050))
}

// Open vSwitch refuses one flow of many: the bridge stays as it was.
func TestRefusedFlow(t *testing.T) {
	newWorld(t)
	on(t, "h2", "ovs-vsctl", "add-br", "br-try", "--", "set", "bridge", "br-try", "protocols=OpenFlow15", "fail_mode=secure")
	t.Cleanup(func() { output("lab", "on", "h2", "ovs-vsctl", "del-br", "br-try") })
	b := vswitch.Open("/run/lab/hosts/h2", "br-try", nil, testr.New(t))
	t.Cleanup(b.Close)
	write := func(ports ...uint32) error {
		ctx, cancel := timeout(t, 10*time.Second)
		defer cancel()
		return b.Write(ctx, func() vswitch.Rules {
			return vswitch.Rules{Flows: func(yield func(vswitch.Flow) bool) {
				for _, p := range ports {
					do := vswitch.Goto(7)
					if p == 3 {
						do = vswitch.Goto(4) // from table 5, and no packet may go back
					}
					if !yield(vswitch.NewFlow(5, 10, 1, uint64(p), []vswitch.Field{vswitch.InPort(p)}, do)) {
						return
					}
				}
			}}
		}, nil)
	}
	has := func() (all []uint64) {
		ctx, cancel := timeout(t, 10*time.Second)
		defer cancel()
		flows, err := b.Flows(ctx, 1)
		must(t, err)
		for _, f := range flows {
			all = append(all, f.Value)
		}
		slices.Sort(all)
		return all
	}
	eventually(t, "the bridge", func() error { return write(1) })
	if err := write(2, 3, 4); err == nil {
		t.Error("a flow goes back to an earlier table, and nobody refuses it")
	}
	if got := has(); !slices.Equal(got, []uint64{1}) {
		t.Errorf("it had the flow 1, and after the refusal it has %v", got)
	}
	must(t, write(2, 4))
	if got := has(); !slices.Equal(got, []uint64{2, 4}) {
		t.Errorf("it has the flows %v", got)
	}
}

// A flood of pings to one shared address takes nothing from others.
func TestForwarderPings(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	routes(t, "h2")
	sends(t, w.host, portOf["h2"])
	w.write(w.table())
	w.announce(true)
	stays := w.comes(t, netip.AddrPortFrom(public4, 1030))
	dropped, began := w.dropped(), time.Now()
	out := output("ip", "netns", "exec", outNS, "ping", "-n", "-q", "-i", "0.001", "-c", "3000", "-W", "1", "-e", "1050", public4.String())
	took := time.Since(began).Seconds()
	n := regexp.MustCompile(`(\d+) received`).FindStringSubmatch(out)
	if n == nil {
		t.Fatal(out)
	}
	answered, _ := strconv.Atoi(n[1])
	got := dropped()
	t.Logf("%d of 3000 pings in %.1f s got an answer, and it dropped %v", answered, took, got)
	// An answer counts as the question does. At first there is a bit more, as Open vSwitch lets a second of it gather.
	if most := float64(forward.DefaultLimits.PingsEach) * (took + 2); answered < 100 || float64(answered) > most || got[forward.TooManyPings] < 1000 {
		t.Errorf("that is not the limit of %d a second", forward.DefaultLimits.PingsEach)
	}
	if gap := stays.gap(began); gap > 200*time.Millisecond {
		t.Errorf("others stood still for %s", gap)
	}
	eventually(t, "a ping after the flood", func() error { _, err := pingFrom(outNS, server4, public4, 1050); return err })
}

// The agent starts while Open vSwitch is away, so nobody knows what it has. Nobody may send to this forwarder before its flows are in.
func TestForwarderStartsWithoutVswitchd(t *testing.T) {
	w := newEdgeWorld(t, false)
	w.says(true)
	eventually(t, "the routes", func() error { // it says so just before
		if w.announced() == 0 {
			return errors.New("there are none")
		}
		return nil
	})
	w.edge.kill()
	run(t, "systemctl", "kill", "--signal=KILL", "h2-ovs-vswitchd")
	w.edge.start()
	eventually(t, "the routes go", func() error {
		if n := w.announced(); n > 0 {
			return fmt.Errorf("%d are there", n)
		}
		return nil
	})
	time.Sleep(3 * time.Second)
	if _, c, err := w.status(); err != nil || c.Status == metav1.ConditionTrue || w.announced() > 0 {
		t.Errorf("Open vSwitch does not run, and it says %+v, %v, with %d routes", c, err, w.announced())
	}
	run(t, "lab", "start", "h2", "ovs-vswitchd")
	eventually(t, "the routes come", func() error {
		if w.announced() == 0 {
			return errors.New("none")
		}
		if flows := on(t, "h2", "ovs-ofctl", "-O", "OpenFlow15", "dump-flows", "br-edge"); !strings.Contains(flows, "nw_dst="+public4.String()) {
			t.Errorf("it has a route, and not the flows:\n%s", flows)
		}
		return nil
	})
	w.says(true)
	w.e.getsOut()
}

// ovs-vswitchd goes, and comes back. What the kernel remembers still passes, and nothing new, until all flows are in again: with many pieces that takes seconds. So meanwhile the
// outside and the hosts have to take other forwarders.
func TestForwarderVswitchdAway(t *testing.T) {
	w := newEdgeWorld(t, false)
	const many = "a.many" // a host with 50 times all ports of an address, which are 50,400 pieces of 64
	w.create(&v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: many}, Spec: v1alpha1.TunnelHostSpec{Address: "10.9.0.77", Number: 77}})
	w.create(&v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: many}})
	w.edit(&v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: many}}, func(o client.Object) {
		for i := range 50 {
			for n := int32(1024); n < 1<<16; n *= 2 {
				s := &o.(*v1alpha1.HostPorts).Spec
				s.Pieces = append(s.Pieces, v1alpha1.HostPiece{Address: netip.AddrFrom4([4]byte{192, 0, 2, byte(100 + i)}).String(), First: n, Ports: n, Giving: int64(len(s.Pieces) + 1), Endpoint: "x", State: v1alpha1.PieceOpen})
			}
		}
	})
	flows := func() int {
		n := regexp.MustCompile(`flow_count=(\d+)`).FindStringSubmatch(output("lab", "on", "h2", "ovs-ofctl", "-O", "OpenFlow15", "dump-aggregate", "br-edge"))
		if n == nil {
			return 0
		}
		count, _ := strconv.Atoi(n[1])
		return count
	}
	eventually(t, "it has all flows", func() error {
		if n := flows(); n < 50_400 {
			return fmt.Errorf("%d", n)
		}
		return nil
	})
	w.says(true)
	all := flows()
	look := func() error {
		return ping("h1", dataplane.PublicAddress(w.tunnel.Spec.ForwarderNumber), 1000, "-I", "pub0", "-W", "0.2")
	}
	must(t, look())

	// away has ovs-vswitchd go, and start again after a while.
	away := func(t *testing.T, pause time.Duration) {
		began := time.Now()
		since := func() time.Duration { return time.Since(began).Round(10 * time.Millisecond) }
		run(t, "systemctl", "kill", "--signal=KILL", "h2-ovs-vswitchd")
		started := make(chan struct{})
		go func() {
			defer close(started)
			time.Sleep(pause)
			for output("systemctl", "is-active", "h2-ovs-vswitchd") == "active\n" {
				time.Sleep(20 * time.Millisecond)
			}
			run(t, "lab", "start", "h2", "ovs-vswitchd")
		}()
		var route, answer time.Duration
		eventually(t, "the outside and the hosts hear it", func() error {
			if route == 0 && w.announced() == 0 {
				route = since()
			}
			if answer == 0 && look() != nil {
				answer = since()
			}
			if route == 0 || answer == 0 {
				return errors.New("not yet")
			}
			return nil
		})
		<-started
		eventually(t, "the routes come", func() error {
			if w.announced() == 0 {
				return errors.New("none")
			}
			return nil
		})
		back := since()
		if n := flows(); n < all {
			t.Errorf("it has a route, and only %d of %d flows", n, all)
		}
		t.Logf("%d flows: the routes went after %s, the hosts got no answer from %s on, and the routes came after %s", all, route, answer, back)
		if most := 3 * time.Second; route > most || answer > most {
			t.Errorf("that is later than %s", most)
		}
		w.e.getsOut()
		eventually(t, "the hosts get answers again", look)
	}
	t.Run("it starts again at once", func(t *testing.T) { away(t, 0) })
	t.Run("it is away for 5 s", func(t *testing.T) { away(t, 5*time.Second) })
	t.Run("and the agent knows all only from the flows", func(t *testing.T) {
		w.stop() // the provider
		w.edge.kill()
		w.edge.start()
		time.Sleep(2 * time.Second)
		away(t, 0)
	})
}
