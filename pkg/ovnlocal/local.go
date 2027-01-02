// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package ovnlocal brings the OVN and the Open vSwitch of one host to what the provider says. It
// takes plain objects, and knows neither an API server nor ectobase.
//
// The order to close a port (Close) waits for nothing else. Whoever has to say that everything is in
// effect calls Apply, and then Settled: OVN's own word comes too early.
package ovnlocal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/vishvananda/netlink"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// State is all that a host is told.
type State struct {
	// VPCs are those that have a VM here, or get one. All rows of any other VPC go.
	VPCs map[types.UID]VPC
	// Hosts are the TunnelHosts, by name. The host itself may be among them. One that is dropped,
	// or not here, gets nothing from this host, and nothing that it sends is taken.
	Hosts map[string]v1alpha1.TunnelHostSpec
	// Taps are the taps of this host, by attachment. An attachment that has to be closed, or is
	// not known to this boot, must not be here: a port opens only for one that is.
	Taps map[string]string
	// Limits are what the VMs behind these taps may send, by attachment. One that is not here has none.
	Limits map[string]Limit
	// Moved are the attachments that came with a live move, and whether their open connections get help.
	Moved map[string]Help
	// Public are the ports of this machine at the switch that hosts and forwarders share.
	Public Public
	// Over are attachments that Close was called for, and that neither this State nor a later one has in
	// Taps. So Apply need not remember them.
	Over []string
}

// Mistakes are what is wrong with single objects in a State. All else is written.
type Mistakes struct {
	// VPCs are those that cannot be written, and why. Such a VPC keeps what it had, but for what the
	// State no longer says of it, and gets nothing new. Its ports close as those of any other.
	VPCs map[types.UID]error
	// Ports are those that stay closed, as their Endpoint is wrong.
	Ports error
	// LeftOut are the rules of groups that stay closed, as they need more than Config.GroupFlows, and Refused the load
	// balancers whose clients are refused here for the same reason.
	LeftOut []v1alpha1.LeftOut
	Refused []types.UID
}

// VPC is a VPC with its interfaces.
type VPC struct {
	v1alpha1.VPCStateSpec
	// Endpoints are by name. All of the VPC, wherever they are.
	Endpoints map[string]v1alpha1.EndpointSpec
	// Groups are its security groups, by their own name. One that an Endpoint names and that is not here
	// allows nothing.
	Groups map[string]v1alpha1.GroupStateSpec
	// Balancers are its load balancers.
	Balancers map[types.UID]v1alpha1.BalancerStateSpec
	// WayOut is the number of the VPC for its way out on this host (nat.Port). 0: it has none.
	WayOut int

	// arrives is the largest packet that may come from outside, if that is larger than the MTU.
	arrives int32
}

// Config says where the OVN of the host is.
type Config struct {
	// Host is the name of the host's TunnelHost. OVN has to know the host by the same name
	// (external_ids:system-id in Open vSwitch).
	Host string
	// Northbound, Southbound and OpenVSwitch are the databases, such as unix:/run/ovn/ovnnb_db.sock.
	Northbound, Southbound, OpenVSwitch string
	// RunDir is where ovs-vswitchd has its pid file and its control socket.
	RunDir string
	// GroupFlows is how many flows the groups and load balancers of one VPC may take. 0: as many as they need.
	GroupFlows int
	// Links is for the network namespace of the taps. Nil: that of the process.
	Links *netlink.Handle
	Log   logr.Logger
}

// Local is the OVN of this host. One Apply or Settled runs at a time, and Close beside them.
type Local struct {
	Config
	nb, sb, ovs client.Client

	turn   sync.Mutex          // of Apply and Settled
	want   *State              // what the last Apply wrote, if it wrote all, but for broken
	broken map[types.UID]error // the VPCs that it could not write
	free   string              // what Unlimited said last
	timed  timed

	// ports is held for writes to Open vSwitch, never while waiting for ovs-vswitchd.
	ports sync.Mutex
	// taps is held for the moment in which a tap goes up or down, and for closed.
	taps sync.Mutex
	// closed are the attachments that Close was called for: an Apply that has an older State must
	// not open them again. State.Over takes them away.
	closed map[string]bool

	health sync.Mutex           // for since
	since  map[string]time.Time // when Health saw each check for the first time
}

// New connects to the databases. It fails if they are not there, or are not set up for this host.
func New(ctx context.Context, c Config) (*Local, error) {
	if c.Links == nil {
		c.Links = &netlink.Handle{}
	}
	l := &Local{Config: c, closed: map[string]bool{}}
	for _, db := range []struct {
		to       *client.Client
		name, at string
		tables   map[string]model.Model
	}{
		{&l.nb, "OVN_Northbound", c.Northbound, northbound},
		{&l.sb, "OVN_Southbound", c.Southbound, southbound},
		{&l.ovs, "Open_vSwitch", c.OpenVSwitch, openVSwitch},
	} {
		var err error
		if *db.to, err = connect(ctx, db.name, db.at, db.tables, c.Log); err != nil {
			l.Disconnect()
			return nil, fmt.Errorf("%s at %s: %w", db.name, db.at, err)
		}
	}
	root, err := one[ovsRoot](ctx, l.ovs)
	if err == nil && (root.ExternalIDs["system-id"] != c.Host || root.ExternalIDs["ovn-is-interconn"] != "true") {
		err = fmt.Errorf("open vSwitch is not set up for %s: it has %v", c.Host, root.ExternalIDs)
	}
	if err != nil {
		l.Disconnect()
		return nil, err
	}
	return l, nil
}

// Disconnect ends the connections. Everything stays as it is.
func (l *Local) Disconnect() {
	for _, c := range []client.Client{l.nb, l.sb, l.ovs} {
		if c != nil {
			c.Close()
		}
	}
}

// Apply writes what differs from want: first the ports that close, then the hosts, then each VPC in a
// transaction of its own, then the ports that open. An error in one does not hold up the others.
//
// When it returns, the databases have it, but for the Mistakes. An error is one of OVN or Open vSwitch.
// Settled says when it is in effect.
func (l *Local) Apply(ctx context.Context, want State) (Mistakes, error) {
	l.turn.Lock()
	defer l.turn.Unlock()
	l.want, l.broken = nil, map[types.UID]error{}
	want.VPCs = narrow(want)
	l.taps.Lock()
	for _, a := range want.Over {
		delete(l.closed, a)
	}
	l.taps.Unlock()
	open, wrong := openPorts(l.Host, want)
	mistakes := Mistakes{Ports: wrong}
	err := errors.Join(
		l.closeOthers(ctx, open),
		l.applyHosts(ctx, want.Hosts),
		l.applyVPCs(ctx, want.VPCs, want.Limits, want.Moved, l.broken, &mistakes),
		l.applyWays(ctx, want.VPCs),
		l.beginTimeouts(ctx, timeoutsOf(want)),
		l.applyPublic(ctx, want),
		l.applyDevices(ctx, devicesOf(l.Host, want)),
		l.open(ctx, open),
	)
	if err == nil {
		l.want = &want
	}
	mistakes.VPCs = maps.Clone(l.broken)
	return mistakes, err
}

// Filled returns once ovn-northd has worked out what ovn-controller needs for the last Apply. If the
// databases began empty while VMs run, ovn-controller may start only then.
func (l *Local) Filled(ctx context.Context) error {
	n, err := l.bumpOVN(ctx)
	if err != nil {
		return err
	}
	return until(ctx, "ovn-northd does not follow", func() (bool, error) {
		g, err := one[nbGlobal](ctx, l.nb)
		return err == nil && g.SbCfg >= n, err
	})
}

// Settled returns once the kernel handles every packet by what the last Apply wrote. Until then, a
// host that is dropped may still be heard, and an address may still have the rights of its old owner.
// It fails if that Apply failed, or if the databases no longer have what it wrote: then Apply again.
func (l *Local) Settled(ctx context.Context) error {
	l.turn.Lock()
	defer l.turn.Unlock()
	if l.want == nil {
		return errors.New("not everything is applied")
	}
	// Open vSwitch has the flows ...
	if err := l.ovnFollowed(ctx); err != nil {
		return err
	}
	// ... and ovn-controller has taken away the tunnels, which are not among them ...
	peers := peersOf(l.Host, l.want.Hosts)
	if err := until(ctx, "a tunnel to a dropped host is still there", func() (bool, error) {
		ports, err := list[ovsPort](ctx, l.ovs)
		return !slices.ContainsFunc(ports, func(p ovsPort) bool {
			host, _, tunnel := strings.Cut(p.ExternalIDs["ovn-chassis-id"], "@")
			return tunnel && peers[host] == ""
		}), err
	}); err != nil {
		return err
	}
	if goesOut(l.want.VPCs) {
		if err := l.zonesKept(ctx); err != nil {
			return err
		}
	}
	// ... ovs-vswitchd has followed, and the kernel has forgotten what it remembered from before.
	if err := l.vswitchdFollowed(ctx); err != nil {
		return err
	}
	if err := l.endTimeouts(ctx); err != nil {
		return err
	}
	if err := vswitch.Rounds(ctx, l.RunDir); err != nil {
		return err
	}
	// A database that began empty meanwhile confirms anything.
	return l.unchanged(ctx)
}

// Answers fails if Open vSwitch or ovn-controller does not answer, or the latter has no database.
func (l *Local) Answers(ctx context.Context) error {
	if _, err := vswitch.Control(ctx, l.RunDir, "ovs-vswitchd", "version"); err != nil {
		return fmt.Errorf("ovs-vswitchd does not answer: %w", err)
	}
	// ovn-controller has its socket where that of its database is.
	says, err := vswitch.Control(ctx, filepath.Dir(strings.TrimPrefix(l.Southbound, "unix:")), "ovn-controller", "connection-status")
	if err == nil && strings.TrimSpace(says) != "connected" {
		err = errors.New(strings.TrimSpace(says))
	}
	if err != nil {
		return fmt.Errorf("ovn-controller does not answer: %w", err)
	}
	return nil
}

// bumpOVN raises the counter that northd follows.
func (l *Local) bumpOVN(ctx context.Context) (int, error) {
	// A new database lacks the row. Whoever comes first makes it, as with ovn-nbctl.
	if rows, err := list[nbGlobal](ctx, l.nb); err != nil {
		return 0, err
	} else if len(rows) == 0 {
		row := ovsdb.Operation{Op: ovsdb.OperationInsert, Table: "NB_Global", Row: ovsdb.Row{"nb_cfg": 0}}
		if _, err := transact(ctx, l.nb, []ovsdb.Operation{row}); err != nil {
			return 0, err
		}
	}
	return bump(ctx, l.nb, "NB_Global", "nb_cfg")
}

// unchanged fails if the databases differ from the last Apply.
func (l *Local) unchanged(ctx context.Context) error {
	hosts, err := l.hostChanges(ctx, peersOf(l.Host, l.want.Hosts))
	if err != nil {
		return err
	}
	limit, err := l.limited(ctx)
	if err != nil {
		return err
	}
	vpcs, err := l.vpcChanges(ctx, l.want.VPCs, l.want.Limits, l.want.Moved, limit, l.broken, &Mistakes{})
	if err != nil {
		return err
	}
	have, err := l.ourPorts(ctx)
	if err != nil {
		return err
	}
	open, _ := openPorts(l.Host, *l.want)
	limits, err := l.wrongLimits(ctx, open)
	if err != nil {
		return err
	}
	devices, err := l.wrongDevices(ctx, devicesOf(l.Host, *l.want))
	if err != nil {
		return err
	}
	public, err := l.publicChanges(ctx, publicRows(l.Host, *l.want))
	if err != nil {
		return err
	}
	l.taps.Lock()
	defer l.taps.Unlock()
	for _, p := range open {
		if _, there := have[p.attachment]; !there && !l.closed[p.attachment] {
			return fmt.Errorf("the port of %s is gone since", p.endpoint)
		}
		delete(have, p.attachment)
	}
	if len(hosts)+len(vpcs)+len(have)+len(limits)+len(public) > 0 || devices.any() || limit == nil {
		return errors.New("the databases were changed since")
	}
	return nil
}

// until polls the local copy of a database.
func until(ctx context.Context, what string, done func() (bool, error)) error {
	for {
		if ok, err := done(); err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", what, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// bump raises a counter that the other side follows, and returns its value.
func bump(ctx context.Context, c client.Client, table, column string) (int, error) {
	all := []ovsdb.Condition{ovsdb.NewCondition(column, ovsdb.ConditionGreaterThanOrEqual, 0)}
	results, err := transact(ctx, c, []ovsdb.Operation{
		{Op: ovsdb.OperationMutate, Table: table, Where: all, Mutations: []ovsdb.Mutation{
			*ovsdb.NewMutation(column, ovsdb.MutateOperationAdd, 1),
		}},
		{Op: ovsdb.OperationSelect, Table: table, Where: all, Columns: []string{column}},
	})
	if err != nil {
		return 0, err
	}
	if len(results) == 2 && len(results[1].Rows) == 1 {
		switch n := results[1].Rows[0][column].(type) {
		case int:
			return n, nil
		case float64:
			return int(n), nil
		}
	}
	return 0, fmt.Errorf("%s has no row yet", table)
}
