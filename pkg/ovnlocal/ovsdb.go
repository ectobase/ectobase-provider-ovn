// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovnlocal

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/go-logr/logr"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// The tables that we use, each with the columns that we use, the UUID first. A column that is not here is neither
// read nor changed.
type (
	nbGlobal struct {
		UUID  string `ovsdb:"_uuid"`
		SbCfg int    `ovsdb:"sb_cfg"`
	}
	logicalRouter struct {
		UUID        string            `ovsdb:"_uuid"`
		Name        string            `ovsdb:"name"`
		Ports       []string          `ovsdb:"ports"`
		Routes      []string          `ovsdb:"static_routes"`
		Copp        *string           `ovsdb:"copp"`
		Options     map[string]string `ovsdb:"options"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	logicalRouterPort struct {
		UUID          string            `ovsdb:"_uuid"`
		Name          string            `ovsdb:"name"`
		MAC           string            `ovsdb:"mac"`
		Networks      []string          `ovsdb:"networks"`
		Ipv6RaConfigs map[string]string `ovsdb:"ipv6_ra_configs"`
	}
	staticRoute struct {
		UUID       string  `ovsdb:"_uuid"`
		Prefix     string  `ovsdb:"ip_prefix"`
		Nexthop    string  `ovsdb:"nexthop"`
		OutputPort *string `ovsdb:"output_port"`
	}
	logicalSwitch struct {
		UUID              string            `ovsdb:"_uuid"`
		Name              string            `ovsdb:"name"`
		Ports             []string          `ovsdb:"ports"`
		ACLs              []string          `ovsdb:"acls"`
		QosRules          []string          `ovsdb:"qos_rules"`
		LoadBalancerGroup []string          `ovsdb:"load_balancer_group"`
		Copp              *string           `ovsdb:"copp"`
		OtherConfig       map[string]string `ovsdb:"other_config"`
		ExternalIDs       map[string]string `ovsdb:"external_ids"`
	}
	logicalSwitchPort struct {
		UUID          string            `ovsdb:"_uuid"`
		Name          string            `ovsdb:"name"`
		Type          string            `ovsdb:"type"`
		Addresses     []string          `ovsdb:"addresses"`
		PortSecurity  []string          `ovsdb:"port_security"`
		Options       map[string]string `ovsdb:"options"`
		Dhcpv4Options *string           `ovsdb:"dhcpv4_options"`
		Dhcpv6Options *string           `ovsdb:"dhcpv6_options"`
	}
	dhcpOptions struct {
		UUID        string            `ovsdb:"_uuid"`
		CIDR        string            `ovsdb:"cidr"`
		Options     map[string]string `ovsdb:"options"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	acl struct {
		UUID      string            `ovsdb:"_uuid"`
		Direction string            `ovsdb:"direction"`
		Priority  int               `ovsdb:"priority"`
		Match     string            `ovsdb:"match"`
		Action    string            `ovsdb:"action"`
		Label     int               `ovsdb:"label"` // the mark of the connections that it lets through, 0: none
		Options   map[string]string `ovsdb:"options"`
	}
	portGroup struct {
		UUID        string            `ovsdb:"_uuid"`
		Name        string            `ovsdb:"name"`
		Ports       []string          `ovsdb:"ports"`
		ACLs        []string          `ovsdb:"acls"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	addressSet struct {
		UUID        string            `ovsdb:"_uuid"`
		Name        string            `ovsdb:"name"`
		Addresses   []string          `ovsdb:"addresses"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	loadBalancer struct {
		UUID            string            `ovsdb:"_uuid"`
		Name            string            `ovsdb:"name"`
		Vips            map[string]string `ovsdb:"vips"` // the targets of each address with a port
		Protocol        *string           `ovsdb:"protocol"`
		HealthCheck     []string          `ovsdb:"health_check"`
		IPPortMappings  map[string]string `ovsdb:"ip_port_mappings"` // the port of a target, and where its checks come from
		SelectionFields []string          `ovsdb:"selection_fields"`
		Options         map[string]string `ovsdb:"options"`
		ExternalIDs     map[string]string `ovsdb:"external_ids"`
	}
	loadBalancerGroup struct {
		UUID         string   `ovsdb:"_uuid"`
		Name         string   `ovsdb:"name"`
		LoadBalancer []string `ovsdb:"load_balancer"`
	}
	loadBalancerHealthCheck struct {
		UUID    string            `ovsdb:"_uuid"`
		Vip     string            `ovsdb:"vip"`
		Options map[string]string `ovsdb:"options"`
	}
	// qos limits the bandwidth of what it matches: "rate" in kbit/s, and "burst" in kbit.
	qos struct {
		UUID      string         `ovsdb:"_uuid"`
		Direction string         `ovsdb:"direction"`
		Priority  int            `ovsdb:"priority"`
		Match     string         `ovsdb:"match"`
		Bandwidth map[string]int `ovsdb:"bandwidth"`
	}
	// copp says how many messages of a kind ovn-controller takes.
	copp struct {
		UUID   string            `ovsdb:"_uuid"`
		Name   string            `ovsdb:"name"`
		Meters map[string]string `ovsdb:"meters"`
	}
	meter struct {
		UUID  string   `ovsdb:"_uuid"`
		Name  string   `ovsdb:"name"`
		Unit  string   `ovsdb:"unit"`
		Fair  *bool    `ovsdb:"fair"`
		Bands []string `ovsdb:"bands"`
	}
	meterBand struct {
		UUID   string `ovsdb:"_uuid"`
		Action string `ovsdb:"action"`
		Rate   int    `ovsdb:"rate"`
	}

	// serviceMonitor is one health check, and what came out of it.
	serviceMonitor struct {
		UUID        string  `ovsdb:"_uuid"`
		LogicalPort string  `ovsdb:"logical_port"`
		IP          string  `ovsdb:"ip"`
		Port        int     `ovsdb:"port"`
		Protocol    *string `ovsdb:"protocol"`
		Status      *string `ovsdb:"status"`
	}
	chassis struct {
		UUID        string            `ovsdb:"_uuid"`
		Name        string            `ovsdb:"name"`
		Encaps      []string          `ovsdb:"encaps"`
		OtherConfig map[string]string `ovsdb:"other_config"`
	}
	encap struct {
		UUID        string            `ovsdb:"_uuid"`
		Type        string            `ovsdb:"type"`
		IP          string            `ovsdb:"ip"`
		Options     map[string]string `ovsdb:"options"`
		ChassisName string            `ovsdb:"chassis_name"`
	}
	ovsRoot struct {
		UUID        string            `ovsdb:"_uuid"`
		CurCfg      int               `ovsdb:"cur_cfg"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	ovsBridge struct {
		UUID        string            `ovsdb:"_uuid"`
		Name        string            `ovsdb:"name"`
		Ports       []string          `ovsdb:"ports"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	ovsPort struct {
		UUID        string            `ovsdb:"_uuid"`
		Name        string            `ovsdb:"name"`
		Interfaces  []string          `ovsdb:"interfaces"`
		ExternalIDs map[string]string `ovsdb:"external_ids"`
	}
	ovsInterface struct {
		UUID         string            `ovsdb:"_uuid"`
		Name         string            `ovsdb:"name"`
		ExternalIDs  map[string]string `ovsdb:"external_ids"`
		Type         string            `ovsdb:"type"`
		MAC          *string           `ovsdb:"mac"`
		MTU          *int              `ovsdb:"mtu_request"`
		KbitRate     int               `ovsdb:"ingress_policing_rate"`
		KbitBurst    int               `ovsdb:"ingress_policing_burst"`
		KpacketRate  int               `ovsdb:"ingress_policing_kpkts_rate"`
		KpacketBurst int               `ovsdb:"ingress_policing_kpkts_burst"`
	}
)

var (
	northbound = map[string]model.Model{
		"NB_Global": &nbGlobal{}, "Logical_Router": &logicalRouter{}, "Logical_Router_Port": &logicalRouterPort{}, "Logical_Router_Static_Route": &staticRoute{},
		"Logical_Switch": &logicalSwitch{}, "Logical_Switch_Port": &logicalSwitchPort{},
		"DHCP_Options": &dhcpOptions{}, "ACL": &acl{}, "Port_Group": &portGroup{}, "Address_Set": &addressSet{}, "QoS": &qos{}, "Copp": &copp{}, "Meter": &meter{}, "Meter_Band": &meterBand{},
		"Load_Balancer": &loadBalancer{}, "Load_Balancer_Group": &loadBalancerGroup{}, "Load_Balancer_Health_Check": &loadBalancerHealthCheck{},
	}
	southbound  = map[string]model.Model{"Chassis": &chassis{}, "Encap": &encap{}, "Service_Monitor": &serviceMonitor{}}
	openVSwitch = map[string]model.Model{
		"Open_vSwitch": &ovsRoot{}, "Bridge": &ovsBridge{}, "Port": &ovsPort{}, "Interface": &ovsInterface{},
	}
)

// connect opens a database and follows its tables. It connects again by itself, and reads anew then.
func connect(ctx context.Context, name, at string, tables map[string]model.Model, log logr.Logger) (client.Client, error) {
	db, err := model.NewClientDBModel(name, tables)
	if err != nil {
		return nil, err
	}
	log = log.WithValues("database", name)
	c, err := client.NewOVSDBClient(db, client.WithEndpoint(at), client.WithLogger(&log),
		client.WithReconnect(5*time.Second, backoff.NewConstantBackOff(200*time.Millisecond)))
	if err != nil {
		return nil, err
	}
	if err := c.Connect(ctx); err != nil {
		return nil, err
	}
	var follow []client.MonitorOption
	for _, t := range tables {
		// Without a list the library asks for all columns, and fails at the first one that is not in t.
		var columns []any
		for v, i := reflect.ValueOf(t).Elem(), 1; i < v.NumField(); i++ {
			columns = append(columns, v.Field(i).Addr().Interface())
		}
		follow = append(follow, client.WithTable(t, columns...))
	}
	if _, err := c.Monitor(ctx, c.NewMonitor(follow...)); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func list[T any](ctx context.Context, c client.Client) ([]T, error) {
	var rows []T
	err := c.List(ctx, &rows)
	return rows, err
}

// one returns the row of a table that has only one.
func one[T any](ctx context.Context, c client.Client) (T, error) {
	rows, err := list[T](ctx, c)
	if err == nil && len(rows) != 1 {
		err = fmt.Errorf("%T: %d rows in place of one", *new(T), len(rows))
	}
	if err != nil {
		return *new(T), err
	}
	return rows[0], nil
}

func transact(ctx context.Context, c client.Client, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	results, err := c.Transact(ctx, ops...)
	if err != nil {
		return nil, err
	}
	if wrong, err := ovsdb.CheckOperationResults(results, ops); err != nil {
		// What only the commit found is err itself, and not in wrong.
		all := []error{err}
		for _, e := range wrong {
			all = append(all, e)
		}
		err = fmt.Errorf("%w: %v", err, wrong)
		if slices.ContainsFunc(all, func(e error) bool {
			switch e.(type) {
			case *ovsdb.ConstraintViolation, *ovsdb.DomainError, *ovsdb.RangeError, *ovsdb.ReferentialIntegrityViolation:
				return true
			}
			return false
		}) {
			err = refused{err}
		}
		return nil, err
	}
	return results, nil
}

// refused is the error of a database that works, but does not take what it was given.
type refused struct{ error }

func (r refused) Unwrap() error { return r.error }

// changes collects the operations of a transaction. The first mistake stays in err.
type changes struct {
	c     client.Client
	ops   []ovsdb.Operation
	left  []string // see vpcChange
	again []string // the same
	n     int
	err   error
}

func (t *changes) add(ops []ovsdb.Operation, err error) {
	t.ops = append(t.ops, ops...)
	if t.err == nil {
		t.err = err
	}
}

// name is one for a new row, for the others in the transaction.
func (t *changes) name() string { t.n++; return fmt.Sprintf("row%d", t.n) }

func (t *changes) create(row model.Model)            { t.add(t.c.Create(row)) }
func (t *changes) update(row model.Model, to ...any) { t.add(t.c.Where(row).Update(row, to...)) }
func (t *changes) remove(row model.Model)            { t.add(t.c.Where(row).Delete()) }

// refer adds references to other rows, or addresses, to a column of row, or takes them away. A row that
// nobody refers to any more goes by itself, in the tables where we use this.
func (t *changes) refer(row model.Model, column any, how ovsdb.Mutator, to []string) {
	if len(to) > 0 {
		t.add(t.c.Where(row).Mutate(row, model.Mutation{Field: column, Mutator: how, Value: to}))
	}
}

// control gives a command to a program of Open vSwitch, as ovs-appctl does, and returns what it says.
func control(ctx context.Context, dir, program, command string, args ...string) (string, error) {
	pid, err := os.ReadFile(filepath.Join(dir, program+".pid"))
	if err != nil {
		return "", err
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(dir, fmt.Sprintf("%s.%s.ctl", program, strings.TrimSpace(string(pid)))))
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	if err := json.NewEncoder(conn).Encode(map[string]any{"id": 0, "method": command, "params": append([]string{}, args...)}); err != nil {
		return "", err
	}
	var answer struct {
		Result string
		Error  any
	}
	if err := json.NewDecoder(conn).Decode(&answer); err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	if answer.Error != nil {
		return "", fmt.Errorf("%s: %v", command, answer.Error)
	}
	return answer.Result, nil
}
