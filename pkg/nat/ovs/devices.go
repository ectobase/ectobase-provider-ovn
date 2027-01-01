// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovs

import (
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
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// The places of the devices in what setUp returns.
const (
	natAt = iota
	refuserAt
	publicAt
)

// setUp brings the devices of the bridge up, with what Linux has to know of each, and returns which they are. 0: it is not there. It looks at all of it each time: Open vSwitch may
// have made them anew, and what comes later with this name has nothing of that.
func (t *Translator) setUp(public nat.Public) (at [3]int, err error) {
	for i, name := range []string{natAt: ovnlocal.NATDevice, refuserAt: ovnlocal.NATRefuser, publicAt: ovnlocal.PublicHost} {
		if name == ovnlocal.PublicHost && !public.Address.IsValid() {
			at[i] = -1 // it needs none
			continue
		}
		link, err := netlink.LinkByName(name)
		if errors.As(err, new(netlink.LinkNotFoundError)) {
			continue
		}
		if err != nil {
			return at, err
		}
		if err := t.quiet(link); err != nil {
			return at, fmt.Errorf("%s: %w", name, err)
		}
		switch name {
		case ovnlocal.NATDevice:
			err = t.ways(link)
		case ovnlocal.PublicHost:
			if err = address(link, netip.PrefixFrom(public.Address, 64), unix.RT_SCOPE_LINK); err == nil {
				err = neighbours(link, public.Forwarders)
			}
		}
		if err != nil {
			return at, fmt.Errorf("%s: %w", name, err)
		}
		at[i] = link.Attrs().Index
	}
	return at, nil
}

// quiet brings a device up. The host has no address there but ours, and takes none.
func (t *Translator) quiet(link netlink.Link) error {
	name := link.Attrs().Name
	// Linux would only say that an argument is invalid.
	if b, err := os.ReadFile(t.sysctl("ipv6", "conf/"+name+"/disable_ipv6")); errors.Is(err, os.ErrNotExist) || err == nil && strings.TrimSpace(string(b)) != "0" {
		return errors.New("this host has IPv6 switched off, and NAT needs it, also for IPv4: see net.ipv6.conf.all.disable_ipv6, and ipv6.disable of the kernel")
	} else if err != nil {
		return err
	}
	for _, s := range [][3]string{
		{"ipv4", "forwarding", "1"}, {"ipv4", "send_redirects", "0"}, {"ipv4", "accept_redirects", "0"},
		{"ipv6", "addr_gen_mode", "1"}, {"ipv6", "accept_ra", "0"}, {"ipv6", "autoconf", "0"}, {"ipv6", "accept_redirects", "0"},
	} {
		if err := t.set(s[0], "conf/"+name+"/"+s[1], s[2]); err != nil {
			return err
		}
	}
	if link.Attrs().Flags&unix.IFF_UP == 0 {
		return netlink.LinkSetUp(link)
	}
	return nil
}

func familyOf(a netip.Addr) int {
	if a.Is4() {
		return netlink.FAMILY_V4
	}
	return netlink.FAMILY_V6
}

func address(link netlink.Link, p netip.Prefix, scope int) error {
	has, err := netlink.AddrList(link, familyOf(p.Addr()))
	if err != nil {
		return err
	}
	if slices.ContainsFunc(has, func(h netlink.Addr) bool { return h.IP.Equal(p.Addr().AsSlice()) }) {
		return nil
	}
	a := &netlink.Addr{IPNet: netOf(p), Scope: scope}
	if p.Addr().Is6() {
		a.Flags = unix.IFA_F_NODAD
	}
	if err := netlink.AddrAdd(link, a); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("the address %s: %w", p, err)
	}
	return nil
}

func netOf(p netip.Prefix) *net.IPNet {
	return &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}
}

// ways has all addresses of VMs behind nat0. What the host itself says to a VM comes from an address that it has only for that, and not from one of its network. All have one neighbour, and nobody asks for its
// MAC: Linux would keep one for each VM.
func (t *Translator) ways(link netlink.Link) error {
	if err := t.forget(link); err != nil {
		return err
	}
	gateway := netip.MustParseAddr(nat.Router6)
	if err := neighbours(link, []nat.Forwarder{{Address: gateway, MAC: nat.HostMAC}}); err != nil {
		return err
	}
	for _, p := range []netip.Prefix{t.Locals.V4, t.Locals.V6} {
		if err := address(link, single(t.Locals.Address(0, p.Addr().Is4())), unix.RT_SCOPE_UNIVERSE); err != nil {
			return err
		}
		r := &netlink.Route{LinkIndex: link.Attrs().Index, Family: familyOf(p.Addr()), Dst: netOf(p), Flags: int(netlink.FLAG_ONLINK)}
		if p.Addr().Is4() {
			r.Via = &netlink.Via{AddrFamily: netlink.FAMILY_V6, Addr: gateway.AsSlice()}
		} else {
			r.Gw = gateway.AsSlice()
		}
		if err := netlink.RouteAdd(r); errors.Is(err, unix.EEXIST) {
			if err := ours(r); err != nil {
				return err
			}
		} else if err != nil {
			return fmt.Errorf("the route to %s: %w", p, err)
		}
	}
	return nil
}

// forget takes away what is there from before the operator chose other addresses. Somebody else may have those now.
func (t *Translator) forget(link netlink.Link) error {
	addresses, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return err
	}
	for _, a := range addresses {
		if ip, _ := netip.AddrFromSlice(a.IP); ip != t.Locals.Address(0, ip.Is4()) {
			if err := netlink.AddrDel(link, &a); err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
				return fmt.Errorf("the address %s of before: %w", ip, err)
			}
		}
	}
	for _, v4 := range []bool{true, false} {
		want := netOf(t.Locals.Of(v4)).String()
		routes, err := netlink.RouteList(link, familyOf(t.Locals.Of(v4).Addr()))
		if err != nil {
			return err
		}
		for _, r := range routes {
			if r.Dst == nil || r.Dst.String() == want || r.Protocol == unix.RTPROT_KERNEL { // those go with their address
				continue
			}
			if err := netlink.RouteDel(&r); err != nil && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("the route to %s of before: %w", r.Dst, err)
			}
		}
	}
	return nil
}

// ours fails if somebody else has a route to the same addresses.
func ours(want *netlink.Route) error {
	have, err := netlink.RouteListFiltered(want.Family, &netlink.Route{Dst: want.Dst}, netlink.RT_FILTER_DST)
	if err != nil {
		return err
	}
	for _, r := range have {
		if r.LinkIndex != want.LinkIndex {
			return fmt.Errorf("somebody else has a route to %s, which are the addresses of the VMs on this host", want.Dst)
		}
	}
	return nil
}

// neighbours has the MAC of each of these there, and of nobody else. OVN answers who asks for that of a forwarder, but only while ovn-controller runs, and the VMs
// have to go on without that.
func neighbours(link netlink.Link, want []nat.Forwarder) error {
	at := link.Attrs().Index
	has, err := netlink.NeighList(at, netlink.FAMILY_V6)
	if err != nil {
		return err
	}
	known := map[netip.Addr]string{}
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
		known[a] = n.HardwareAddr.String()
	}
	for _, f := range want {
		mac, err := net.ParseMAC(f.MAC)
		if err != nil {
			return err
		}
		if known[f.Address] == mac.String() {
			continue
		}
		if err := netlink.NeighSet(&netlink.Neigh{LinkIndex: at, Family: netlink.FAMILY_V6, State: netlink.NUD_PERMANENT, IP: f.Address.AsSlice(), HardwareAddr: mac}); err != nil {
			return fmt.Errorf("the neighbour %s: %w", f.Address, err)
		}
	}
	return nil
}
