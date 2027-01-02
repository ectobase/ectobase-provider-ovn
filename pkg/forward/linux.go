// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package forward passes packets on between the hosts and the outside, for public addresses, with flows of Open vSwitch and routes of Linux. It keeps no
// connections. Which host a packet belongs to follows from its address and port alone (Table), so every forwarder does the same.
//
//	outside <-> uplink <-> Linux <-> edge0 [bridge br-edge] <-> OVN <-> tunnel <-> host
//
// What it makes is its own, and it changes nothing of others: the flows of that bridge, what the device edge0 has, one small table of nftables, and routes with the
// protocol Protocol. The uplink and the way to the outside are the operator's, and whoever announces the routes is somebody else.
package forward

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// Protocol is that of our routes (ip route show proto 94). So they are found again, whatever happened to the agent.
const Protocol = 94

// toHosts is the preference of our rules of policy routing, and hostTable the routing table that they lead to. What goes to a public range goes
// to edge0 by them, whether this forwarder is ready or not: somebody may still send. The routes that we announce are apart from that, and so are only there while it is.
const toHosts, hostTable = 94, 0x5f000000

// goesOn is how long what comes for a range that went still gets to edge0, where it is dropped. Our route goes at once, and until the routers outside know that, we would send such a packet back to them.
const goesOn = 10 * time.Second

// again is how often we look at the operator's routes.
const again = 10 * time.Second

// nobody is the address of the neighbour that all goes to, as the flows find the host. Without it, Linux would keep a neighbour for each address that somebody tries, and have no room for others.
var nobody, nobodyMAC = dataplane.PublicAddress(0), dataplane.PublicMAC(0)

// Linux is the forwarder in the network that the process is in. One of Found, Write and Remove runs at a time, and the others at any: a Write of very many flows takes
// seconds, and the outside has to hear meanwhile that this forwarder is not ready.
type Linux struct {
	// SysctlDir is /proc/sys/net, or where a container has the host's.
	SysctlDir string
	// RunDir is where the sockets of Open vSwitch are.
	RunDir string
	// VRF is the one whose routing table has the way to the outside. edge0 becomes a part of it, and it gets our routes. Empty: the main table.
	VRF string
	// FirstNAT to LastNAT are the ports that VMs of this machine leave by with its own addresses (nat.Config), if it is a host too.
	FirstNAT, LastNAT uint16
	// Limits are for what the agent has to look at itself. Zero: DefaultLimits.
	Limits Limits
	Log    logr.Logger

	icmp    icmp
	written *rules      // the last ones, or nil: not known
	adopted bool        // written is what the last agent wrote, as far as its flows say it
	lost    atomic.Bool // somebody took flows away, so all of them have to be written

	// mu is for what follows: the connection, and what is in Linux itself. Whoever holds it does not wait for Open vSwitch.
	mu         sync.Mutex
	bridge     *vswitch.Bridge
	answers    bool // the hosts get answers to their looks
	public     []netip.Prefix
	at         int // the edge0 that has the routes
	routes     map[netip.Prefix]bool
	going      map[netip.Prefix]time.Time // until when a range that is none any more keeps its rule
	looked     time.Time                  // at the operator's routes, for these ranges
	lookedFor  []netip.Prefix
	filtered   string // the table of nftables that was written, and the generation of the kernel's rules then
	generation uint32
}

// ErrNoDevice says that OVN did not make edge0 yet.
var ErrNoDevice = errors.New("there is no " + ovnlocal.PublicForwarder + " yet")

func device() (netlink.Link, error) {
	link, err := netlink.LinkByName(ovnlocal.PublicForwarder)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		return nil, ErrNoDevice
	}
	return link, err
}

// open begins to speak with the bridge.
func (l *Linux) open() *vswitch.Bridge {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bridge != nil {
		return l.bridge
	}
	if l.Limits == (Limits{}) {
		l.Limits = DefaultLimits
	}
	l.going = map[netip.Prefix]time.Time{}
	var b *vswitch.Bridge
	ready := make(chan struct{})
	b = vswitch.Open(l.RunDir, ovnlocal.ForwarderBridge, func(p vswitch.Packet) { <-ready; l.icmp.pass(p, b.Send) }, l.Log)
	close(ready)
	l.bridge = b
	return b
}

// opened is the bridge, or nil.
func (l *Linux) opened() *vswitch.Bridge {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bridge
}

// Close ends the connection to Open vSwitch. The bridge goes on by its flows, but for the ICMP of shared addresses.
func (l *Linux) Close() {
	l.mu.Lock()
	b := l.bridge
	l.bridge = nil
	l.mu.Unlock()
	if b != nil {
		b.Close()
	}
}

// Found is what is there when the agent starts.
type Found struct {
	// There says that the bridge has flows, and History from which life of the store they are.
	There   bool
	History string
	// Hosts are the numbers of those in it.
	Hosts []int32
	// Answers says that the last agent was ready.
	Answers bool
	// Announced are the routes.
	Announced []netip.Prefix
	// Port is that of edge0.
	Port ovnlocal.PublicPort
}

// foundIn is how long Found waits for Open vSwitch. Without edge0 there is nothing to find, and without an answer in that time it may have lost its flows anyway.
const foundIn = 5 * time.Second

// Found looks at the kernel and at Open vSwitch. Call it first.
func (l *Linux) Found(ctx context.Context) (f Found, err error) {
	b := l.open()
	if there, err := l.found(ctx, &f); err != nil || !there {
		return f, err
	}
	ctx, cancel := context.WithTimeout(ctx, foundIn)
	defer cancel()
	if err := b.Adopt(ctx, func() (func() vswitch.Rules, error) {
		r, err := l.adopt(ctx, b)
		if err != nil || r == nil {
			return nil, err
		}
		l.written, l.adopted = r, true
		return r.all, nil
	}); err != nil {
		l.written = nil
		l.Log.Info("nobody knows what the last agent wrote, so this one begins anew", "why", err.Error())
	}
	if l.written != nil {
		l.icmp.table.Store(l.written.table)
		f.There, f.History, f.Hosts, f.Answers = true, l.written.table.History, l.written.table.Hosts(), answering(ctx)
	}
	return f, nil
}

// found looks at what is in Linux.
func (l *Linux) found(ctx context.Context, f *Found) (there bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.routes, l.answers = map[netip.Prefix]bool{}, answering(ctx)
	link, err := device()
	if errors.Is(err, ErrNoDevice) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	rules, err := ourRules()
	if err != nil {
		return false, err
	}
	l.public = slices.Collect(maps.Keys(rules))
	for _, family := range families {
		all, err := netlink.RouteListFiltered(family, &netlink.Route{LinkIndex: link.Attrs().Index, Protocol: Protocol, Table: 0}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_PROTOCOL|netlink.RT_FILTER_TABLE)
		if err != nil {
			return false, err
		}
		for _, r := range all {
			if r.Table == hostTable {
				continue
			}
			if p, ok := prefixOf(r.Dst); ok {
				l.routes[p] = true
			}
		}
	}
	f.Announced = slices.Collect(maps.Keys(l.routes))
	f.Port.MTU, l.at = int32(link.Attrs().MTU), link.Attrs().Index //nolint:gosec // an MTU
	f.Port.Number, err = numberOf(link)
	return err == nil, err
}

// adopt reads what the last agent wrote, from the flows. nil: there is nothing. So everything goes on if this agent cannot ask the provider, and it is written anew if Open vSwitch starts
// again meanwhile.
func (l *Linux) adopt(ctx context.Context, b *vswitch.Bridge) (*rules, error) {
	notes, err := b.Flows(ctx, note)
	if err != nil || len(notes) == 0 {
		return nil, err
	}
	numbers, err1 := b.Flows(ctx, shared)
	pieces, err2 := b.Flows(ctx, piece)
	targets, err3 := b.Flows(ctx, target)
	owners, err4 := b.Flows(ctx, owner)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		return nil, err
	}
	t := &Table{History: notes[0].Note, Grains: make(map[Grain]int32, len(pieces)), Whole: map[netip.Addr]Whole{}}
	addresses, meters := map[uint32]netip.Addr{}, map[netip.Addr]uint32{}
	for _, s := range numbers {
		if a, ok := s.Match.Address(vswitch.Destination); ok {
			n := uint32(s.Value) //nolint:gosec // as flows.go wrote it
			addresses[n], meters[a] = a, n
		}
	}
	// The number of the address is in the value, as Open vSwitch does not give registers back as they were written: it puts two into one field.
	for _, s := range pieces {
		if a := addresses[uint32(s.Value>>32)]; a.IsValid() { //nolint:gosec // as above
			t.Grains[Grain{a, uint16(s.Value)}] = int32(uint16(s.Value >> 16)) //nolint:gosec // as above
		}
	}
	for _, s := range targets {
		if a, ok := s.Match.Address(vswitch.Destination); ok {
			t.Whole[a] = Whole{To: int32(s.Value)} //nolint:gosec // as above
		}
	}
	for _, s := range owners {
		if a, ok := s.Match.Address(vswitch.Source); ok {
			w := t.Whole[a]
			w.From = append(w.From, int32(s.Value)) //nolint:gosec // as above
			slices.Sort(w.From)
			t.Whole[a] = w
		}
	}
	return rulesFor(t, l.Limits, &rules{meters: meters}), nil
}

// numberOf is the number that the MAC of edge0 has.
func numberOf(link netlink.Link) (int32, error) {
	mac := link.Attrs().HardwareAddr
	if len(mac) != 6 {
		return 0, fmt.Errorf("%s has the MAC %q", link.Attrs().Name, mac)
	}
	return int32(mac[4])<<8 | int32(mac[5]), nil
}

func prefixOf(n *net.IPNet) (netip.Prefix, bool) {
	if n == nil {
		return netip.Prefix{}, false
	}
	a, ok := netip.AddrFromSlice(n.IP)
	bits, _ := n.Mask.Size()
	return netip.PrefixFrom(a, bits), ok
}

func netOf(p netip.Prefix) *net.IPNet {
	return &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}
}

// Write brings the bridge to want, and says whether that changed anything. New packets go by it then, and Settled says when all do.
func (l *Linux) Write(ctx context.Context, want *Table) (changed bool, err error) {
	b := l.open()
	if err := l.inLinux(ctx, want.Public); err != nil { // first: with the flows, packets come
		return false, err
	}
	there, err := l.There(ctx)
	if err != nil {
		return false, err
	}
	if l.lost.Swap(false) {
		l.written = nil
	}
	if there && b.There() && l.written != nil && l.written.table == want && !l.adopted {
		return false, nil
	}
	old := l.written
	now := rulesFor(want, l.Limits, old)
	var change *vswitch.Change // everything, as another version of us may have written other flows
	if old != nil && !l.adopted {
		c := now.since(old)
		change = &c
	}
	l.written, l.adopted = nil, false // nobody knows, until it is done
	// The agent and the flows change one after the other. A packet that is between them goes where the new table or the old one says, as with any that is on its way.
	l.icmp.table.Store(want)
	err = b.Write(ctx, now.all, change)
	if err == nil || errors.Is(err, vswitch.ErrAway) { // then the bridge gets this table once Open vSwitch is back, and b.There says when
		l.written = now
	}
	return true, err
}

// inLinux has all that a forwarder needs besides the flows.
func (l *Linux) inLinux(ctx context.Context, public []netip.Prefix) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	link, err := device()
	if err != nil {
		return err
	}
	l.public = public
	if err := l.filter(ctx); err != nil {
		return err
	}
	if l.at != link.Attrs().Index { // its routes went with the old one
		l.at, l.routes = link.Attrs().Index, map[netip.Prefix]bool{}
	}
	return l.setUp(link, public)
}

// There says whether the bridge has all flows of a Write. While the next one is on its way, those of the last one count. Who takes away or changes single flows is on their own.
func (l *Linux) There(ctx context.Context) (bool, error) {
	b := l.opened()
	if b == nil || !b.Passes() {
		return false, nil
	}
	there, err := b.Has(ctx, note)
	if err == nil && !there {
		l.lost.Store(true)
	}
	return there, err
}

// Cached is what the kernel of this machine remembers of the flows.
func (l *Linux) Cached(ctx context.Context) (vswitch.Cache, error) {
	return vswitch.Cached(ctx, l.RunDir)
}

// Settled returns once no packet goes by a table from before the last Write.
func (l *Linux) Settled(ctx context.Context) error {
	b := l.opened()
	if b == nil {
		return errors.New("nothing is written")
	}
	return b.Settled(ctx)
}

// silent is the chain that is only there while the hosts get no answers to their looks.
const tableName, silent = "ectobase-forwarder", "silent"

// answering says whether the hosts get answers, as the last agent left it.
func answering(ctx context.Context) bool {
	rules, err := nft.Run(ctx, "", "list", "table", "inet", tableName)
	return err == nil && !strings.Contains(rules, "chain "+silent)
}

// filter has Linux keep no connections of what passes here: another program on the machine, such as Docker or kube-proxy, makes it do so for everything, and then a flood would
// fill that table for the whole machine. And while this forwarder is not ready, Linux does not answer the looks of the hosts. That is no flow, as Open vSwitch may be what is away.
func (l *Linux) filter(ctx context.Context) error {
	sets := ""
	for _, v := range []struct {
		name string
		four bool
	}{{"4", true}, {"6", false}} {
		var all []string
		for _, p := range l.public {
			if p.Addr().Is4() == v.four {
				all = append(all, p.String())
			}
		}
		elements := ""
		if len(all) > 0 {
			elements = " elements = { " + strings.Join(all, ", ") + " };"
		}
		sets += fmt.Sprintf("\tset public%s { type ipv%s_addr; flags interval; auto-merge;%s }\n", v.name, v.name, elements)
	}
	looks := ""
	if !l.answers {
		looks = fmt.Sprintf("\t# It is not ready.\n\tchain %s { type filter hook input priority filter; policy accept;\n\t\tiifname %q icmpv6 type echo-request drop\n\t}\n", silent, ovnlocal.PublicForwarder)
	}
	in, out, after := l.answersToHost()
	want := fmt.Sprintf(`table inet %[1]s
delete table inet %[1]s
table inet %[1]s {
%[2]s	chain in { type filter hook prerouting priority raw; policy accept;
		# The tunnels have another port for each connection in them, so each would take two places of the kernel's table.
		udp dport 6081 fib daddr type local notrack
%[6]s		iifname %[3]q notrack
		# What a VM of this machine sends to a public address is for the NAT of the host.
		iifname %[4]q accept
		ip daddr @public4 notrack
		ip6 daddr @public6 notrack
	}
	# What this machine itself says about a packet, for example that it is too large.
	chain out { type filter hook output priority raw; policy accept;
		udp dport 6081 notrack
%[7]s		ip daddr @public4 notrack
		ip6 daddr @public6 notrack
	}
	# Answers to connections of this machine, and nothing else: so nobody can fill the table of the kernel by it.
	chain known { type filter hook prerouting priority mangle; policy accept;
		iifname %[3]q ct state new drop
	}
%[8]s%[5]s}
`, tableName, sets, ovnlocal.PublicForwarder, ovnlocal.NATDevice, looks, in, out, after)
	generation, err := nft.Generation()
	if err != nil {
		return err
	}
	if want == l.filtered {
		if generation == l.generation {
			return nil
		}
		// Somebody changed some rule. Was it ours?
		if _, err := nft.Run(ctx, "", "list", "chain", "inet", tableName, "out"); err == nil {
			l.generation = generation
			return nil
		}
	}
	l.filtered = ""
	if _, err := nft.Run(ctx, want, "-f", "-"); err != nil {
		return fmt.Errorf("the rules, which need the kernel modules nf_tables, nft_ct and nft_fib_inet: %w", err)
	}
	if l.generation, err = nft.Generation(); err != nil {
		return err
	}
	l.filtered = want
	return nil
}

// answersToHost are the rules for a machine that is a host too. What its VMs send to a public address with an address of the machine comes back by edge0, and only with the
// connection Linux knows for which VM it is. The machine itself may have the same ports, so its own connections by them are kept too. If a VM has such a port for the same
// destination already, Linux gives the machine another one, and that has to be one of these as well: to others the answers come without a connection. An ICMP error never makes an entry.
func (l *Linux) answersToHost() (in, out, after string) {
	if l.LastNAT == 0 {
		return "", "", ""
	}
	ports := fmt.Sprintf("%d-%d", l.FirstNAT, l.LastNAT)
	for _, what := range []string{
		"meta l4proto { tcp, udp } th dport " + ports, "icmp type echo-reply icmp id " + ports, "icmpv6 type echo-reply icmpv6 id " + ports,
		"icmp type { destination-unreachable, time-exceeded, parameter-problem }", "icmpv6 type { destination-unreachable, packet-too-big, time-exceeded, parameter-problem }",
	} {
		in += fmt.Sprintf("\t\tiifname %q %s fib daddr type local accept\n", ovnlocal.PublicForwarder, what)
	}
	for _, what := range []string{"meta l4proto { tcp, udp } th sport " + ports, "icmp type echo-request icmp id " + ports, "icmpv6 type echo-request icmpv6 id " + ports} {
		out += "\t\t" + what + " accept\n"
		after += fmt.Sprintf("\t\toifname %q %s fib saddr type local snat to :%s\n", ovnlocal.PublicForwarder, what, ports)
	}
	return in, out, "\tchain after { type nat hook postrouting priority srcnat - 1; policy accept;\n" + after + "\t}\n"
}

func (l *Linux) set(name, value string) error {
	f := filepath.Join(l.SysctlDir, name)
	b, err := os.ReadFile(f)
	if err != nil || strings.TrimSpace(string(b)) == value {
		return err
	}
	return os.WriteFile(f, []byte(value), 0)
}

func (l *Linux) is(name, value string) bool {
	b, err := os.ReadFile(filepath.Join(l.SysctlDir, name))
	return err == nil && strings.TrimSpace(string(b)) == value
}

var families = []int{netlink.FAMILY_V4, netlink.FAMILY_V6}

// setUp takes edge0 up and gives it its address, and sends to it what goes to the public addresses.
func (l *Linux) setUp(link netlink.Link, public []netip.Prefix) error {
	name := link.Attrs().Name
	for _, s := range [][2]string{
		// An address of a VM may have no route here, or one to the outside. 2 also holds if rp_filter is on for all interfaces.
		{"ipv4/conf/" + name + "/rp_filter", "2"}, {"ipv4/conf/" + name + "/forwarding", "1"}, {"ipv4/conf/" + name + "/accept_redirects", "0"},
		{"ipv6/conf/" + name + "/addr_gen_mode", "1"}, {"ipv6/conf/" + name + "/accept_ra", "0"}, {"ipv6/conf/" + name + "/autoconf", "0"}, {"ipv6/conf/" + name + "/accept_redirects", "0"},
	} {
		if err := l.set(s[0], s[1]); err != nil {
			return err
		}
	}
	// In the VRF, as the kernel looks there for the way of what it says itself about a packet. This takes the addresses away, so it comes first.
	if err := l.join(link); err != nil {
		return err
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		if err := netlink.LinkSetUp(link); err != nil {
			return err
		}
	}
	number, err := numberOf(link)
	if err != nil {
		return err
	}
	own := &net.IPNet{IP: dataplane.PublicAddress(number).AsSlice(), Mask: net.CIDRMask(64, 128)}
	if have, err := netlink.AddrList(link, netlink.FAMILY_V6); err != nil {
		return err
	} else {
		for _, a := range have { // one that it had with another number
			if !a.IP.Equal(own.IP) {
				if err := netlink.AddrDel(link, &a); err != nil {
					return fmt.Errorf("its old address: %w", err)
				}
			}
		}
	}
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: own, Flags: unix.IFA_F_NODAD}); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("the address: %w", err)
	}
	// Without an address of IPv4 the kernel takes no IPv4 packet from it whose sender has no route to it, also with rp_filter 2: so none while it is not
	// ready. With the scope of the host, it is never the sender of anything.
	four := &netlink.Addr{IPNet: netOf(netip.PrefixFrom(netip.MustParseAddr(nat.Host4), 32)), Scope: unix.RT_SCOPE_HOST}
	if err := netlink.AddrAdd(link, four); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("the address of IPv4: %w", err)
	}
	// Without edge0 its routes are gone, and what comes for a public address would go back to the outside by the default route. These stay, and are the last choice.
	for _, f := range families {
		if err := netlink.RouteAdd(last(f)); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("the route that drops: %w", err)
		}
	}
	hardware, err := net.ParseMAC(nobodyMAC)
	if err != nil {
		return err
	}
	if err := netlink.NeighSet(&netlink.Neigh{LinkIndex: link.Attrs().Index, Family: netlink.FAMILY_V6, State: netlink.NUD_PERMANENT, IP: nobody.AsSlice(), HardwareAddr: hardware}); err != nil {
		return fmt.Errorf("the neighbour: %w", err)
	}
	for _, r := range []*netlink.Route{
		{Family: netlink.FAMILY_V4, Dst: netOf(netip.MustParsePrefix("0.0.0.0/0")), Via: &netlink.Via{AddrFamily: unix.AF_INET6, Addr: nobody.AsSlice()}},
		{Family: netlink.FAMILY_V6, Dst: netOf(netip.MustParsePrefix("::/0")), Gw: nobody.AsSlice()},
	} {
		r.LinkIndex, r.Table, r.Protocol = link.Attrs().Index, hostTable, Protocol
		if err := netlink.RouteAdd(r); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("the route to the hosts: %w", err)
		}
	}
	have, err := ourRules()
	if err != nil {
		return err
	}
	maps.DeleteFunc(l.going, func(p netip.Prefix, _ time.Time) bool {
		_, there := have[p]
		return !there || slices.Contains(public, p)
	})
	now, ranges := time.Now(), slices.Clone(public)
	for p := range have {
		if slices.Contains(public, p) {
			continue
		}
		if _, known := l.going[p]; !known {
			l.going[p] = now.Add(goesOn)
		}
		if now.Before(l.going[p]) {
			ranges = append(ranges, p)
		}
	}
	slices.SortFunc(ranges, netip.Prefix.Compare)
	if !slices.Equal(ranges, l.lookedFor) || now.Sub(l.looked) > again {
		if err := l.leaveToOperator(ranges); err != nil {
			return fmt.Errorf("what the operator has routes for: %w", err)
		}
		l.looked, l.lookedFor = now, ranges
	}
	return ruleTo(ranges, have)
}

// leaveToOperator finds the routes of others for a part of a range, such as the network of the uplink with the next router, and has our table say nothing about them: then those
// count, as without us. One for a whole range does not count, as some have one only to announce it.
func (l *Linux) leaveToOperator(ranges []netip.Prefix) error {
	table := 0
	if len(ranges) > 0 { // without one, a VRF may be gone already
		var err error
		if table, err = l.table(); err != nil {
			return err
		}
	}
	want, have := map[netip.Prefix]bool{}, map[netip.Prefix]bool{}
	complete := true
	for _, f := range families {
		if err := netlink.RouteListFilteredIter(f, &netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE, func(r netlink.Route) bool {
			p, ok := prefixOf(r.Dst)
			switch {
			case !ok:
			case r.Table == hostTable:
				if r.Type == unix.RTN_THROW {
					have[p] = true
				}
			case r.Table == table && r.Protocol != Protocol && slices.ContainsFunc(ranges, func(all netip.Prefix) bool { return all.Bits() < p.Bits() && all.Contains(p.Addr()) }):
				want[p] = true
			}
			return true
		}); errors.Is(err, netlink.ErrDumpInterrupted) {
			complete = false // with a large table that changes all the time. What it found is there, and the rest comes the next time
		} else if err != nil {
			return err
		}
	}
	var errs []error
	for p := range want {
		if !have[p] {
			l.Log.Info("the machine has a route for a part of a public range. That one counts, and no VM gets what comes here for these addresses", "route", p.String())
			errs = append(errs, netlink.RouteAdd(throw(p)))
		}
	}
	for p := range have {
		if complete && !want[p] {
			errs = append(errs, netlink.RouteDel(throw(p)))
		}
	}
	return errors.Join(errs...)
}

// throw is a route that says: ask the next rule.
func throw(p netip.Prefix) *netlink.Route {
	return &netlink.Route{Family: familyOf(p.Addr()), Dst: netOf(p), Table: hostTable, Protocol: Protocol, Type: unix.RTN_THROW}
}

func familyOf(a netip.Addr) int {
	if a.Is4() {
		return netlink.FAMILY_V4
	}
	return netlink.FAMILY_V6
}

// join makes edge0 a part of the VRF, or takes it out of the one of before.
func (l *Linux) join(link netlink.Link) error {
	want := 0
	if l.VRF != "" {
		vrf, err := l.vrf()
		if err != nil {
			return err
		}
		want = vrf.Index
	}
	if link.Attrs().MasterIndex == want {
		return nil
	}
	return netlink.LinkSetMasterByIndex(link, want)
}

func (l *Linux) vrf() (*netlink.Vrf, error) {
	link, err := netlink.LinkByName(l.VRF)
	if err != nil {
		return nil, fmt.Errorf("the VRF %s: %w", l.VRF, err)
	}
	vrf, is := link.(*netlink.Vrf)
	if !is {
		return nil, fmt.Errorf("%s is no VRF", l.VRF)
	}
	return vrf, nil
}

// table is the routing table with the way to the outside.
func (l *Linux) table() (int, error) {
	if l.VRF == "" {
		return unix.RT_TABLE_MAIN, nil
	}
	vrf, err := l.vrf()
	if err != nil {
		return 0, err
	}
	return int(vrf.Table), nil
}

// last is the route in our table that drops.
func last(family int) *netlink.Route {
	return &netlink.Route{Family: family, Dst: netOf(everything[family]), Table: hostTable, Protocol: Protocol, Type: unix.RTN_BLACKHOLE, Priority: 1 << 30}
}

// ruleTo makes a rule for each range, and takes away all others of ours.
func ruleTo(ranges []netip.Prefix, have map[netip.Prefix]netlink.Rule) error {
	var errs []error
	for _, p := range ranges {
		if _, there := have[p]; there {
			delete(have, p)
			continue
		}
		r := netlink.NewRule()
		r.Family, r.Priority, r.Dst, r.Table = familyOf(p.Addr()), toHosts, netOf(p), hostTable
		if err := netlink.RuleAdd(r); err != nil {
			errs = append(errs, fmt.Errorf("the rule for %s: %w", p, err))
		}
	}
	for _, r := range have {
		errs = append(errs, netlink.RuleDel(&r))
	}
	return errors.Join(errs...)
}

// ourRules are those that are there: with our preference and our table.
func ourRules() (map[netip.Prefix]netlink.Rule, error) {
	ours := map[netip.Prefix]netlink.Rule{}
	for _, f := range families {
		have, err := netlink.RuleListFiltered(f, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range have {
			if r.Priority != toHosts || r.Table != hostTable {
				continue
			}
			p, _ := prefixOf(r.Dst)
			r.Family = f
			ours[p] = r
		}
	}
	return ours, nil
}

// Announce makes the routes that tell the outside of these addresses, and takes away all others of ours. ready: the hosts get answers to
// their looks. Whoever stops tells the outside first, and whoever begins tells it last.
func (l *Linux) Announce(ctx context.Context, ready bool, public []netip.Prefix) error {
	if !ready {
		public = nil
	} else if there, _ := l.There(ctx); !there {
		return errors.New("the flows are not in, so nobody may send anything yet")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if ready {
		if err := l.answer(ctx, true); err != nil {
			return err
		}
	}
	link, err := device()
	if errors.Is(err, ErrNoDevice) { // its routes are gone too
		l.routes = map[netip.Prefix]bool{}
		return l.answer(ctx, false)
	} else if err != nil {
		return err
	}
	table, err := l.table()
	if err != nil {
		return err
	}
	var errs []error
	route := func(p netip.Prefix) *netlink.Route {
		return &netlink.Route{LinkIndex: link.Attrs().Index, Dst: netOf(p), Table: table, Protocol: Protocol, Scope: netlink.SCOPE_LINK}
	}
	for _, p := range public {
		// One that is there already is found so, and nobody hears of it.
		if err := netlink.RouteAdd(route(p)); err == nil {
			l.routes[p] = true
		} else if !errors.Is(err, unix.EEXIST) {
			errs = append(errs, fmt.Errorf("the route to %s: %w", p, err))
		} else if !l.routes[p] {
			errs = append(errs, fmt.Errorf("there is a route to %s already that is not ours", p))
		}
	}
	for p := range l.routes {
		if slices.Contains(public, p) {
			continue
		}
		if err := netlink.RouteDel(route(p)); err != nil && !errors.Is(err, unix.ESRCH) {
			errs = append(errs, fmt.Errorf("the route to %s that goes: %w", p, err))
			continue
		}
		delete(l.routes, p)
	}
	if !ready {
		errs = append(errs, l.answer(ctx, false))
	}
	return errors.Join(errs...)
}

// answer has Linux get the looks of the hosts, which it answers, or not.
func (l *Linux) answer(ctx context.Context, yes bool) error {
	if l.answers == yes {
		return nil
	}
	l.answers = yes
	err := l.filter(ctx)
	if err != nil {
		l.answers = !yes // so the next one tries it again
	}
	return err
}

// Remove takes all away but edge0 and its bridge, which have to be gone before: without our rules Linux would do anything with what comes from there.
func (l *Linux) Remove(ctx context.Context) error {
	if _, err := device(); err == nil {
		return errors.New(ovnlocal.PublicForwarder + " is still there")
	} else if !errors.Is(err, ErrNoDevice) {
		return err
	}
	l.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	have, err := ourRules()
	if err != nil {
		return err
	}
	err = errors.Join(ruleTo(nil, have), l.leaveToOperator(nil))
	for _, f := range families {
		if e := netlink.RouteDel(last(f)); e != nil && !errors.Is(e, unix.ESRCH) {
			err = errors.Join(err, e)
		}
	}
	if _, missing := nft.Run(ctx, "", "list", "table", "inet", tableName); missing == nil {
		_, e := nft.Run(ctx, "delete table inet "+tableName+"\n", "-f", "-")
		err = errors.Join(err, e)
	}
	l.icmp.table.Store(nil)
	l.written, l.adopted = nil, false
	l.answers, l.public, l.at, l.filtered, l.routes = false, nil, 0, "", map[netip.Prefix]bool{}
	l.going, l.looked, l.lookedFor = map[netip.Prefix]time.Time{}, time.Time{}, nil
	return err
}

// Dropped counts the packets that were dropped, by the reason. It begins anew when everything is written anew.
func (l *Linux) Dropped(ctx context.Context) (map[string]uint64, error) {
	b := l.opened()
	if b == nil {
		return nil, errors.New("nothing is written")
	}
	n := map[string]uint64{WrongSender: l.icmp.wrong.Load(), NoPiece: l.icmp.nobody.Load(), TooManyPings: b.Missed()}
	for kind, reason := range reasonOf {
		flows, err := b.Flows(ctx, kind)
		if err != nil {
			return nil, err
		}
		for _, f := range flows {
			n[reason] += f.Packets
		}
	}
	meters, err := b.Dropped(ctx)
	for m, dropped := range meters {
		if m == allErrors {
			n[TooManyErrors] += dropped
		} else {
			n[TooManyPings] += dropped
		}
	}
	return n, err
}

// Hop is a next router.
type Hop struct {
	Address netip.Addr
	Link    int
}

// Routers are the next routers to the outside, by whether they are for IPv4: those of the default routes with the least metric.
func (l *Linux) Routers() (map[bool][]Hop, error) {
	table, err := l.table()
	if err != nil {
		return nil, err
	}
	hops := map[bool][]Hop{}
	for _, f := range families {
		all, err := netlink.RouteListFiltered(f, &netlink.Route{Table: table, Dst: netOf(everything[f])}, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_DST)
		if err != nil {
			return nil, err
		}
		best := -1
		for _, r := range all {
			if r.Type != unix.RTN_UNICAST || best >= 0 && r.Priority > best {
				continue
			}
			if best < 0 || r.Priority < best {
				best, hops[f == netlink.FAMILY_V4] = r.Priority, nil
			}
			paths := r.MultiPath
			if len(paths) == 0 {
				paths = []*netlink.NexthopInfo{{LinkIndex: r.LinkIndex, Gw: r.Gw, Via: r.Via}}
			}
			for _, p := range paths {
				ip := p.Gw
				if v, is := p.Via.(*netlink.Via); is && v != nil {
					ip = v.Addr
				}
				a, _ := netip.AddrFromSlice(ip)
				hops[f == netlink.FAMILY_V4] = append(hops[f == netlink.FAMILY_V4], Hop{a.Unmap(), p.LinkIndex})
			}
		}
	}
	return hops, nil
}

var everything = map[int]netip.Prefix{netlink.FAMILY_V4: netip.MustParsePrefix("0.0.0.0/0"), netlink.FAMILY_V6: netip.MustParsePrefix("::/0")}

// Needs says what of the machine keeps it from passing packets on, and what only makes it worse. The agent changes none of it: it is
// the operator's, and holds for all that the machine does.
func (l *Linux) Needs(hops map[bool][]Hop, families map[bool]bool) (missing, better []string) {
	for v4 := range families {
		if v4 {
			seen := map[string]bool{}
			for _, h := range hops[true] {
				link, err := netlink.LinkByIndex(h.Link)
				if err != nil {
					continue // the look at the router says so
				}
				name := link.Attrs().Name
				if !seen[name] && !l.is("ipv4/conf/"+name+"/forwarding", "1") {
					missing = append(missing, fmt.Sprintf("net.ipv4.conf.%s.forwarding is not 1", name))
				}
				seen[name] = true
			}
		} else if !l.is("ipv6/conf/all/forwarding", "1") {
			missing = append(missing, "net.ipv6.conf.all.forwarding is not 1")
		}
		if f := map[bool]string{true: "ipv4", false: "ipv6"}[v4]; len(hops[v4]) > 1 && l.is(f+"/fib_multipath_hash_policy", "0") {
			better = append(better, fmt.Sprintf("net.%s.fib_multipath_hash_policy is 0: all from one address to another takes the same of the %d next routers", f, len(hops[v4])))
		}
	}
	slices.Sort(missing)
	return missing, better
}
