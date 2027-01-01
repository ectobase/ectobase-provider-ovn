// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Two VPCs with the same ranges and addresses. Each VM reaches those of its own VPC, on the same host and
// on another, in the same subnet and in the next one.
func TestVPCs(t *testing.T) {
	w := newWorld(t)
	began := time.Now()
	guests := map[string]*vm{}
	for _, vpc := range []string{"a", "b"} {
		for _, g := range []struct {
			name, subnet, host string
			n                  int32
		}{{"1", "one", "h1", 11}, {"2", "one", "h2", 12}, {"3", "two", "h2", 13}, {"4", "one", "h1", 14}} {
			if vpc == "b" && g.name == "3" {
				continue
			}
			guests[vpc+g.name] = w.boot(types.UID(vpc), g.subnet, vpc+g.name, g.n, g.host)
			guests[vpc+g.name].place()
		}
	}
	w.apply()
	for _, c := range [][3]string{
		{"a1", "a2", "vm-a2"}, {"a1", "a3", "vm-a3"}, {"a1", "a4", "vm-a4"}, {"a3", "a1", "vm-a1"}, {"a2", "a3", "vm-a3"},
		{"b1", "a2", "vm-b2"}, {"b2", "a1", "vm-b1"}, {"b1", "a4", "vm-b4"}, {"b1", "a3", "nobody"},
	} {
		guests[c[0]].reaches(guests[c[1]], c[2])
	}
	noErrors(t, began)
}

// A subnet with one family, and one with the other.
func TestOneFamily(t *testing.T) {
	w := newWorld(t)
	v := w.vpcs["a"]
	v.Subnets = []v1alpha1.SubnetState{v.Subnets[0], v.Subnets[1]}
	v.Subnets[0].IPv6, v.Subnets[1].IPv4 = "", ""
	w.vpcs["a"] = v
	began := time.Now()
	for i, subnet := range []string{"one", "two"} {
		x, y := w.boot("a", subnet, subnet+"1", 11, "h1"), w.boot("a", subnet, subnet+"2", 12, "h2")
		x.place()
		y.place()
		w.apply()
		x.reaches(y, y.ns)
		if x.v4.IsValid() != (i == 0) || x.v6.IsValid() != (i == 1) {
			t.Fatal("not one family")
		}
	}
	noErrors(t, began)
}

// A port opens only for the attachment and the host that the Endpoint names.
func TestClosedUntilPlaced(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	y.place()
	for _, c := range []struct {
		name  string
		place *v1alpha1.Place
	}{
		{"no place", nil},
		{"another attachment", &v1alpha1.Place{Host: "h1", Attachment: "earlier"}},
		{"another host", &v1alpha1.Place{Host: "h2", Attachment: x.attached}},
	} {
		e := w.vpcs["a"].Endpoints["a1"]
		e.Place = c.place
		w.vpcs["a"].Endpoints["a1"] = e
		w.apply()
		// As a VMM does when it opens the tap.
		run(t, "ip", "-n", "h1", "link", "set", x.tap, "up")
		if got := x.ask(y.v4); got != "nobody" {
			t.Errorf("%s: %s answers", c.name, got)
		}
		if got := y.ask(x.v6); got != "nobody" {
			t.Errorf("%s: %s answers", c.name, got)
		}
	}
	x.place()
	w.apply()
	x.reaches(y, y.ns)
}

// From the moment in which Close returns, no packet gets through, whatever of OVN hangs, and also if a VMM
// opens the tap again.
func TestClose(t *testing.T) {
	for _, hangs := range []string{"nothing", "ovn-controller", "ovn-northd"} {
		t.Run(hangs+" hangs", func(t *testing.T) {
			w := newWorld(t)
			x, y, z := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("a", "one", "a4", 14, "h1")
			x.place()
			y.place()
			z.place()
			w.apply()
			from, to, local, others := x.sendTo(y), y.sendTo(x), x.sendTo(z), y.sendTo(z)
			for _, f := range []*flow{from, to, local, others} {
				f.starts(t)
			}
			old := w.state("h1")
			if hangs != "nothing" {
				freeze(t, "h1", hangs)
			}
			began := time.Now()
			must(t, w.locals["h1"].Close(w.ctx(), x.attached, x.tap))
			closed := time.Now()
			t.Logf("closed after %v", closed.Sub(began))
			if d := closed.Sub(began); d > 100*time.Millisecond {
				t.Errorf("it took %v", d)
			}
			run(t, "ip", "-n", "h1", "link", "set", x.tap, "up")
			time.Sleep(500 * time.Millisecond)
			if a, b, c := from.after(closed), to.after(closed), local.after(closed); a+b+c > 0 {
				t.Errorf("after it was closed, %d packets came from the VM to another host, %d to it, and %d to a VM on the same host", a, b, c)
			}
			if gap := others.gap(began); gap > 100*time.Millisecond {
				t.Errorf("the others did not hear each other for %v", gap)
			}
			thaw("h1", hangs)
			// An Apply that began with what was true before.
			_, err := w.locals["h1"].Apply(w.ctx(), old)
			must(t, err)
			must(t, w.locals["h1"].Settled(w.ctx()))
			run(t, "ip", "-n", "h1", "link", "set", x.tap, "up")
			time.Sleep(200 * time.Millisecond)
			if n := from.after(closed) + to.after(closed); n > 0 {
				t.Errorf("an Apply opened it again: %d packets", n)
			}
		})
	}
}

// Open vSwitch does not answer: Close may not say that the port is closed, but the VM is silent. An order
// of an Apply that is still on its way does not open the port afterwards.
func TestCloseWithoutOpenVSwitch(t *testing.T) {
	for _, hangs := range []string{"ovs-vswitchd", "ovsdb-ovs"} {
		t.Run(hangs, func(t *testing.T) {
			w := newWorld(t)
			x, y, z := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("a", "one", "a4", 14, "h1")
			x.place()
			y.place()
			w.apply()
			from := x.sendTo(y)
			from.starts(t)
			freeze(t, "h1", hangs)
			short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			z.place()
			go func() { _, _ = w.locals["h1"].Apply(short, w.state("h1")) }() // it wants to open a4
			time.Sleep(100 * time.Millisecond)
			began := time.Now()
			for _, g := range []*vm{x, z} {
				if err := w.locals["h1"].Close(short, g.attached, g.tap); err == nil {
					t.Errorf("Open vSwitch did not say that the port of %s is closed", g.name)
				}
			}
			if n := from.after(began.Add(50 * time.Millisecond)); n > 0 {
				t.Errorf("the tap is not down: %d packets", n)
			}
			thaw("h1", hangs)
			for _, g := range []*vm{x, z} {
				must(t, w.locals["h1"].Close(w.ctx(), g.attached, g.tap))
				run(t, "ip", "-n", "h1", "link", "set", g.tap, "up")
			}
			closed := time.Now()
			w.apply("h2")
			if got := z.ask(y.v4); got != "nobody" {
				t.Errorf("a4 is open: %s answers", got)
			}
			if n := from.after(closed); n > 0 {
				t.Errorf("%d packets after it was closed", n)
			}
		})
	}
}

// h2 drops h1, for whatever reason: from Settled on nothing gets through, neither to it nor from it.
func TestDrop(t *testing.T) {
	w := newWorld(t)
	x, y, z := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("a", "one", "a4", 14, "h2")
	x.place()
	y.place()
	z.place()
	w.apply()
	from, to, others := x.sendTo(y), y.sendTo(x), y.sendTo(z)
	for _, f := range []*flow{from, to, others} {
		f.starts(t)
	}
	h := w.hosts["h1"]
	h.DroppedFor = []string{"some attachment"}
	w.hosts["h1"] = h
	began := time.Now()
	w.apply("h2")
	settled := time.Now()
	t.Logf("in effect after %v", settled.Sub(began))
	time.Sleep(500 * time.Millisecond)
	if a, b := from.after(settled), to.after(settled); a+b > 0 {
		t.Errorf("%d packets from the dropped host, %d to it", a, b)
	}
	if gap := others.gap(began); gap > 100*time.Millisecond {
		t.Errorf("two VMs of the receiver did not hear each other for %v", gap)
	}
	h.DroppedFor = nil
	w.hosts["h1"] = h
	w.apply("h2")
	from.starts(t)
	to.starts(t)
}

// The kernel remembers a flow for each connection. It still takes packets by these when OVN says that the
// host is dropped.
func TestDropWithManyConnections(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	// With the last tunnel Open vSwitch forgets all flows at once. So there is one more.
	w.hosts["other"] = v1alpha1.TunnelHostSpec{Address: "10.9.0.250"}
	w.apply()
	on(t, "h2", "ovs-appctl", "upcall/disable-megaflows") // as rules with ports in them do
	t.Cleanup(func() { output("lab", "on", "h2", "ovs-appctl", "upcall/enable-megaflows") })
	const connections = 60000
	sink := y.socket(":0")
	port := sink.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	var last atomic.Int64
	go func() {
		for b := make([]byte, 8); ; {
			if _, _, err := sink.ReadFromUDPAddrPort(b); err != nil {
				return
			}
			last.Store(time.Now().UnixNano())
		}
	}()
	var raw int
	x.inside(func() (err error) {
		raw, err = unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_UDP)
		return err
	})
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		defer func() { _ = unix.Close(raw) }()
		to := &unix.SockaddrInet4{Addr: y.v4.As4()}
		p := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, 0), port)
		p = append(p, 0, 12, 0, 0, 'm', 'a', 'n', 'y')
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			binary.BigEndian.PutUint16(p, uint16(1024+i%connections))
			_ = unix.Sendto(raw, p, 0, to)
			if i%30 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	time.Sleep(9 * time.Second)
	flows := on(t, "h2", "ovs-appctl", "upcall/show")
	h := w.hosts["h1"]
	h.DroppedFor = []string{"some attachment"}
	w.hosts["h1"] = h
	began := time.Now()
	w.apply("h2")
	settled := time.Now()
	time.Sleep(time.Second)
	end := time.Unix(0, last.Load())
	t.Logf("last packet after %v, in effect after %v, with\n%s", end.Sub(began), settled.Sub(began), flows)
	if end.Sub(settled) > 5*time.Millisecond {
		t.Errorf("packets came for %v after it was in effect", end.Sub(settled))
	}
}

// The second run is on h2, with the same Endpoint. It opens in the moment in which it becomes the place,
// and the first one closes.
func TestMove(t *testing.T) {
	w := newWorld(t)
	old, y, z := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h1"), w.boot("a", "two", "a3", 13, "h2")
	old.place()
	y.place()
	z.place()
	target := w.boot("a", "one", "a1@2", 11, "h2")
	w.apply()
	y.reaches(target, old.ns)
	z.reaches(target, old.ns)
	if got := target.ask(y.v4); got != "nobody" {
		t.Errorf("the target is open: %s answers", got)
	}
	before := old.sendTo(z)
	before.starts(t)
	from, near, far := target.sendTo(z), y.sendTo(target), z.sendTo(target)
	began := time.Now()
	target.place()
	w.apply()
	settled := time.Now()
	for _, f := range []*flow{from, near, far} {
		f.starts(t)
	}
	t.Logf("first packet from the VM after %v, to it from the host that it left after %v, from the new one after %v. In effect everywhere after %v",
		from.first().Sub(began), near.first().Sub(began), far.first().Sub(began), settled.Sub(began))
	for _, g := range []*vm{y, z} {
		g.reaches(target, target.ns)
	}
	target.reaches(y, y.ns)
	if n := before.after(settled); n > 0 {
		t.Errorf("%d packets of the old run", n)
	}
}

// The host that a VM leaves has to find the way to it. northd writes the new place, and ovn-controller, as it
// lets go of the port, writes none, into the same row. Here both write while the database does not answer, and
// it takes ovn-controller, which connected last, last.
func TestMoveWithSlowDatabase(t *testing.T) {
	w := newWorld(t)
	old, near := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h1")
	old.place()
	near.place()
	target := w.boot("a", "one", "a1@2", 11, "h2")
	run(t, "lab", "stop", "h1", "ovn-controller")
	run(t, "lab", "start", "h1", "ovn-controller")
	w.apply()
	near.reaches(old, old.ns)
	target.place()
	freeze(t, "h1", "ovsdb-sb")
	time.AfterFunc(300*time.Millisecond, func() { thaw("h1", "ovsdb-sb") })
	w.apply()
	near.reaches(target, target.ns)
}

// Whatever is restarted, a closed port stays closed, and open ones go on.
func TestRestarts(t *testing.T) {
	w := newWorld(t)
	x, y, shut := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2"), w.boot("a", "one", "a4", 14, "h1")
	x.place()
	y.place()
	shut.place()
	w.apply()
	must(t, w.locals["h1"].Close(w.ctx(), shut.attached, shut.tap))
	delete(w.taps["h1"], shut.attached)
	run(t, "ip", "-n", "h1", "link", "set", shut.tap, "up")
	w.apply("h1")
	from, to, bad := x.sendTo(y), y.sendTo(x), shut.sendTo(y)
	from.starts(t)
	to.starts(t)
	restart := func(program string) func() {
		return func() {
			run(t, "lab", "stop", "h1", program)
			run(t, "lab", "start", "h1", program)
		}
	}
	for _, c := range []struct {
		name string
		gap  time.Duration
		do   func()
	}{
		{"the agent", 50 * time.Millisecond, func() { w.connect("h1") }},
		{"ovn-controller", 100 * time.Millisecond, restart("ovn-controller")},
		{"ovn-northd", 100 * time.Millisecond, restart("ovn-northd")},
		{"ovsdb-nb", 100 * time.Millisecond, restart("ovsdb-nb")},
		{"ovsdb-sb", 100 * time.Millisecond, restart("ovsdb-sb")},
		{"ovsdb-ovs", 100 * time.Millisecond, restart("ovsdb-ovs")},
		// nix/images/start.sh keeps the flows of the kernel until ovn-controller has filled it again.
		{"ovs-vswitchd", time.Second, restart("ovs-vswitchd")},
	} {
		began := time.Now()
		c.do()
		w.apply("h1")
		time.Sleep(300 * time.Millisecond)
		from.starts(t)
		to.starts(t)
		a, b := from.gap(began), to.gap(began)
		t.Logf("restart of %s: in the longest gap %v from the VM, %v to it", c.name, a, b)
		if max(a, b) > c.gap {
			t.Errorf("that is more than %v", c.gap)
		}
		if n := bad.after(began); n > 0 {
			t.Errorf("the closed port is open: %d packets", n)
		}
	}
}

// A rollout of the chart: Open vSwitch goes with its database, and comes back seconds later, on one host after the other.
// Meanwhile the kernel goes on with the connections that it knows: those whose second packet had an answer. The first ones have
// kernel flows of their own.
func TestOpenVSwitchRollout(t *testing.T) {
	for _, groups := range []bool{false, true} {
		t.Run(fmt.Sprintf("groups %v", groups), func(t *testing.T) {
			w := newWorld(t)
			x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "two", "a2", 12, "h2")
			for _, g := range []*vm{x, y} {
				g.place()
				w.limits[g.attached] = ovnlocal.Limit{Mbits: 1000, Connections: 8000} // the default for one vCPU
			}
			if groups {
				w.group("a", "x", v1alpha1.GroupStateSpec{Ingress: rule("y", ""), LimitsEgress: true, Egress: rule("y", "")})
				w.group("a", "y", v1alpha1.GroupStateSpec{Ingress: rule("x", "")})
				x.joins("x")
				y.joins("y")
			}
			w.apply()
			flows := map[string]*flow{"UDP from h1": x.sendTo(y), "UDP from h2": y.sendTo(x)}
			pings := map[string]func() string{}
			for _, a := range [][2]netip.Addr{{x.v4, y.v4}, {x.v6, y.v6}} {
				flows["TCP to "+a[1].String()] = x.talk(y, a[1], false)
				flows["TCP to "+a[0].String()] = y.talk(x, a[0], false)
				pings[a[1].String()] = x.pingAll(a[1])
				pings[a[0].String()] = y.pingAll(a[0])
			}
			for _, f := range flows {
				f.starts(t)
			}
			time.Sleep(time.Second) // the pings too

			began := time.Now()
			for _, h := range []string{"h2", "h1"} {
				run(t, "lab", "stop", h, "ovs-vswitchd")
				run(t, "lab", "stop", h, "ovsdb-ovs")
				time.Sleep(2 * time.Second)
				run(t, "lab", "start", h, "ovsdb-ovs")
				run(t, "lab", "start", h, "ovs-vswitchd")
			}
			w.apply()
			t.Logf("after %v all is in effect again", time.Since(began).Round(time.Millisecond))
			for name, f := range flows {
				f.starts(t)
				// A limited VM can send next to nothing from when OVN has put the meters back until the kernel's flows are made
				// anew: these name the meters by numbers, and the numbers may have changed. TCP needs a moment more.
				// Gaps of up to 0.62 s were seen: https://github.com/ectobase/ectobase-provider-ovn/issues/29
				if gap := f.gap(began); gap > time.Second {
					t.Errorf("%s: nothing for %v", name, gap)
				}
			}
			for to, end := range pings {
				if lost := end(); lost != "" {
					t.Errorf("pings to %s without an answer: %s", to, lost)
				}
			}
		})
	}
}

// The database comes back empty. Settled must not say that all is in effect, though OVN says so.
func TestEmptyDatabase(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	w.apply()
	for _, db := range []string{"nb", "sb"} {
		run(t, "lab", "stop", "h1", "ovsdb-"+db)
		file := "/run/lab/hosts/h1/" + db + ".db"
		// The second line of the file is a record with the schema alone: an empty database.
		run(t, "bash", "-c", "head -n 2 "+file+" > /run/empty && mv /run/empty "+file)
		run(t, "lab", "start", "h1", "ovsdb-"+db)
		short, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := w.locals["h1"].Settled(short); err == nil {
			t.Errorf("%s is empty, and all is in effect", db)
		} else {
			t.Log(err)
		}
		cancel()
		w.apply("h1")
		x.reaches(y, y.ns)
	}
}

// The host's containers start again with new databases, and the VMs run on. ovn-controller starts once
// they are filled, and nobody notices.
func TestStartWithEmptyDatabases(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	w.apply()
	from, to := x.sendTo(y), y.sendTo(x)
	from.starts(t)
	to.starts(t)
	began := time.Now()
	programs := []string{"ovn-controller", "ovn-northd", "ovsdb-nb", "ovsdb-sb"}
	for _, p := range programs {
		run(t, "lab", "stop", "h1", p)
	}
	for _, db := range []string{"nb", "sb"} {
		file := "/run/lab/hosts/h1/" + db + ".db"
		run(t, "bash", "-c", "head -n 2 "+file+" > /run/empty && mv /run/empty "+file)
	}
	for _, p := range programs[1:] {
		run(t, "lab", "start", "h1", p)
	}
	for _, db := range []string{"nb", "sb"} {
		run(t, "bash", "-c", "until [ -S /run/lab/hosts/h1/"+db+".sock ]; do sleep 0.02; done")
	}
	w.connect("h1")
	_, err := w.locals["h1"].Apply(w.ctx(), w.state("h1"))
	must(t, err)
	must(t, w.locals["h1"].Filled(w.ctx()))
	filled := time.Now()
	run(t, "lab", "start", "h1", "ovn-controller")
	must(t, w.locals["h1"].Settled(w.ctx()))
	time.Sleep(300 * time.Millisecond)
	from.starts(t)
	to.starts(t)
	a, b := from.gap(began), to.gap(began)
	t.Logf("filled after %v. In the longest gap %v from the VM, %v to it", filled.Sub(began), a, b)
	if max(a, b) > 200*time.Millisecond {
		t.Error("that is too long")
	}
}

// A VPC that cannot be written keeps what is still right of it, and loses what is not. Another VPC, and a
// drop, get in effect as ever, also after a restart of the agent.
func TestBrokenVPC(t *testing.T) {
	for name, spoil := range map[string]func(*ovnlocal.VPC){
		"it makes no sense": func(v *ovnlocal.VPC) { v.Subnets[1].IPv4 = "10.0.2.0/99" },
		"the database refuses it": func(v *ovnlocal.VPC) {
			v.Subnets = append(v.Subnets, v1alpha1.SubnetState{UID: "b-one", Number: 1_000_005, IPv4: "10.0.3.0/24"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			h1 := func() {
				t.Helper()
				wrong, err := w.locals["h1"].Apply(w.ctx(), w.state("h1"))
				must(t, err)
				if len(wrong.VPCs) != 1 || wrong.VPCs["a"] == nil || wrong.Ports != nil {
					t.Fatalf("wrong is %+v", wrong)
				}
				must(t, w.locals["h1"].Settled(w.ctx()))
			}
			x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
			here, there := w.boot("a", "one", "a3", 13, "h1"), w.boot("a", "one", "a4", 14, "h2")
			other, member := w.boot("b", "one", "b1", 11, "h1"), w.boot("a", "one", "a6", 16, "h1")
			for _, g := range []*vm{x, y, here, there, other, member} {
				g.place()
			}
			w.group("a", "g", v1alpha1.GroupStateSpec{Ingress: append(rule("", "0.0.0.0/0"), rule("", "::/0")...)})
			member.joins("g")
			w.apply()
			from, to, revoked := x.sendTo(y), y.sendTo(x), y.sendTo(member)
			revoked.starts(t)
			from.starts(t)
			to.starts(t)
			x.reaches(there, there.ns)
			here.reaches(y, y.ns)

			right := w.vpcs["a"]
			began := time.Now()
			bad := right
			bad.Subnets = slices.Clone(right.Subnets)
			spoil(&bad)
			bad.Groups = map[string]v1alpha1.GroupStateSpec{"g": {}}
			w.vpcs["a"] = bad
			delete(bad.Endpoints, "a4")
			delete(bad.Endpoints, "a3")
			late, more := w.boot("a", "one", "a5", 15, "h2"), w.boot("b", "one", "b2", 12, "h2")
			late.place()
			more.place()
			w.vpcs["a"] = right
			w.apply("h2")
			w.vpcs["a"] = bad
			for range 2 {
				h1()
				ended := time.Now()
				other.reaches(more, more.ns)
				if n := revoked.after(ended.Add(100 * time.Millisecond)); n > 0 {
					t.Errorf("a right was taken away, and %d packets come in", n)
				}
				x.reaches(late, "nobody")
				for _, name := range []string{here.name, there.name} {
					if left := on(t, "h1", "ovn-nbctl", "--columns=name", "--bare", "find", "Logical_Switch_Port", "name="+name); strings.TrimSpace(left) != "" {
						t.Errorf("OVN still has the address of %s", name)
					}
				}
				if strings.Contains(on(t, "h1", "ovs-vsctl", "list-ports", "br-int"), here.tap) {
					t.Error("the port of a3 is there, and nobody wants it")
				}
				w.connect("h1") // as after a restart
			}
			if a, b := from.gap(began), to.gap(began); max(a, b) > 200*time.Millisecond {
				t.Errorf("what was right was silent for %v and %v", a, b)
			}

			// Its number got another owner.
			moved := bad
			moved.Number += 8
			w.vpcs["a"] = moved
			h1()
			x.reaches(y, "nobody")
			if left := on(t, "h1", "ovn-nbctl", "--columns=name", "--bare", "find", "Logical_Router", "name=a"); strings.TrimSpace(left) != "" {
				t.Errorf("the router with the old number is there: %s", left)
			}

			// It is right again.
			w.vpcs["a"] = right
			w.apply("h1")
			x.reaches(y, y.ns)
			x.reaches(late, late.ns)

			// Broken again. A port closes on order, and a drop gets in effect.
			w.vpcs["a"] = bad
			h1()
			x.reaches(y, y.ns)
			must(t, w.locals["h1"].Close(w.ctx(), x.attached, x.tap))
			closed := time.Now()
			run(t, "ip", "-n", "h1", "link", "set", x.tap, "up")
			h := w.hosts["h2"]
			h.DroppedFor = []string{"some attachment"}
			w.hosts["h2"] = h
			h1()
			other.reaches(more, "nobody")
			if a, b := from.after(closed), to.after(closed); a+b > 0 {
				t.Errorf("after it was closed, %d packets came from the VM, and %d to it", a, b)
			}
		})
	}
}

// A VM without any address gets them from its own host, and a route.
func TestDHCP(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "two", "a3", 13, "h2")
	x.place()
	y.place()
	w.apply()
	x.lease()
	x.reaches(y, y.ns)
}

// lease takes the addresses away from a guest, and waits until it has all of them again, and its routes,
// from router advertisements and DHCP.
func (g *vm) lease() {
	g.w.t.Helper()
	if wrong := g.leased(); wrong != "" {
		g.w.t.Fatal(wrong)
	}
}

// leased says what is missing after 20 seconds.
func (g *vm) leased() string {
	x, t := g, g.w.t
	t.Helper()
	log, _ := g.client()
	want := []string{x.v4.String() + "/24", x.v6.String() + "/", "mtu 1500", "default via 10.0.1.1", "default via fe80::"}
	var got string
	for range 100 {
		got = run(t, "ip", "-n", x.ns, "addr", "show", "dev", "eth0") + run(t, "ip", "-n", x.ns, "route") + run(t, "ip", "-n", x.ns, "-6", "route")
		missing := 0
		for _, s := range want {
			if !strings.Contains(got, s) {
				missing++
			}
		}
		if missing == 0 {
			return ""
		}
		time.Sleep(200 * time.Millisecond)
	}
	said, _ := os.ReadFile(log)
	return fmt.Sprintf("not all of %q in:\n%s\n%s", want, got, said)
}

// client takes the addresses away from a guest, and starts its DHCP client anew, without the leases of an earlier one. It returns the client's
// log, and where it writes the DNS servers that it learned, in the files v4 and v6.
func (g *vm) client() (log, learned string) {
	x, t := g, g.w.t
	t.Helper()
	if g.release != nil {
		g.release()
	}
	run(t, "ip", "-n", x.ns, "addr", "flush", "dev", "eth0", "scope", "global")
	run(t, "ip", "-n", x.ns, "route", "flush", "default")
	dir := t.TempDir()
	log, learned = filepath.Join(dir, "log"), filepath.Join(dir, "learned")
	must(t, os.Mkdir(learned, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "hook"), []byte(`#!/bin/sh
cd "`+learned+`" || exit
case $reason in
BOUND | RENEW | REBIND | REBOOT) echo "$new_domain_name_servers" > v4 ;;
BOUND6 | RENEW6 | REBIND6 | REBOOT6) echo "$new_dhcp6_name_servers" > v6 ;;
esac
`), 0o700)) //nolint:gosec // it is a program
	client := exec.Command("ip", "netns", "exec", x.ns, "unshare", "-m", "sh", "-c",
		"mkdir -p /run/dhcpcd /var/lib/dhcpcd; mount -t tmpfs t /run/dhcpcd; mount -t tmpfs t /var/lib/dhcpcd; exec dhcpcd -f /dev/null -B -d --noarp --script "+filepath.Join(dir, "hook")+" eth0")
	out, err := os.Create(log) //nolint:gosec // in our own directory
	must(t, err)
	client.Stdout, client.Stderr = out, out
	must(t, client.Start())
	g.renew = func() { must(t, client.Process.Signal(unix.SIGUSR1)) }
	g.release = sync.OnceFunc(func() { _ = client.Process.Signal(unix.SIGTERM); _ = client.Wait(); _ = out.Close() }) // it gives everything back
	t.Cleanup(g.release)
	return log, learned
}

// What a VM sends to all reaches nobody, neither on another host nor on its own.
func TestNoBroadcast(t *testing.T) {
	w := newWorld(t)
	x, near, far := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a4", 14, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	near.place()
	far.place()
	w.apply()
	x.reaches(near, near.ns)
	got := map[string]func() []string{near.ns: near.flooded(), far.ns: far.flooded()}
	run(t, "ip", "-n", x.ns, "route", "add", "224.0.0.0/4", "dev", "eth0")
	for _, to := range []string{"255.255.255.255:9", "10.0.1.255:9", "224.0.0.251:9", "239.1.1.1:9", "[ff02::fb%eth0]:9", "[ff05::1%eth0]:9"} {
		x.inside(func() error {
			c, err := net.Dial("udp", to)
			if err == nil {
				_, err = c.Write([]byte("to all"))
				_ = c.Close()
			}
			return err
		})
	}
	time.Sleep(300 * time.Millisecond)
	for who, packets := range got {
		for _, p := range packets() {
			t.Errorf("%s got a packet that was for all: %s", who, p)
		}
	}
	// ARP and ND still work.
	run(t, "ip", "-n", x.ns, "neigh", "flush", "all")
	x.reaches(far, far.ns)
	x.reaches(near, near.ns)
}

// noErrors looks for what OVN only writes to its log: a match with a mistake is just missing.
func noErrors(t *testing.T, since time.Time) {
	t.Helper()
	log := output("journalctl", "--output=cat", "--no-pager", fmt.Sprintf("--since=@%.3f", float64(since.UnixMilli())/1000), "--unit=h?-ovn-*")
	if log == "" || strings.Contains(log, "No entries") {
		t.Error("no log")
	}
	for line := range strings.Lines(log) {
		for _, bad := range []string{"|ERR|", "error parsing", "Unknown chassis", "Duplicate"} {
			if strings.Contains(line, bad) {
				t.Errorf("OVN: %s", line)
			}
		}
	}
}

func freeze(t *testing.T, host, program string) {
	t.Helper()
	run(t, "systemctl", "kill", "--signal=STOP", host+"-"+program)
	t.Cleanup(func() { thaw(host, program) })
}

func thaw(host, program string) {
	if program != "nothing" {
		output("systemctl", "kill", "--signal=CONT", host+"-"+program)
	}
}
