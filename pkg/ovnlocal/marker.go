// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"slices"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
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
	// The name of the bridge with OVN's flows, and of the socket at which it speaks OpenFlow.
	ovnBridge     = "br-int"
	openFlowAt    = ovnBridge + ".mgmt"
	askEvery      = 10 * time.Millisecond
	openFlow15    = 6
	typeHello     = 0
	typeError     = 1
	typeMultipart = 18 // and one more is the reply
	flowsOf       = 1  // the multipart messages for flows,
	metersOf      = 10 // and for meters
	openFlowHead  = 8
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
	var conn net.Conn
	defer func() {
		if conn != nil {
			_ = conn.Close()
		}
	}()
	for {
		// ovs-vswitchd may start again meanwhile. All that has no answer counts as no.
		var err error
		if conn == nil {
			conn, err = openFlow(ctx, filepath.Join(l.RunDir, openFlowAt))
		}
		there := false
		if err == nil {
			there, err = hasFlowTo(ctx, conn, marker)
		}
		if there {
			return nil
		}
		if err != nil && conn != nil {
			_ = conn.Close()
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

// openFlow connects to a bridge, with the version that ovn-controller speaks.
func openFlow(ctx context.Context, at string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", at)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write([]byte{openFlow15, typeHello, 0, openFlowHead, 0, 0, 0, 0}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// hasFlowTo says whether there is a flow for what is sent to a MAC.
func hasFlowTo(ctx context.Context, conn net.Conn, to net.HardwareAddr) (bool, error) {
	b := []byte{0xff, 0, 0, 0}            // of any table,
	b = append(b, 0xff, 0xff, 0xff, 0xff) // to any port
	b = append(b, 0xff, 0xff, 0xff, 0xff) // and group,
	b = append(b, make([]byte, 4+8+8)...) // with any cookie
	b = append(b, 0, 1, 0, 14, 0x80, 0, 3<<1, 6)
	b = append(b, to...)
	b = append(b, 0, 0)
	flows, err := ask(ctx, conn, flowsOf, b)
	return len(flows) > 0, err
}

// bandwidthMeters counts the meters for bits. Those of OVN itself count packets.
func bandwidthMeters(ctx context.Context, conn net.Conn) (int, error) {
	all, err := ask(ctx, conn, metersOf, []byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0})
	n := 0
	for err == nil && len(all) > 0 {
		var size int
		if len(all) >= openFlowHead {
			size = int(binary.BigEndian.Uint16(all))
		}
		if size < openFlowHead || size > len(all) {
			return 0, fmt.Errorf("a meter of Open vSwitch that is none: %x", all)
		}
		if all[3]&1 != 0 { // kbit/s
			n++
		}
		all = all[size:]
	}
	return n, err
}

// ask sends a multipart request, and returns what the replies have of it.
func ask(ctx context.Context, conn net.Conn, kind byte, request []byte) (all []byte, err error) {
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	b := []byte{openFlow15, typeMultipart, 0, 0, 0, 0, 0, 1, 0, kind, 0, 0, 0, 0, 0, 0}
	b = append(b, request...)
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
	if _, err := conn.Write(b); err != nil {
		return nil, err
	}
	for {
		head := make([]byte, openFlowHead)
		if _, err := io.ReadFull(conn, head); err != nil {
			return nil, err
		}
		size := int(binary.BigEndian.Uint16(head[2:])) - openFlowHead
		if size < 0 {
			return nil, fmt.Errorf("a message of Open vSwitch that is none: %x", head)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(conn, body); err != nil {
			return nil, err
		}
		switch head[1] {
		case typeError:
			return nil, fmt.Errorf("an OpenFlow error of Open vSwitch: %x", body)
		case typeMultipart + 1:
			if size < 8 {
				return nil, fmt.Errorf("a reply of Open vSwitch that is none: %x", body)
			}
			// The kind and the flags come first. One flag says that there is more.
			all = append(all, body[8:]...)
			if body[3]&1 == 0 {
				return all, nil
			}
		}
	}
}
