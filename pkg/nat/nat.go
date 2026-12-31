// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package nat gives the VMs of a host a way out: each interface gets a block of ports of one of the host's own
// addresses. Here is who has which block, and when another one may get it. What translates the packets is a
// Translator, which gets plain facts. So it can be replaced, for example by one that a network card carries out.
package nat

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"strings"
	"time"
)

// Block is some ports of an address, for TCP and UDP and as the identifiers of pings.
type Block struct {
	Address netip.Addr `json:"address"`
	First   uint16     `json:"first"`
	Last    uint16     `json:"last"`
}

func (b Block) String() string {
	return fmt.Sprintf("%s ports %d-%d", b.Address, b.First, b.Last)
}

// Size is how many ports it has.
func (b Block) Size() int { return int(b.Last) - int(b.First) + 1 }

func (b Block) overlaps(o Block) bool {
	return b.Address == o.Address && b.First <= o.Last && o.First <= b.Last
}

func (b Block) contains(o Block) bool {
	return b.Address == o.Address && b.First <= o.First && o.Last <= b.Last
}

// Mapping says that an address in a VPC leaves with a block.
type Mapping struct {
	// VPC is the number of the VPC on this host (Record.Numbers).
	VPC   int
	Inner netip.Addr
	Block
}

// State is all that a Translator has to know.
type State struct {
	// VPCs are the numbers of those that have a port here (Port).
	VPCs     []int
	Mappings []Mapping
	// Never are addresses that no VM reaches, whatever AllowPrivate says: those that the hosts have their tunnels at.
	Never []netip.Addr
}

// Host is what a Translator finds on the host.
type Host struct {
	// Out are the addresses that VMs may leave with.
	Out []netip.Addr
	// Own are all addresses of the host, on any interface. A VM with one of them has no way out here.
	Own []netip.Addr
	// Missing says why Out has none of a family, or nothing.
	Missing []string
}

// ErrNoPort: a VPC has no port here (Port), so nothing comes from it.
var ErrNoPort = errors.New("a VPC has no port on this host yet")

// Translator changes the addresses of what leaves the VPCs.
type Translator interface {
	Host(ctx context.Context) (Host, error)
	// Found are the blocks that something is translated to now, by a rule or in an open connection. before: there was an
	// Apply since the host started, and no Remove after it.
	Found(ctx context.Context) (blocks []Block, before bool, err error)
	// Apply brings the translation to want. After it returned without an error, exactly these Mappings are in effect,
	// and no connection is left that is not of one of them: those of a VM that is gone have ended. The connections of
	// the others go on. Whatever is not translated does not leave.
	// If the port of a VPC is not there (ErrNoPort), all else is done.
	Apply(ctx context.Context, want State) error
	// Full are those of the Mappings that have no port free for a destination of theirs, or hardly one.
	Full(ctx context.Context) ([]Mapping, error)
	// Remove takes away all that Apply made, and ends all connections. The ports of the VPCs may still be there: also then nothing
	// of a VPC leaves as it is.
	Remove(ctx context.Context) error
}

// What a VPC and the host hand packets over at. It is the same for each VPC, as each has a port of its own. No
// subnet of a VPC may have these addresses, and dataplane.MAC gives none of these MACs.
const (
	RouterMAC, HostMAC = "02:00:00:00:00:01", "02:00:00:00:00:02"
	Router4, Host4     = "169.254.1.1", "169.254.1.2"
	Router6, Host6     = "fe80::1", "fe80::2"
)

// PortPrefix is what the names of the ports begin with that VPCs have towards the host.
const PortPrefix = "ovnout"

// Port is the name of that of a VPC, by its number.
func Port(vpc int) string { return fmt.Sprintf("%s%d", PortPrefix, vpc) }

// MaxVPCs is how many VPCs a host can have at once with a way out.
const MaxVPCs = 1000

// Config is what the operator says. Without an Interface there is no way out.
type Config struct {
	// Interface is the way out.
	Interface string
	// Ranges say which addresses of that interface are used. Empty: the first one of each family.
	Ranges []netip.Prefix
	// First to Last are the ports that are given out, and PortsPerVM how many each interface gets: a power of two.
	First, Last uint16
	PortsPerVM  int
	// VMsPerHost is how many interfaces have to get a block. With fewer blocks, none is given out.
	VMsPerHost int
	// AllowPrivate are private ranges that VMs may reach.
	AllowPrivate []netip.Prefix
	// Wait is how long a block is kept from all other interfaces after its VM is gone: a late answer may still come.
	Wait time.Duration
}

// DefaultConfig is that of the chart, without an interface.
var DefaultConfig = Config{First: 32768, Last: 65535, PortsPerVM: 1024, VMsPerHost: 24, Wait: 10 * time.Minute}

// On says whether VMs get a way out at all.
func (c Config) On() bool { return c.Interface != "" }

// private are the ranges that AllowPrivate may open. The others stay closed: they mean the host or its own link.
var private = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fc00::/7"),
}

// smallest is how few ports a block may have.
const smallest = 64

// Check says what is wrong with it. Whether there are enough blocks depends on the host: see Fits.
func (c Config) Check() error {
	if !c.On() {
		return nil
	}
	var errs []error
	if c.First < 1024 || c.Last < c.First {
		errs = append(errs, fmt.Errorf("ports %d-%d: they have to be from 1024 on, the lower one first", c.First, c.Last))
	}
	if c.PortsPerVM < smallest || bits.OnesCount(uint(c.PortsPerVM)) != 1 {
		errs = append(errs, fmt.Errorf("%d ports for each VM: it has to be a power of two, and %d or more", c.PortsPerVM, smallest))
	}
	if c.VMsPerHost < 1 {
		errs = append(errs, fmt.Errorf("%d VMs for each host: at least one", c.VMsPerHost))
	}
	if c.Wait < 0 {
		errs = append(errs, errors.New("the wait is below 0"))
	}
	for _, p := range c.Ranges {
		if p != p.Masked() || p.Addr().Is4In6() {
			errs = append(errs, fmt.Errorf("the range %s of addresses: did you mean %s?", p, p.Masked()))
		}
	}
	for _, p := range c.AllowPrivate {
		if p != p.Masked() || !within(p, private) {
			errs = append(errs, fmt.Errorf("the private range %s: it has to be within one of %s", p, private))
		}
	}
	return errors.Join(errs...)
}

func within(p netip.Prefix, all []netip.Prefix) bool {
	for _, a := range all {
		if a.Contains(p.Addr()) && a.Bits() <= p.Bits() {
			return true
		}
	}
	return false
}

// perAddress is how many blocks of a size an address has.
func (c Config) perAddress(size int) int { return (int(c.Last) - int(c.First) + 1) / size }

// Blocks are all blocks of one family.
func (c Config) Blocks(out []netip.Addr, v4 bool) []Block {
	var all []Block
	for _, a := range out {
		if a.Is4() != v4 {
			continue
		}
		for i := range c.perAddress(c.PortsPerVM) {
			first := int(c.First) + i*c.PortsPerVM
			all = append(all, Block{a, uint16(first), uint16(first + c.PortsPerVM - 1)}) //nolint:gosec // at most Last
		}
	}
	return all
}

// Fits says what to do if these addresses have too few blocks for VMsPerHost. The agent never makes blocks smaller by
// itself.
func (c Config) Fits(out []netip.Addr) error {
	var errs []error
	for _, v4 := range []bool{true, false} {
		n := 0
		for _, a := range out {
			if a.Is4() == v4 {
				n++
			}
		}
		one := c.perAddress(c.PortsPerVM)
		if n == 0 || n*one >= c.VMsPerHost {
			continue
		}
		var would []string
		if one > 0 {
			would = append(would, fmt.Sprintf("vmsPerHost %d", n*one), fmt.Sprintf("%d addresses in addressRanges", (c.VMsPerHost+one-1)/one))
		}
		for size := c.PortsPerVM / 2; size >= smallest; size /= 2 {
			if n*c.perAddress(size) >= c.VMsPerHost {
				would = append(would, fmt.Sprintf("portsPerVM %d", size))
				break
			}
		}
		if len(would) == 0 {
			would = []string{"more ports"}
		}
		errs = append(errs, fmt.Errorf("%s has %d blocks of %d ports, and vmsPerHost is %d. One of these would fit: %s",
			Family(v4), n*one, c.PortsPerVM, c.VMsPerHost, strings.Join(would, ", ")))
	}
	return errors.Join(errs...)
}

// Family is its name.
func Family(v4 bool) string {
	if v4 {
		return "IPv4"
	}
	return "IPv6"
}
