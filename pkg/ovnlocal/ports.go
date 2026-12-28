// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/vishvananda/netlink"
)

// attachmentID marks a port in Open vSwitch as ours, and says whose it is.
const attachmentID = "ovn.ectobase.dev/attachment"

// port is one that is open: a tap in Open vSwitch.
type port struct {
	attachment, tap, endpoint string
	limit                     Limit
}

// Limit is what the VM behind a port may send, bits and packets counted apart. 0 is no limit. The kernel drops
// what is over it before Open vSwitch sees the packet.
type Limit struct {
	Mbits    int // a second
	Kpackets int // 1000 packets, a second
}

// set writes the limit into the row of the port. The burst is 80 percent of a second, as Open vSwitch recommends:
// TCP does not get near the rate with less.
func (m Limit) set(i *ovsInterface) {
	i.KbitRate, i.KpacketRate = m.Mbits*1000, m.Kpackets
	i.KbitBurst, i.KpacketBurst = i.KbitRate*8/10, (m.Kpackets*8+9)/10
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
	return nil, errors.New("open vSwitch has no br-int yet: ovn-controller makes it")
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
