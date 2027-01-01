// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package forward passes packets on between the hosts and the outside, for public addresses, with Linux: nftables and routes. It keeps no
// connections. Which host a packet belongs to follows from its address and port alone (Table), so every forwarder does the same.
//
// What it makes is its own, and it changes nothing of others: two tables of nftables, the device edge0, rules of policy routing with the
// preference 94, the routing table Mark, and routes with the protocol Protocol. Whoever announces these
// to the outside is somebody else. The one thing for the whole machine is
// net.ipv4.icmp_errors_use_inbound_ifaddr, and only where fwmark_reflect is on.
package forward

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Protocol is that of our routes (ip route show proto 94). So they are found again, whatever happened to the agent.
const Protocol = 94

// toHosts is the preference of our rule, beside those of the translator (nat/linux). It sends what is marked for a host to edge0.
const toHosts = 94

// Linux is the forwarder in the network that the process is in. One of its methods runs at a time.
type Linux struct {
	// SysctlDir is /proc/sys/net, or where a container has the host's.
	SysctlDir string
	// VRF is the one whose routing table has the way to the outside. edge0 becomes a part of it, and it gets our routes. Empty: the main table.
	VRF string

	written    *Table // the last one, or nil: not known
	answers    bool   // the hosts get answers to their looks
	at         int    // the edge0 that it was written for
	handles    string // of our tables
	generation uint32 // of the kernel's rules when the handles were seen. 0: not known
	routes     map[netip.Prefix]bool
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

type tables []struct {
	Table *struct {
		Family, Name, Comment string
		Handle                int
	}
	Map *struct {
		Elem [][]any
	}
	Set *struct {
		Elem []any
	}
	Counter *struct {
		Name    string
		Packets uint64
	}
}

// ask runs a command of nft that lists something.
func ask(ctx context.Context, args ...string) (tables, error) {
	out, err := nft.Run(ctx, "", append([]string{"-j"}, args...)...)
	if err != nil {
		return nil, err
	}
	var all struct{ Nftables tables }
	return all.Nftables, json.Unmarshal([]byte(out), &all)
}

// ours says which tables of ours are there, and from which life of the store.
func ours(ctx context.Context) (handles, history string, err error) {
	all, err := ask(ctx, "list", "tables")
	if err != nil {
		return "", "", err
	}
	for _, t := range all {
		if t.Table != nil && t.Table.Name == tableName {
			handles += fmt.Sprintf("%s %d ", t.Table.Family, t.Table.Handle)
			history += t.Table.Comment // only one of the two has it
		}
	}
	return handles, history, nil
}

// Found is what is in the kernel when the agent starts.
type Found struct {
	// There says that there is a table, and History from which life of the store it is.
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

// Found looks at the kernel. Call it first.
func (l *Linux) Found(ctx context.Context) (f Found, err error) {
	l.routes = map[netip.Prefix]bool{}
	if link, err := device(); err == nil {
		for _, family := range families {
			all, err := netlink.RouteListFiltered(family, &netlink.Route{LinkIndex: link.Attrs().Index, Protocol: Protocol, Table: 0}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_PROTOCOL|netlink.RT_FILTER_TABLE)
			if err != nil {
				return f, err
			}
			for _, r := range all {
				if r.Table == Mark {
					continue
				}
				if p, ok := prefixOf(r.Dst); ok {
					l.routes[p] = true
				}
			}
		}
		l.at = link.Attrs().Index
		if f.Port.Number, err = numberOf(link); err != nil {
			return f, err
		}
		f.Port.MTU = int32(link.Attrs().MTU) //nolint:gosec // an MTU
	} else if !errors.Is(err, ErrNoDevice) {
		return f, err
	}
	f.Announced = slices.Collect(maps.Keys(l.routes))
	handles, history, err := ours(ctx)
	if err != nil || handles == "" {
		return f, err
	}
	f.There, f.History = true, history
	l.handles = handles
	if strings.Count(handles, " ") != 4 {
		return f, nil // one of the two is gone, so nothing is passed on
	}
	hosts, err1 := ask(ctx, "list", "map", "netdev", tableName, "mac")
	answers, err2 := ask(ctx, "list", "set", "inet", tableName, "answers")
	if err := errors.Join(err1, err2); err != nil {
		return f, err
	}
	for _, t := range hosts {
		if t.Map == nil {
			continue
		}
		for _, e := range t.Map.Elem {
			if mark, ok := e[0].(float64); ok {
				f.Hosts = append(f.Hosts, int32(uint32(mark)&^markMask)) //nolint:gosec // 15 bits
			}
		}
	}
	for _, t := range answers {
		l.answers = l.answers || t.Set != nil && len(t.Set.Elem) > 0
	}
	f.Answers = l.answers
	return f, nil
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

// Write brings the kernel to want, and says whether that changed anything. The device goes up last: before, nothing would check what comes from it.
func (l *Linux) Write(ctx context.Context, want *Table) (changed bool, err error) {
	link, err := device()
	if err != nil {
		return false, err
	}
	there, err := l.There(ctx)
	if err != nil {
		return false, err
	}
	if !there || l.at != link.Attrs().Index { // the rules of edge0 went with it, and its routes too
		l.written = nil
	}
	if l.at != link.Attrs().Index {
		l.routes = map[netip.Prefix]bool{}
	}
	if s := want.since(l.written, l.answers); s != "" {
		l.written, l.handles, l.generation = nil, "", 0
		if _, err := nft.Run(ctx, s, "-f", "-"); err != nil {
			return false, fmt.Errorf("the rules, which need the kernel modules nf_tables and nft_tproxy: %w", err)
		}
		generation, err := nft.Generation()
		if err != nil {
			return false, err
		}
		if l.handles, _, err = ours(ctx); err != nil {
			return false, err
		}
		l.written, l.at, l.generation = want, link.Attrs().Index, generation
		changed = true
	}
	return changed, l.setUp(link)
}

// There says whether our tables are still those that were written. It asks the kernel only if somebody changed some rule since. Who changes something
// inside of them is on their own.
func (l *Linux) There(ctx context.Context) (bool, error) {
	if l.handles == "" {
		return false, nil
	}
	now, err := nft.Generation()
	if err != nil || now == l.generation {
		return err == nil, err
	}
	handles, _, err := ours(ctx)
	if err != nil || handles != l.handles {
		return false, err
	}
	l.generation = now
	return true, nil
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

// setUp gives edge0 its address and its routes, and takes it up.
func (l *Linux) setUp(link netlink.Link) error {
	// This is for the whole machine, so only where it is needed: with fwmark_reflect, which the NAT of a host turns on, the kernel chooses the address of an error
	// while that has the mark for a host. It then takes that of any interface, and the outside may not accept it. Now it takes the one at which the packet came in.
	if l.is("ipv4/fwmark_reflect", "1") {
		if err := l.set("ipv4/icmp_errors_use_inbound_ifaddr", "1"); err != nil {
			return err
		}
	}
	name, at := link.Attrs().Name, link.Attrs().Index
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
	hardware, err := net.ParseMAC(nobodyMAC)
	if err != nil {
		return err
	}
	if err := netlink.NeighSet(&netlink.Neigh{LinkIndex: at, Family: netlink.FAMILY_V6, State: netlink.NUD_PERMANENT, IP: nobody.AsSlice(), HardwareAddr: hardware}); err != nil {
		return fmt.Errorf("the neighbour: %w", err)
	}
	for _, r := range []*netlink.Route{
		{Family: netlink.FAMILY_V4, Dst: netOf(netip.MustParsePrefix("0.0.0.0/0")), Via: &netlink.Via{AddrFamily: unix.AF_INET6, Addr: nobody.AsSlice()}},
		{Family: netlink.FAMILY_V6, Dst: netOf(netip.MustParsePrefix("::/0")), Gw: nobody.AsSlice()},
	} {
		r.LinkIndex, r.Table, r.Protocol = at, Mark, Protocol
		if err := netlink.RouteAdd(r); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("the route to the hosts: %w", err)
		}
	}
	return rules()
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

// rules makes the rules of policy routing.
func rules() error {
	want := map[string]*netlink.Rule{}
	for _, f := range families {
		mask := uint32(markMask)
		r := netlink.NewRule()
		r.Family, r.Priority, r.Mark, r.Mask, r.Table = f, toHosts, Mark, &mask, Mark
		want[ruleKey(r)] = r
	}
	have, err := ourRules()
	if err != nil {
		return err
	}
	there := map[string]bool{}
	for i := range have {
		there[ruleKey(&have[i])] = true
	}
	var errs []error
	for k, r := range want {
		if !there[k] {
			errs = append(errs, netlink.RuleAdd(r))
		}
	}
	for i := range have { // after that, so that there always is one
		if want[ruleKey(&have[i])] == nil {
			errs = append(errs, netlink.RuleDel(&have[i]))
		}
	}
	return errors.Join(errs...)
}

func ruleKey(r *netlink.Rule) string {
	mask := uint32(0)
	if r.Mask != nil {
		mask = *r.Mask
	}
	return fmt.Sprint(r.Family, " ", r.Priority, " ", r.Mark, " ", mask, " ", r.Table)
}

// ourRules are those that are there: with our preference and our mark.
func ourRules() (all []netlink.Rule, err error) {
	for _, f := range families {
		have, err := netlink.RuleListFiltered(f, nil, 0)
		if err != nil {
			return nil, err
		}
		for _, r := range have {
			if r.Family = f; r.Priority == toHosts && r.Mark == Mark {
				all = append(all, r)
			}
		}
	}
	return all, nil
}

// Announce makes the routes that tell the outside of these addresses, and takes away all others of ours. ready: the hosts get answers to
// their looks. Whoever stops tells the outside first, and whoever begins tells it last.
func (l *Linux) Announce(ctx context.Context, ready bool, public []netip.Prefix) error {
	if !ready {
		public = nil
	}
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

// answer has the kernel answer the looks of the hosts, or not.
func (l *Linux) answer(ctx context.Context, yes bool) error {
	if l.answers == yes {
		return nil
	}
	if l.handles != "" {
		verb := map[bool]string{true: "add", false: "delete"}[yes]
		if _, err := nft.Run(ctx, fmt.Sprintf("%s element %sanswers { %q }\n", verb, inet, ovnlocal.PublicForwarder), "-f", "-"); err != nil {
			return err
		}
	}
	l.answers = yes // and so the next whole table has it
	return nil
}

// Remove takes all away but edge0, which has to be gone before: without our rules it would pass on whatever comes.
func (l *Linux) Remove(ctx context.Context) error {
	if _, err := device(); err == nil {
		return errors.New(ovnlocal.PublicForwarder + " is still there")
	} else if !errors.Is(err, ErrNoDevice) {
		return err
	}
	have, err := ourRules()
	if err != nil {
		return err
	}
	var errs []error
	for i := range have {
		errs = append(errs, netlink.RuleDel(&have[i]))
	}
	handles, _, err := ours(ctx)
	errs = append(errs, err)
	for _, family := range []string{"inet", "netdev"} {
		if strings.Contains(handles, family+" ") {
			_, err := nft.Run(ctx, "delete table "+family+" "+tableName+"\n", "-f", "-")
			errs = append(errs, err)
		}
	}
	l.written, l.handles, l.generation, l.answers, l.at, l.routes = nil, "", 0, false, 0, map[netip.Prefix]bool{}
	return errors.Join(errs...)
}

// Dropped counts the packets that were dropped, by the reason. It begins anew with each whole table.
func (l *Linux) Dropped(ctx context.Context) (map[string]uint64, error) {
	all, err := ask(ctx, "list", "counters", "table", "inet", tableName)
	n := map[string]uint64{}
	for _, t := range all {
		if t.Counter != nil {
			n[t.Counter.Name] = t.Counter.Packets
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
