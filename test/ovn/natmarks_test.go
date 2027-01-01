// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"embed"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// Others on a host have rules too, and they change the mark of each packet, also of ours: Calico, Cilium and kube-proxy do. We use none.

// loads puts a table of somebody else on a host. It is gone after the test.
func loads(t *testing.T, h, chains string) {
	t.Helper()
	c := exec.Command("ip", "netns", "exec", h, "nft", "-f", "-")
	c.Stdin = strings.NewReader("table inet others\ndelete table inet others\ntable inet others {\n" + chains + "\n}\n")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { output("ip", "netns", "exec", h, "nft", "delete", "table", "inet", "others") })
}

// before are the hooks where others can come before rules of ours that go by the mark, each with a priority before them. earliest is the one before all that we do with
// what the host itself says: only there it matters what they change.
var before = []string{"prerouting priority -460", "prerouting priority -300", "prerouting priority -1", "input priority -1", "forward priority -1", "output priority -300", "output priority 0", "output priority 199",
	"postrouting priority -150", "postrouting priority 99"}

const earliest = "output priority -460"

// changing has a rule at each of these hooks.
func changing(rule string, hooks ...string) string {
	s := &strings.Builder{}
	for i, h := range hooks {
		fmt.Fprintf(s, "\tchain change%d { type filter hook %s; %s; }\n", i, h, rule)
	}
	return s.String()
}

// changes are what others may do to a mark.
var changes = []struct{ name, chains string }{
	{"the bits of Calico and kube-proxy are set", changing("meta mark set meta mark | 0x3fc000", append(before, earliest, "forward priority 9")...)},
	{"the bits of Calico and kube-proxy are cleared", changing("meta mark set meta mark & 0xffc03fff", append(before, earliest, "forward priority 9")...)},
	{"those of Cilium are set", changing("meta mark set meta mark | 0xf00", before...)},
	{"those of Cilium are cleared", changing("meta mark set meta mark & 0xfffff0ff", before...)},
	{"all are set", changing("meta mark set 0xffffffff", before...)},
	{"all are cleared", changing("meta mark set 0", before...)},
}

// refuses are rules of somebody else that say no to a VM, after all of ours.
const refuses = `	chain refuses { type filter hook forward priority 10; policy accept;
		tcp dport 81 reject with tcp reset
		udp dport 81 reject with icmpx port-unreachable
	}
`

// What Calico 3.33.1 writes on a node, in both of its modes: by iptables-save, and by nft list table. It is from a cluster of the same installation as the demo of ectobase, with a few pods.
//
//go:embed testdata/calico.iptables testdata/calico.nft
var calico embed.FS

// loadsCalico puts the rules of Calico on a host, by iptables or by nft. They are for IPv4 only, as in that installation.
func loadsCalico(t *testing.T, h, by string) {
	t.Helper()
	do := func(stdin string, command ...string) {
		t.Helper()
		c := exec.Command("ip", append([]string{"netns", "exec", h}, command...)...)
		c.Stdin = strings.NewReader(stdin)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", command, err, out)
		}
	}
	rules, err := calico.ReadFile("testdata/calico." + by)
	must(t, err)
	if by == "nft" {
		t.Cleanup(func() { output("ip", "netns", "exec", h, "nft", "delete", "table", "ip", "calico") })
		do(strings.ReplaceAll(string(rules), "l4proto ipencap", "l4proto 4"), "nft", "-f", "-") // the test machine has no names of protocols
		return
	}
	t.Cleanup(func() {
		for _, table := range []string{"raw", "mangle", "nat", "filter"} {
			output("ip", "netns", "exec", h, "nft", "delete", "table", "ip", table)
		}
		output("ip", "netns", "exec", h, "ipset", "destroy")
	})
	do(`create cali40all-vxlan-net hash:net
		create cali40dscp-src-net hash:net
		create cali40network-ip-pools hash:net
		create cali40masq-ipam-pools hash:net
		create cali40this-host hash:ip
		add cali40network-ip-pools 10.244.0.0/16
		add cali40masq-ipam-pools 10.244.0.0/16
		add cali40this-host 203.0.113.1
	`, "ipset", "restore")
	do(string(rules), "iptables-restore")
}

// besideOthers runs a test with each of these on the host of the VMs.
func besideOthers(t *testing.T, f func(t *testing.T)) {
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			loads(t, "h1", c.chains+refuses)
			f(t)
		})
	}
	for _, by := range []string{"iptables", "nft"} {
		t.Run("Calico by "+by, func(t *testing.T) {
			loadsCalico(t, "h1", by)
			loads(t, "h1", refuses)
			f(t)
			if got := output("ip", "netns", "exec", "h1", "nft", "list", "ruleset", "ip"); !strings.Contains(got, "cali") {
				t.Error("the rules of Calico are not there")
			}
		})
	}
}

// saysNo checks what the host says to a VM: by a rule of ours, and by one of somebody else that comes after all of ours.
func (g *vm) saysNo(t *testing.T) {
	t.Helper()
	for _, to := range []string{"10.200.0.9:7", "[fd00:9::9]:7", netip.AddrPortFrom(server4, 81).String(), netip.AddrPortFrom(server6, 81).String()} {
		at := netip.MustParseAddrPort(to)
		if err := g.refusal(at); !errors.Is(err, unix.ECONNREFUSED) {
			t.Errorf("%s calls %s, which is refused, and hears: %v", g.ns, to, err)
		}
		if err := g.hears(at, "closed"); !errors.Is(err, unix.ECONNREFUSED) && !errors.Is(err, unix.EHOSTUNREACH) && !errors.Is(err, unix.EACCES) {
			t.Errorf("%s asks %s, which is refused, and hears: %v", g.ns, to, err)
		}
	}
}

// hears sends a datagram, and returns what the VM hears of it.
func (g *vm) hears(to netip.AddrPort, body string) error {
	g.w.t.Helper()
	var c net.Conn
	g.inside(func() (err error) { c, err = net.Dial("udp", to.String()); return err })
	defer func() { _ = c.Close() }()
	for range 12 { // Linux says it only once a second to the same address, after the first few
		if _, err := c.Write([]byte(body)); err != nil {
			return err
		}
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, err := c.Read(make([]byte, 100)); !errors.Is(err, unix.EAGAIN) && !isTimeout(err) {
			return err
		}
	}
	return errors.New("nothing")
}

func isTimeout(err error) bool {
	var e net.Error
	return errors.As(err, &e) && e.Timeout()
}

// twins are two VMs on one host with the same addresses, in two VPCs. Each has open connections to the same servers, from the same ports.
type twins struct {
	*natWorld
	a, b   *vm
	blocks map[*vm]nat.Block
	open   []twin
	port   uint16 // the last one that they called from
}

type twin struct {
	g   *vm
	c   net.Conn
	who string // as whom the outside knows it
}

func newTwins(t *testing.T) *twins {
	w := &twins{natWorld: newNATWorld(t), blocks: map[*vm]nat.Block{}, port: 7000}
	w.a, w.b = w.boot("a", "one", "a1", 11, "h1"), w.boot("b", "one", "b1", 11, "h1")
	for i, g := range []*vm{w.a, w.b} {
		g.place()
		w.blocks[g] = w.give(g, i)
	}
	w.translate("h1")
	w.callAgain(t)
	return w
}

// callAgain opens new connections, in place of those that they had.
func (w *twins) callAgain(t *testing.T) {
	t.Helper()
	for _, o := range w.open {
		_ = o.c.Close()
	}
	w.open = nil
	for _, to := range []netip.Addr{server4, server6, other4, other6} {
		w.port++
		for _, g := range []*vm{w.a, w.b} {
			for _, network := range []string{"tcp", "udp"} {
				from := netip.AddrPortFrom(g.v4, w.port)
				if to.Is6() {
					from = netip.AddrPortFrom(g.v6, w.port)
				}
				var c net.Conn
				g.inside(func() (err error) {
					d := net.Dialer{Timeout: 2 * time.Second, LocalAddr: net.Addr(net.TCPAddrFromAddrPort(from))}
					if network == "udp" {
						d.LocalAddr = net.UDPAddrFromAddrPort(from)
					}
					c, err = d.Dial(network, netip.AddrPortFrom(to, 7).String())
					return err
				})
				t.Cleanup(func() { _ = c.Close() })
				who, err := says(c)
				must(t, err)
				w.open = append(w.open, twin{g, c, who})
			}
		}
	}
}

// strays has all open connections ask, and says what each VM gets that is for the other one. The answers name the address and port that the outside knows a VM by, and those
// of the two VMs differ. lost are those without an answer.
func (w *twins) strays() (wrong map[string]int, lost int) {
	count, names := map[*vm][]func() (int, int){}, map[*vm][]string{}
	for _, o := range w.open {
		g := map[*vm]*vm{w.a: w.b, w.b: w.a}[o.g] // that must not get it
		count[g], names[g] = append(count[g], sniff(w.t, g.ns, "eth0", o.who)), append(names[g], o.who)
	}
	for _, o := range w.open {
		_ = o.c.SetDeadline(time.Now().Add(300 * time.Millisecond))
		b := make([]byte, 100)
		if _, err := o.c.Write([]byte("?")); err != nil {
			lost++
			continue
		}
		n, err := o.c.Read(b)
		if got := strings.TrimSpace(string(b[:n])); err != nil || !strings.HasPrefix(got, o.who) {
			lost++
		}
	}
	wrong = map[string]int{}
	for g, all := range count {
		for i, f := range all {
			if come, _ := f(); come > 0 {
				wrong[g.ns+" gets what is for "+names[g][i]] = come
			}
		}
	}
	return wrong, lost
}

// Two VPCs have the same addresses on one host, and somebody changes the marks at each hook: all goes on, and no answer gets to the other VPC.
func TestMarksOfOthers(t *testing.T) {
	w := newTwins(t)
	v4, v6 := w.far("1300")
	check := func(t *testing.T) {
		t.Helper()
		if wrong, lost := w.strays(); len(wrong) > 0 || lost > 0 {
			t.Errorf("of %d connections %d get no answer, and %v", len(w.open), lost, wrong)
		}
		for _, g := range []*vm{w.a, w.b} {
			g.goesOut(w.natWorld, w.blocks[g])
			g.saysNo(t)
		}
		for g, to := range map[*vm]netip.Addr{w.a: v4, w.b: v6} {
			if out := g.biggest(to); !strings.Contains(out, "1300") {
				t.Errorf("%s does not learn of a small link outside: %s", g.ns, out)
			}
		}
		run(t, "ip", "-n", "h1", "link", "set", "wan0", "mtu", "1400")
		for g, to := range map[*vm]netip.Addr{w.a: server6, w.b: server4} {
			if out := g.biggest(to); !strings.Contains(out, "1400") {
				t.Errorf("%s does not learn that the link of the host is small: %s", g.ns, out)
			}
			output("ip", "-n", g.ns, "route", "flush", "cache")
			output("ip", "-n", g.ns, "-6", "route", "flush", "cache")
		}
		run(t, "ip", "-n", "h1", "link", "set", "wan0", "mtu", "1500")
		w.noLeak()
		w.forget()
	}
	besideOthers(t, check)
	w.callAgain(t)
	if wrong, lost := w.strays(); len(wrong) > 0 || lost > 0 {
		t.Errorf("they are gone, and of %d connections %d get no answer, and %v", len(w.open), lost, wrong)
	}
}

// In one VPC, VMs leave by the host and by the forwarders, and one VM has open connections by both, while others change the marks. It begins with the first VM of its VPC
// that gets an address of its own: what the others have open by the host goes on.
func TestBothWaysBesideOthers(t *testing.T) {
	w := &ownWorld{edgeWorld: newEdgeWorld(t, false, natFlags(8, time.Second)...)}
	w.dump()
	w.x = w.host.guest(otherNetwork, "x", 11)
	y := w.host.guest(otherNetwork, "y", 12)
	w.allows(otherNetwork, v1alpha1.GroupRule{Prefix: "0.0.0.0/0"}, v1alpha1.GroupRule{Prefix: "::/0"})
	w.joins(w.x, "open")
	serveIn(t, w.x.ns, callPort, " "+w.x.ns)
	w.says(true)
	for _, g := range []*vm{w.e, w.x, y} {
		g.getsOut()
	}
	w.settled(w.host)
	byHost, byPieces := own{publicOf("h1", true), publicOf("h1", false)}, own{public4, public6}
	isAs := func(t *testing.T, g *vm, want own) {
		t.Helper()
		for _, to := range []netip.Addr{server4, server6} {
			if who, err := netip.ParseAddrPort(g.asks(to)); err != nil || who.Addr().Unmap() != want.of(to.Is4()) {
				t.Errorf("%s asks %s as %s, not as %s: %v", g.ns, to, who, want.of(to.Is4()), err)
			}
		}
	}

	all := map[string]*pairs{"e by its piece": w.pairs(w.e, byPieces, false)}
	t.Run("the first one of its own", func(t *testing.T) {
		loads(t, "h1", changes[0].chains)
		all["x by the host"], all["y by the host"] = w.pairs(w.x, byHost, false), w.pairs(y, byHost, false)
		w.has(slices.Concat(pieces(1024), ownOfX.pieces("x", 7, v1alpha1.PieceOpen))...)
		w.gets(w.x, ownOfX)
		for what, p := range all {
			p.goOn("x has an address of its own: " + what)
		}
		isAs(t, w.x, ownOfX)
		isAs(t, y, byHost)
	})
	all["x by its own address"], all["to x, by its own address"] = w.pairs(w.x, ownOfX, false), w.pairs(w.x, ownOfX, true)

	// And y gets a piece, as when the VPC turns to public addresses.
	ofY := pieces(3072)
	for i := range ofY {
		ofY[i].Giving, ofY[i].Endpoint = 3072, "y"
	}
	w.way(otherNetwork, v1alpha1.NATDedicated)
	w.has(slices.Concat(pieces(1024), ownOfX.pieces("x", 7, v1alpha1.PieceOpen), ofY)...)
	w.edit(&v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(otherNetwork.vpc)}}, func(o client.Object) { o.(*v1alpha1.VPCState).Spec.MTU = 1300 })
	w.settled(w.host)
	y.leavesBy(3072)
	all["y by its piece"] = w.pairs(y, byPieces, false)
	besideOthers(t, func(t *testing.T) {
		w.out.forget()
		for what, p := range all {
			p.goOn(t.Name() + ": " + what)
		}
		isAs(t, w.e, byPieces)
		isAs(t, w.x, ownOfX)
		isAs(t, y, byPieces)
		// The VPC is smaller than what the forwarder sends. What the host says of it has to go by the forwarders too.
		back := noWayOut(t)
		for _, g := range []*vm{w.x, y} {
			for _, to := range []netip.Addr{other4, other6} {
				if !w.out.learns(g, to, 1380) {
					t.Errorf("%s sends more to %s than the VPC takes, and does not learn it", to, g.ns)
				}
			}
		}
		back()
		if got := w.out.seen(func(p packet) bool {
			return slices.ContainsFunc(inside, func(n netip.Prefix) bool { return n.Contains(p.to.Addr()) || n.Contains(p.from.Addr()) })
		}); len(got) > 0 {
			t.Errorf("%d packets with an inner address get out, the first one is %+v", len(got), got[0])
		}
	})
}

// Packets that belong to no connection, or whose connection somebody else has Linux take for another one: they go nowhere. Rules of others that come after ours change
// nothing: what has a zone already gets no other one, and stays tracked.
func TestNoConnection(t *testing.T) {
	w := newTwins(t)
	a := w.a
	// silent checks that nothing of a VM gets out.
	silent := func(t *testing.T) {
		t.Helper()
		if got := w.seen(func(p packet) bool { return !p.from.Addr().IsLinkLocalUnicast() && p.protocol != unix.IPPROTO_ICMPV6 }); len(got) > 0 { // that is the host itself
			t.Errorf("%d packets get out, the first one is from %s to %s, protocol %d", len(got), got[0].from, got[0].to, got[0].protocol)
		}
		w.noLeak()
	}
	// some checks that all that is open goes on, or nothing of it.
	some := func(t *testing.T, all bool) {
		t.Helper()
		want := len(w.open)
		if all {
			want = 0
		}
		if wrong, lost := w.strays(); len(wrong) > 0 || lost != want {
			t.Errorf("of %d connections %d get no answer, and %v", len(w.open), lost, wrong)
		}
	}
	sends := func(a *vm) {
		for _, x := range [][2]netip.Addr{{a.v4, server4}, {a.v6, server6}} {
			from, to := netip.AddrPortFrom(x[0], 999), netip.AddrPortFrom(x[1], 7)
			a.sendRaw(datagram(from, to, []byte("lost")))
			a.sendRaw(packetOf(x[0], x[1], unix.IPPROTO_TCP, tcpTo1030(x[0], x[1], syn, "lost"), 0, 0))
		}
	}
	t.Run("invalid", func(t *testing.T) {
		w.forget()
		for _, x := range [][2]netip.Addr{{a.v4, server4}, {a.v6, server6}} {
			for _, flags := range []byte{0, syn | 1, 0x3f} { // no TCP knows these
				a.sendRaw(packetOf(x[0], x[1], unix.IPPROTO_TCP, tcpTo1030(x[0], x[1], flags, "invalid"), 0, 0))
			}
		}
		// An error about something that never was.
		about := datagram(netip.AddrPortFrom(server4, 7), netip.AddrPortFrom(a.v4, 999), []byte("never"))
		body := append([]byte{3, 3, 0, 0, 0, 0, 0, 0}, about...)
		sum := checksum(body)
		body[2], body[3] = byte(sum>>8), byte(sum)
		a.sendRaw(packetOf(a.v4, server4, unix.IPPROTO_ICMP, body, 0, 0))
		silent(t)
	})
	for _, c := range []struct {
		name, rule string
		priority   int
		goesOn     bool // or what begins gets out, and nothing comes back
	}{
		{"untracked", "notrack", -300, true},
		{"untracked before ours", "notrack", -460, true},
		{"another zone", "ct zone set 7", -300, true},
		{"another zone before ours", "ct zone set 7", -460, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.callAgain(t)
			loads(t, "h1", fmt.Sprintf(`chain raw { type filter hook prerouting priority %d; iifname "nat0" %s; }`, c.priority, c.rule))
			w.forget()
			some(t, c.goesOn)
			sends(a)
			w.noLeak()
		})
	}
	// The same for what comes back: it is for no VM then, and none gets it.
	for name, rule := range map[string]string{"answers are untracked": "notrack", "answers are in another zone": "ct zone set 7"} {
		t.Run(name, func(t *testing.T) {
			w.callAgain(t)
			loads(t, "h1", `chain raw { type filter hook prerouting priority -300; iifname "wan0" meta l4proto { tcp, udp } `+rule+`; }`)
			w.forget()
			some(t, false)
			w.noLeak()
		})
	}
	// What finds no translation does not leave as it is: the last rule of ours sees to that. It may happen for a moment when a block goes.
	t.Run("not translated", func(t *testing.T) {
		run(t, "ip", "netns", "exec", "h1", "nft", "flush", "chain", "inet", "ectobase-nat", "translate")
		w.forget()
		sends(w.b) // that has nothing open from these ports
		w.noLeak()
	})
}
