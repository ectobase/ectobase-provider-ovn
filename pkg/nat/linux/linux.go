// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package linux translates with Linux: nftables, its table of connections, and policy routes.
//
// What it makes is its own, and it changes nothing of others: a table of nftables, rules of policy routing with the
// preferences 90 to 93, routing tables and marks from Mark on, zones from ovnlocal.FirstZone on, and what belongs to the
// ports of the VPCs. The one thing for the whole host is net.*.fwmark_reflect: without it, a refusal for a VM would look
// for its way in the host's network.
package linux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// Translator is a nat.Translator for the network that the process is in.
type Translator struct {
	nat.Config
	// SysctlDir is /proc/sys/net, or where a container has the host's.
	SysctlDir string

	text, listed string        // the table that was written last, and what nft says of it
	done         []nat.Mapping // those of the last Apply that ended all other connections
	cleaned      bool
}

var _ nat.Translator = (*Translator)(nil)

// nft runs nft with a script.
func nft(ctx context.Context, script string, args ...string) (string, error) {
	var out, wrong bytes.Buffer
	c := exec.CommandContext(ctx, "nft", args...)
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(script), &out, &wrong
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(wrong.String()))
	}
	return out.String(), nil
}

// list is what nft says of our table, or "".
func list(ctx context.Context) (string, error) {
	tables, err := nft(ctx, "", "list", "tables", "inet")
	if err != nil || !strings.Contains(tables+"\n", " "+tableName+"\n") {
		return "", err
	}
	return nft(ctx, "", "--stateless", "list", "table", "inet", tableName)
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
	if err := addRules(want.VPCs, t.Interface); err != nil {
		return err
	}
	text := t.table(want)
	listed, err := list(ctx)
	if err != nil {
		return err
	}
	if listed == "" || text != t.text || listed != t.listed {
		if _, err := nft(ctx, text, "-f", "-"); err != nil {
			return err
		}
		t.text, t.cleaned = text, false
		if t.listed, err = list(ctx); err != nil {
			return err
		}
	}
	var missing []error
	for _, vpc := range want.VPCs {
		if there, err := t.port(vpc); err != nil {
			return fmt.Errorf("the port %s: %w", nat.Port(vpc), err)
		} else if !there {
			missing = append(missing, fmt.Errorf("%s: %w", nat.Port(vpc), nat.ErrNoPort))
		}
	}
	if err := lower(want.VPCs); err != nil {
		return err
	}
	if err := removeRules(want.VPCs, t.Interface); err != nil {
		return err
	}
	if !t.cleaned {
		if err := endOthers(ctx, want.Mappings); err != nil {
			return err
		}
		t.cleaned = true
	}
	t.done = want.Mappings
	return errors.Join(missing...)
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
		if _, err := nft(ctx, t.table(nat.State{}), "-f", "-"); err != nil {
			return err
		}
		if err := endOthers(ctx, nil); err != nil {
			return err
		}
		if _, err := nft(ctx, "delete table inet "+tableName+"\n", "-f", "-"); err != nil {
			return err
		}
	}
	t.text, t.listed, t.done, t.cleaned = "", "", nil, false
	if err := endOthers(ctx, nil); err != nil {
		return err
	}
	return removeRules(nil, "")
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
	if err := connections(ctx, func(c *connection) error {
		if c.translated() {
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

// Full counts the connections of each VM to each destination. The kernel tries only some of the ports, by chance. So with more
// than nine tenths of them in use, it does not always find a free one.
func (t *Translator) Full(ctx context.Context) ([]nat.Mapping, error) {
	type to struct {
		mapping  int
		protocol uint8
		address  netip.Addr
		port     uint16
	}
	at := index(t.done)
	n := map[to]int{}
	if err := connections(ctx, func(c *connection) error {
		if i, ok := at[key{c.vpc, c.inner}]; ok {
			n[to{i, c.protocol, c.to, c.toPort}]++
		}
		return nil
	}); err != nil {
		return nil, err
	}
	full := map[int]bool{}
	for d, n := range n {
		if size := t.done[d.mapping].Size(); n >= size-size/16 {
			full[d.mapping] = true
		}
	}
	var all []nat.Mapping
	for i, m := range t.done {
		if full[i] {
			all = append(all, m)
		}
	}
	return all, nil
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
