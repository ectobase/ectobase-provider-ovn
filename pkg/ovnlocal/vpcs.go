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
	"strconv"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

type subnet = v1alpha1.SubnetState

// vpcID marks a row as ours, and says of which VPC it is. subnetID and groupID are for those of a subnet and
// of a security group.
const vpcID, subnetID, groupID = "ovn.ectobase.dev/vpc", "ovn.ectobase.dev/subnet", "ovn.ectobase.dev/group"

// vpcRows are the rows of a VPC in the northbound database. They have no UUID, and refer to each other
// by name.
type vpcRows struct {
	router      *logicalRouter
	routerPorts map[string]*logicalRouterPort
	routes      map[string]*staticRoute // by prefix
	switches    map[string]*switchRows
	dhcp        map[string]*dhcpOptions // by dhcpKey
	groups      groupRows
	balancers   balancerRows
}

type switchRows struct {
	row   *logicalSwitch
	ports map[string]*logicalSwitchPort // Dhcpv4Options and Dhcpv6Options are a dhcpKey
	acls  map[string]*acl               // by themselves
	qos   map[string]*qos               // the same
}

func routerPortName(s types.UID) string { return "router-" + string(s) }
func switchPortName(s types.UID) string { return "switch-" + string(s) }
func dhcpKey(s types.UID, family string) *string {
	key := string(s) + " " + family
	return &key
}

// rowsOf turns a VPC into its rows on this host. The limits are by attachment.
func rowsOf(host string, uid types.UID, v VPC, limits map[string]Limit) (*vpcRows, error) {
	ids := map[string]string{vpcID: string(uid)}
	r := &vpcRows{
		router: &logicalRouter{
			Name: string(uid), ExternalIDs: ids,
			Options: map[string]string{"requested-tnl-key": strconv.Itoa(int(v.Number)), "mac_binding_age_threshold": learnedFor},
		},
		routerPorts: map[string]*logicalRouterPort{}, routes: map[string]*staticRoute{}, switches: map[string]*switchRows{}, dhcp: map[string]*dhcpOptions{},
	}
	if v.WayOut != 0 {
		r.addWay(uid)
	}
	for _, s := range v.Subnets {
		if err := r.addSubnet(uid, v.MTU, v.DNSServers, s); err != nil {
			return nil, fmt.Errorf("subnet %s: %w", s.UID, err)
		}
		if v.arrives != 0 {
			// The sender outside hears that its packet is too large. By itself the router would drop it.
			r.routerPorts[routerPortName(s.UID)].Options = map[string]string{"gateway_mtu": strconv.Itoa(int(v.MTU))}
		}
	}
	for _, s := range v.Subnets {
		if own := proxied(v, s.UID); own != "" {
			r.switches[string(s.UID)].ports[switchPortName(s.UID)].Options[proxyOption] = own
		}
	}
	for name, e := range v.Endpoints {
		i := slices.IndexFunc(v.Subnets, func(s subnet) bool { return s.UID == e.Subnet })
		if i < 0 || e.Place == nil {
			continue // it is nowhere
		}
		s := r.switches[string(e.Subnet)]
		s.ports[name] = endpointPort(host, name, e, v.Subnets[i])
		if e.Place.Host != host {
			continue
		}
		limit := limits[e.Place.Attachment]
		if limit.Mbits > 0 {
			q := limit.bandwidth(name)
			s.qos[q.key()] = q
		}
		if limit.Connections > 0 {
			s.ports[name].Options[connectionLimit] = strconv.Itoa(limit.Connections)
		}
	}
	return r, nil
}

// proxyOption is that of a router's port with the addresses that it answers for, beside its own.
const proxyOption = "arp_proxy"

// connectionLimit is the option of a port with the most connections that Open vSwitch takes for it.
const connectionLimit = "ct-zone-limit"

// dnsServers is the option of DHCP or DHCPv6 with the servers of one family. Without any there is none, and the row stays what it was.
func dnsServers(all []string, v4 bool) map[string]string {
	var of []string
	for _, s := range all {
		if a, err := netip.ParseAddr(s); err == nil && a.Is4() == v4 {
			of = append(of, s)
		}
	}
	if len(of) == 0 {
		return nil
	}
	return map[string]string{"dns_server": "{" + strings.Join(of, ", ") + "}"}
}

func (r *vpcRows) addSubnet(vpc types.UID, mtu int32, dns []string, s subnet) error {
	ids := map[string]string{vpcID: string(vpc), subnetID: string(s.UID)}
	// The router has the same MAC and addresses on each host, so each host is the gateway of its VMs.
	mac := dataplane.MAC(s.Number, dataplane.RouterPort)
	rp := &logicalRouterPort{Name: routerPortName(s.UID), MAC: mac}
	mtuText := strconv.Itoa(int(mtu))
	for _, text := range []string{s.IPv4, s.IPv6} {
		if text == "" {
			continue
		}
		cidr, err := netip.ParsePrefix(text)
		if err != nil {
			return err
		}
		gateway := ovn.Gateway(cidr)
		servers := dnsServers(dns, gateway.Is4())
		rp.Networks = append(rp.Networks, netip.PrefixFrom(gateway, cidr.Bits()).String())
		if gateway.Is4() {
			options := map[string]string{"server_id": gateway.String(), "server_mac": mac, "router": gateway.String(), "lease_time": "3600", "mtu": mtuText}
			maps.Copy(options, servers)
			r.dhcp[*dhcpKey(s.UID, "IPv4")] = &dhcpOptions{CIDR: cidr.Masked().String(), ExternalIDs: ids, Options: options}
			continue
		}
		options := map[string]string{"server_id": mac}
		maps.Copy(options, servers)
		r.dhcp[*dhcpKey(s.UID, "IPv6")] = &dhcpOptions{CIDR: cidr.Masked().String(), ExternalIDs: ids, Options: options}
		rp.Ipv6RaConfigs = map[string]string{"address_mode": "dhcpv6_stateful", "send_periodic": "true", "mtu": mtuText}
	}
	r.routerPorts[rp.Name] = rp

	sp := &logicalSwitchPort{Name: switchPortName(s.UID), Type: "router", Addresses: []string{"router"}, Options: map[string]string{
		"router-port": rp.Name, "requested-tnl-key": strconv.Itoa(int(dataplane.RouterPort)),
	}}
	r.switches[string(s.UID)] = &switchRows{
		row: &logicalSwitch{Name: string(s.UID), ExternalIDs: ids, OtherConfig: map[string]string{
			"requested-tnl-key": strconv.Itoa(int(s.Number)),
		}},
		ports: map[string]*logicalSwitchPort{sp.Name: sp},
		acls:  map[string]*acl{},
		qos:   map[string]*qos{},
	}
	// There is no broadcast and no multicast. To other hosts the option of the remote ports sees to it,
	// and on this one these rules, so that nobody relies on two VMs being together. OVN answers ARP, ND
	// and DHCP itself. It lets ND through before it comes to the rules.
	for _, a := range []*acl{
		{Direction: "to-lport", Priority: inDrop, Action: "drop", Match: "1"},
		{Direction: "to-lport", Priority: inAlways, Action: "allow", Match: fmt.Sprintf("arp || outport == %q", sp.Name)},
		{Direction: "from-lport", Priority: outAll, Action: "allow-related", Match: "ip", Options: afterBalancer},
		{Direction: "from-lport", Priority: outAlways, Action: "allow", Match: fmt.Sprintf("inport == %q || (udp.src == 68 && udp.dst == 67) || (udp.src == 546 && udp.dst == 547)", sp.Name), Options: afterBalancer},
		// The answer to a health check. OVN has a rule of its own for it, but only among those before the load balancers.
		{Direction: "from-lport", Priority: outAlways, Action: "allow", Match: "eth.dst == $svc_monitor_mac", Options: afterBalancer},
		{Direction: "from-lport", Priority: noMcast, Action: "drop", Match: "eth.mcast && ip", Options: afterBalancer},
	} {
		r.switches[string(s.UID)].acls[a.key()] = a
	}
	return nil
}

func endpointPort(host, name string, e v1alpha1.EndpointSpec, s subnet) *logicalSwitchPort {
	at := dataplane.MAC(s.Number, e.Number)
	for _, a := range slices.Sorted(slices.Values(e.Addresses)) {
		at += " " + a
	}
	p := &logicalSwitchPort{Name: name, Addresses: []string{at}, Options: map[string]string{
		"requested-tnl-key": strconv.Itoa(int(e.Number)), "requested-chassis": e.Place.Host,
	}}
	if e.Place.Host != host {
		p.Type = "remote"
		// Else a flood goes to each. Above some 680 of them OVN gives up on it, and then nobody gets an
		// answer to an IPv6 router solicitation.
		p.Options["receive_multicast"] = "false"
		return p
	}
	p.PortSecurity = []string{at}
	p.Options["iface-id-ver"] = e.Place.Attachment
	for _, a := range e.Addresses {
		if ip, err := netip.ParseAddr(a); err != nil {
			continue
		} else if ip.Is4() {
			p.Dhcpv4Options = dhcpKey(s.UID, "IPv4")
		} else {
			p.Dhcpv6Options = dhcpKey(s.UID, "IPv6")
			// The guest chooses its link-local address, and without one it gets no IPv6. So it can claim
			// that of another VM in its subnet too: OVN lets router and neighbour messages through before it
			// comes to any rule. They do not leave the subnet.
			p.PortSecurity[0] += " fe80::/64"
		}
	}
	return p
}

// The columns of a row are those that we set, but for the references to its parts. Its key is what is in
// them.

func (r *logicalRouter) columns() []any { return []any{&r.Copp, &r.Options, &r.ExternalIDs} }
func (r *logicalRouterPort) columns() []any {
	return []any{&r.MAC, &r.Networks, &r.Ipv6RaConfigs, &r.Options}
}
func (r *logicalSwitch) columns() []any { return []any{&r.Copp, &r.OtherConfig, &r.ExternalIDs} }
func (r *dhcpOptions) columns() []any   { return []any{&r.CIDR, &r.Options, &r.ExternalIDs} }
func (r *acl) columns() []any {
	return []any{&r.Direction, &r.Priority, &r.Match, &r.Action, &r.Label, &r.Options}
}
func (r *qos) columns() []any { return []any{&r.Direction, &r.Priority, &r.Match, &r.Bandwidth} }
func (r *logicalSwitchPort) columns() []any {
	return []any{&r.Type, &r.Addresses, &r.PortSecurity, &r.Options, &r.Dhcpv4Options, &r.Dhcpv6Options}
}

func (r *logicalRouter) key() string {
	return fmt.Sprintf("%q %q %q", text(r.Copp), r.Options, r.ExternalIDs)
}
func (r *logicalRouterPort) key() string {
	return fmt.Sprintf("%q %q %q %q", r.MAC, slices.Sorted(slices.Values(r.Networks)), r.Ipv6RaConfigs, r.Options)
}
func (r *logicalSwitch) key() string {
	return fmt.Sprintf("%q %q %q", text(r.Copp), r.OtherConfig, r.ExternalIDs)
}
func (r *dhcpOptions) key() string { return fmt.Sprintf("%q %q %q", r.CIDR, r.Options, r.ExternalIDs) }
func (r *acl) key() string {
	return fmt.Sprintf("%s %d %q %s %d %q", r.Direction, r.Priority, r.Match, r.Action, r.Label, r.Options)
}
func (r *qos) key() string {
	return fmt.Sprintf("%s %d %q %v", r.Direction, r.Priority, r.Match, r.Bandwidth)
}
func (r *logicalSwitchPort) key() string {
	return fmt.Sprintf("%q %q %q %q %q %q", r.Type, r.Addresses, r.PortSecurity, r.Options, text(r.Dhcpv4Options), text(r.Dhcpv6Options))
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// What a guest makes ovn-controller do itself has a limit, as it has one thread for all of that, and all VMs of the
// host need it, for DHCP and others.
//
// A router of OVN learns each address that a neighbour advertisement names, though it needs none of them,
// as it knows all addresses of the subnets. A guest may name any link-local address, and OVN sets no
// limit: one VM could fill the databases and the flows of the whole host. OVN has no switch for it. So a router
// takes one a second, and forgets them after a minute.
//
// ovn-controller also writes the answer to each connection that a load balancer refuses, and reads the answers to
// health checks, for which a guest can send anything. Beyond the limit a client hears nothing, and tries again.
const (
	routerLimit = "ectobase-learning"
	switchLimit = "ectobase-answers"
	learnedFor  = "60"
)

// messageLimit is how many messages of a kind each router or switch gives to ovn-controller, a second.
type messageLimit struct {
	meter string
	rate  int
}

// Those of the switches must not have nd-na: with that, OVN also limits the answers to the VMs' own questions for neighbours.
var messageLimits = map[string]map[string]messageLimit{
	routerLimit: {"nd-na": {routerLimit, 1}},
	switchLimit: {"reject": {"ectobase-reject", 1000}, "svc-monitor": {"ectobase-svc-monitor", 5000}},
}

// limited returns the UUIDs of the limits that the routers and switches refer to, by name. nil: not all are there and as
// they have to be.
func (l *Local) limited(ctx context.Context) (map[string]string, error) {
	limits, err1 := list[copp](ctx, l.nb)
	meters, err2 := list[meter](ctx, l.nb)
	bands, err3 := byUUID(ctx, l.nb, func(b meterBand) string { return b.UUID })
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for name, kinds := range messageLimits {
		want := map[string]string{}
		for kind, m := range kinds {
			want[kind] = m.meter
			if !slices.ContainsFunc(meters, func(have meter) bool {
				return have.Name == m.meter && have.Unit == "pktps" && have.Fair != nil && *have.Fair && len(have.Bands) == 1 && bands[have.Bands[0]].Rate == m.rate
			}) {
				return nil, nil
			}
		}
		i := slices.IndexFunc(limits, func(c copp) bool { return c.Name == name && maps.Equal(c.Meters, want) })
		if i < 0 {
			return nil, nil
		}
		out[name] = limits[i].UUID
	}
	return out, nil
}

// limitMessages returns the same, and makes them if it has to.
func (l *Local) limitMessages(ctx context.Context) (map[string]string, error) {
	if limit, err := l.limited(ctx); err != nil || limit != nil {
		return limit, err
	}
	t := changes{c: l.nb}
	remove := func(table, name string) {
		t.ops = append(t.ops, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: table, Where: []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, name)}})
	}
	each := true // router or switch, and not all of them together
	at := map[string]int{}
	for _, name := range slices.Sorted(maps.Keys(messageLimits)) {
		remove("Copp", name)
		row := &copp{UUID: t.name(), Name: name, Meters: map[string]string{}}
		for _, kind := range slices.Sorted(maps.Keys(messageLimits[name])) {
			m := messageLimits[name][kind]
			remove("Meter", m.meter)
			band := &meterBand{UUID: t.name(), Action: "drop", Rate: m.rate}
			t.create(band)
			t.create(&meter{UUID: t.name(), Name: m.meter, Unit: "pktps", Fair: &each, Bands: []string{band.UUID}})
			row.Meters[kind] = m.meter
		}
		at[name] = len(t.ops)
		t.create(row)
	}
	if t.err != nil {
		return nil, t.err
	}
	results, err := transact(ctx, l.nb, t.ops)
	if err != nil {
		return nil, fmt.Errorf("the limits for what ovn-controller gets: %w", err)
	}
	out := map[string]string{}
	for name, i := range at {
		out[name] = results[i].UUID.GoUUID
	}
	return out, nil
}

// applyVPCs brings the northbound database to want, with one transaction for each VPC that differs. Those
// that cannot be written are in broken, and are cut.
func (l *Local) applyVPCs(ctx context.Context, want map[types.UID]VPC, limits map[string]Limit, moved map[string]Help, broken map[types.UID]error, mistakes *Mistakes) error {
	limit, err := l.limitMessages(ctx)
	if err != nil {
		return err
	}
	again, err := l.applyVPCsOnce(ctx, want, limits, moved, limit, broken, mistakes)
	if err != nil || len(again) == 0 {
		return err
	}
	if err := l.forgotten(ctx, again); err != nil {
		return err
	}
	_, err = l.applyVPCsOnce(ctx, want, limits, moved, limit, broken, mistakes)
	return err
}

// applyVPCsOnce returns the VMs whose health checks it ended, to begin anew.
func (l *Local) applyVPCsOnce(ctx context.Context, want map[types.UID]VPC, limits map[string]Limit, moved map[string]Help, limit map[string]string, broken map[types.UID]error, mistakes *Mistakes) ([]string, error) {
	var again []string
	all, err := l.vpcChanges(ctx, want, limits, moved, limit, broken, mistakes)
	errs := []error{err}
	// Those that have to wait for ovn-controller come last.
	slices.SortStableFunc(all, func(a, b vpcChange) int { return cmp.Compare(len(a.left), len(b.left)) })
	for _, c := range all {
		err := l.released(ctx, c.left)
		if err == nil {
			_, err = transact(ctx, l.nb, c.ops)
		}
		if v, wanted := want[c.vpc]; wanted && broken[c.vpc] == nil && errors.As(err, new(refused)) {
			broken[c.vpc] = err
			t := changes{c: l.nb}
			t.cut(l.Host, c.have, v, c.groups, c.balancers)
			if err = t.err; err == nil {
				_, err = transact(ctx, l.nb, t.ops)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("VPC %s: %w", c.vpc, err))
		}
		again = append(again, c.again...)
	}
	return again, errors.Join(errs...)
}

// released waits until ovn-controller let go of ports that were here, before they get a place on another
// host. Else both write the place into the same row: northd the other host, and ovn-controller, as it lets
// go, none. If it comes second, this host never again finds the way to the port.
func (l *Local) released(ctx context.Context, ports []string) error {
	if len(ports) == 0 {
		return nil
	}
	if err := l.ovnFollowed(ctx); err != nil {
		return err
	}
	none, err := ovsdb.NewOvsSet([]ovsdb.UUID{})
	if err != nil {
		return err
	}
	var bound []ovsdb.Operation
	for _, p := range ports {
		bound = append(bound, ovsdb.Operation{Op: ovsdb.OperationSelect, Table: "Port_Binding", Columns: []string{"logical_port"}, Where: []ovsdb.Condition{
			ovsdb.NewCondition("logical_port", ovsdb.ConditionEqual, p),
			ovsdb.NewCondition("type", ovsdb.ConditionEqual, ""),
			ovsdb.NewCondition("chassis", ovsdb.ConditionNotEqual, none),
		}})
	}
	return until(ctx, "ovn-controller does not let go of a port", func() (bool, error) {
		results, err := transact(ctx, l.sb, bound)
		return !slices.ContainsFunc(results, func(r ovsdb.OperationResult) bool { return len(r.Rows) > 0 }), err
	})
}

type vpcChange struct {
	vpc       types.UID
	have      *vpcRows
	ops       []ovsdb.Operation
	left      []string // the ports that were here, and are on another host now
	groups    groupRows
	balancers balancerRows
	again     []string // the VMs whose health checks end, to begin anew
}

// vpcChanges returns what is to do for each VPC that differs. Those that go come first, as another may
// have got their number. A VPC that is in broken, or gets there as there are no rows for it, is only cut.
func (l *Local) vpcChanges(ctx context.Context, want map[types.UID]VPC, limits map[string]Limit, moved map[string]Help, limit map[string]string, broken map[types.UID]error, mistakes *Mistakes) ([]vpcChange, error) {
	have, err := l.readVPCs(ctx)
	if err != nil {
		return nil, err
	}
	mistakes.LeftOut, mistakes.Refused = nil, nil
	var out []vpcChange
	var errs []error
	done := func(uid types.UID, t changes, groups groupRows, balancers balancerRows) {
		if t.err != nil {
			errs = append(errs, fmt.Errorf("VPC %s: %w", uid, t.err))
		} else if len(t.ops) > 0 {
			out = append(out, vpcChange{uid, have[uid], t.ops, t.left, groups, balancers, t.again})
		}
	}
	for _, uid := range slices.Sorted(maps.Keys(have)) {
		if _, wanted := want[uid]; !wanted {
			t := changes{c: l.nb}
			t.vpc(have[uid], &vpcRows{})
			done(uid, t, groupRows{}, balancerRows{})
		}
	}
	for _, uid := range slices.Sorted(maps.Keys(want)) {
		have[uid] = cmp.Or(have[uid], &vpcRows{})
		rows, err := rowsOf(l.Host, uid, want[uid], limits)
		groups, left, refused := groupsOf(l.Host, uid, want[uid], l.GroupFlows)
		mistakes.LeftOut, mistakes.Refused = append(mistakes.LeftOut, left...), append(mistakes.Refused, refused...)
		balancers := balancersOf(l.Host, uid, want[uid], refused, have[uid].balancers)
		groups.help(l.Host, uid, want[uid], moved, have[uid])
		t := changes{c: l.nb}
		if err == nil && broken[uid] == nil {
			forRouter, forSwitches := limit[routerLimit], limit[switchLimit]
			rows.router.Copp, rows.groups, rows.balancers = &forRouter, groups, balancers
			for _, s := range rows.switches {
				s.row.Copp = &forSwitches
			}
			t.vpc(have[uid], rows)
			err = t.err
		}
		if err != nil {
			broken[uid] = err
		}
		if broken[uid] != nil {
			t = changes{c: l.nb}
			t.cut(l.Host, have[uid], want[uid], groups, balancers)
		}
		done(uid, t, groups, balancers)
	}
	return out, errors.Join(errs...)
}

// cut takes away what the provider no longer says of a VPC that cannot be written: each port that is not
// as it is now, and each switch or router whose number is another one's. What is still right stays, so
// its VMs go on. An address or a number that got another owner has no rights from before here. So the
// host may say that it applied all, though this VPC lacks what is new. The groups are written, for the ports
// that stay: a right that was taken away ends here too. Without such a port there are none, or a VPC that was
// just taken away as a whole would get them again. The same goes for the load balancers, whose addresses and
// targets may be another one's now.
func (t *changes) cut(host string, have *vpcRows, v VPC, groups groupRows, balancers balancerRows) {
	if r := have.router; r != nil && r.Options["requested-tnl-key"] != strconv.Itoa(int(v.Number)) {
		t.vpc(have, &vpcRows{})
		return
	}
	stay, switches := map[string]string{}, map[*logicalSwitch][]string{}
	for _, id := range slices.Sorted(maps.Keys(have.switches)) {
		s := have.switches[id]
		if id == waySwitch(types.UID(s.row.ExternalIDs[vpcID])) && v.WayOut != 0 {
			continue
		}
		i := slices.IndexFunc(v.Subnets, func(n subnet) bool {
			return string(n.UID) == id && s.row.OtherConfig["requested-tnl-key"] == strconv.Itoa(int(n.Number))
		})
		if i < 0 {
			t.remove(s.row)
			continue
		}
		switches[s.row] = s.row.LoadBalancerGroup
		var gone []string
		for _, name := range slices.Sorted(maps.Keys(s.ports)) {
			was := *s.ports[name]
			was.Options = maps.Clone(was.Options)
			if was.Type == "router" {
				if own := proxied(v, v.Subnets[i].UID); own != was.Options[proxyOption] {
					if was.Options[proxyOption] = own; own == "" {
						delete(was.Options, proxyOption)
					}
					t.update(&was, &was.Options)
				}
				continue
			}
			if e, there := v.Endpoints[name]; there && string(e.Subnet) == id && e.Place != nil {
				now := endpointPort(host, name, e, v.Subnets[i])
				// DHCP only answers the VM itself, and these are references.
				was.Dhcpv4Options, was.Dhcpv6Options, now.Dhcpv4Options, now.Dhcpv6Options = nil, nil, nil, nil
				// A limit is no right.
				delete(was.Options, connectionLimit)
				if was.key() == now.key() {
					stay[name] = was.UUID
					continue
				}
			}
			gone = append(gone, was.UUID)
		}
		t.refer(s.row, &s.row.Ports, ovsdb.MutateOperationDelete, gone)
	}
	if len(stay) == 0 {
		groups, balancers = groupRows{}, balancerRows{}
	}
	t.balancers(have.balancers, balancers, switches)
	t.groups(have.groups, groups, stay)
}

// vpc turns the rows that are there into want.
func (t *changes) vpc(have, want *vpcRows) {
	// The ports refer to the DHCP options by UUID, so these come first.
	uuids := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(want.dhcp)) {
		row := want.dhcp[k]
		if old := have.dhcp[k]; old == nil {
			row.UUID = t.name()
			t.create(row)
		} else if row.UUID = old.UUID; row.key() != old.key() {
			t.update(row, row.columns()...)
		}
		uuids[k] = row.UUID
	}

	if want.router == nil {
		if have.router != nil {
			t.remove(have.router)
		}
	} else {
		if have.router == nil {
			want.router.UUID = t.name()
			t.create(want.router)
		} else if want.router.UUID = have.router.UUID; want.router.key() != have.router.key() {
			t.update(want.router, want.router.columns()...)
		}
		diff(t, want.router, &want.router.Ports, have.routerPorts, want.routerPorts,
			func(p *logicalRouterPort) *string { return &p.UUID })
		diff(t, want.router, &want.router.Routes, have.routes, want.routes, func(r *staticRoute) *string { return &r.UUID })
	}

	for _, name := range slices.Sorted(maps.Keys(have.switches)) {
		if want.switches[name] == nil {
			t.remove(have.switches[name].row)
		}
	}
	ports, balanced := map[string]string{}, map[*logicalSwitch][]string{}
	for _, name := range slices.Sorted(maps.Keys(want.switches)) {
		s, old := want.switches[name], have.switches[name]
		if old == nil {
			old = &switchRows{}
			s.row.UUID = t.name()
			t.create(s.row)
		} else if s.row.UUID = old.row.UUID; s.row.key() != old.row.key() {
			t.update(s.row, s.row.columns()...)
		}
		if s.row.ExternalIDs[subnetID] != "" {
			balanced[s.row] = nil
			if old.row != nil {
				balanced[s.row] = old.row.LoadBalancerGroup
			}
		}
		for name, p := range s.ports {
			if was := old.ports[name]; was != nil && was.Type == "" && p.Type == "remote" {
				t.left = append(t.left, name)
			}
			for _, ref := range []**string{&p.Dhcpv4Options, &p.Dhcpv6Options} {
				if *ref != nil {
					uuid, there := uuids[**ref]
					if *ref = &uuid; !there {
						*ref = nil
					}
				}
			}
		}
		diff(t, s.row, &s.row.Ports, old.ports, s.ports, func(p *logicalSwitchPort) *string { return &p.UUID })
		for name, p := range s.ports {
			ports[name] = p.UUID
		}
		diff(t, s.row, &s.row.ACLs, old.acls, s.acls, func(a *acl) *string { return &a.UUID })
		diff(t, s.row, &s.row.QosRules, old.qos, s.qos, func(q *qos) *string { return &q.UUID })
	}

	t.groups(have.groups, want.groups, ports)
	t.balancers(have.balancers, want.balancers, balanced)

	for _, k := range slices.Sorted(maps.Keys(have.dhcp)) {
		if want.dhcp[k] == nil {
			t.remove(have.dhcp[k])
		}
	}
}

// diff turns the rows that a column of parent refers to into want.
func diff[T any, R interface {
	*T
	key() string
	columns() []any
}](t *changes, parent, column any, have, want map[string]R, uuid func(R) *string) {
	var added, gone []string
	for _, name := range slices.Sorted(maps.Keys(want)) {
		row := want[name]
		if old := have[name]; old == nil {
			*uuid(row) = t.name()
			t.create(row)
			added = append(added, *uuid(row))
		} else if *uuid(row) = *uuid(old); row.key() != old.key() {
			t.update(row, row.columns()...)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(have)) {
		if want[name] == nil {
			gone = append(gone, *uuid(have[name]))
		}
	}
	t.refer(parent, column, ovsdb.MutateOperationDelete, gone)
	t.refer(parent, column, ovsdb.MutateOperationInsert, added)
}

func byUUID[T any](ctx context.Context, c client.Client, uuid func(T) string) (map[string]T, error) {
	rows, err := list[T](ctx, c)
	m := make(map[string]T, len(rows))
	for _, r := range rows {
		m[uuid(r)] = r
	}
	return m, err
}

// readVPCs returns the rows with our mark, from the local copy of the database. A row without it is
// left alone.
func (l *Local) readVPCs(ctx context.Context) (map[types.UID]*vpcRows, error) {
	routers, err1 := list[logicalRouter](ctx, l.nb)
	routerPorts, err2 := byUUID(ctx, l.nb, func(r logicalRouterPort) string { return r.UUID })
	switches, err3 := list[logicalSwitch](ctx, l.nb)
	ports, err4 := byUUID(ctx, l.nb, func(r logicalSwitchPort) string { return r.UUID })
	acls, err5 := byUUID(ctx, l.nb, func(r acl) string { return r.UUID })
	rules, err6 := byUUID(ctx, l.nb, func(r qos) string { return r.UUID })
	dhcp, err7 := list[dhcpOptions](ctx, l.nb)
	groups, err8 := list[portGroup](ctx, l.nb)
	sets, err9 := list[addressSet](ctx, l.nb)
	balancers, err10 := list[loadBalancer](ctx, l.nb)
	balancerGroups, err11 := list[loadBalancerGroup](ctx, l.nb)
	routes, err12 := byUUID(ctx, l.nb, func(r staticRoute) string { return r.UUID })
	if err := errors.Join(err1, err2, err3, err4, err5, err6, err7, err8, err9, err10, err11, err12); err != nil {
		return nil, err
	}
	out := map[types.UID]*vpcRows{}
	of := func(ids map[string]string) *vpcRows {
		uid := types.UID(ids[vpcID])
		if uid == "" {
			return nil
		}
		if out[uid] == nil {
			out[uid] = &vpcRows{routerPorts: map[string]*logicalRouterPort{}, routes: map[string]*staticRoute{}, switches: map[string]*switchRows{}, dhcp: map[string]*dhcpOptions{},
				groups:    groupRows{ports: map[string]*portGroupRows{}, sets: map[string]*addressSet{}},
				balancers: balancerRows{all: map[string]*loadBalancer{}, checks: map[string]*loadBalancer{}}}
		}
		return out[uid]
	}
	for _, r := range routers {
		if v := of(r.ExternalIDs); v != nil {
			v.router = &r
			for _, id := range r.Ports {
				p := routerPorts[id]
				v.routerPorts[p.Name] = &p
			}
			for _, id := range r.Routes {
				route := routes[id]
				v.routes[route.Prefix] = &route
			}
		}
	}
	for _, s := range switches {
		if v := of(s.ExternalIDs); v != nil {
			rows := &switchRows{row: &s, ports: map[string]*logicalSwitchPort{}, acls: map[string]*acl{}, qos: map[string]*qos{}}
			for _, id := range s.Ports {
				p := ports[id]
				rows.ports[p.Name] = &p
			}
			for _, id := range s.ACLs {
				a := acls[id]
				rows.acls[a.key()] = &a
			}
			for _, id := range s.QosRules {
				q := rules[id]
				rows.qos[q.key()] = &q
			}
			v.switches[s.Name] = rows
		}
	}
	for _, g := range groups {
		if v := of(g.ExternalIDs); v != nil {
			rows := &portGroupRows{row: &g, acls: map[string]*acl{}}
			for _, id := range g.ACLs {
				a := acls[id]
				rows.acls[a.key()] = &a
			}
			v.groups.ports[g.Name] = rows
		}
	}
	for _, s := range sets {
		if v := of(s.ExternalIDs); v != nil {
			v.groups.sets[s.Name] = &s
		}
	}
	for _, b := range balancers {
		if v := of(b.ExternalIDs); v == nil {
			continue
		} else if b.ExternalIDs[checksID] != "" {
			v.balancers.checks[b.Name] = &b
		} else {
			v.balancers.all[b.Name] = &b
		}
	}
	for _, g := range balancerGroups {
		if uid, ours := strings.CutPrefix(g.Name, balancerGroup); ours {
			of(map[string]string{vpcID: uid}).balancers.group = &g
		}
	}
	for _, d := range dhcp {
		if v := of(d.ExternalIDs); v != nil {
			family := "IPv6"
			if p, err := netip.ParsePrefix(d.CIDR); err == nil && p.Addr().Is4() {
				family = "IPv4"
			}
			v.dhcp[*dhcpKey(types.UID(d.ExternalIDs[subnetID]), family)] = &d
		}
	}
	return out, nil
}
