// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"testing"
	"time"
)

// refuseFlows makes the Open vSwitch of a host refuse what ovn-controller installs, after it had to connect
// again. Open vSwitch goes on with the flows that it has, until accept.
func refuseFlows(t *testing.T, host string) (accept func()) {
	vsctl := func(args ...string) { run(t, append([]string{"lab", "on", host, "ovs-vsctl"}, args...)...) }
	// A table that takes one flow. Those that it has stay.
	vsctl("--", "--id=@full", "create", "Flow_Table", "flow_limit=1", "overflow_policy=refuse",
		"--", "set", "bridge", "br-int", "flow_tables:8=@full")
	accept = func() { output("lab", "on", host, "ovs-vsctl", "clear", "bridge", "br-int", "flow_tables") }
	t.Cleanup(accept)
	// ovn-controller speaks only OpenFlow 1.5. Without it, Open vSwitch ends the connection.
	vsctl("set", "bridge", "br-int", "protocols=OpenFlow13")
	vsctl("clear", "bridge", "br-int", "protocols")
	return accept
}

// ovn-controller loses its connection to Open vSwitch, connects again, and Open vSwitch refuses the flows,
// again and again. It goes on with those that it had. OVN says then that all is in effect. Settled must not.
func TestSettledWithoutFlows(t *testing.T) {
	w := newWorld(t)
	x, y := w.boot("a", "one", "a1", 11, "h1"), w.boot("a", "one", "a2", 12, "h2")
	x.place()
	y.place()
	w.apply()
	flow := x.sendTo(y)
	flow.starts(t)

	accept := refuseFlows(t, "h1")

	// The provider takes a2 away, and h2 did not hear of it.
	delete(w.vpcs["a"].Endpoints, "a2")
	if _, err := w.locals["h1"].Apply(w.ctx(), w.state("h1")); err != nil {
		t.Fatal(err)
	}
	// Until after a try to connect: the longest pause between two is 8 seconds.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	err, said := w.locals["h1"].Settled(ctx), time.Now()
	time.Sleep(300 * time.Millisecond)
	switch n := flow.after(said); {
	case n == 0:
		t.Fatal("the old flows are gone, so this tests nothing")
	case err == nil:
		t.Errorf("Settled says that all is in effect, and %d packets came to the old place since", n)
	default:
		t.Logf("Settled: %v", err)
	}

	accept()
	if err := w.locals["h1"].Settled(w.ctx()); err != nil {
		t.Fatalf("Open vSwitch takes the flows again: %v", err)
	}
	said = time.Now()
	time.Sleep(300 * time.Millisecond)
	if n := flow.after(said); n > 0 {
		t.Errorf("%d packets came to the old place after Settled", n)
	}
}
