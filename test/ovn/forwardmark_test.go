// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"embed"
	"net"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// What kube-proxy 1.37 writes on a node, by iptables-save and by nft list table, with a Service of two endpoints and one of none.
//
//go:embed testdata
var kubeProxy embed.FS

// besideOthers runs a test with the rules of others on the same machine. A forwarder can be a node of Kubernetes: kube-proxy masquerades by the bit 0x4000 of the mark, older kubelets drop by
// 0x8000, Calico sets 0x10000 in all that is passed on, and Cilium 0xc00 in what the machine itself says. We set none, so it does not matter what they set.
func (w *forwarderWorld) besideOthers(t *testing.T, test func(t *testing.T)) {
	restore := func(program, rules string) {
		t.Helper()
		b, err := kubeProxy.ReadFile("testdata/" + rules)
		must(t, err)
		text := regexp.MustCompile(`-m nfacct --nfacct-name +\S+ `).ReplaceAllString(string(b), "") // they only count
		if strings.HasPrefix(program, "ip") {
			text += "*filter\n-A KUBE-FIREWALL -m mark --mark 0x8000/0x8000 -j DROP\nCOMMIT\n" // of a kubelet before 1.28
		}
		c := exec.Command("ip", slices.Concat([]string{"netns", "exec", w.edge}, strings.Fields(program))...)
		c.Stdin = strings.NewReader(text)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %s: %v: %s", program, rules, err, out)
		}
	}
	clean := func() {
		for _, table := range strings.Fields("ip/filter ip/nat ip/mangle ip6/filter ip6/nat ip6/mangle ip/kube-proxy ip6/kube-proxy inet/others") { // the first ones are those of iptables
			family, name, _ := strings.Cut(table, "/")
			output("ip", "netns", "exec", w.edge, "nft", "delete", "table", family, name)
		}
	}
	t.Run("kube-proxy with iptables", func(t *testing.T) {
		t.Cleanup(clean)
		restore("iptables-restore --noflush", "kube-proxy.iptables")
		restore("ip6tables-restore --noflush", "kube-proxy.ip6tables")
		test(t)
	})
	t.Run("kube-proxy with nftables", func(t *testing.T) {
		t.Cleanup(clean)
		restore("nft -f -", "kube-proxy.nft")
		restore("nft -f -", "kube-proxy.ip6.nft")
		test(t)
	})
	t.Run("somebody changes the mark", func(t *testing.T) {
		t.Cleanup(clean)
		// Each place where others have rules. They set all bits.
		rules := "table inet others { counter seen { };\n"
		for _, c := range []string{"prerouting priority -150", "forward priority -150", "output priority 10", "postrouting priority 300"} {
			name, _, _ := strings.Cut(c, " ")
			rules += "chain " + name + " { type filter hook " + c + "; meta mark 0 counter name seen; meta mark set 0xffffffff; }\n"
		}
		run(t, "ip", "netns", "exec", w.edge, "nft", rules+"}")
		test(t)
		if got := on(t, w.edge, "nft", "list", "counter", "inet", "others", "seen"); strings.Contains(got, "packets 0 ") {
			t.Error("no packet came by their rules, so this shows nothing")
		}
	})
}

func TestForwarderBesideOthers(t *testing.T) {
	w := newForwarderWorld(t, "h2")
	sends(t, w.host, portOf["h2"])
	routes(t, "h2")
	w.write(w.table())
	w.announce(true)
	eventually(t, "the forwarder gets out", func() error {
		_, err := asksFrom(t, w.host, netip.AddrPortFrom(public4, 1030), server4, 1)
		return err
	})
	w.besideOthers(t, func(t *testing.T) {
		output("ip", "netns", "exec", w.edge, "conntrack", "-F")
		w.exchange(t)
		// Their rules have the kernel remember connections, but for those that pass here, and for the tunnels.
		got := on(t, w.edge, "conntrack", "-L") + on(t, w.edge, "conntrack", "-L", "-f", "ipv6")
		for _, no := range []string{"=" + public4.String() + " ", "=" + public6.String() + " ", "dport=6081 "} {
			if strings.Contains(got, no) {
				t.Errorf("the forwarder's kernel remembers %q:\n%.600s", no, got)
			}
		}
	})
}

// A packet for the ports of one host comes to another one that has ports of the same address, as it could if somebody changed the number of the host at a forwarder. Nobody gets it, also if
// both hosts have a connection to where it is from.
func TestPacketAtAnotherHost(t *testing.T) {
	w := newEdgeWorld(t, true) // e is on h1, and g on h2, which is the forwarder too
	w.says(true)
	g := w.edge.guest(theNetwork, "g", 13)
	w.edit(&v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: w.edge.name}}, func(o client.Object) {
		p := pieces(3072)
		p[0].Endpoint, p[1].Endpoint = "g", "g"
		o.(*v1alpha1.HostPorts).Spec.Pieces = p
	})
	w.e.getsOut()
	g.getsOut()
	for _, server := range []netip.Addr{server4, server6} {
		open := map[*vm]*net.UDPConn{w.e: w.e.socket(":0"), g: g.socket(":0")}
		at := map[*vm]netip.AddrPort{}
		hears := func(v *vm) string {
			b := make([]byte, 100)
			_ = open[v].SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			n, _, _ := open[v].ReadFromUDPAddrPort(b)
			return string(b[:n])
		}
		for v, c := range open {
			eventually(t, "the outside answers "+v.name, func() error {
				if _, err := c.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(server, 7)); err != nil {
					return err
				}
				var err error
				at[v], err = netip.ParseAddrPort(hears(v))
				return err
			})
		}
		if at[g].Addr() != at[w.e].Addr() {
			t.Fatalf("they are %s and %s, not at one address", at[g], at[w.e])
		}
		send := func(to *vm, body string) { // to the host of g, whoever it is for
			defer wrongTable(t, "h2")()
			sendFrame(t, "h2", "edge0", dataplane.PublicMAC(3), datagram(netip.AddrPortFrom(server, 7), at[to], []byte(body)))
		}
		send(w.e, "for e")
		if got := hears(g) + hears(w.e); got != "" {
			t.Errorf("a packet for %s came to the other host, and a VM hears %q", at[w.e], got)
		}
		send(g, "for g")
		if got := hears(g); got != "for g" {
			t.Errorf("g hears %q of what is for it, so this shows nothing", got)
		}
	}
}
