// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"

	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// The marker shows that what the northbound database says is in Open vSwitch. OVN's own counter (hv_cfg)
// does not: once ovn-controller has lost its connection to Open vSwitch, the counter says that all is
// done, whatever became of the flows. That is a fault of OVN (seen in 26.09): ofctrl_seqno_flush in
// controller/ofctrl.c starts the numbers again, but not the one that says how far Open vSwitch has come. Once OVN
// has a fix, hv_cfg is enough, and the marker can go.
//
// It is a port of one more switch, of no VPC, with a random MAC. Each time it gets another one. northd takes
// the transactions in their order, and ovn-controller too. ovn-controller changes the flows of one round all
// together or not at all. So once Open vSwitch has the flow for that MAC, it has all that was written before.
//
// A port, as northd works out only that port anew. For most other rows it works out everything.
const (
	markerName = "ectobase-marker"
	// The name of the bridge with OVN's flows.
	ovnBridge = "br-int"
	askEvery  = 10 * time.Millisecond
)

// ovnFollowed waits until Open vSwitch has all flows for what the northbound database says now, and for
// what was in the southbound database before.
func (l *Local) ovnFollowed(ctx context.Context) error {
	marker := make(net.HardwareAddr, 6)
	_, _ = rand.Read(marker) // it never fails
	marker[0] = 0x0a         // no VM has such a one (dataplane.MAC)
	if err := l.mark(ctx, marker); err != nil {
		return fmt.Errorf("the marker: %w", err)
	}
	var conn *vswitch.Conn
	defer func() {
		if conn != nil {
			conn.Close()
		}
	}()
	for {
		// ovs-vswitchd may start again meanwhile. All that has no answer counts as no.
		var err error
		if conn == nil {
			conn, err = vswitch.Dial(ctx, vswitch.SocketOf(l.RunDir, ovnBridge))
		}
		there := false
		if err == nil {
			there, err = conn.HasFlowTo(ctx, marker)
		}
		if there {
			return nil
		}
		if err != nil && conn != nil {
			conn.Close()
			conn = nil
		}
		select {
		case <-ctx.Done():
			if err == nil {
				err = ctx.Err()
			}
			return fmt.Errorf("the flows of OVN are not in Open vSwitch: %w", err)
		case <-time.After(askEvery):
		}
	}
}

// mark writes the marker.
func (l *Local) mark(ctx context.Context, marker net.HardwareAddr) error {
	routers, err1 := list[logicalRouter](ctx, l.nb)
	ports, err2 := list[logicalSwitchPort](ctx, l.nb)
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	t := changes{c: l.nb}
	i := slices.IndexFunc(ports, func(p logicalSwitchPort) bool { return p.Name == markerName })
	if i >= 0 && slices.ContainsFunc(routers, func(r logicalRouter) bool { return r.Name == markerName && r.Options["chassis"] == l.Host }) {
		ports[i].Addresses = []string{marker.String()}
		t.update(&ports[i], &ports[i].Addresses)
	} else {
		named := []ovsdb.Condition{ovsdb.NewCondition("name", ovsdb.ConditionEqual, markerName)}
		for _, table := range []string{"Logical_Router", "Logical_Switch"} {
			t.ops = append(t.ops, ovsdb.Operation{Op: ovsdb.OperationDelete, Table: table, Where: named})
		}
		// The router is there for its option: with it, the host has the flows of the router and of its switch,
		// though it has no VM there.
		const link = markerName + "-router"
		gateway := &logicalRouterPort{UUID: t.name(), Name: link, MAC: "0a:00:00:00:00:01", Networks: []string{"169.254.0.1/32"}}
		up := &logicalSwitchPort{UUID: t.name(), Name: markerName + "-switch", Type: "router", Addresses: []string{"router"}, Options: map[string]string{"router-port": link}}
		port := &logicalSwitchPort{UUID: t.name(), Name: markerName, Addresses: []string{marker.String()}}
		t.create(gateway)
		t.create(up)
		t.create(port)
		t.create(&logicalRouter{UUID: t.name(), Name: markerName, Ports: []string{gateway.UUID}, Options: map[string]string{"chassis": l.Host}})
		t.create(&logicalSwitch{UUID: t.name(), Name: markerName, Ports: []string{up.UUID, port.UUID}})
	}
	if t.err != nil {
		return t.err
	}
	_, err := transact(ctx, l.nb, t.ops)
	return err
}
