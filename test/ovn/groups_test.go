// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// group makes a security group of a VPC, or changes it.
func (w *world) group(vpc types.UID, name string, g v1alpha1.GroupStateSpec) {
	v := w.vpcs[vpc]
	v.Groups = maps.Clone(v.Groups)
	if v.Groups == nil {
		v.Groups = map[string]v1alpha1.GroupStateSpec{}
	}
	v.Groups[name] = g
	w.vpcs[vpc] = v
}

// joins gives the interface of a guest these groups, and no others.
func (g *vm) joins(groups ...string) {
	e := g.w.vpcs[g.vpc].Endpoints[g.name]
	e.Groups = groups
	g.w.vpcs[g.vpc].Endpoints[g.name] = e
}

func rule(group, prefix string, ports ...v1alpha1.PortRange) []v1alpha1.GroupRule {
	return []v1alpha1.GroupRule{{Group: group, Prefix: prefix, Ports: ports}}
}

func on80(protocol string) v1alpha1.PortRange {
	return v1alpha1.PortRange{Protocol: protocol, Port: 80}
}

// listen accepts TCP on a port of the guest, and answers a line with the guest's name.
func (g *vm) listen(ports ...int) {
	for _, port := range ports {
		var l net.Listener
		g.inside(func() (err error) { l, err = net.Listen("tcp", fmt.Sprintf(":%d", port)); return err })
		g.w.t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte(g.ns))
				_ = c.Close()
			}
		}()
	}
}

// probes are what the tests try, each with IPv4 and IPv6.
var probes = []string{"tcp 80", "tcp 81", "tcp 6005", "udp 7", "ping"}

// gets says which of the probes get from a guest to another one, such as "tcp 80 IPv4". They run side by side.
func (g *vm) gets(to *vm) []string {
	g.w.t.Helper()
	var mu sync.Mutex
	var wg sync.WaitGroup
	var through []string
	for _, p := range probes {
		for _, family := range []string{"IPv4", "IPv6"} {
			at := map[string]netip.Addr{"IPv4": to.v4, "IPv6": to.v6}[family]
			kind, port, _ := strings.Cut(p, " ")
			try := func() bool {
				switch kind {
				case "ping":
					return exec.Command("ip", "netns", "exec", g.ns, "ping", "-c1", "-W1", at.String()).Run() == nil
				case "udp":
					return g.ask(at) == to.ns
				}
				var c net.Conn
				var err error
				g.inside(func() error {
					c, err = net.DialTimeout("tcp", net.JoinHostPort(at.String(), port), time.Second)
					return nil
				})
				if err != nil {
					return false
				}
				defer func() { _ = c.Close() }()
				_ = c.SetReadDeadline(time.Now().Add(time.Second))
				b, _ := io.ReadAll(c)
				return string(b) == to.ns
			}
			wg.Go(func() {
				if try() {
					mu.Lock()
					defer mu.Unlock()
					through = append(through, p+" "+family)
				}
			})
		}
	}
	wg.Wait()
	slices.Sort(through)
	return through
}

// sees fails unless exactly these probes get through. "*" stands for both families.
func (g *vm) sees(to *vm, want ...string) {
	g.w.t.Helper()
	var all []string
	for _, w := range want {
		if p, both := strings.CutSuffix(w, " *"); both {
			all = append(all, p+" IPv4", p+" IPv6")
		} else {
			all = append(all, w)
		}
	}
	slices.Sort(all)
	if got := g.gets(to); !slices.Equal(got, all) {
		g.w.t.Errorf("from %s to %s get %q, not %q", g.ns, to.ns, got, all)
	}
}

var everything = []string{"tcp 80 *", "tcp 81 *", "tcp 6005 *", "udp 7 *", "ping *"}

// groupsWorld has web and other on h1, db on h2 in another subnet, and a VM of another customer with the
// addresses of web.
func groupsWorld(t *testing.T) (w *world, web, db, other, stranger *vm) {
	w = newWorld(t)
	web, db = w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "two", "a2", 12, "h2")
	other, stranger = w.boot("a", "one", "a3", 13, "h1"), w.boot("b", "one", "b1", 11, "h2")
	for _, g := range []*vm{web, db, other, stranger} {
		g.place()
		g.listen(80, 81, 6005)
	}
	return w, web, db, other, stranger
}

// Each kind of rule, for both families.
func TestGroupRules(t *testing.T) {
	w, web, db, other, stranger := groupsWorld(t)
	began := time.Now()
	w.apply()
	web.sees(db, everything...)
	db.sees(other, everything...)
	w.group("a", "web", v1alpha1.GroupStateSpec{})
	web.joins("web")
	db.joins("db")
	w.apply()
	web.sees(db) // there is no group db: nothing gets in
	for name, c := range map[string]struct {
		rules []v1alpha1.GroupRule
		want  []string
	}{
		"no rules":             {nil, nil},
		"a group":              {rule("web", ""), everything},
		"a port":               {rule("web", "", on80("TCP")), []string{"tcp 80 *"}},
		"some ports":           {rule("web", "", v1alpha1.PortRange{Protocol: "TCP", Port: 81, EndPort: 6010}, v1alpha1.PortRange{Protocol: "UDP", Port: 7}), []string{"tcp 81 *", "tcp 6005 *", "udp 7 *"}},
		"a port and a range":   {rule("web", "", on80("TCP"), v1alpha1.PortRange{Protocol: "TCP", Port: 6000, EndPort: 6010}), []string{"tcp 80 *", "tcp 6005 *"}},
		"all of TCP":           {rule("web", "", v1alpha1.PortRange{Protocol: "TCP"}), []string{"tcp 80 *", "tcp 81 *", "tcp 6005 *"}},
		"ICMP":                 {rule("web", "", v1alpha1.PortRange{Protocol: "ICMP"}), []string{"ping *"}},
		"a prefix":             {rule("", "10.0.1.0/24"), []string{"tcp 80 IPv4", "tcp 81 IPv4", "tcp 6005 IPv4", "udp 7 IPv4", "ping IPv4"}},
		"a prefix of IPv6":     {rule("", "fd00:0:0:1::/64", on80("TCP")), []string{"tcp 80 IPv6"}},
		"one address":          {rule("", web.v4.String()+"/32", on80("TCP")), []string{"tcp 80 IPv4"}},
		"the world":            {rule("", "0.0.0.0/0", on80("TCP")), []string{"tcp 80 IPv4"}},
		"the world of IPv6":    {rule("", "::/0", v1alpha1.PortRange{Protocol: "ICMP"}), []string{"ping IPv6"}},
		"somebody else":        {rule("", other.v4.String()+"/32"), nil},
		"a group of nobody":    {rule("nobody", ""), nil},
		"two rules for a peer": {append(rule("web", "", on80("TCP")), rule("web", "", v1alpha1.PortRange{Protocol: "ICMP"})...), []string{"tcp 80 *", "ping *"}},
	} {
		t.Run(name, func(t *testing.T) {
			w.t = t
			w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: c.rules})
			w.apply()
			web.sees(db, c.want...)
		})
	}
	w.t = t
	w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: rule("web", "")})
	w.apply()
	other.sees(db)
	db.sees(web) // web has a group without rules
	db.sees(other, everything...)
	if got := stranger.ask(web.v4); got != stranger.ns { // it has the same address, and asks itself
		t.Errorf("another VPC is open: %s", got)
	}
	// Two groups: what any of them allows.
	w.group("a", "ping", v1alpha1.GroupStateSpec{Ingress: rule("", "10.0.0.0/8", v1alpha1.PortRange{Protocol: "ICMP"})})
	db.joins("ping", "db")
	w.apply()
	web.sees(db, everything...)
	other.sees(db, "ping IPv4")
	db.joins()
	w.apply()
	other.sees(db, everything...)
	noErrors(t, began)
}

// A VM may send everything until one of its groups limits it. DHCP and router advertisements always work.
func TestEgress(t *testing.T) {
	w, web, db, other, _ := groupsWorld(t)
	began := time.Now()
	w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: rule("", "10.0.0.0/8")})
	db.joins("db")
	w.group("a", "out", v1alpha1.GroupStateSpec{Ingress: rule("", "::/0"), LimitsEgress: true, Egress: rule("db", "", on80("TCP"))})
	w.group("a", "free", v1alpha1.GroupStateSpec{Ingress: rule("", "10.0.0.0/8")})
	web.joins("out", "free") // free says nothing about sending
	w.apply()
	web.sees(db, "tcp 80 IPv4") // db lets in no IPv6
	web.sees(other)
	other.sees(web, everything...) // answers need no rule
	w.group("a", "more", v1alpha1.GroupStateSpec{LimitsEgress: true, Egress: rule("", "10.0.1.0/24")})
	web.joins("out", "more")
	w.apply()
	web.sees(db, "tcp 80 IPv4")
	web.sees(other, "tcp 80 IPv4", "tcp 81 IPv4", "tcp 6005 IPv4", "udp 7 IPv4", "ping IPv4")
	w.group("a", "closed", v1alpha1.GroupStateSpec{LimitsEgress: true})
	web.joins("closed")
	w.apply()
	web.sees(other)
	web.lease()
	web.sees(other)
	web.joins("free")
	w.apply()
	web.sees(other, everything...)
	noErrors(t, began)
}

// talk opens a TCP connection to port 8080 of another guest. One end sends all the time, and the flow is what
// arrives at the other: from the guest that opened it, or only to it.
func (g *vm) talk(to *vm, at netip.Addr, answers bool) *flow {
	g.w.t.Helper()
	c, s := g.dial(to, at)
	if answers {
		return talks(s, c)
	}
	return talks(c, s)
}

// dial returns both ends of a new connection, first that of the guest that opened it.
func (g *vm) dial(to *vm, at netip.Addr) (c, s net.Conn) {
	t := g.w.t
	t.Helper()
	var l net.Listener
	to.inside(func() (err error) { l, err = net.Listen("tcp", ":8080"); return err })
	g.inside(func() (err error) {
		c, err = net.DialTimeout("tcp", netip.AddrPortFrom(at, 8080).String(), 5*time.Second)
		return err
	})
	s, err := l.Accept()
	must(t, err)
	must(t, l.Close()) // the next one listens there too
	t.Cleanup(func() { _, _ = c.Close(), s.Close() })
	return c, s
}

// talks lets one end of a connection send all the time. The flow is what the other one gets.
func talks(from, end net.Conn) *flow {
	f := &flow{}
	go func() {
		for {
			if _, err := from.Write([]byte("x")); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	go func() {
		for b := make([]byte, 100); ; {
			if _, err := end.Read(b); err != nil {
				return
			}
			f.mu.Lock()
			f.arrivals = append(f.arrivals, time.Now())
			f.mu.Unlock()
		}
	}()
	return f
}

// Open TCP connections end when the right for them goes, whoever talks, and those with another right go on.
func TestRevoke(t *testing.T) {
	w, web, db, other, _ := groupsWorld(t)
	w.group("a", "web", v1alpha1.GroupStateSpec{})
	w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: append(rule("web", ""), rule("", other.v4.String()+"/32")...)})
	for name, take := range map[string]func(){
		"the rule goes":           func() { w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: rule("", other.v4.String()+"/32")}) },
		"the peer leaves":         func() { web.joins() },
		"the peer's groups go":    func() { web.joins("gone") },
		"it gets another group":   func() { db.joins("only-other") },
		"the whole group is gone": func() { v := w.vpcs["a"]; delete(v.Groups, "db"); db.joins("db", "only-other") },
	} {
		t.Run(name, func(t *testing.T) {
			w.t = t
			w.group("a", "only-other", v1alpha1.GroupStateSpec{Ingress: rule("", other.v4.String()+"/32")})
			w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: append(rule("web", ""), rule("", other.v4.String()+"/32")...)})
			web.joins("web")
			db.joins("db")
			w.apply()
			flows := map[string]*flow{
				"the client talks": web.talk(db, db.v4, false), "the server talks": web.talk(db, db.v4, true),
				"the client talks, IPv6": web.talk(db, db.v6, false), "the server talks, IPv6": web.talk(db, db.v6, true),
			}
			stays := other.talk(db, db.v4, true)
			stays.starts(t)
			for _, f := range flows {
				f.starts(t)
			}
			took := time.Now()
			take()
			w.apply()
			done := time.Now()
			time.Sleep(2 * time.Second)
			for who, f := range flows {
				if n := f.after(done.Add(100 * time.Millisecond)); n > 0 {
					t.Errorf("%s: %d packets arrive after it is in effect", who, n)
				}
			}
			t.Logf("in effect after %v", done.Sub(took).Round(time.Millisecond))
			if gap := stays.gap(took); gap > 300*time.Millisecond {
				t.Errorf("the connection of the other VM has a gap of %v", gap)
			}
		})
	}
	w.t = t
}

// The groups hold while the programs of a host start again, and what somebody changes by hand comes back.
func TestGroupsStay(t *testing.T) {
	w, web, db, other, _ := groupsWorld(t)
	w.group("a", "web", v1alpha1.GroupStateSpec{})
	w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: rule("web", "")})
	web.joins("web")
	db.joins("db")
	w.apply()
	good, bad := web.talk(db, db.v4, false), other.sendTo(db)
	good.starts(t)
	for _, program := range []string{"the agent", "ovn-controller", "ovn-northd", "ovsdb-nb", "ovsdb-sb", "ovs-vswitchd"} {
		began := time.Now()
		if program == "the agent" {
			w.connect("h2")
		} else {
			run(t, "lab", "stop", "h2", program)
			run(t, "lab", "start", "h2", program)
		}
		w.apply("h2")
		good.starts(t)
		if n := bad.after(began); n > 0 {
			t.Errorf("restart of %s: %d packets get in without a right", program, n)
		}
	}
	for what, command := range map[string][]string{
		"the port groups":  {"--all", "destroy", "port_group"},
		"the addresses":    {"--all", "destroy", "address_set"},
		"a rule too many":  {"acl-add", "a-two", "to-lport", "2000", "ip", "allow"},
		"all of a switch":  {"clear", "logical_switch", "a-two", "acls"},
		"another customer": {"acl-del", "b-one"},
	} {
		on(t, "h2", append([]string{"ovn-nbctl"}, command...)...)
		if err := w.locals["h2"].Settled(w.ctx()); err == nil {
			t.Errorf("nobody notices a change by hand: %s", what)
		}
		w.apply("h2")
		web.sees(db, everything...)
		other.sees(db)
	}
}

// A VPC with a large group does not take more flows than a VPC may: what does not fit is closed and said, and
// the rest goes on.
func TestGroupTooLarge(t *testing.T) {
	const members, most = 1000, 3000
	w, web, db, other, _ := groupsWorld(t)
	for i := range members {
		host := v1alpha1.EndpointSpec{VPC: "a", Subnet: "a-two", Number: int32(1000 + i), Addresses: []string{fmt.Sprintf("10.9.%d.%d", i/250, i%250+1), fmt.Sprintf("fd00:0:0:9::%x", i+1)}, Groups: []string{"big"}} // it has its addresses, and is nowhere yet
		w.vpcs["a"].Endpoints[fmt.Sprintf("big-%d", i)] = host
	}
	w.group("a", "big", v1alpha1.GroupStateSpec{})
	w.group("a", "web", v1alpha1.GroupStateSpec{})
	w.group("a", "db", v1alpha1.GroupStateSpec{Ingress: append(rule("big", ""), rule("web", "", on80("TCP"))...)})
	web.joins("web")
	other.joins("big")
	flows := func() (n int) {
		_, s, _ := strings.Cut(on(t, "h2", "ovs-ofctl", "-O", "OpenFlow15", "dump-aggregate", "br-int"), "flow_count=")
		_, err := fmt.Sscan(s, &n)
		must(t, err)
		return n
	}
	w.apply()
	without := flows()
	db.joins("db")
	w.apply()
	with := flows() - without
	other.sees(db, everything...)
	t.Logf("a rule for %d members with IPv4 and IPv6 takes %d flows", members, with)
	if want := 4 * members; with < want*9/10 || with > want*11/10 {
		t.Errorf("the agent counts %d", want)
	}
	for _, bound := range []int{most, 0} {
		w.groupFlows = bound
		w.connect("h2")
		wrong, err := w.locals["h2"].Apply(w.ctx(), w.state("h2"))
		must(t, err)
		must(t, w.locals["h2"].Settled(w.ctx()))
		if bound == 0 {
			if other.sees(db, everything...); wrong.LeftOut != nil {
				t.Errorf("without a bound %v is left out", wrong.LeftOut)
			}
			continue
		}
		if len(wrong.LeftOut) != 1 || wrong.LeftOut[0].Group != "a.db" || !slices.Equal(wrong.LeftOut[0].Peers, []string{"big"}) {
			t.Errorf("%v is left out", wrong.LeftOut)
		}
		if n := flows() - without; n > most {
			t.Errorf("%d flows, and there may be %d", n, most)
		}
		other.sees(db)
		web.sees(db, "tcp 80 *")
	}
}
