// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package nat gives the VMs of a host a way out: each interface gets blocks of ports of the host's own addresses, a small
// one at first, and more as it needs them. Here is who has which block, and when another one may get it. What translates the
// packets is a Translator, which gets plain facts. So it can be replaced, for example by one that a network card carries out.
package nat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"slices"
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

// Whole: it is an address that an interface has for itself. New connections of this From go by it, and by no other Block, and each keeps its port.
func (b Block) Whole() bool { return b.First == 0 && b.Last == 65535 }

func (b Block) overlaps(o Block) bool {
	return b.Address == o.Address && b.First <= o.Last && o.First <= b.Last
}

func (b Block) contains(o Block) bool {
	return b.Address == o.Address && b.First <= o.First && o.Last <= b.Last
}

// From is an address in a VPC. VPC is the number of that on this host (Record.Numbers).
type From struct {
	VPC   int
	Inner netip.Addr
}

// Mapping says that an address in a VPC leaves with a block. It may have several.
type Mapping struct {
	VPC   int
	Inner netip.Addr
	Block
	// Rests: only for the connections that it has. Each From has a block that does not rest.
	Rests bool
	// Share is how many of the new connections it gets, next to the Shares of the others of this From. 0: its Size.
	Share int
	// Public: it is one of an address behind the forwarders (State.Public), and not of the host. A From can have both while it goes over from one to the other.
	Public bool
	// In: with a whole address, new connections from outside get in by it, as its VM is here. Those that the VM has go by it in any case.
	In bool
}

// Share is that of a block that has so many ports in use for one destination: about as many as are free. One that is older has more in
// use than a new one, and by its size alone it would be full long before that. In eighths of its size, so that it does not
// change with each connection.
func (b Block) Share(used int) int {
	eighth := b.Size() / 8
	return max(1, (b.Size()-used+eighth-1)/eighth*eighth)
}

// From is whose block it is.
func (m Mapping) From() From { return From{m.VPC, m.Inner} }

// Use is what is open.
type Use struct {
	// Most is how many ports each needs for the one destination that it needs most for.
	Most map[From]int
	// Open is how many connections each block has, and Full how many of its ports the one destination needs that needs most.
	Open, Full map[Block]int
}

// Look is how often somebody has to count all connections (Translator.Use). In between, Translator.Busy says who may need more.
const Look = 10 * time.Second

// State is all that a Translator has to know.
type State struct {
	// VPCs are the numbers of those that have a port here (Port).
	VPCs     []int
	Mappings []Mapping
	// Never are addresses that no VM reaches, whatever AllowPrivate says: those that the hosts have their tunnels at.
	Never []netip.Addr
	// Dedicated are those of VPCs that leave by Public, and never by the addresses of the host. Of the others, each Mapping says it (Public), and whatever has a whole
	// address leaves by Public too.
	Dedicated []int
	Public    Public
}

// Public is a device of the host with the forwarders behind it, for VPCs with public addresses of their own (dedicated NAT), and for VMs with a whole one.
// From there the host takes only answers to their connections, what is for a whole address, and pings to the address of the device.
type Public struct {
	// Device is its name. Empty: there is none, and then those VPCs do not get out. While it is not there yet, they do not either.
	Device string
	// Address is the link-local one that the device has.
	Address netip.Addr
	// Forwarders get what leaves: each of them some of the connections.
	Forwarders []Forwarder
}

// Forwarder is one, with its link-local address and its MAC behind the device.
type Forwarder struct {
	Address netip.Addr
	MAC     string
}

// Host is what a Translator finds on the host.
type Host struct {
	// Out are the addresses that VMs may leave with.
	Out []netip.Addr
	// Own are all addresses of the host, on any interface. A VM with one of them has no way out here.
	Own []netip.Addr
	// Missing says why Out has none of a family, or nothing.
	Missing []string
	// Forwards6: the host passes on packets with IPv6. ByPort: with several forwarders, it goes by the ports of a connection too, and not only by
	// the addresses.
	Forwards6, ByPort bool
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
	// Busy are those that opened many connections just now, for the size of their blocks. Whoever is not among them has not
	// used half of its ports since the last Look. It is cheap, and Use is not.
	Busy(ctx context.Context) ([]From, error)
	// Use counts the connections, of these or, with nil, of all.
	Use(ctx context.Context, of []From) (Use, error)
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
	// First to Last are the ports that are given out.
	First, Last uint16
	// StartPorts is how many each interface gets at first, and MaxPorts how many it can have at most: powers of two. Who has
	// more, from before a change of these, keeps it.
	StartPorts, MaxPorts int
	// VMsPerHost is how many interfaces have to get a block at first. With fewer of those, none is given out.
	VMsPerHost int
	// AllowPrivate are private ranges that VMs may reach.
	AllowPrivate []netip.Prefix
	// Wait is how long a block is kept from all other interfaces after its VM is gone: a late answer may still come.
	Wait time.Duration
	// Idle is for how long an interface has not needed a block before it goes back.
	Idle time.Duration
}

// DefaultConfig is that of the chart, without an interface.
var DefaultConfig = Config{First: 32768, Last: 65535, StartPorts: 64, MaxPorts: 4096, VMsPerHost: 24, Wait: 10 * time.Minute, Idle: 5 * time.Minute}

// On says whether VMs get a way out at all.
func (c Config) On() bool { return c.Interface != "" }

// private are the ranges that AllowPrivate may open. The others stay closed: they mean the host or its own link.
var private = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fc00::/7"),
}

// smallest is how few ports a block may have, and largest how many an interface.
const smallest, largest = 64, 32768

// CheckSizes says what is wrong with StartPorts and MaxPorts. The controller has only these, and Wait.
func (c Config) CheckSizes() error {
	var errs []error
	power := func(n int) bool { return n > 0 && bits.OnesCount(uint(n)) == 1 }
	if !power(c.StartPorts) || c.StartPorts < smallest || c.StartPorts > 4096 {
		errs = append(errs, fmt.Errorf("%d ports for each VM at first: it has to be a power of two from %d to 4096", c.StartPorts, smallest))
	}
	if !power(c.MaxPorts) || c.MaxPorts < c.StartPorts || c.MaxPorts > largest {
		errs = append(errs, fmt.Errorf("%d ports for each VM at most: it has to be a power of two, from what it has at first, %d, to %d", c.MaxPorts, c.StartPorts, largest))
	}
	return errors.Join(errs...)
}

// Check says what is wrong with it. Whether there are enough blocks depends on the host: see Fits.
func (c Config) Check() error {
	var errs []error
	// These two count for dedicated NAT as well.
	if c.Idle < 0 {
		errs = append(errs, errors.New("the time of --nat-idle is below 0"))
	}
	for _, p := range c.AllowPrivate {
		if p != p.Masked() || !within(p, private) {
			errs = append(errs, fmt.Errorf("the private range %s: it has to be within one of %s", p, private))
		}
	}
	if !c.On() {
		return errors.Join(errs...)
	}
	if c.First < 1024 || c.Last < c.First {
		errs = append(errs, fmt.Errorf("ports %d-%d: they have to be from 1024 on, the lower one first", c.First, c.Last))
	}
	errs = append(errs, c.CheckSizes())
	if c.VMsPerHost < 1 {
		errs = append(errs, fmt.Errorf("%d VMs for each host: at least one", c.VMsPerHost))
	}
	if c.Wait < 0 {
		errs = append(errs, errors.New("the time of --nat-wait is below 0"))
	}
	for _, p := range c.Ranges {
		if p != p.Masked() || p.Addr().Is4In6() {
			errs = append(errs, fmt.Errorf("the range %s of addresses: did you mean %s?", p, p.Masked()))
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

// Room is what can be given out of one family.
func (c Config) Room(out []netip.Addr, v4 bool) (all []Block) {
	for _, a := range out {
		if a.Is4() == v4 {
			all = append(all, Block{a, c.First, c.Last})
		}
	}
	return all
}

// power is the largest power of two up to n.
func power(n int) int { return 1 << (bits.Len(uint(n)) - 1) } //nolint:gosec // above 0

// More is how many ports an interface should get that has some, and needs most of them for one destination: as many again
// from the half on. A connection takes a port by chance, so with more in use, it does not always find a free one.
func (c Config) More(has, most int) int {
	if has < smallest || 2*most < has || c.MaxPorts-has < smallest {
		return 0
	}
	return power(min(has, c.MaxPorts-has))
}

// Spare are the blocks that an interface can do without, the large ones first: it then uses a quarter of the others at most. So
// it is far from the half at which it would get more.
func (c Config) Spare(has []Lease, most int) map[Block]bool {
	has = slices.Clone(has)
	slices.SortFunc(has, func(a, b Lease) int {
		return cmp.Or(cmp.Compare(a.Size(), b.Size()), a.Address.Compare(b.Address), cmp.Compare(a.First, b.First))
	})
	spare, ports := map[Block]bool{}, 0
	for _, l := range has {
		if ports >= max(c.StartPorts, 4*most) {
			spare[l.Block] = true
		}
		ports += l.Size()
	}
	return spare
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
		one := c.perAddress(c.StartPorts)
		if n == 0 || n*one >= c.VMsPerHost {
			continue
		}
		var would []string
		if one > 0 {
			would = append(would, fmt.Sprintf("vmsPerHost %d", n*one), fmt.Sprintf("%d addresses in addressRanges", (c.VMsPerHost+one-1)/one))
		}
		for size := c.StartPorts / 2; size >= smallest; size /= 2 {
			if n*c.perAddress(size) >= c.VMsPerHost {
				would = append(would, fmt.Sprintf("startPorts %d", size))
				break
			}
		}
		if len(would) == 0 {
			would = []string{"more ports"}
		}
		errs = append(errs, fmt.Errorf("%s has %d blocks of %d ports, and vmsPerHost is %d. One of these would fit: %s",
			Family(v4), n*one, c.StartPorts, c.VMsPerHost, strings.Join(would, ", ")))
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
