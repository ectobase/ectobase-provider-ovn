// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	"fmt"
	"net/netip"
	"strings"
)

// The numbers in the tunnels. A packet between two hosts has the number of the subnet and
// that of the interface.
const (
	// FirstNumber and LastNumber are for routers and switches. Below, a local OVN gives out
	// numbers by itself. Above, OVN keeps them for joining several OVNs.
	FirstNumber, LastNumber int32 = 1_000_000, 16_711_679
	// PublicNumber is that of the switch public, which hosts and forwarders share. No VPC gets it.
	PublicNumber = LastNumber + 1
	// RouterPort is the number of the router's port in each subnet.
	RouterPort int32 = 1
	// FirstPort and LastPort are for interfaces. Above are OVN's multicast groups.
	FirstPort, LastPort int32 = 2, 32767
)

// The sizes of pieces of public addresses. Forwarders look for them by a fixed grid of SmallestPiece.
const (
	SmallestPiece, LargestPiece int32 = 64, 32768
	// AllPorts is the size of a whole address, which is one piece from port 0 on: a VM's own address.
	AllPorts int32 = 65536
	// FirstPublicPort is the first port of a public address that somebody gets.
	FirstPublicPort int32 = 1024
)

// MAC is the address of an interface: of the subnet's number and its own. So no two in the
// whole provider have the same, and nobody has to give them out. The gateway of a subnet is
// RouterPort, on every host alike. Running guests have these addresses: they stay as they are.
func MAC(subnet, port int32) string {
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", byte(subnet>>16), byte(subnet>>8), byte(subnet), byte(port>>8), byte(port))
}

// HolderName is the name of a Machine's interface: of the UID of the Machine and its name
// there. Its InterfaceRecord has it too.
func HolderName(machineID, iface string) string { return machineID + "." + iface }

// HostName is the name of a host: of its cell, a DNS label, and its name there.
func HostName(cell, host string) string { return cell + "." + host }

// PublicMAC is the MAC of a port of the switch public, by its number: of a host, or of a forwarder.
func PublicMAC(number int32) string { return MAC(PublicNumber, number) }

// PublicAddress is its link-local address there: what the kernel makes of that MAC by default (EUI-64).
func PublicAddress(number int32) netip.Addr {
	public := PublicNumber
	return netip.AddrFrom16([16]byte{0xfe, 0x80, 9: byte(public >> 16), byte(public >> 8), 0xff, 0xfe, byte(public), byte(number >> 8), byte(number)})
}

// SplitHostName takes a HostName apart, and says whether it is one.
func SplitHostName(name string) (cell, host string, ok bool) {
	cell, host, _ = strings.Cut(name, ".")
	return cell, host, cell != "" && host != ""
}
