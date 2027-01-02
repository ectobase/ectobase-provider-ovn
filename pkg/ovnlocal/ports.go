// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/vishvananda/netlink"

	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// attachmentID marks a port in Open vSwitch as ours, and says whose it is.
const attachmentID = "ovn.ectobase.dev/attachment"

// port is one that is open: a tap in Open vSwitch.
type port struct {
	attachment, tap, endpoint string
	limit                     Limit
}

// Limit is what the VM behind a port may send, bits and packets counted apart, and how many connections it may have
// at once, those to it among them. 0 is no limit. What it sends over it is
// dropped: packets at the tap, before Open vSwitch sees them, and bits by a rule of OVN. The port itself takes
// only one of the two. With both, Linux refuses, and Open vSwitch (4.0.1) sets none.
type Limit struct {
	Mbits       int // a second
	Kpackets    int // 1000 packets, a second
	Connections int
}

// MaxLimit is the most for each. Above, the rate in kbit/s does not fit into the 32 bits of a meter.
const MaxLimit = math.MaxUint32 / 1000

// Both bursts are 80 percent of a second, as Open vSwitch recommends: TCP does not get near the rate with less.
func burst(rate int) int { return (rate*8 + 9) / 10 }

// set writes the limit for packets into the row of the port.
func (m Limit) set(i *ovsInterface) {
	i.KbitRate, i.KbitBurst = 0, 0
	i.KpacketRate, i.KpacketBurst = m.Kpackets, burst(m.Kpackets)
}

// bandwidth is the rule for what comes from a port of a switch. It has a meter of its own.
func (m Limit) bandwidth(port string) *qos {
	rate := m.Mbits * 1000
	// The kernel counts what a meter gets back after a pause in 32 bits.
	most := min(burst(rate), MaxLimit)
	return &qos{Direction: "from-lport", Priority: 100, Match: fmt.Sprintf("inport == %q", port), Bandwidth: map[string]int{"rate": rate, "burst": most}}
}

func (i *ovsInterface) limits() [4]int {
	return [4]int{i.KbitRate, i.KbitBurst, i.KpacketRate, i.KpacketBurst}
}

// openPorts are the ports that have to be open: those whose Endpoint names this host and an attachment
// that has a tap here. All others are closed.
func openPorts(host string, s State) ([]port, error) {
	var open []port
	var errs []error
	for uid, vpc := range s.VPCs {
		for name, e := range vpc.Endpoints {
			if e.Place == nil || e.Place.Host != host || s.Taps[e.Place.Attachment] == "" {
				continue
			}
			if !slices.ContainsFunc(vpc.Subnets, func(n subnet) bool { return n.UID == e.Subnet }) {
				errs = append(errs, fmt.Errorf("VPC %s: the subnet %s of interface %s is not there", uid, e.Subnet, name))
				continue
			}
			open = append(open, port{e.Place.Attachment, s.Taps[e.Place.Attachment], name, s.Limits[e.Place.Attachment]})
		}
	}
	slices.SortFunc(open, func(a, b port) int { return strings.Compare(a.endpoint, b.endpoint) })
	return open, errors.Join(errs...)
}

// Close closes the port of an attachment for good, and returns once no packet of it gets through and
// none gets to it. It waits neither for OVN nor for an Apply that runs. The rows in OVN stay until the
// next Apply.
//
// The tap goes down first. That needs only the kernel, so the VM is silent also if Close fails. It is
// not enough to say that the port is closed: a VMM that opens the tap again sets it up, for example when
// the guest restarts.
func (l *Local) Close(ctx context.Context, attachment, tap string) error {
	l.taps.Lock()
	l.closed[attachment] = true
	err := l.down(tap)
	l.taps.Unlock()
	if err != nil {
		return err
	}
	for {
		// A transaction in any case: one of an Apply may be on its way still, and this one comes after it.
		if err := l.removePorts(ctx, func(p ovsPort) bool { return p.Name == tap }); err != nil {
			return err
		}
		if err := l.vswitchdFollowed(ctx); err != nil {
			return err
		}
		ports, err := list[ovsPort](ctx, l.ovs)
		if err != nil || !slices.ContainsFunc(ports, func(p ovsPort) bool { return p.Name == tap }) {
			return err
		}
	}
}

func (l *Local) down(tap string) error {
	link, err := l.Links.LinkByName(tap)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		return nil
	}
	if err != nil {
		return err
	}
	return l.Links.LinkSetDown(link)
}

// vswitchdFollowed waits until ovs-vswitchd has brought the kernel to what its database says now.
func (l *Local) vswitchdFollowed(ctx context.Context) error {
	n, err := bump(ctx, l.ovs, "Open_vSwitch", "next_cfg")
	if err != nil {
		return err
	}
	return until(ctx, "ovs-vswitchd does not follow", func() (bool, error) {
		root, err := one[ovsRoot](ctx, l.ovs)
		return err == nil && root.CurCfg >= n, err
	})
}

// ourPorts are the ports that we made, by attachment.
func (l *Local) ourPorts(ctx context.Context) (map[string]ovsPort, error) {
	all, err := list[ovsPort](ctx, l.ovs)
	ours := map[string]ovsPort{}
	for _, p := range all {
		if a := p.ExternalIDs[attachmentID]; a != "" {
			ours[a] = p
		}
	}
	return ours, err
}

// closeOthers closes each port of ours that is not in open.
func (l *Local) closeOthers(ctx context.Context, open []port) error {
	have, err := l.ourPorts(ctx)
	if err != nil {
		return err
	}
	for _, p := range open {
		if have[p.attachment].Name == p.tap {
			delete(have, p.attachment)
		}
	}
	if len(have) == 0 {
		return nil
	}
	l.taps.Lock()
	var errs []error
	for _, p := range have {
		errs = append(errs, l.down(p.Name))
	}
	l.taps.Unlock()
	return errors.Join(append(errs, l.removePorts(ctx, func(p ovsPort) bool {
		return have[p.ExternalIDs[attachmentID]].UUID == p.UUID
	}))...)
}

// ErrNoBridge: Open vSwitch never had the bridge of OVN, so nothing of it is in effect, and it takes no ports yet.
var ErrNoBridge = errors.New("open vSwitch has no br-int yet: ovn-controller makes it")

func (l *Local) bridge(ctx context.Context) (*ovsBridge, error) {
	bridges, err := list[ovsBridge](ctx, l.ovs)
	if err != nil {
		return nil, err
	}
	for _, b := range bridges {
		if b.Name == ovnBridge {
			return &b, nil
		}
	}
	return nil, ErrNoBridge
}

func (l *Local) removePorts(ctx context.Context, which func(ovsPort) bool) error {
	l.ports.Lock()
	defer l.ports.Unlock()
	ports, err := list[ovsPort](ctx, l.ovs)
	if err != nil {
		return err
	}
	var gone []string
	for _, p := range ports {
		if which(p) {
			gone = append(gone, p.UUID)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	br, err := l.bridge(ctx)
	if err != nil {
		return err
	}
	t := changes{c: l.ovs}
	t.refer(br, &br.Ports, ovsdb.MutateOperationDelete, gone)
	if t.err != nil {
		return t.err
	}
	_, err = transact(ctx, l.ovs, t.ops)
	return err
}

// open puts the taps into Open vSwitch, and sets them up. OVN connects a port only if its row names the
// same attachment (iface-id-ver).
func (l *Local) open(ctx context.Context, want []port) error {
	have, err := l.ourPorts(ctx)
	if err != nil {
		return err
	}
	errs := []error{l.limit(ctx, want)}
	for _, p := range want {
		if err := l.openOne(ctx, p, have[p.attachment].Name == p.tap); err != nil {
			errs = append(errs, fmt.Errorf("the port of %s: %w", p.endpoint, err))
		}
	}
	return errors.Join(errs...)
}

// wrongLimits are the rows of the ports whose limit is not what it should be, as they should be.
func (l *Local) wrongLimits(ctx context.Context, want []port) ([]*ovsInterface, error) {
	have, err := list[ovsInterface](ctx, l.ovs)
	if err != nil {
		return nil, err
	}
	limits := map[string]Limit{}
	for _, p := range want {
		limits[p.tap] = p.limit
	}
	var wrong []*ovsInterface
	for _, i := range have {
		if m, ours := limits[i.Name]; ours {
			was := i.limits()
			if m.set(&i); i.limits() != was {
				wrong = append(wrong, &i)
			}
		}
	}
	return wrong, nil
}

// limit corrects the limits of the ports that are there.
func (l *Local) limit(ctx context.Context, want []port) error {
	wrong, err := l.wrongLimits(ctx, want)
	if err != nil {
		return err
	}
	t := changes{c: l.ovs}
	for _, i := range wrong {
		t.update(i, &i.KbitRate, &i.KbitBurst, &i.KpacketRate, &i.KpacketBurst)
	}
	if t.err != nil {
		return t.err
	}
	_, err = transact(ctx, l.ovs, t.ops)
	return err
}

func (l *Local) openOne(ctx context.Context, p port, there bool) error {
	link, err := l.Links.LinkByName(p.tap)
	if err != nil {
		return err
	}
	if !there {
		if err := l.addPort(ctx, p); err != nil {
			return err
		}
	}
	l.taps.Lock()
	defer l.taps.Unlock()
	if l.closed[p.attachment] {
		return nil
	}
	return l.Links.LinkSetUp(link)
}

func (l *Local) addPort(ctx context.Context, p port) error {
	l.ports.Lock()
	defer l.ports.Unlock()
	l.taps.Lock()
	closed := l.closed[p.attachment]
	l.taps.Unlock()
	if closed {
		return nil
	}
	br, err := l.bridge(ctx)
	if err != nil {
		return err
	}
	t := changes{c: l.ovs}
	ids := map[string]string{attachmentID: p.attachment}
	iface := &ovsInterface{UUID: t.name(), Name: p.tap, ExternalIDs: map[string]string{
		"iface-id": p.endpoint, "iface-id-ver": p.attachment,
	}}
	p.limit.set(iface)
	row := &ovsPort{UUID: t.name(), Name: p.tap, Interfaces: []string{iface.UUID}, ExternalIDs: ids}
	t.create(iface)
	t.create(row)
	t.refer(br, &br.Ports, ovsdb.MutateOperationInsert, []string{row.UUID})
	if t.err != nil {
		return t.err
	}
	_, err = transact(ctx, l.ovs, t.ops)
	return err
}

// Unlimited says what of the limits is not in effect, though the databases have it: ovs-vswitchd only logs when
// Linux does not take a limit, and OVN leaves one away if Open vSwitch has no meters. Ask it after Settled.
//
// OVN connects a port that just opened a moment later, and sets its limit then. So what is new counts only
// after two seconds.
func (l *Local) Unlimited(ctx context.Context) (string, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	if l.want == nil {
		return "", errors.New("not everything is applied")
	}
	for end := time.Now().Add(2 * time.Second); ; {
		now, err := l.unlimited(ctx)
		if err != nil || now == "" || now == l.free || time.Now().After(end) {
			l.free = now
			return now, err
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s: %w", now, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (l *Local) unlimited(ctx context.Context) (string, error) {
	open, _ := openPorts(l.Host, *l.want)
	l.taps.Lock()
	open = slices.DeleteFunc(open, func(p port) bool { return l.closed[p.attachment] })
	l.taps.Unlock()
	var free []string
	rules, connections := 0, map[string]int{}
	for _, p := range open {
		if p.limit.Mbits > 0 {
			rules++
		}
		if p.limit.Kpackets == 0 && p.limit.Connections == 0 {
			continue
		}
		link, err := l.Links.LinkByName(p.tap)
		if errors.As(err, new(netlink.LinkNotFoundError)) {
			continue
		}
		if err != nil {
			return "", err
		}
		if p.limit.Connections > 0 {
			connections[p.endpoint] = p.limit.Connections
		}
		if p.limit.Kpackets == 0 {
			continue
		}
		filters, err := l.Links.FilterList(link, netlink.HANDLE_INGRESS)
		if err != nil {
			return "", err
		}
		if len(filters) == 0 {
			free = append(free, p.endpoint)
		}
	}
	var all []string
	if len(free) > 0 {
		slices.Sort(free)
		all = append(all, fmt.Sprintf("Linux took no limit for the packets of %d VM interfaces, such as %s", len(free), free[0]))
	}
	if rules > 0 {
		conn, err := vswitch.Dial(ctx, vswitch.SocketOf(l.RunDir, ovnBridge))
		if err != nil {
			return "", err
		}
		defer conn.Close()
		if n, err := conn.BandwidthMeters(ctx); err != nil {
			return "", err
		} else if n < rules {
			all = append(all, fmt.Sprintf("%d VM interfaces should have a limit for their bandwidth, and Open vSwitch has %d", rules, n))
		}
	}
	if len(connections) > 0 {
		br, err := l.bridge(ctx)
		if err != nil {
			return "", err
		}
		if s := unlimitedConnections(ctx, l.RunDir, connections, br.ExternalIDs); s != "" {
			all = append(all, s)
		}
	}
	return strings.Join(all, "; "), nil
}

// unlimitedConnections says which ports have not the limit in the kernel that they should have. OVN gives each port
// a zone in the kernel's table, and notes it at the bridge. If the kernel cannot say it, the VMs go on all the same.
func unlimitedConnections(ctx context.Context, dir string, want map[string]int, bridge map[string]string) string {
	var free, asked []string
	limits := map[string]string{} // by zone
	for port := range want {
		if zone := bridge["ct-zone-"+port]; zone != "" {
			asked = append(asked, zone)
		}
	}
	// The kernel's answer has room for some 300.
	for some := range slices.Chunk(asked, 100) {
		said, err := vswitch.Control(ctx, dir, "ovs-vswitchd", "dpctl/ct-get-limits", "system@ovs-system", "zone="+strings.Join(some, ","))
		if err != nil {
			return "nobody knows whether the VMs have a limit for their connections: " + strings.TrimSpace(err.Error())
		}
		for line := range strings.Lines(said) { // zone=1,limit=20,count=3
			if zone, rest, ok := strings.Cut(strings.TrimSpace(line), ",limit="); ok {
				limits[strings.TrimPrefix(zone, "zone=")], _, _ = strings.Cut(rest, ",")
			}
		}
	}
	for port, n := range want {
		if limits[bridge["ct-zone-"+port]] != strconv.Itoa(n) {
			free = append(free, port)
		}
	}
	if len(free) == 0 {
		return ""
	}
	slices.Sort(free)
	return fmt.Sprintf("Linux has not the limit for the connections of %d VM interfaces, such as %s", len(free), free[0])
}
