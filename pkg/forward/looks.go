// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package forward

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Hosts looks at hosts through the tunnels, by the numbers of their ports, and returns the first one that answers. As all looks, it asks those that
// did not answer again after retry. The packets are as large as
// they can be, and nobody may cut them: so a network that lost some of its MTU does not pass for a good one.
func (l *Linux) Hosts(ctx context.Context, numbers []int32, retry time.Duration) (int32, error) {
	first := func(all []int32) bool { return len(all) > 0 }
	all, size, err := answers(ctx, ovnlocal.PublicForwarder, numbers, retry, first)
	if len(all) > 0 {
		return all[0], nil
	}
	return 0, errors.Join(fmt.Errorf("none of %d hosts answers to %d bytes through the tunnel", len(numbers), size), err)
}

// Forwarders looks at forwarders in the same way, from a host, and returns those that answer before ctx ends.
func Forwarders(ctx context.Context, numbers []int32, retry time.Duration) ([]int32, error) {
	all, _, err := answers(ctx, ovnlocal.PublicHost, numbers, retry, func(all []int32) bool { return len(all) == len(numbers) })
	if len(all) > 0 {
		return all, nil // what is wrong with another one says nothing about these
	}
	return nil, err
}

// answers asks the ports of the switch public with these numbers, by one of our devices there. It returns those that answered, once they are enough or ctx
// ends, and how large the packets were. All questions of a look are the same packet, with a number that no other look has: what comes late counts for none.
func answers(ctx context.Context, device string, numbers []int32, retry time.Duration, enough func([]int32) bool) (all []int32, size int, err error) {
	link, err := netlink.LinkByName(device)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		err = ErrNoDevice
	}
	if err != nil {
		return nil, 0, err
	}
	size = link.Attrs().MTU
	fd, err := socket(unix.AF_INET6, unix.SOCK_RAW, unix.IPPROTO_ICMPV6, link.Attrs().Name)
	if err != nil {
		return nil, size, err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := errors.Join(
		unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_PROBE), // of full size, whatever the kernel remembers
		unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_DONTFRAG, 1),
	); err != nil {
		return nil, size, err
	}
	const request, reply, header = 128, 129, 40
	b := make([]byte, link.Attrs().MTU-header)
	b[0] = request
	binary.BigEndian.PutUint64(b[8:], rand.Uint64()) // the kernel writes the checksum
	binary.BigEndian.PutUint32(b[4:], rand.Uint32())
	asked := map[netip.Addr]int32{}
	for _, n := range numbers {
		asked[dataplane.PublicAddress(n)] = n
	}
	ask := func() (err error) {
		for a, n := range asked {
			if slices.Contains(all, n) {
				continue
			}
			if e := unix.Sendto(fd, b, 0, &unix.SockaddrInet6{ZoneId: uint32(link.Attrs().Index), Addr: a.As16()}); e != nil { //nolint:gosec // an index
				err = e
			}
		}
		return err
	}
	_, err = receive(ctx, fd, retry, ask, func(m []byte, from unix.Sockaddr) bool {
		at, is := from.(*unix.SockaddrInet6)
		if is && len(m) == len(b) && m[0] == reply && string(m[4:16]) == string(b[4:16]) {
			if n := asked[netip.AddrFrom16(at.Addr)]; n != 0 && !slices.Contains(all, n) {
				all = append(all, n)
			}
		}
		return enough(all)
	})
	return all, size, err
}

// Router looks at a next router, by ARP or ND: one that answers no ping is well all the same.
func (l *Linux) Router(ctx context.Context, h Hop, retry time.Duration) error {
	link, err := netlink.LinkByIndex(h.Link)
	if err != nil {
		return err
	}
	a := link.Attrs()
	if a.Flags&net.FlagUp == 0 || a.OperState == netlink.OperDown || a.OperState == netlink.OperLowerLayerDown {
		return fmt.Errorf("%s is down", a.Name)
	}
	if !h.Address.IsValid() || a.RawFlags&unix.IFF_NOARP != 0 || len(a.HardwareAddr) != 6 {
		return nil // there is nobody to ask, as with a tunnel
	}
	ask := arp
	if h.Address.Is6() {
		ask = nd
	}
	there, err := ask(ctx, link, h.Address, retry)
	if err == nil && !there {
		err = fmt.Errorf("the next router %s at %s does not answer", h.Address, a.Name)
	}
	return err
}

func arp(ctx context.Context, link netlink.Link, to netip.Addr, retry time.Duration) (bool, error) {
	a := link.Attrs()
	fd, err := socket(unix.AF_PACKET, unix.SOCK_DGRAM, int(swapped(unix.ETH_P_ARP)), "")
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	at := &unix.SockaddrLinklayer{Protocol: swapped(unix.ETH_P_ARP), Ifindex: a.Index}
	if err := unix.Bind(fd, at); err != nil {
		return false, err
	}
	const ethernet, request, reply = 1, 1, 2
	b := binary.BigEndian.AppendUint16(nil, ethernet)
	b = binary.BigEndian.AppendUint16(b, unix.ETH_P_IP)
	b = append(b, 6, 4, 0, request)
	b = append(b, a.HardwareAddr...)
	b = append(b, source(link, to).AsSlice()...)
	b = append(b, make([]byte, 6)...)
	b = append(b, to.AsSlice()...)
	all := *at
	all.Halen = 6
	copy(all.Addr[:], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	return receive(ctx, fd, retry, func() error { return unix.Sendto(fd, b, 0, &all) }, func(m []byte, _ unix.Sockaddr) bool {
		return len(m) >= 28 && m[7] == reply && string(m[14:18]) == string(to.AsSlice())
	})
}

// source is our address in the network of the router. Without one it is any of ours there, or 0.0.0.0, as for a question whether an address is taken.
func source(link netlink.Link, to netip.Addr) netip.Addr {
	all, _ := netlink.AddrList(link, netlink.FAMILY_V4)
	from := netip.IPv4Unspecified()
	for _, a := range all {
		p, ok := prefixOf(a.IPNet)
		if ok && p.Addr().Unmap().Is4() {
			if from = p.Addr().Unmap(); p.Contains(to) {
				break
			}
		}
	}
	return from
}

func nd(ctx context.Context, link netlink.Link, to netip.Addr, retry time.Duration) (bool, error) {
	a := link.Attrs()
	fd, err := socket(unix.AF_INET6, unix.SOCK_RAW, unix.IPPROTO_ICMPV6, a.Name)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_MULTICAST_HOPS, 255); err != nil {
		return false, err
	}
	const solicitation, advertisement, sourceMAC = 135, 136, 1
	t := to.As16()
	b := append([]byte{solicitation, 0, 0, 0, 0, 0, 0, 0}, t[:]...)
	b = append(append(b, sourceMAC, 1), a.HardwareAddr...)
	group := [16]byte{0: 0xff, 1: 0x02, 11: 1, 12: 0xff, 13: t[13], 14: t[14], 15: t[15]}
	ask := func() error {
		return unix.Sendto(fd, b, 0, &unix.SockaddrInet6{ZoneId: uint32(a.Index), Addr: group}) //nolint:gosec // an index
	}
	return receive(ctx, fd, retry, ask, func(m []byte, _ unix.Sockaddr) bool {
		return len(m) >= 24 && m[0] == advertisement && string(m[8:24]) == string(t[:])
	})
}

func swapped(v uint16) uint16 {
	return binary.NativeEndian.Uint16(binary.BigEndian.AppendUint16(nil, v))
}

func socket(family, kind, protocol int, device string) (int, error) {
	fd, err := unix.Socket(family, kind|unix.SOCK_CLOEXEC, protocol)
	if err == nil && device != "" {
		if err = unix.BindToDevice(fd, device); err != nil {
			_ = unix.Close(fd)
		}
	}
	return fd, err
}

// receive asks, and again after each retry, and waits for a packet that is right, until ctx ends. A question that cannot be sent, as a queue is full, is
// one that got lost: the error is that of the last one, if no answer came.
func receive(ctx context.Context, fd int, retry time.Duration, ask func() error, right func(m []byte, from unix.Sockaddr) bool) (bool, error) {
	b := make([]byte, 1<<16)
	var next time.Time
	var unsent error
	for ctx.Err() == nil {
		if now := time.Now(); !now.Before(next) {
			unsent = ask()
			next = now.Add(retry)
		}
		left := 10 * time.Millisecond // so that it sees that ctx ended
		if end, ok := ctx.Deadline(); ok {
			left = max(time.Microsecond, min(left, time.Until(end)))
		}
		wait := unix.NsecToTimeval(left.Nanoseconds())
		if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &wait); err != nil {
			return false, err
		}
		n, from, err := unix.Recvfrom(fd, b, 0)
		if err == nil && right(b[:n], from) {
			return true, nil
		}
	}
	return false, unsent
}
