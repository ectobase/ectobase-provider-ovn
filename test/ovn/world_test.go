// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// world is what the provider would say, with an ovnlocal on each host of the lab. A test changes it,
// and then tells hosts of it (apply).
type world struct {
	t          *testing.T
	vpcs       map[types.UID]ovnlocal.VPC
	hosts      map[string]v1alpha1.TunnelHostSpec
	groupFlows int
	taps       map[string]map[string]string // of each host
	limits     map[string]ovnlocal.Limit    // by attachment
	moved      map[string]ovnlocal.Help     // by attachment
	locals     map[string]*ovnlocal.Local
	links      map[string]*netlink.Handle
	ways       map[string]map[types.UID]int // of each host, the numbers of the VPCs that have a way out
	shared     map[string]ovnlocal.Public   // of each host, its ports at the switch public
}

var patience = 20 * time.Second

// newWorld has two VPCs with the same ranges, for IPv4 and IPv6.
func newWorld(t *testing.T) *world {
	names := hosts(t)
	if len(names) < 2 {
		t.Skip("needs two hosts")
	}
	w := &world{
		t: t, vpcs: map[types.UID]ovnlocal.VPC{}, hosts: map[string]v1alpha1.TunnelHostSpec{},
		taps: map[string]map[string]string{}, limits: map[string]ovnlocal.Limit{}, locals: map[string]*ovnlocal.Local{}, links: map[string]*netlink.Handle{}, ways: map[string]map[types.UID]int{},
	}
	for i, vpc := range []types.UID{"a", "b"} {
		n := int32(1_000_000 + 10*i)
		w.vpcs[vpc] = ovnlocal.VPC{
			VPCStateSpec: v1alpha1.VPCStateSpec{Number: n, MTU: 1500, Subnets: []v1alpha1.SubnetState{
				{UID: vpc + "-one", Number: n + 1, IPv4: "10.0.1.0/24", IPv6: "fd00:0:0:1::/64"},
				{UID: vpc + "-two", Number: n + 2, IPv4: "10.0.2.0/24", IPv6: "fd00:0:0:2::/64"},
			}},
			Endpoints: map[string]v1alpha1.EndpointSpec{},
		}
	}
	for _, h := range names {
		ip := on(t, h, "ovs-vsctl", "get", "open_vswitch", ".", "external_ids:ovn-encap-ip")
		w.hosts[h] = v1alpha1.TunnelHostSpec{Address: strings.Trim(strings.TrimSpace(ip), `"`)}
		w.taps[h] = map[string]string{}
		ns, err := netns.GetFromName(h)
		must(t, err)
		w.links[h], err = netlink.NewHandleAt(ns)
		must(t, err)
		w.connect(h)
	}
	t.Cleanup(func() {
		if t.Failed() {
			for _, h := range names {
				t.Logf("%s:\n%s%s", h, output("lab", "on", h, "ovn-nbctl", "show"), output("lab", "on", h, "ovn-sbctl", "show"))
			}
		}
		for _, h := range names {
			ctx, cancel := context.WithTimeout(context.Background(), patience)
			if _, err := w.locals[h].Apply(ctx, ovnlocal.State{}); err != nil {
				t.Errorf("%s: nothing is wanted any more: %v", h, err)
			}
			cancel()
			w.locals[h].Disconnect()
			output("lab", "on", h, "ovn-nbctl", "--if-exists", "lr-del", "ectobase-marker", "--", "--if-exists", "ls-del", "ectobase-marker") // of every host, for good
			if left := left(h); left != "" {
				t.Errorf("left on %s:\n%s", h, left)
			}
		}
	})
	return w
}

// left is what of a test is still in OVN's databases.
func left(h string) string {
	return strings.TrimSpace(output("lab", "on", h, "ovn-nbctl", "show") + output("lab", "on", h, "ovn-sbctl", "find", "chassis", "other_config:is-remote=true") +
		output("lab", "on", h, "ovn-nbctl", "--bare", "--columns=name", "list", "port_group", "--", "list", "address_set", "--", "list", "load_balancer", "--", "list", "load_balancer_group") +
		output("lab", "on", h, "ovn-sbctl", "--bare", "--columns=logical_port", "list", "service_monitor"))
}

// The check at the end of each test finds what is left, and only that.
func TestLeft(t *testing.T) {
	h := hosts(t)[0]
	if got := left(h); got != "" {
		t.Fatalf("before: %q", got)
	}
	for _, c := range [][2][]string{
		{{"pg-add", "forgotten"}, {"pg-del", "forgotten"}},
		{{"create", "address_set", "name=forgotten"}, {"destroy", "address_set", "forgotten"}},
		{{"ls-add", "forgotten"}, {"ls-del", "forgotten"}},
		{{"lb-add", "forgotten", "192.0.2.1:1", "192.0.2.2:1"}, {"lb-del", "forgotten"}},
		{{"create", "load_balancer_group", "name=forgotten"}, {"destroy", "load_balancer_group", "forgotten"}},
	} {
		on(t, h, append([]string{"ovn-nbctl"}, c[0]...)...)
		if got := left(h); !strings.Contains(got, "forgotten") {
			t.Errorf("%v: it says %q", c[0], got)
		}
		on(t, h, append([]string{"ovn-nbctl"}, c[1]...)...)
	}
	if got := left(h); got != "" {
		t.Errorf("after: %q", got)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func output(command ...string) string {
	out, _ := exec.Command(command[0], command[1:]...).CombinedOutput()
	return string(out)
}

func (w *world) ctx() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	w.t.Cleanup(cancel)
	return ctx
}

// connect starts an ovnlocal for a host, as after a start of the agent.
func (w *world) connect(h string) {
	w.t.Helper()
	if old := w.locals[h]; old != nil {
		old.Disconnect()
	}
	d := "/run/lab/hosts/" + h
	l, err := ovnlocal.New(w.ctx(), ovnlocal.Config{
		Host: h, Northbound: "unix:" + d + "/nb.sock", Southbound: "unix:" + d + "/sb.sock", OpenVSwitch: "unix:" + d + "/db.sock",
		RunDir: d, Links: w.links[h], GroupFlows: w.groupFlows, Log: testr.NewWithOptions(w.t, testr.Options{Verbosity: 0}),
	})
	must(w.t, err)
	w.locals[h] = l
}

// state is what the provider says to a host now: a copy.
func (w *world) state(h string) ovnlocal.State {
	s := ovnlocal.State{VPCs: map[types.UID]ovnlocal.VPC{}, Hosts: maps.Clone(w.hosts), Taps: maps.Clone(w.taps[h]), Limits: maps.Clone(w.limits), Moved: maps.Clone(w.moved), Public: w.shared[h]}
	for uid, v := range w.vpcs {
		v.Endpoints = maps.Clone(v.Endpoints)
		v.WayOut = w.ways[h][uid]
		s.VPCs[uid] = v
	}
	return s
}

// apply tells hosts of the present state, all if none is named, and waits until it is in effect.
func (w *world) apply(hosts ...string) {
	w.t.Helper()
	if len(hosts) == 0 {
		hosts = slices.Sorted(maps.Keys(w.locals))
	}
	var wg sync.WaitGroup
	var failed atomic.Bool
	for _, h := range hosts {
		wg.Go(func() {
			if wrong, err := w.locals[h].Apply(w.ctx(), w.state(h)); err != nil || len(wrong.VPCs) > 0 || wrong.Ports != nil {
				w.t.Errorf("%s: apply: %v, %+v", h, err, wrong)
				failed.Store(true)
			} else if err := w.locals[h].Settled(w.ctx()); err != nil {
				w.t.Errorf("%s: settled: %v", h, err)
				failed.Store(true)
			}
		})
	}
	wg.Wait()
	if failed.Load() { // not if the test failed before: it cleans up with this, and has to go on
		w.t.FailNow()
	}
}

// vm is a guest: a network namespace that has its tap on one host. The far end of a veth pair stands in
// for the tap.
type vm struct {
	w                             *world
	vpc                           types.UID
	name, ns, host, tap, attached string
	v4, v6                        netip.Addr
	release                       func() // its DHCP client, if it has one
	renew                         func() // tells it to renew its leases now
	// With an agent: its device, and the tap of the host that it is on.
	inner *os.File
	outer atomic.Pointer[os.File]
}

// boot makes a guest with interface number n of a subnet, and its closed tap on host h. The Endpoint has
// no place yet. A name of the form x@2 is a second run of x, with the same Endpoint.
func (w *world) boot(vpc types.UID, subnet, name string, n int32, h string) *vm {
	w.t.Helper()
	i := slices.IndexFunc(w.vpcs[vpc].Subnets, func(s v1alpha1.SubnetState) bool { return s.UID == vpc+"-"+types.UID(subnet) })
	s := w.vpcs[vpc].Subnets[i]
	endpoint, _, _ := strings.Cut(name, "@")
	g := &vm{w: w, vpc: vpc, name: endpoint, ns: "vm-" + name, host: h, tap: "t-" + name, attached: "attachment-" + name}
	e := v1alpha1.EndpointSpec{VPC: vpc, Subnet: s.UID, Number: n}
	at := func(cidr string) (a netip.Addr) {
		if cidr == "" {
			return a
		}
		a = netip.MustParsePrefix(cidr).Addr()
		for range n {
			a = a.Next()
		}
		e.Addresses = append(e.Addresses, a.String())
		return a
	}
	g.v4, g.v6 = at(s.IPv4), at(s.IPv6)
	if _, there := w.vpcs[vpc].Endpoints[endpoint]; !there {
		w.vpcs[vpc].Endpoints[endpoint] = e
	}
	remove := func() {
		for on := range w.taps { // it may have moved
			output("ip", "-n", on, "link", "del", g.tap)
		}
		output("ip", "netns", "del", g.ns)
	}
	remove() // of a run that was killed
	run(w.t, "ip", "netns", "add", g.ns)
	w.t.Cleanup(remove)
	for _, c := range []string{
		"-n $h link add $t type veth peer name eth0 address $m netns $n", "-n $n link set lo up",
		"netns exec $h sysctl -qw net.ipv6.conf.$t.disable_ipv6=1",
		"netns exec $n sysctl -qw net.ipv6.conf.eth0.accept_dad=0 net.ipv6.conf.eth0.accept_ra=0",
		"-n $n link set eth0 up",
	} {
		c = strings.NewReplacer("$h", h, "$n", g.ns, "$t", g.tap, "$m", dataplane.MAC(s.Number, n)).Replace(c)
		run(w.t, append([]string{"ip"}, strings.Fields(c)...)...)
	}
	for _, a := range []struct {
		addr netip.Addr
		net  string
	}{{g.v4, s.IPv4}, {g.v6, s.IPv6}} {
		if !a.addr.IsValid() {
			continue
		}
		p := netip.MustParsePrefix(a.net)
		run(w.t, "ip", "-n", g.ns, "addr", "add", netip.PrefixFrom(a.addr, p.Bits()).String(), "dev", "eth0")
		run(w.t, "ip", "-n", g.ns, "route", "add", "default", "via", p.Addr().Next().String(), "dev", "eth0")
	}
	w.taps[h][g.attached] = g.tap
	g.answer()
	return g
}

// place makes the host of a guest the place of its Endpoint.
func (g *vm) place() {
	e := g.w.vpcs[g.vpc].Endpoints[g.name]
	e.Place = &v1alpha1.Place{Host: g.host, Attachment: g.attached}
	g.w.vpcs[g.vpc].Endpoints[g.name] = e
}

// inside runs f in the network of the guest. What it opens stays there.
func (g *vm) inside(f func() error) {
	g.w.t.Helper()
	must(g.w.t, in(g.ns, f))
}

// in runs f in a network namespace.
func in(name string, f func() error) error {
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // and never unlocked: the thread ends with this goroutine
		ns, err := netns.GetFromName(name)
		if err == nil {
			if err = netns.Set(ns); err == nil {
				err = f()
			}
			_ = ns.Close()
		}
		done <- err
	}()
	return <-done
}

func (g *vm) socket(at string) (c *net.UDPConn) {
	g.w.t.Helper()
	g.inside(func() (err error) {
		addr, err := net.ResolveUDPAddr("udp", at)
		if err == nil {
			c, err = net.ListenUDP("udp", addr)
		}
		return err
	})
	g.w.t.Cleanup(func() { _ = c.Close() })
	return c
}

// answer lets the guest say its name to all who ask.
func (g *vm) answer() {
	c := g.socket(":7")
	go func() {
		b := make([]byte, 100)
		for {
			n, from, err := c.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			_, _ = c.WriteToUDPAddrPort(append([]byte(g.ns+" "), b[:n]...), from)
		}
	}()
}

// ask returns who answers at an address, or "nobody".
func (g *vm) ask(to netip.Addr) string {
	g.w.t.Helper()
	c := g.socket(":0")
	defer func() { _ = c.Close() }()
	b := make([]byte, 100)
	for range 5 {
		if _, err := c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, 7)); err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if n, _, err := c.ReadFromUDPAddrPort(b); err == nil {
			return strings.TrimSuffix(string(b[:n]), " ?")
		}
	}
	return "nobody"
}

// pingAll pings an address ten times a second. The function that it returns ends it, and names those that got no answer, if they
// are more than two in a row.
func (g *vm) pingAll(to netip.Addr) func() string {
	g.w.t.Helper()
	var out bytes.Buffer
	began := time.Now()
	c := exec.Command("ip", "netns", "exec", g.ns, "ping", "-n", "-i", "0.1", to.String())
	c.Stdout = &out
	must(g.w.t, c.Start())
	end := sync.OnceFunc(func() {
		_ = c.Process.Kill()
		_ = c.Wait()
	})
	g.w.t.Cleanup(end)
	return func() string {
		sent := int(time.Since(began) / (100 * time.Millisecond))
		end()
		var lost []string
		last := 0
		for _, m := range regexp.MustCompile(`icmp_seq=(\d+) `).FindAllStringSubmatch(out.String(), -1) {
			n, _ := strconv.Atoi(m[1])
			if n > last+3 {
				lost = append(lost, fmt.Sprintf("%d to %d", last+1, n-1))
			}
			last = max(last, n)
		}
		if last+10 < sent {
			lost = append(lost, fmt.Sprintf("all after %d", last))
		}
		return strings.Join(lost, ", ")
	}
}

// reaches checks who answers at the addresses of a guest, IPv4 and IPv6.
func (g *vm) reaches(to *vm, want string) {
	g.w.t.Helper()
	for _, a := range []netip.Addr{to.v4, to.v6} {
		if a.IsValid() {
			if got := g.ask(a); got != want {
				g.w.t.Errorf("%s asks %s: %s answers, not %s", g.ns, a, got, want)
			}
		}
	}
}

// flooded returns the IP packets for all that the guest gets, but for those that OVN lets through before it
// comes to our rules: ND, and MLD, with which a guest says which groups it wants.
func (g *vm) flooded() func() []string {
	g.w.t.Helper()
	var fd int
	g.inside(func() (err error) {
		all := int(binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL}))
		fd, err = unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, all)
		return err
	})
	return func() (got []string) {
		defer func() { _ = unix.Close(fd) }()
		b := make([]byte, 2000)
		for {
			size, from, err := unix.Recvfrom(fd, b, 0)
			if err != nil {
				return got
			}
			if l, ok := from.(*unix.SockaddrLinklayer); !ok || l.Pkttype == unix.PACKET_OUTGOING || size < 60 || b[0]&1 == 0 {
				continue
			}
			kind, next := binary.BigEndian.Uint16(b[12:]), b[14+6]
			if next == unix.IPPROTO_HOPOPTS {
				next = b[14+40]
			}
			if kind == unix.ETH_P_IP || kind == unix.ETH_P_IPV6 && next != unix.IPPROTO_ICMPV6 {
				got = append(got, fmt.Sprintf("%x", b[:size]))
			}
		}
	}
}

// flow is a stream of packets from one guest to another, one each 2 ms and family.
type flow struct {
	mu       sync.Mutex
	arrivals []time.Time
}

func (g *vm) sendTo(to *vm) *flow {
	g.w.t.Helper()
	f := &flow{}
	stop := make(chan struct{})
	g.w.t.Cleanup(func() { close(stop) })
	for _, a := range []netip.Addr{to.v4, to.v6} {
		if !a.IsValid() {
			continue
		}
		in, out := to.socket(net.JoinHostPort(a.String(), "0")), g.socket(":0")
		port := in.LocalAddr().(*net.UDPAddr).AddrPort().Port()
		go func() {
			b := make([]byte, 8)
			for {
				if _, _, err := in.ReadFromUDPAddrPort(b); err != nil {
					return
				}
				f.mu.Lock()
				f.arrivals = append(f.arrivals, time.Now())
				f.mu.Unlock()
			}
		}()
		go func() {
			for n := uint64(0); ; n++ {
				select {
				case <-stop:
					return
				case <-time.After(2 * time.Millisecond):
					_, _ = out.WriteToUDPAddrPort(binary.BigEndian.AppendUint64(nil, n), netip.AddrPortFrom(a, port))
				}
			}
		}()
	}
	return f
}

// after counts the packets that arrived since a moment. The first milliseconds are for what is already
// in the receiver's socket.
func (f *flow) after(since time.Time) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.arrivals {
		if a.Sub(since) > 5*time.Millisecond {
			n++
		}
	}
	return n
}

func (f *flow) first() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.arrivals[0]
}

// gap is the longest silence since a moment.
func (f *flow) gap(since time.Time) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	last, longest := since, time.Duration(0)
	for _, a := range f.arrivals {
		if a.After(since) {
			longest = max(longest, a.Sub(last))
			last = a
		}
	}
	return max(longest, time.Since(last))
}

func (f *flow) starts(t *testing.T) {
	t.Helper()
	began := time.Now()
	for f.after(began) < 20 {
		if time.Since(began) > patience {
			t.Fatal("no packet arrives")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
