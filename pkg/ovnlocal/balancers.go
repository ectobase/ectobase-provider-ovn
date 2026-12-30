// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// Each switch of a VPC has the load balancers of the VPC, on each host with a VM of it. So a connection gets its
// target at the client, and no other host has a part in it.
//
// OVN chooses by the addresses and ports, and by the number of a target in the list, but never by the
// target itself. So all hosts choose the same, if they have the same list in the same order. After a live
// move the new host has to choose again for a connection that it does not know.

// checksID marks a load balancer that is only for the health checks. No switch has it.
const checksID = "ovn.ectobase.dev/checks"

// balancerGroup begins the name of the group with the load balancers of a VPC. OVN has no other mark there.
const balancerGroup = "ectobase-"

// verdictAfter is how long OVN needs at most to find a new target ill. It calls it ill from the beginning.
const verdictAfter = 5 * time.Second

// The checks: one a second, and two that fail in a row make it ill.
var checkOptions = map[string]string{"interval": "1", "timeout": "1", "failure_count": "2", "success_count": "1"}

// balancerRows are the load balancers of a VPC, by name: those that its switches have, and those for the checks of the
// VMs on this host.
type balancerRows struct {
	group  *loadBalancerGroup
	all    map[string]*loadBalancer
	checks map[string]*loadBalancer
	// again are the VMs whose checks have to stop first, as they began with another attachment.
	again []string
}

func (r *loadBalancer) columns() []any {
	return []any{&r.Vips, &r.Protocol, &r.IPPortMappings, &r.SelectionFields, &r.Options, &r.ExternalIDs}
}

func (r *loadBalancer) key() string {
	return fmt.Sprintf("%q %q %q %q %q %q", r.Vips, text(r.Protocol), r.IPPortMappings, slices.Sorted(slices.Values(r.SelectionFields)), r.Options, r.ExternalIDs)
}

// balancerFlows is what a load balancer takes of a host, at most: for each port and address two flows in each switch, two for the choice,
// and one for each place.
func balancerFlows(b v1alpha1.BalancerStateSpec, subnets int) int {
	return len(b.Addresses) * len(b.Ports) * (2*subnets + 2 + len(b.Targets))
}

// balancersOf turns the load balancers of a VPC into rows. One that is refused gets no targets: then its
// clients hear at once that nobody is there. have is what the database has.
func balancersOf(host string, uid types.UID, v VPC, refused []types.UID, have balancerRows) balancerRows {
	r := balancerRows{all: map[string]*loadBalancer{}, checks: map[string]*loadBalancer{}}
	if len(v.Balancers) == 0 {
		return r
	}
	r.group = &loadBalancerGroup{Name: balancerGroup + string(uid)}
	for _, id := range slices.Sorted(maps.Keys(v.Balancers)) {
		b := v.Balancers[id]
		for _, a := range b.Addresses {
			own, err := netip.ParseAddr(a)
			if err != nil {
				continue
			}
			for _, p := range b.Ports {
				name := fmt.Sprintf("%s %s %s", id, v1alpha1.FamilyOf(a), p.Protocol)
				row := r.all[name]
				if row == nil {
					protocol := strings.ToLower(p.Protocol)
					row = &loadBalancer{Name: name, Protocol: &protocol, Vips: map[string]string{}, SelectionFields: fieldsOf(own, b.ClientIP),
						// OVN refuses only if it is told to.
						Options: map[string]string{"reject": "true"}, ExternalIDs: map[string]string{vpcID: string(uid)}}
					r.all[name] = row
				}
				var to string
				if !slices.Contains(refused, id) {
					to = strings.Join(choices(v, b, a, p), ",")
				}
				row.Vips[netip.AddrPortFrom(own, uint16(p.Port)).String()] = to
			}
		}
		r.check(host, uid, v, b, have)
	}
	return r
}

// fieldsOf is what OVN chooses by. Without them it takes a number of the kernel, which each host works out in its own way.
func fieldsOf(a netip.Addr, clientIP bool) []string {
	fields := []string{"ip_src", "ip_dst"}
	if !a.Is4() {
		fields = []string{"ipv6_src", "ipv6_dst"}
	}
	if clientIP {
		return fields
	}
	return append(fields, "tp_src", "tp_dst")
}

// choices is the list from which OVN chooses for a port at an address: each place with its target, or with the one that fills it.
func choices(v VPC, b v1alpha1.BalancerStateSpec, address string, p v1alpha1.BalancerPort) []string {
	at, healthy := make([]netip.Addr, len(b.Targets)), make([]bool, len(b.Targets))
	for i, t := range b.Targets {
		if slices.Contains(t.Healthy, b.CheckOf(address, p)) {
			at[i] = addressOf(v.Endpoints[string(t.Endpoint)], v1alpha1.FamilyOf(address))
			healthy[i] = at[i].IsValid()
		}
	}
	var all []string
	for _, i := range dataplane.Fill(healthy) {
		all = append(all, netip.AddrPortFrom(at[i], uint16(p.TargetPort)).String())
	}
	return all
}

func addressOf(e v1alpha1.EndpointSpec, family string) netip.Addr {
	for _, a := range e.Addresses {
		if ip, err := netip.ParseAddr(a); err == nil && v1alpha1.FamilyOf(a) == family {
			return ip
		}
	}
	return netip.Addr{}
}

// check adds the checks of the targets that are on this host. The address that they are for does not matter.
func (r *balancerRows) check(host string, uid types.UID, v VPC, b v1alpha1.BalancerStateSpec, have balancerRows) {
	for _, t := range b.Targets {
		name := string(t.Endpoint)
		e := v.Endpoints[name]
		if e.Place == nil || e.Place.Host != host {
			continue
		}
		for _, c := range b.ChecksOf(e.Addresses) {
			from := ""
			for _, s := range b.Sources {
				if i := slices.IndexFunc(s.Addresses, func(a string) bool { return v1alpha1.FamilyOf(a) == c.Family }); s.Subnet == e.Subnet && i >= 0 {
					from = s.Addresses[i]
				}
			}
			ip := addressOf(e, c.Family)
			if from == "" || !ip.IsValid() {
				continue
			}
			key := fmt.Sprintf("%s checks %s %s", uid, c.Family, c.Protocol)
			if was := have.checks[key]; was != nil && cmp.Or(was.ExternalIDs[name], e.Place.Attachment) != e.Place.Attachment {
				// OVN would go on with what it knows of the port.
				r.again = append(r.again, name)
				continue
			}
			row := r.checks[key]
			vip := "192.0.2.1:1"
			at := ip.String()
			if c.Family == "IPv6" {
				vip, at, from = "[2001:db8::1]:1", "["+at+"]", "["+from+"]"
			}
			if row == nil {
				protocol := strings.ToLower(c.Protocol)
				row = &loadBalancer{Name: key, Protocol: &protocol, Vips: map[string]string{}, IPPortMappings: map[string]string{},
					ExternalIDs: map[string]string{vpcID: string(uid), checksID: c.Family}}
				r.checks[key] = row
			}
			target := netip.AddrPortFrom(ip, uint16(c.Port)).String()
			if all := strings.Split(row.Vips[vip], ","); !slices.Contains(all, target) {
				row.Vips[vip] = strings.TrimPrefix(row.Vips[vip]+","+target, ",")
			}
			row.IPPortMappings[at] = name + ":" + from
			row.ExternalIDs[name] = e.Place.Attachment
		}
	}
}

// proxied are the addresses in a subnet for which its router answers, as no VM has them.
func proxied(v VPC, s types.UID) string {
	var all []string
	for _, b := range v.Balancers {
		if b.Subnet == s {
			all = append(all, b.Addresses...)
		}
	}
	slices.Sort(all)
	return strings.Join(all, " ")
}

// self are the rules for a VM with groups that gets a connection of its own through a load balancer: it comes
// from the address of the load balancer, which no group has. Nobody else can send from there.
func self(group string, v VPC) (acls []*acl) {
	var of [2][]string
	for _, b := range v.Balancers {
		for _, a := range b.Addresses {
			if ip, err := netip.ParseAddr(a); err == nil {
				of[family(ip)] = append(of[family(ip)], a)
			}
		}
	}
	for f, all := range of {
		if slices.Sort(all); len(all) > 0 {
			acls = append(acls, &acl{Direction: "to-lport", Priority: inRule, Match: fmt.Sprintf("outport == @%s && ip%d.src == {%s}", group, 4+2*f, strings.Join(all, ", ")), Action: "allow-related"})
		}
	}
	return acls
}

// balancers turns the load balancers that are there into want, and gives them to the switches that stay.
func (t *changes) balancers(have, want balancerRows, switches map[*logicalSwitch][]string) {
	t.again = append(t.again, want.again...)
	var added, gone []string
	for _, name := range slices.Sorted(maps.Keys(want.all)) {
		row := want.all[name]
		if old := have.all[name]; old == nil {
			row.UUID = t.name()
			t.create(row)
			added = append(added, row.UUID)
		} else if row.UUID = old.UUID; row.key() != old.key() {
			t.update(row, row.columns()...)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(have.all)) {
		if old := have.all[name]; want.all[name] == nil {
			t.remove(old)
		} else if have.group != nil && !slices.Contains(have.group.LoadBalancer, old.UUID) {
			added = append(added, old.UUID)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(want.checks)) {
		row, old := want.checks[name], have.checks[name]
		if old != nil && len(old.HealthCheck) == 1 {
			if row.UUID = old.UUID; row.key() != old.key() {
				t.update(row, row.columns()...)
			}
			continue
		}
		if old != nil {
			t.remove(old)
		}
		check := &loadBalancerHealthCheck{UUID: t.name(), Options: checkOptions}
		for vip := range row.Vips {
			check.Vip = vip
		}
		row.UUID, row.HealthCheck = t.name(), []string{check.UUID}
		t.create(check)
		t.create(row)
	}
	for _, name := range slices.Sorted(maps.Keys(have.checks)) {
		if want.checks[name] == nil {
			t.remove(have.checks[name])
		}
	}

	group := ""
	if want.group != nil {
		if have.group == nil {
			want.group.UUID = t.name()
			for _, row := range want.all {
				if !slices.Contains(added, row.UUID) {
					added = append(added, row.UUID)
				}
			}
			slices.Sort(added)
			want.group.LoadBalancer = added
			t.create(want.group)
		} else {
			want.group.UUID = have.group.UUID
			t.refer(want.group, &want.group.LoadBalancer, ovsdb.MutateOperationInsert, added)
		}
		group = want.group.UUID
	}
	for row, had := range switches {
		added, gone = nil, slices.DeleteFunc(slices.Clone(had), func(id string) bool { return id == group })
		if group != "" && !slices.Contains(had, group) {
			added = []string{group}
		}
		t.refer(row, &row.LoadBalancerGroup, ovsdb.MutateOperationDelete, gone)
		t.refer(row, &row.LoadBalancerGroup, ovsdb.MutateOperationInsert, added)
	}
	if want.group == nil && have.group != nil {
		t.remove(have.group)
	}
}

// forgotten waits until OVN has no check of these VMs any more.
func (l *Local) forgotten(ctx context.Context, vms []string) error {
	return until(ctx, "ovn-northd does not end the checks of a VM", func() (bool, error) {
		all, err := list[serviceMonitor](ctx, l.sb)
		return !slices.ContainsFunc(all, func(m serviceMonitor) bool { return slices.Contains(vms, m.LogicalPort) }), err
	})
}

// Health says which checks the VMs on this host pass, each with its attachment. One that has not the result of all its
// checks yet is not here. It does not wait for an Apply.
func (l *Local) Health(ctx context.Context) ([]v1alpha1.Checked, error) {
	rows, err1 := list[loadBalancer](ctx, l.nb)
	found, err2 := list[serviceMonitor](ctx, l.sb)
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	key := func(port, at, protocol string) string { return port + " " + at + " " + protocol }
	l.health.Lock()
	defer l.health.Unlock()
	since, now := map[string]time.Time{}, time.Now()
	monitors := map[string]serviceMonitor{}
	for _, m := range found {
		if since[m.UUID] = now; !l.since[m.UUID].IsZero() {
			since[m.UUID] = l.since[m.UUID]
		}
		if ip, err := netip.ParseAddr(m.IP); err == nil {
			monitors[key(m.LogicalPort, netip.AddrPortFrom(ip, uint16(m.Port)).String(), text(m.Protocol))] = m
		}
	}
	l.since = since
	all, open := map[string]*v1alpha1.Checked{}, map[string]bool{}
	for _, row := range rows {
		family := row.ExternalIDs[checksID]
		if family == "" {
			continue
		}
		for _, targets := range row.Vips {
			for _, target := range strings.Split(targets, ",") {
				at, err := netip.ParseAddrPort(target)
				if err != nil {
					continue
				}
				ip := at.Addr().String()
				if family == "IPv6" {
					ip = "[" + ip + "]"
				}
				name, _, _ := strings.Cut(row.IPPortMappings[ip], ":")
				c := all[name]
				if c == nil {
					c = &v1alpha1.Checked{Endpoint: types.UID(name), Attachment: row.ExternalIDs[name]}
					all[name] = c
				}
				m := monitors[key(name, target, text(row.Protocol))]
				switch {
				case text(m.Status) == "online":
					c.Healthy = append(c.Healthy, v1alpha1.Check{Family: family, Protocol: strings.ToUpper(text(row.Protocol)), Port: int32(at.Port())})
				case m.UUID == "" || text(m.Status) == "" || now.Sub(since[m.UUID]) < verdictAfter:
					open[name] = true
				}
			}
		}
	}
	var out []v1alpha1.Checked
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if open[name] {
			continue
		}
		slices.SortFunc(all[name].Healthy, func(a, b v1alpha1.Check) int {
			return cmp.Or(cmp.Compare(a.Family, b.Family), cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Port, b.Port))
		})
		out = append(out, *all[name])
	}
	return out, nil
}
