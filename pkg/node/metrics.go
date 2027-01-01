// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// wayCounts is what there is of the way out in one family.
type wayCounts struct {
	family           string
	ports            nat.Ports
	interfaces, full int // those that have ports, and of these the ones with the most
}

// wayForwarders are the forwarders that VPCs with dedicated NAT leave by.
type wayForwarders struct {
	answers map[string]bool // by its name
	byOne   bool            // all from one address to another goes by the same one, and there are more
}

// The metrics of a host, most of them of the way out. None has a label for a VM: their number would grow with each one that ever ran here. Which ones they are
// is in the HostState.
var (
	wayPorts      = prometheus.NewDesc("ectobase_ovn_way_out_ports", "Ports of the host's addresses for the way out of VMs: used by an interface, waiting after that, or free.", []string{"family", "state"}, nil)
	wayInterfaces = prometheus.NewDesc("ectobase_ovn_way_out_interfaces", "Interfaces that have ports for the way out.", []string{"family"}, nil)
	wayFull       = prometheus.NewDesc("ectobase_ovn_way_out_interfaces_at_most", "Interfaces that have as many ports as one can get.", []string{"family"}, nil)
	wayWithout    = prometheus.NewDesc("ectobase_ovn_way_out_interfaces_without", "Interfaces whose VPC has a way out, and that have none, or not for all that they want, by the reason that the HostState names.", []string{"family", "reason"}, nil)
	wayAnswers    = prometheus.NewDesc("ectobase_ovn_way_out_forwarder_answers", "1 for a forwarder that answers this host, 0 for one that does not and gets nothing more, unless none does.", []string{"forwarder"}, nil)
	wayByOne      = prometheus.NewDesc("ectobase_ovn_way_out_hash_policy_missing", "1 if all connections from one address to another go by the same forwarder, and there are more: net.ipv4.fib_multipath_hash_policy and that of IPv6 have to be 1.", nil, nil)
	connections   = prometheus.NewDesc("ectobase_ovn_host_connections", "Places that are taken in the host's table of connections (nf_conntrack_count), which all of its VMs share.", nil, nil)
	connectionsAt = prometheus.NewDesc("ectobase_ovn_host_connections_max", "How many places that table has (nf_conntrack_max).", nil, nil)

	wayReasons = []v1alpha1.WayOutReason{v1alpha1.WayOutNoBlock, v1alpha1.WayOutNoMoreBlocks, v1alpha1.WayOutNoPort, v1alpha1.WayOutHostAddress, v1alpha1.WayOutNotOffered, v1alpha1.WayOutNoForwarder}
)

// Describe is for prometheus.Collector.
func (n *Node) Describe(c chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{wayPorts, wayInterfaces, wayFull, wayWithout, wayAnswers, wayByOne, connections, connectionsAt} {
		c <- d
	}
}

// Collect is for prometheus.Collector. It says nothing of a way out that is switched off, but always how full the table of connections is.
func (n *Node) Collect(c chan<- prometheus.Metric) {
	n.mu.Lock()
	says, counts, by := n.wayOut, n.counts, n.by
	n.mu.Unlock()
	is := func(d *prometheus.Desc, v int, labels ...string) {
		c <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v), labels...)
	}
	if n.cfg.Connections != nil {
		if taken, all, err := n.cfg.Connections(); err == nil { // without the module there is no table, and nothing to say
			is(connections, taken)
			is(connectionsAt, all)
		}
	}
	for _, f := range counts {
		is(wayPorts, f.ports.Used, f.family, "used")
		is(wayPorts, f.ports.Waiting, f.family, "waiting")
		is(wayPorts, f.ports.Free, f.family, "free")
		is(wayInterfaces, f.interfaces, f.family)
		is(wayFull, f.full, f.family)
	}
	if by != nil {
		of := map[bool]int{true: 1}
		for name, answers := range by.answers {
			is(wayAnswers, of[answers], name)
		}
		is(wayByOne, of[by.byOne])
	}
	if says == nil {
		return
	}
	for _, v4 := range []bool{true, false} {
		without := map[v1alpha1.WayOutReason]int{}
		for _, w := range says.Without {
			if w.Family == nat.Family(v4) {
				without[w.Reason]++
			}
		}
		for _, r := range wayReasons { // also if there is none, so that an alert ends
			is(wayWithout, without[r], nat.Family(v4), string(r))
		}
	}
}
