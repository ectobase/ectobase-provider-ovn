// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package linux translates with Linux: nftables, its table of connections, and policy routes.
//
// What it makes is its own, and it changes nothing of others: a table of nftables, rules of policy routing with the
// preferences 90 to 93, routing tables and marks from Mark on, zones from ovnlocal.FirstZone on, and what belongs to the
// ports of the VPCs and to pub0, the port that the forwarders of dedicated NAT are behind. The one thing for the whole host is
// net.*.fwmark_reflect: without it, a refusal for a VM would look for its way in the host's network.
package linux

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/internal/nft"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// Translator is a nat.Translator for the network that the process is in.
type Translator struct {
	nat.Config
	// SysctlDir is /proc/sys/net, or where a container has the host's.
	SysctlDir string

	written    *table        // the last one
	generation uint32        // the one of the kernel's rules with that. Another one: somebody else changed something. 0: not known
	listed     string        // what nft says of written, or ""
	done       []nat.Mapping // those of the last Apply that ended all other connections
	cleaned    bool
}

var _ nat.Translator = (*Translator)(nil)

// busy is a set in what nft lists. The rules change what is in it.
var busy = regexp.MustCompile(`(?s)\tset busy[46] \{.*?\n\t\}\n`)

// list is what nft says of our table, or "".
func list(ctx context.Context) (string, error) {
	tables, err := nft.Run(ctx, "", "list", "tables", "inet")
	if err != nil || !strings.Contains(tables+"\n", " "+tableName+"\n") {
		return "", err
	}
	listed, err := nft.Run(ctx, "", "--stateless", "list", "table", "inet", tableName)
	return busy.ReplaceAllString(listed, ""), err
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
		if ip, ok := netip.AddrFromSlice(a.IP); ok {
			h.Own = append(h.Own, ip.Unmap())
		}
	}
	if err := t.passes(&h); err != nil {
		return h, err
	}
	if t.Interface == "" {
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

// Apply writes what differs. The rules come first, and then the ports: one that is down takes nothing. Last it ends the
// connections that are not in want.
func (t *Translator) Apply(ctx context.Context, want nat.State) error {
	for _, family := range []string{"ipv4", "ipv6"} {
		if err := t.set(family, "fwmark_reflect", "1"); err != nil && (family == "ipv4" || !errors.Is(err, os.ErrNotExist)) {
			return err
		}
	}
	if err := addRules(want, t.Interface); err != nil {
		return err
	}
	// After an error somewhere below, the next one looks at all connections.
	clean := t.cleaned
	t.cleaned = false
	known, err := t.write(ctx, t.table(want))
	if err != nil {
		return err
	}
	var missing []error
	for _, vpc := range want.VPCs {
		if there, err := t.port(vpc); err != nil {
			return fmt.Errorf("the port %s: %w", nat.Port(vpc), err)
		} else if !there {
			missing = append(missing, fmt.Errorf("%s: %w", nat.Port(vpc), nat.ErrNoPort))
		}
	}
	if err := t.public(want.Public); err != nil {
		return err
	}
	if err := lower(want.VPCs); err != nil {
		return err
	}
	if err := removeRules(want, t.Interface); err != nil {
		return err
	}
	// More blocks end no connection.
	if gone := gone(t.done, want.Mappings); !clean || !known {
		err = endOthers(ctx, want.Mappings, nil)
	} else if len(gone) > 0 {
		err = endOthers(ctx, want.Mappings, gone)
	}
	if err != nil {
		return err
	}
	t.done, t.cleaned = slices.Clone(want.Mappings), true // the caller may go on with its own
	return errors.Join(missing...)
}

// gone is who had a block that it does not have any more.
func gone(had, has []nat.Mapping) (all []nat.From) {
	type one struct {
		nat.From
		nat.Block
	}
	there := map[one]bool{}
	for _, m := range has {
		there[one{m.From(), m.Block}] = true
	}
	for _, m := range had {
		if !there[one{m.From(), m.Block}] && !slices.Contains(all, m.From()) {
			all = append(all, m.From())
		}
	}
	return all
}

// write brings our table to want. To read it takes longer than to write it, so it does that only if somebody changed some rule on the
// host, maybe one of ours. known: it was as we wrote it.
func (t *Translator) write(ctx context.Context, want *table) (known bool, err error) {
	before, err := nft.Generation()
	if err != nil {
		return false, err
	}
	if t.written != nil && (t.generation == 0 || t.generation != before) {
		listed, err := list(ctx)
		if err != nil {
			return false, err
		}
		if listed == "" || listed != t.listed {
			t.written = nil
		}
		t.generation = before
	}
	known = t.written != nil
	script := want.since(t.written)
	if script == "" {
		if t.listed != "" {
			return known, nil
		}
		listed, err := list(ctx)
		if err != nil {
			return false, err
		}
		if after, err := nft.Generation(); err != nil || after != t.generation {
			return known, err // the next pass finds out what happened
		}
		t.listed = listed
		return known, nil
	}
	t.written, t.listed = nil, ""
	if _, err := nft.Run(ctx, script, "-f", "-"); err != nil {
		return false, err
	}
	after, err := nft.Generation()
	if err != nil {
		return false, err
	}
	if t.written, t.generation = want, after; after != before+1 {
		t.generation = 0
	}
	return known, nil
}

// lower takes down the ports of all other VPCs, if they are still there: OVN takes them away later. Until then, without our rules, what
// comes from them would leave as it is, and what the host says about it would take the way of the host.
func lower(vpcs []int) error {
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	for _, l := range links {
		name := l.Attrs().Name
		if !strings.HasPrefix(name, nat.PortPrefix) || slices.ContainsFunc(vpcs, func(v int) bool { return nat.Port(v) == name }) || l.Attrs().Flags&unix.IFF_UP == 0 {
			continue
		}
		if err := netlink.LinkSetDown(l); err != nil && !errors.Is(err, unix.ENODEV) {
			return err
		}
	}
	return nil
}

// Remove takes all away.
func (t *Translator) Remove(ctx context.Context) error {
	if err := lower(nil); err != nil {
		return err
	}
	listed, err := list(ctx)
	if err != nil {
		return err
	}
	if listed != "" {
		// First one without VPCs, until their connections are gone: it drops the answers.
		if _, err := nft.Run(ctx, t.table(nat.State{}).whole(), "-f", "-"); err != nil {
			return err
		}
		if err := endOthers(ctx, nil, nil); err != nil {
			return err
		}
		if _, err := nft.Run(ctx, "delete table inet "+tableName+"\n", "-f", "-"); err != nil {
			return err
		}
	}
	t.written, t.listed, t.done, t.cleaned = nil, "", nil, false
	if err := endOthers(ctx, nil, nil); err != nil {
		return err
	}
	return removeRules(nat.State{}, "")
}

// target finds the blocks of the rules that translate.
var target = regexp.MustCompile(`snat ip6? to \[?([0-9a-f:.]+?)\]?:(\d+)-(\d+)`)

// Found are the blocks of the rules, and the ports of the connections.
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
	if err := connectionsOf(ctx, nil, true, func(c *connection) error {
		if c.translated() && !c.own { // a whole address is never one of the host, and who has it is on record elsewhere
			seen[nat.Block{Address: c.public, First: c.port, Last: c.port}] = true
		}
		return nil
	}); err != nil {
		return nil, false, err
	}
	var all []nat.Block
	for b := range seen {
		all = append(all, b)
	}
	return all, listed != "", nil
}

// Busy are those in the sets that the rules of a VM put it into (busy).
func (t *Translator) Busy(ctx context.Context) (all []nat.From, err error) {
	if t.written == nil { // there may be no table
		return nil, nil
	}
	for _, name := range []string{"busy4", "busy6"} {
		of, err := elements(name)
		if err != nil {
			return nil, fmt.Errorf("the set %s: %w", name, err)
		}
		all = append(all, of...)
	}
	return all, ctx.Err()
}

// Use counts. A connection with TCP that has ended keeps its block from being empty, but no other one from its port.
func (t *Translator) Use(ctx context.Context, of []nat.From) (nat.Use, error) {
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
	n, in, has := map[to]int{}, map[by]int{}, blocksOf(t.done)
	use := nat.Use{Most: map[nat.From]int{}, Open: map[nat.Block]int{}, Full: map[nat.Block]int{}}
	count := func(c *connection) error {
		b, there := has.of(c)
		if !there || c.own { // it does not run out of ports
			return nil
		}
		use.Open[b]++
		if !c.over {
			d := to{c.from(), c.protocol, c.to, c.toPort}
			n[d]++
			use.Most[d.from] = max(use.Most[d.from], n[d])
			in[by{d, b}]++
			use.Full[b] = max(use.Full[b], in[by{d, b}])
		}
		return nil
	}
	return use, connectionsOf(ctx, of, false, count)
}

// port sets up the port of a VPC. False: it is not there.
func (t *Translator) port(vpc int) (bool, error) {
	name := nat.Port(vpc)
	link, err := netlink.LinkByName(name)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, s := range [][3]string{
		{"ipv4", "forwarding", "1"},
		// A packet of a VM comes from an address that the host has no route to, but with the mark of the VPC. This one
		// also holds if the operator has rp_filter on for all interfaces.
		{"ipv4", "rp_filter", "0"}, {"ipv4", "src_valid_mark", "1"},
		{"ipv4", "send_redirects", "0"}, {"ipv4", "accept_redirects", "0"},
		// The host has no address there, and takes none.
		{"ipv6", "addr_gen_mode", "1"}, {"ipv6", "accept_ra", "0"}, {"ipv6", "autoconf", "0"}, {"ipv6", "accept_redirects", "0"},
	} {
		if err := t.set(s[0], "conf/"+name+"/"+s[1], s[2]); err != nil && (s[0] != "ipv6" || !errors.Is(err, os.ErrNotExist)) {
			return false, err
		}
	}
	if err := marked(link); err != nil {
		return false, err
	}
	if link.Attrs().Flags&unix.IFF_UP == 0 {
		if err := netlink.LinkSetUp(link); err != nil {
			return false, err
		}
	}
	return true, routes(link, vpc)
}
