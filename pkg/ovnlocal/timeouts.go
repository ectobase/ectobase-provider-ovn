// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"errors"
	"maps"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// How long the kernel keeps a connection of a zone that nobody uses, in seconds.
//
// Open vSwitch has a mistake there (4.0.1, 3.3 and main, ct_zones_reconfigure in vswitchd/bridge.c): of a zone that it did not know it only notes the timeouts, and hands them on to the kernel once they change. So after each
// start it goes by none of them, and the database does not show that. So they are written twice: first each a second longer, and as they should be once Open vSwitch has that.

// timeouts are by zone, each as a CT_Timeout_Policy has them.
type timeouts map[int]map[string]int

// timed is what one run of ovs-vswitchd has, and what it has yet to get.
type timed struct {
	run        string
	has, lacks timeouts
}

// dnsTimeout is for how many seconds a question to a DNS server holds its port. By itself the kernel would keep it for 30, and a VM with a small block could not ask more than twice a second.
const dnsTimeout = 5

// timeoutsOf are those of the zones that are ours.
func timeoutsOf(s State) timeouts {
	all := timeouts{}
	for _, v := range s.VPCs {
		if v.WayOut != 0 {
			all[FirstDNSZone-1+v.WayOut] = map[string]int{"udp_first": dnsTimeout, "udp_single": dnsTimeout, "udp_multiple": dnsTimeout}
		}
	}
	return all
}

// beginTimeouts writes those of the zones that lack something, each a second longer. endTimeouts writes the right ones, after Open vSwitch has followed. A zone that is not in want any more stays as it is: another VPC soon gets the number.
// ovn-controller changes only its own zones.
func (l *Local) beginTimeouts(ctx context.Context, want timeouts) error {
	if len(want) == 0 {
		return nil
	}
	run, err := vswitch.Run(l.RunDir)
	if err != nil {
		return err
	}
	if l.timed.run != run {
		l.timed = timed{run: run, has: timeouts{}}
	}
	l.timed.lacks = timeouts{}
	rows, err := l.timeoutRows(ctx)
	if err != nil {
		return err
	}
	for zone, values := range want {
		if !maps.Equal(l.timed.has[zone], values) || !maps.Equal(rows[zone].Timeouts, values) {
			l.timed.lacks[zone] = values
			delete(l.timed.has, zone)
		}
	}
	longer := timeouts{}
	for zone, values := range l.timed.lacks {
		longer[zone] = map[string]int{}
		for name, seconds := range values {
			longer[zone][name] = seconds + 1
		}
	}
	return l.writeTimeouts(ctx, longer)
}

func (l *Local) endTimeouts(ctx context.Context) error {
	if len(l.timed.lacks) == 0 {
		return nil
	}
	if err := l.writeTimeouts(ctx, l.timed.lacks); err != nil {
		return err
	}
	if err := l.vswitchdFollowed(ctx); err != nil {
		return err
	}
	maps.Copy(l.timed.has, l.timed.lacks)
	l.timed.lacks = nil
	return nil
}

// theDatapath is the kernel's, in the database of Open vSwitch.
const theDatapath = "system"

// timeoutRows are the policies that the database has, by zone.
func (l *Local) timeoutRows(ctx context.Context) (map[int]ovsTimeouts, error) {
	root, err1 := one[ovsRoot](ctx, l.ovs)
	datapaths, err2 := byUUID(ctx, l.ovs, func(d ovsDatapath) string { return d.UUID })
	zones, err3 := byUUID(ctx, l.ovs, func(z ovsZone) string { return z.UUID })
	policies, err4 := byUUID(ctx, l.ovs, func(p ovsTimeouts) string { return p.UUID })
	all := map[int]ovsTimeouts{}
	for zone, id := range datapaths[root.Datapaths[theDatapath]].Zones {
		if p := zones[id].Timeouts; p != nil {
			all[zone] = policies[*p]
		}
	}
	return all, errors.Join(err1, err2, err3, err4)
}

func (l *Local) writeTimeouts(ctx context.Context, want timeouts) error {
	rows, err := l.timeoutRows(ctx)
	if err != nil {
		return err
	}
	root, err1 := one[ovsRoot](ctx, l.ovs)
	datapaths, err2 := byUUID(ctx, l.ovs, func(d ovsDatapath) string { return d.UUID })
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	t := changes{c: l.ovs}
	path, there := datapaths[root.Datapaths[theDatapath]]
	added := map[int]string{}
	for zone, values := range want {
		if row, has := rows[zone]; has {
			if !maps.Equal(row.Timeouts, values) {
				row.Timeouts = values
				t.update(&row, &row.Timeouts)
			}
			continue
		}
		policy := &ovsTimeouts{UUID: t.name(), Timeouts: values}
		row := &ovsZone{UUID: t.name(), Timeouts: &policy.UUID}
		t.create(policy)
		t.create(row)
		added[zone] = row.UUID
	}
	switch {
	case len(added) == 0:
	case there:
		t.add(l.ovs.Where(&path).Mutate(&path, model.Mutation{Field: &path.Zones, Mutator: ovsdb.MutateOperationInsert, Value: added}))
	default:
		path = ovsDatapath{UUID: t.name(), Zones: added}
		t.create(&path)
		t.add(l.ovs.Where(&root).Mutate(&root, model.Mutation{Field: &root.Datapaths, Mutator: ovsdb.MutateOperationInsert, Value: map[string]string{theDatapath: path.UUID}}))
	}
	if t.err != nil || len(t.ops) == 0 {
		return t.err
	}
	_, err = transact(ctx, l.ovs, t.ops)
	return err
}
