// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// public sets up the device that the forwarders are behind, and the way to them. It looks at all of it each time: OVN takes the device away with the
// last forwarder, and what comes later with this name has nothing of that.
func (t *Translator) public(want nat.Public) error {
	if want.Device == "" {
		return nil
	}
	link, err := netlink.LinkByName(want.Device)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, s := range [][3]string{
		{"ipv4", "forwarding", "1"}, {"ipv4", "send_redirects", "0"}, {"ipv4", "accept_redirects", "0"},
		// With the mark of the VPC, the way back to where an answer comes from is by this device too. So it passes a strict rp_filter, and the host
		// needs no such route of its own.
		{"ipv4", "src_valid_mark", "1"},
		{"ipv6", "addr_gen_mode", "1"}, {"ipv6", "accept_ra", "0"}, {"ipv6", "autoconf", "0"}, {"ipv6", "accept_redirects", "0"},
	} {
		if err := t.set(s[0], "conf/"+want.Device+"/"+s[1], s[2]); err != nil && (s[0] != "ipv6" || !errors.Is(err, os.ErrNotExist)) {
			return err
		}
	}
	if link.Attrs().Flags&unix.IFF_UP == 0 {
		if err := netlink.LinkSetUp(link); err != nil {
			return err
		}
	}
	has, err := netlink.AddrList(link, netlink.FAMILY_V6)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(has, func(h netlink.Addr) bool { return h.IP.Equal(want.Address.AsSlice()) }) {
		a := &netlink.Addr{IPNet: &net.IPNet{IP: want.Address.AsSlice(), Mask: net.CIDRMask(64, 128)}, Scope: unix.RT_SCOPE_LINK, Flags: unix.IFA_F_NODAD}
		if err := netlink.AddrAdd(link, a); err != nil && !errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("%s at %s: %w", a.IPNet, want.Device, err)
		}
	}
	if err := neighbours(link, want.Forwarders); err != nil {
		return fmt.Errorf("the forwarders as neighbours: %w", err)
	}
	for _, f := range families {
		if err := toForwarders(link, f, want.Forwarders); err != nil {
			return fmt.Errorf("the route to the forwarders: %w", err)
		}
	}
	return nil
}

// neighbours has the MAC of each forwarder there, and of nobody else. OVN answers who asks for it, but only while ovn-controller runs, and the VMs
// have to go on without that.
func neighbours(link netlink.Link, want []nat.Forwarder) error {
	at := link.Attrs().Index
	has, err := netlink.NeighList(at, netlink.FAMILY_V6)
	if err != nil {
		return err
	}
	known := map[netip.Addr]net.HardwareAddr{}
	for _, n := range has {
		a, _ := netip.AddrFromSlice(n.IP)
		if n.State != netlink.NUD_PERMANENT {
			continue
		}
		if !slices.ContainsFunc(want, func(f nat.Forwarder) bool { return f.Address == a }) {
			if err := netlink.NeighDel(&n); err != nil && !errors.Is(err, unix.ENOENT) {
				return err
			}
			continue
		}
		known[a] = n.HardwareAddr
	}
	for _, f := range want {
		mac, err := net.ParseMAC(f.MAC)
		if err != nil {
			return err
		}
		if bytes.Equal(known[f.Address], mac) {
			continue
		}
		if err := netlink.NeighSet(&netlink.Neigh{LinkIndex: at, Family: netlink.FAMILY_V6, State: netlink.NUD_PERMANENT, IP: f.Address.AsSlice(), HardwareAddr: mac}); err != nil {
			return err
		}
	}
	return nil
}

// toForwarders is one route with a next hop for each. Without any there is none: then a packet finds only the way of the host, and our table refuses it.
func toForwarders(link netlink.Link, family int, want []nat.Forwarder) error {
	at := link.Attrs().Index
	has, err := netlink.RouteListFiltered(family, &netlink.Route{Table: forwarders}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return err
	}
	var to []netip.Addr
	for _, f := range want {
		to = append(to, f.Address)
	}
	slices.SortFunc(to, netip.Addr.Compare)
	if len(to) == 0 {
		for _, r := range has {
			if err := netlink.RouteDel(&r); err != nil && !errors.Is(err, unix.ESRCH) {
				return err
			}
		}
		return nil
	}
	if len(has) == 1 && slices.Equal(hops(has[0], at), to) {
		return nil
	}
	r := &netlink.Route{Family: family, Table: forwarders, Dst: everything(family)}
	for _, a := range to {
		hop := &netlink.NexthopInfo{LinkIndex: at}
		if family == netlink.FAMILY_V4 {
			hop.Via = &netlink.Via{AddrFamily: netlink.FAMILY_V6, Addr: a.AsSlice()}
		} else {
			hop.Gw = a.AsSlice()
		}
		r.MultiPath = append(r.MultiPath, hop)
	}
	return netlink.RouteReplace(r)
}

// hops are the next hops of a route, sorted. One by another device is none of ours.
func hops(r netlink.Route, at int) (all []netip.Addr) {
	paths := r.MultiPath
	if len(paths) == 0 {
		paths = []*netlink.NexthopInfo{{LinkIndex: r.LinkIndex, Gw: r.Gw, Via: r.Via}}
	}
	for _, p := range paths {
		ip := p.Gw
		if via, is := p.Via.(*netlink.Via); is {
			ip = via.Addr
		}
		a, _ := netip.AddrFromSlice(ip)
		if p.LinkIndex != at {
			a = netip.Addr{}
		}
		all = append(all, a)
	}
	slices.SortFunc(all, netip.Addr.Compare)
	return all
}

func everything(family int) *net.IPNet {
	if family == netlink.FAMILY_V6 {
		return &net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}
	}
	return &net.IPNet{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}
}

// passes reads what the host needs for dedicated NAT, and what only the operator sets for the whole host.
func (t *Translator) passes(h *nat.Host) error {
	is := func(family, name string) (string, error) {
		b, err := os.ReadFile(t.sysctl(family, name))
		if family == "ipv6" && errors.Is(err, os.ErrNotExist) {
			return "", nil // without IPv6
		}
		return strings.TrimSpace(string(b)), err
	}
	v6, err1 := is("ipv6", "conf/all/forwarding")
	by4, err2 := is("ipv4", "fib_multipath_hash_policy")
	by6, err3 := is("ipv6", "fib_multipath_hash_policy")
	h.Forwards6, h.ByPort = v6 != "" && v6 != "0", by4 == "1" && (by6 == "1" || by6 == "")
	return errors.Join(err1, err2, err3)
}
