// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package ovs translates with flows of Open vSwitch, in a bridge of its own between the VPCs of a host and the outside (ovnlocal.NATBridge). What leaves with an address of the
// host goes on to Linux by the device nat0, and Linux gives it a port of its block: so it goes by the routes of the host, and no two connections of the host get the same port,
// whoever they are of.
//
// What it makes is its own, and it changes nothing of others: the flows of that bridge, two small tables of nftables, and what belongs to the devices nat0, pub0 and refuse0.
// It needs no marks and no policy routes.
package ovs

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// DefaultLimits are those without others.
var DefaultLimits = Limits{Pings: 1000, Errors: 1000}

// Check says whether Open vSwitch can count that.
func (l Limits) Check() error {
	for _, n := range []int{l.Pings, l.Errors} {
		if n < 1 || n > math.MaxUint32 {
			return fmt.Errorf("a limit has to be from 1 to %d, and it is %d", math.MaxUint32, n)
		}
	}
	return nil
}

// Translator is a nat.Translator for the network that the process is in.
type Translator struct {
	nat.Config
	// SysctlDir is /proc/sys/net, or where a container has the host's.
	SysctlDir string
	// RunDir is where the sockets of Open vSwitch are.
	RunDir string
	Limits Limits
	Log    logr.Logger

	bridge  *vswitch.Bridge
	icmp    icmp
	flows   *rules // the last ones, or nil: not known
	devices [3]int // those that the tables and flows are for

	written    *table        // the last one
	generation uint32        // the one of the kernel's rules with that. Another one: somebody else changed something. 0: not known
	listed     string        // what nft says of written, or ""
	done       []nat.Mapping // those of the last Apply that ended all other connections
	cleaned    bool
	began      map[nat.From]uint64 // how many connections each had begun when somebody last looked at all of it
}

var _ nat.Translator = (*Translator)(nil)

// list is what nft says of our tables, or "".
func list(ctx context.Context) (string, error) {
	tables, err := nft.Run(ctx, "", "list", "tables")
	if err != nil {
		return "", err
	}
	all := ""
	for _, family := range []string{"inet", "netdev"} {
		if !strings.Contains(tables+"\n", family+" "+tableName+"\n") {
			continue
		}
		listed, err := nft.Run(ctx, "", "--stateless", "list", "table", family, tableName)
		if err != nil {
			return "", err
		}
		all += listed
	}
	return all, nil
}

func (t *Translator) sysctl(family, name string) string {
	return filepath.Join(append([]string{t.SysctlDir, family}, strings.Split(name, "/")...)...)
}

// set writes a sysctl, unless it has the value.
func (t *Translator) set(family, name, value string) error {
	f := t.sysctl(family, name)
	b, err := os.ReadFile(f)
	if err != nil || strings.TrimSpace(string(b)) == value {
		return err
	}
	return os.WriteFile(f, []byte(value), 0)
}

// Host says what addresses there are. A family that the host does not forward has none for VMs: turning that on would
// make the host a router for others too, and with IPv6 it may lose its own routes, so that is up to the operator.
func (t *Translator) Host(context.Context) (nat.Host, error) {
	h := nat.Host{}
	all, err := netlink.AddrList(nil, netlink.FAMILY_ALL)
	if err != nil {
		return h, err
	}
	for _, a := range all {
		ip, _ := netip.AddrFromSlice(a.IP)
		ip = ip.Unmap()
		h.Own = append(h.Own, ip)
		if t.Locals.Has(ip) && ip != t.Locals.Address(0, ip.Is4()) {
			h.Missing = append(h.Missing, fmt.Sprintf("the host has the address %s, and VMs have those of %s and %s on the host itself: give them others with --nat-local-ranges", ip, t.Locals.V4, t.Locals.V6))
		}
	}
	if t.Interface == "" || len(h.Missing) > 0 {
		return h, nil
	}
	link, err := netlink.LinkByName(t.Interface)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		h.Missing = append(h.Missing, "the host has no interface "+t.Interface)
		return h, nil
	}
	if err != nil {
		return h, err
	}
	for _, f := range []struct {
		v4            bool
		family        int
		name, switch_ string
	}{{true, netlink.FAMILY_V4, "ipv4", "conf/" + t.Interface + "/forwarding"}, {false, netlink.FAMILY_V6, "ipv6", "conf/all/forwarding"}} {
		found, err := netlink.AddrList(link, f.family)
		if err != nil {
			return h, err
		}
		var out []netip.Addr
		for _, a := range found {
			ip, _ := netip.AddrFromSlice(a.IP)
			ip = ip.Unmap()
			const passing = unix.IFA_F_TEMPORARY | unix.IFA_F_DEPRECATED | unix.IFA_F_TENTATIVE | unix.IFA_F_DADFAILED
			if a.Scope != unix.RT_SCOPE_UNIVERSE || a.Flags&passing != 0 {
				continue
			}
			if t.Locals.Has(ip) {
				continue
			}
			if len(t.Ranges) == 0 && len(out) == 0 || contains(t.Ranges, ip) {
				out = append(out, ip)
			}
		}
		name := nat.Family(f.v4)
		if len(out) == 0 {
			h.Missing = append(h.Missing, fmt.Sprintf("%s has no %s address for VMs", t.Interface, name))
			continue
		}
		b, err := os.ReadFile(t.sysctl(f.name, f.switch_))
		if err != nil {
			return h, err
		}
		if strings.TrimSpace(string(b)) == "0" {
			h.Missing = append(h.Missing, fmt.Sprintf("the host does not forward %s: net.%s.%s is 0", name, f.name, strings.ReplaceAll(f.switch_, "/", ".")))
			continue
		}
		h.Out = append(h.Out, out...)
	}
	return h, nil
}

func contains(all []netip.Prefix, a netip.Addr) bool {
	for _, p := range all {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// open begins to speak with the bridge.
func (t *Translator) open() {
	if t.bridge != nil {
		return
	}
	if t.Limits == (Limits{}) {
		t.Limits = DefaultLimits
	}
	var b *vswitch.Bridge
	ready := make(chan struct{})
	b = vswitch.Open(t.RunDir, ovnlocal.NATBridge, func(p vswitch.Packet) { <-ready; t.icmp.pass(p, b.SendBy) }, t.Log)
	close(ready)
	t.bridge = b
}

// Close ends the connection to Open vSwitch. The bridge goes on by its flows, but for the ICMP of shared public addresses.
func (t *Translator) Close() {
	if t.bridge != nil {
		t.bridge.Close()
		t.bridge = nil
	}
}

// Apply writes what differs: first what Linux does, and then the flows, which bring the packets there. Last it ends the connections that are not in want.
func (t *Translator) Apply(ctx context.Context, want nat.State) error {
	t.open()
	devices, err := t.setUp(want.Public)
	if err != nil {
		return err
	}
	// After an error somewhere below, the next one looks at all connections.
	clean := t.cleaned
	t.cleaned = false
	if devices != t.devices { // what was for the old ones went with them
		t.written, t.flows, clean = nil, nil, false
	}
	t.devices = devices
	if err := t.write(ctx, t.table(want)); err != nil {
		return err
	}
	// The bridge lets nothing pass that is not in want, whatever devices it has. If it is gone, nothing passes, and it gets these flows as soon as it is there again.
	if !bridge(devices) && len(want.VPCs) == 0 { // and without a VPC there is none, so this waits for nobody
		t.Close()
		t.flows = nil
	} else if err := t.writeFlows(ctx, want, clean); err != nil && (bridge(devices) || !errors.Is(err, vswitch.ErrAway)) {
		return err
	}
	// More blocks end no connection.
	if gone := gone(t.done, want.Mappings); !clean {
		err = t.endOthers(ctx, want.Mappings, nil, nil)
	} else if len(gone) > 0 {
		err = t.endOthers(ctx, want.Mappings, gone, t.blocksOf(t.done).numbers)
	}
	if err != nil {
		return err
	}
	t.done, t.cleaned = slices.Clone(want.Mappings), true // the caller may go on with its own
	if slices.Contains(devices[:], 0) && len(want.VPCs) > 0 {
		return fmt.Errorf("the bridge %s: %w", ovnlocal.NATBridge, nat.ErrNoPort)
	}
	return nil
}

// bridge says whether it is there: any of its devices is.
func bridge(devices [3]int) bool {
	return slices.ContainsFunc(devices[:], func(at int) bool { return at > 0 })
}

// writeFlows brings the bridge to want. known: the flows of before are those of t.done.
func (t *Translator) writeFlows(ctx context.Context, want nat.State, known bool) error {
	old, now := t.flows, t.rulesFor(want, t.flows)
	if old != nil && t.bridge.There() && now.same(old) {
		return nil
	}
	var change *vswitch.Change
	if old != nil {
		c := now.since(old)
		change = &c
	}
	t.flows = nil // nobody knows, until it is done
	t.icmp.know(want.Mappings, now.of)
	if err := t.bridge.Write(ctx, now.all, change); err != nil {
		return err
	}
	if !known || reused(t.done, want) {
		if err := t.bridge.Settled(ctx); err != nil {
			return err
		}
	}
	t.flows = now
	return nil
}

// reused says whether something goes that may belong to another VM as soon as the caller knows: what is public, maybe to one on this host, or the number of a VPC. What the datapath
// remembers would still take a packet to the old one.
func reused(had []nat.Mapping, want nat.State) bool {
	had = slices.DeleteFunc(slices.Clone(had), func(m nat.Mapping) bool { return !m.Public && !m.Whole() && slices.Contains(want.VPCs, m.VPC) })
	return len(gone(had, want.Mappings)) > 0
}

// gone is who had a block that it does not have any more.
func gone(had, has []nat.Mapping) (all []nat.From) {
	type one struct {
		nat.From
		nat.Block
	}
	there, seen := map[one]bool{}, map[nat.From]bool{}
	for _, m := range has {
		there[one{m.From(), m.Block}] = true
	}
	for _, m := range had {
		if !there[one{m.From(), m.Block}] && !seen[m.From()] {
			seen[m.From()] = true
			all = append(all, m.From())
		}
	}
	return all
}

// write brings our table to want. To read it takes longer than to write it, so it does that only if somebody changed some rule on the
// host, maybe one of ours.
func (t *Translator) write(ctx context.Context, want *table) error {
	before, err := nft.Generation()
	if err != nil {
		return err
	}
	if t.written != nil && (t.generation == 0 || t.generation != before) {
		listed, err := list(ctx)
		if err != nil {
			return err
		}
		if listed == "" || listed != t.listed {
			t.written = nil
		}
		t.generation = before
	}
	script := want.since(t.written)
	if script == "" {
		if t.listed != "" {
			return nil
		}
		listed, err := list(ctx)
		if err != nil {
			return err
		}
		if after, err := nft.Generation(); err != nil || after != t.generation {
			return err // the next pass finds out what happened
		}
		t.listed = listed
		return nil
	}
	t.written, t.listed = nil, ""
	if _, err := nft.Run(ctx, script, "-f", "-"); err != nil {
		return err
	}
	after, err := nft.Generation()
	if err != nil {
		return err
	}
	if t.written, t.generation = want, after; after != before+1 {
		t.generation = 0
	}
	return nil
}

// Remove takes all away. OVN takes the bridge and its devices.
func (t *Translator) Remove(ctx context.Context) error {
	t.open()
	t.flows, t.written, t.cleaned = nil, nil, false // if it fails halfway, nobody knows what is there
	// First nobody begins or gets anything, until the connections are gone. Without the bridge nothing passes.
	if devices, err := t.setUp(nat.Public{}); err != nil {
		return err
	} else if !bridge(devices) {
		t.Close() // nobody writes the flows of before when it comes back
	} else if err := t.writeFlows(ctx, nat.State{}, false); err != nil {
		return err
	}
	if err := t.endOthers(ctx, nil, nil, nil); err != nil {
		return err
	}
	tables, err := nft.Run(ctx, "", "list", "tables")
	if err != nil {
		return err
	}
	for _, family := range []string{"inet", "netdev"} {
		if strings.Contains(tables+"\n", family+" "+tableName+"\n") {
			if _, err := nft.Run(ctx, "delete table "+family+" "+tableName+"\n", "-f", "-"); err != nil {
				return err
			}
		}
	}
	t.Close()
	t.flows, t.written, t.listed, t.done, t.cleaned, t.devices, t.began = nil, nil, "", nil, false, [3]int{}, nil
	return nil
}

// target finds the blocks of the rules that translate.
var target = regexp.MustCompile(`snat ip6? to \[?([0-9a-f:.]+?)\]?:(\d+)-(\d+)`)

// Found are the blocks of the host in the rules, and the ports of the connections.
func (t *Translator) Found(ctx context.Context) ([]nat.Block, bool, error) {
	listed, err := list(ctx)
	if err != nil {
		return nil, false, err
	}
	seen := map[nat.Block]bool{}
	for _, m := range target.FindAllStringSubmatch(listed, -1) {
		address, err1 := netip.ParseAddr(m[1])
		first, err2 := strconv.ParseUint(m[2], 10, 16)
		last, err3 := strconv.ParseUint(m[3], 10, 16)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, false, fmt.Errorf("the rule %q: %w", m[0], err)
		}
		seen[nat.Block{Address: address, First: uint16(first), Last: uint16(last)}] = true
	}
	if err := t.connectionsOf(ctx, nil, nil, func(c *connection) error {
		if c.linux && t.Locals.Number(c.public) == 0 { // else it was not translated. What is public is on record elsewhere
			seen[nat.Block{Address: c.public, First: c.port, Last: c.port}] = true
		}
		return nil
	}); err != nil {
		return nil, false, err
	}
	return slices.Collect(maps.Keys(seen)), listed != "", nil
}

// busy: whoever began so many connections since somebody last looked at all of it may soon need more ports. Nobody uses half of them without that.
func busy(ports int, began uint64) bool { return began >= uint64(ports/4) } //nolint:gosec // a number of ports

// Busy asks the flows for how many connections each VM began. Open vSwitch brings that up to date about each half a second.
func (t *Translator) Busy(ctx context.Context) (all []nat.From, err error) {
	if t.flows == nil {
		return nil, nil
	}
	now, err := t.begun(ctx)
	if err != nil {
		return nil, err
	}
	if len(now) == 0 && t.flows.begins > 0 {
		t.flows = nil // somebody took them away, so all has to be written
		return nil, nil
	}
	ports := map[nat.From]int{}
	for _, m := range t.done {
		if !m.Rests && !m.Whole() {
			ports[m.From()] += m.Size()
		}
	}
	for f, n := range now {
		if n < t.began[f] { // the flow is a new one
			delete(t.began, f)
		}
		if ports[f] > 0 && busy(ports[f], n-t.began[f]) {
			all = append(all, f)
			t.note(f, n) // who asks now looks at all its connections
		}
	}
	return all, nil
}

func (t *Translator) note(f nat.From, n uint64) {
	if t.began == nil {
		t.began = map[nat.From]uint64{}
	}
	t.began[f] = n
}

// begun is how many connections each has begun since its flow is there.
func (t *Translator) begun(ctx context.Context) (map[nat.From]uint64, error) {
	flows, err := t.bridge.Flows(ctx, counts)
	if err != nil {
		return nil, err
	}
	now := map[nat.From]uint64{}
	for _, f := range flows {
		if a, ok := f.Match.Address(vswitch.Source); ok {
			now[nat.From{VPC: int(f.Value), Inner: a}] = f.Packets //nolint:gosec // as rulesFor wrote it
		}
	}
	return now, nil
}

// Use counts. A connection with TCP that has ended keeps its block from being empty, but no other one from its port.
func (t *Translator) Use(ctx context.Context, of []nat.From) (use nat.Use, err error) {
	type to struct {
		from     nat.From
		protocol uint8
		address  netip.Addr
		port     uint16
	}
	type by struct {
		to
		nat.Block
	}
	if of == nil && t.flows != nil {
		if now, err := t.begun(ctx); err != nil {
			return nat.Use{}, err
		} else {
			t.began = now
		}
	}
	defer func() {
		if err != nil {
			t.began = nil // nobody counted, so all that began something are busy
		}
	}()
	n, in, has := map[to]int{}, map[by]int{}, t.blocksOf(t.done)
	use = nat.Use{Most: map[nat.From]int{}, Open: map[nat.Block]int{}, Full: map[nat.Block]int{}}
	// endOthers left nothing. But ovs-vswitchd may send a packet on late, by flows that are gone. And if a VM gets or loses a block between the first two packets of a connection, the second one may
	// write another block than that of the connection, which then hangs. Both are rare, and end here.
	mends := of == nil && t.cleaned && t.flows != nil
	var wrong []*connection
	count := func(c *connection) error {
		from, b, there := has.of(c)
		if !there && mends {
			wrong = append(wrong, c.copied())
		}
		if !there || !b.Address.IsValid() || b.Whole() { // it does not run out of ports, or the other half of it counts
			return nil
		}
		use.Open[b]++
		if !c.over {
			d := to{from, c.protocol, c.to, c.toPort}
			n[d]++
			use.Most[from] = max(use.Most[from], n[d])
			in[by{d, b}]++
			use.Full[b] = max(use.Full[b], in[by{d, b}])
		}
		return nil
	}
	if err := t.connectionsOf(ctx, of, has.numbers, count); err != nil {
		return use, err
	}
	for _, c := range wrong {
		if err := c.end(); err != nil {
			return use, err
		}
	}
	return use, nil
}
