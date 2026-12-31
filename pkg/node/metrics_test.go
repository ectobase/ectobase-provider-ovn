// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

// What the metrics say of a host with a VM that has the most, one that cannot grow and one that has nothing.
func TestMetrics(t *testing.T) {
	h, now := growHost(t, 6), time.Now()
	h.cfg.NAT.MaxPorts = 128
	h.restart()
	is := func(lines ...string) {
		t.Helper()
		var want []string
		for _, l := range lines {
			name, _, _ := strings.Cut(l, "{")
			if d := map[string]string{
				"ports":              "Ports of the host's addresses for the way out of VMs: used by an interface, waiting after that, or free.",
				"interfaces":         "Interfaces that have ports for the way out.",
				"interfaces_at_most": "Interfaces that have as many ports as one can get.",
				"interfaces_without": "Interfaces whose VPC has a way out, and that have none, or not for all that they want, by the reason that the HostState names.",
			}[name]; d != "" && !strings.Contains(strings.Join(want, "\n"), " ectobase_ovn_way_out_"+name+" ") {
				want = append(want, "# HELP ectobase_ovn_way_out_"+name+" "+d, "# TYPE ectobase_ovn_way_out_"+name+" gauge")
			}
			want = append(want, "ectobase_ovn_way_out_"+l)
		}
		if err := testutil.CollectAndCompare(h.Node, strings.NewReader(strings.Join(want, "\n")+"\n"),
			"ectobase_ovn_way_out_ports", "ectobase_ovn_way_out_interfaces", "ectobase_ovn_way_out_interfaces_at_most"); err != nil {
			t.Error(err)
		}
	}
	without := func(reason string) float64 {
		return testutil.ToFloat64(only{h.Node, reason})
	}
	is() // it has not looked yet
	for _, id := range []string{"1", "2", "3"} {
		h.starts(id, "v")
	}
	h.has("1", "2", "3")
	is(`interfaces{family="IPv4"} 3`, `interfaces_at_most{family="IPv4"} 0`, `ports{family="IPv4",state="free"} 192`, `ports{family="IPv4",state="used"} 192`, `ports{family="IPv4",state="waiting"} 0`)
	h.opens("1", 1, 64)
	h.opens("2", 1, 64)
	h.look(false, now)
	delete(h.vms, "3")
	h.pass()
	h.starts("4", "v")
	h.starts("5", "w")
	h.pass()
	is(`interfaces{family="IPv4"} 3`, `interfaces_at_most{family="IPv4"} 2`, `ports{family="IPv4",state="free"} 0`, `ports{family="IPv4",state="used"} 320`, `ports{family="IPv4",state="waiting"} 64`)
	h.opens("4", 1, 40)
	h.opens("1", 1, 60)
	h.look(true, now)
	for reason, want := range map[string]float64{"NoBlock": 1, "NoMoreBlocks": 1, "NoPort": 1, "HostAddress": 0, "NotOffered": 0} {
		if got := without(reason); got != want {
			t.Errorf("%v interfaces lack it for %s, not %v", got, reason, want)
		}
	}
	if problems, err := testutil.CollectAndLint(h.Node); err != nil || len(problems) > 0 {
		t.Errorf("%v, %v", problems, err)
	}
}

// only is a collector with the one IPv4 metric of another one that has a label.
type only struct {
	prometheus.Collector
	label string
}

func (o only) Collect(c chan<- prometheus.Metric) {
	all := make(chan prometheus.Metric, 100)
	o.Collector.Collect(all)
	close(all)
	for m := range all {
		var d dto.Metric
		if err := m.Write(&d); err != nil {
			continue
		}
		labels := map[string]string{}
		for _, l := range d.Label {
			labels[l.GetName()] = l.GetValue()
		}
		if labels["family"] == "IPv4" && labels["reason"] == o.label {
			c <- m
		}
	}
}
