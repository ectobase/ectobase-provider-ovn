// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// TapPrefix begins the name of each tap of the agent.
const TapPrefix = "ovn-"

// TapName is the tap of an attachment. An interface has 15 characters at most, so it is a hash.
func TapName(attachment string) string {
	sum := sha256.Sum256([]byte(attachment))
	return TapPrefix + hex.EncodeToString(sum[:])[:11]
}

// KernelTaps are taps in the network namespace of the process.
type KernelTaps struct {
	// SysctlDir is /proc/sys/net, or where a container has the host's.
	SysctlDir string
}

var _ Taps = KernelTaps{}

func find(name string) (netlink.Link, error) {
	l, err := netlink.LinkByName(name)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		return nil, nil
	}
	return l, err
}

// Ensure makes the tap as Cloud Hypervisor opens it. It is down, and the host has no IPv6 address on it.
func (k KernelTaps) Ensure(name string, mtu int32) error {
	l, err := find(name)
	if err != nil {
		return err
	}
	if l == nil {
		l = &netlink.Tuntap{
			LinkAttrs: netlink.LinkAttrs{Name: name, MTU: int(mtu)}, Mode: netlink.TUNTAP_MODE_TAP,
			Flags: netlink.TUNTAP_NO_PI | netlink.TUNTAP_VNET_HDR,
		}
		if err := netlink.LinkAdd(l); err != nil {
			return fmt.Errorf("making the tap %s: %w", name, err)
		}
		for _, f := range l.(*netlink.Tuntap).Fds {
			_ = f.Close()
		}
	}
	f := filepath.Join(k.SysctlDir, "ipv6", "conf", name, "disable_ipv6")
	if err := os.WriteFile(f, []byte("1"), 0); err != nil && !errors.Is(err, os.ErrNotExist) { // a host without IPv6
		return err
	}
	return netlink.LinkSetMTU(l, int(mtu))
}

// Delete deletes the tap, if there is one.
func (KernelTaps) Delete(name string) error {
	l, err := find(name)
	if err != nil || l == nil {
		return err
	}
	return netlink.LinkDel(l)
}

// List returns the taps with our name.
func (KernelTaps) List() ([]string, error) {
	all, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	var ours []string
	for _, l := range all {
		if _, tap := l.(*netlink.Tuntap); tap && strings.HasPrefix(l.Attrs().Name, TapPrefix) {
			ours = append(ours, l.Attrs().Name)
		}
	}
	return ours, nil
}

// InUse tries to open the tap: a second one cannot.
func (KernelTaps) InUse(name string) (bool, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	r, err := unix.NewIfreq(name)
	if err != nil {
		return false, err
	}
	r.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	err = unix.IoctlIfreq(fd, unix.TUNSETIFF, r)
	if errors.Is(err, unix.EBUSY) {
		return true, nil
	}
	return false, err
}
