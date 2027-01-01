// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// pieceOf is an open one of 64 ports.
func pieceOf(first int32, giving int64, endpoint string) v1alpha1.HostPiece {
	return v1alpha1.HostPiece{Address: "198.51.100.1", First: first, Ports: 64, Giving: giving, Endpoint: types.UID(endpoint), State: v1alpha1.PieceOpen}
}

func is(x v1alpha1.HostPiece, state v1alpha1.PieceState) v1alpha1.HostPiece {
	x.State = state
	return x
}

func closedOf(all ...v1alpha1.HostPiece) (out []v1alpha1.ClosedPiece) {
	for _, x := range all {
		out = append(out, v1alpha1.ClosedPiece{Address: x.Address, First: x.First, Giving: x.Giving})
	}
	return out
}

// What a host does with each piece, by what it has and what the provider says.
func TestFollowPorts(t *testing.T) {
	x := pieceOf(1024, 7, "i")
	had := func(all ...piece) *ports { return &ports{Open: all} }
	of := func(x v1alpha1.HostPiece) piece { return piece{HostPiece: x, Attachment: "one"} }
	larger, others, again := x, x, x
	larger.First, larger.Ports = 1024, 128
	others.Endpoint = "j"
	again.Giving = 8
	all := x
	all.First, all.Ports = 0, dataplane.AllPorts
	rests := is(all, v1alpha1.PieceResting)
	here := map[types.UID]string{"i": "one"}
	for what, c := range map[string]struct {
		has      *ports
		here     map[types.UID]string
		restored bool
		says     []v1alpha1.HostPiece
		open     []piece
		closed   []v1alpha1.HostPiece
	}{
		"a new one":                                   {has: had(), here: here, says: []v1alpha1.HostPiece{x}, open: []piece{of(x)}},
		"one that it has":                             {has: had(of(x)), here: here, says: []v1alpha1.HostPiece{x}, open: []piece{of(x)}},
		"one that rests now":                          {has: had(of(x)), here: here, says: []v1alpha1.HostPiece{is(x, v1alpha1.PieceResting)}, open: []piece{of(is(x, v1alpha1.PieceResting))}},
		"one that is open again":                      {has: had(of(is(x, v1alpha1.PieceResting))), here: here, says: []v1alpha1.HostPiece{x}, open: []piece{of(x)}},
		"one that has to close":                       {has: had(of(x)), here: here, says: []v1alpha1.HostPiece{is(x, v1alpha1.PieceClosing)}, closed: []v1alpha1.HostPiece{x}},
		"one that has to close, and was never open":   {has: had(), here: here, says: []v1alpha1.HostPiece{is(x, v1alpha1.PieceClosing)}, closed: []v1alpha1.HostPiece{x}},
		"a new one that rests":                        {has: had(), here: here, says: []v1alpha1.HostPiece{is(x, v1alpha1.PieceResting)}},
		"a whole one that rests":                      {has: had(), here: here, says: []v1alpha1.HostPiece{rests}, open: []piece{of(rests)}},
		"a whole one that does not rest any more":     {has: had(of(rests)), here: here, says: []v1alpha1.HostPiece{all}, open: []piece{of(all)}},
		"a whole one that goes":                       {has: had(of(rests)), here: here},
		"restored: a whole one that rests":            {has: had(), here: here, restored: true, says: []v1alpha1.HostPiece{rests}},
		"one that is not named any more":              {has: had(of(x)), here: here},
		"the same ports with another giving":          {has: had(of(x)), here: here, says: []v1alpha1.HostPiece{again}, open: []piece{of(again)}},
		"the same ports, and more":                    {has: had(of(x)), here: here, says: []v1alpha1.HostPiece{larger}, closed: []v1alpha1.HostPiece{larger}},
		"the same ports for another one":              {has: had(of(x)), here: map[types.UID]string{"i": "one", "j": "two"}, says: []v1alpha1.HostPiece{others}, closed: []v1alpha1.HostPiece{others}},
		"its interface does not run here":             {has: had(), says: []v1alpha1.HostPiece{x}},
		"its interface does not run here any more":    {has: had(of(x)), says: []v1alpha1.HostPiece{x}, closed: []v1alpha1.HostPiece{x}},
		"its interface started again":                 {has: had(of(x)), here: map[types.UID]string{"i": "two"}, says: []v1alpha1.HostPiece{x}, closed: []v1alpha1.HostPiece{x}},
		"one that it closed":                          {has: &ports{Closed: closedOf(x)}, here: here, says: []v1alpha1.HostPiece{x}, closed: []v1alpha1.HostPiece{x}},
		"one that it closed, which is gone":           {has: &ports{Closed: closedOf(x)}, here: here},
		"the host started again":                      {here: here, says: []v1alpha1.HostPiece{x}, closed: []v1alpha1.HostPiece{x}},
		"the host started again, and nobody has any":  {here: here},
		"restored: one that it has":                   {has: had(of(x)), here: here, restored: true, says: []v1alpha1.HostPiece{x}, open: []piece{of(x)}},
		"restored: one that is new":                   {has: had(), here: here, restored: true, says: []v1alpha1.HostPiece{x}},
		"restored: one that is not named any more":    {has: had(of(x)), here: here, restored: true},
		"restored: one of before, for somebody else":  {has: had(of(x)), here: here, restored: true, says: []v1alpha1.HostPiece{again}},
		"restored: one that has to close":             {has: had(of(x)), here: here, restored: true, says: []v1alpha1.HostPiece{is(x, v1alpha1.PieceClosing)}, closed: []v1alpha1.HostPiece{x}},
		"restored: one that is of before its restart": {here: here, restored: true, says: []v1alpha1.HostPiece{x}, closed: []v1alpha1.HostPiece{x}},
	} {
		here := func(x v1alpha1.HostPiece) (string, bool) { return c.here[x.Endpoint], false }
		got := c.has.follow(&v1alpha1.HostPortsSpec{Restored: c.restored, Pieces: c.says}, here)
		if want := (&ports{Open: c.open, Closed: closedOf(c.closed...)}); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, not %+v", what, got, want)
		}
		// Said once more, it changes nothing.
		if more := got.follow(&v1alpha1.HostPortsSpec{Restored: c.restored, Pieces: c.says}, here); !reflect.DeepEqual(got, more) {
			t.Errorf("%s: the second time it is %+v, not %+v", what, more, got)
		}
		// What is open before and after never closes in between.
		if c.has != nil {
			for _, p := range c.has.both(got) {
				if !slices.ContainsFunc(got.Open, func(x piece) bool { return same(x.HostPiece, p.HostPiece) }) {
					t.Errorf("%s: %+v goes on, and closes", what, p)
				}
			}
		}
	}
}

// dedicatedHost is one without shared NAT, and with a VM in a VPC that has dedicated NAT.
func dedicatedHost(t *testing.T) *waysHost {
	h := newWaysHost(t)
	h.cfg.NAT.Interface, h.out = "", nil
	h.restart()
	h.dedicated = map[types.UID]bool{"v": true}
	h.hosts = map[string]v1alpha1.TunnelHostSpec{"c.h": {Number: 2}, "edge": {Forwarder: "edge", ForwarderNumber: 300}}
	h.gives() // the host is known to the provider before it has a VM
	h.pass()
	h.starts("1", "v")
	return h
}

func (h *waysHost) gives(all ...v1alpha1.HostPiece) { h.says = &v1alpha1.HostPortsSpec{Pieces: all} }

// translated checks which pieces are, and which of them rest.
func (h *waysHost) translated(what string, all ...v1alpha1.HostPiece) {
	h.t.Helper()
	h.pass()
	h.translatedNow(what, all...)
}

func (h *waysHost) translatedNow(what string, all ...v1alpha1.HostPiece) {
	h.t.Helper()
	var has, want []string
	for _, m := range h.rules {
		has = append(has, fmt.Sprint(m.Block, m.Rests))
	}
	for _, x := range all {
		l, _ := piece{HostPiece: x}.lease()
		want = append(want, fmt.Sprint(l.Block, l.Rests))
	}
	slices.Sort(has)
	slices.Sort(want)
	if !slices.Equal(has, want) {
		h.t.Errorf("%s: %v are translated, not %v", what, has, want)
	}
}

// closes checks what the host says is closed.
func (h *waysHost) closes(what string, all ...v1alpha1.HostPiece) {
	h.t.Helper()
	if got, want := h.rec.Ports.Closed, closedOf(all...); !slices.Equal(got, want) {
		h.t.Errorf("%s: it says that %+v are closed, not %+v", what, got, want)
	}
	saved, err := loadRecord(h.cfg.StateDir, h.boot)
	must(h.t, err)
	if !slices.Equal(saved.Ports.Closed, closedOf(all...)) {
		h.t.Errorf("%s: on the disk is %+v", what, saved.Ports.Closed)
	}
}

// The life of a piece: given, resting, closed, and given to somebody else. The VPC has its port while there is one.
func TestPieceLives(t *testing.T) {
	h := dedicatedHost(t)
	x, y := pieceOf(1024, 1, "i-1"), pieceOf(2048, 2, "i-1")
	h.translated("nothing is given")
	h.gives(x)
	if says, want := h.pass(); len(says.Without) != 0 || want.VPCs["v"].WayOut == 0 {
		t.Errorf("with a piece the host says %+v, and the port of its VPC is %d", says, want.VPCs["v"].WayOut)
	}
	h.translatedNow("one is given", x)
	if got := h.wants; len(got.Dedicated) != 1 || got.Public.Device != "pub0" || len(got.Public.Forwarders) != 1 {
		t.Errorf("the translator hears %+v", got)
	}
	h.gives(x, y)
	h.translated("another one", x, y)
	h.kernel.connect(h.from("1"), 1)
	h.gives(is(x, v1alpha1.PieceResting), y)
	h.translated("one rests", is(x, v1alpha1.PieceResting), y)
	if len(h.open) != 1 {
		t.Error("its connection ends with the rest")
	}
	h.kernel.closes = true
	h.gives(is(x, v1alpha1.PieceClosing), y)
	h.translated("one has to close", y)
	h.kernel.closes = false
	h.closes("one has to close", x)
	if len(h.open) != 0 {
		t.Error("its connection goes on")
	}
	h.gives(x, y)
	h.translated("it is never open again", y)
	h.gives(y)
	h.translated("it is gone", y)
	h.closes("it is gone")
	again := x
	again.Giving = 9
	h.gives(again, y)
	h.translated("the same ports again", again, y)
	// The VM ends, and the host says so without being asked.
	delete(h.vms, "1")
	h.translated("the VM is gone")
	h.closes("the VM is gone", again, y)
	// The same interface again gets others.
	h.starts("1#2", "v")
	third := pieceOf(4096, 10, "i-1")
	h.gives(again, y, third)
	h.translated("it is here again", third)
	h.closes("it is here again", again, y)
}

// OVN needs about a second for each pass. A VM that is there already does not wait for that.
func TestPieceDoesNotWaitForOVN(t *testing.T) {
	h := dedicatedHost(t)
	x, y := pieceOf(1024, 1, "i-1"), pieceOf(2048, 2, "i-1")
	h.gives(x)
	h.pass()
	h.gives(x, y)
	h.between = func() { h.translatedNow("before OVN is asked", x, y) }
	h.translated("after that", x, y)
	// A port of OVN that is not there yet is nothing new: the end of the pass has to do it.
	h.gives(x, y, pieceOf(4096, 3, "i-1"))
	h.stays = nat.ErrNoPort
	h.between = func() { h.stays = nil }
	h.translated("once the port is there", x, y, pieceOf(4096, 3, "i-1"))
	// Without the rest of the host, the pass begins again.
	h.gives(x)
	h.fails = errors.New("no kernel")
	h.between = nil
	if h.pass(); !h.unsure {
		t.Error("nobody tries again")
	}
}

// The agent starts again, and nothing changes. The host starts again, and all is closed.
func TestPiecesAfterARestart(t *testing.T) {
	h := dedicatedHost(t)
	x := pieceOf(1024, 1, "i-1")
	h.gives(x)
	h.pass()
	h.kernel.connect(h.from("1"), 1)
	h.restart()
	h.translated("the agent starts again", x)
	if all := h.rec.NAT.Leases; len(all) > 0 {
		t.Errorf("its pieces are on record as blocks of the host too: %v", all)
	}
	h.says = nil
	h.restart()
	h.translated("the agent starts again, and the provider has no HostPorts", x)
	if len(h.open) != 1 {
		t.Error("its connection ended")
	}
	h.boot, h.rules, h.open, h.before = "two", nil, nil, false
	h.vms = map[string]vmOfWays{}
	h.gives(x)
	h.restart()
	h.starts("1", "v")
	h.translated("the host starts again")
	h.closes("the host starts again", x)
}

// Without shared NAT, nobody checks its flags.
func TestPiecesWithoutSharedNAT(t *testing.T) {
	h := dedicatedHost(t)
	h.cfg.NAT = nat.Config{Wait: time.Hour, Idle: time.Hour}
	h.restart()
	x := pieceOf(1024, 1, "i-1")
	h.gives(x)
	h.translated("shared NAT is off", x)
	h.look(true, time.Now())
	if says := h.wayOut; says == nil || says.Message != "" || len(says.Without) > 0 {
		t.Errorf("the host says %+v", says)
	}
}

// While the host has something that the provider took, it does not say that it did what the provider says. Nor while there is no word of it.
func TestPiecesThatDoNotClose(t *testing.T) {
	h := dedicatedHost(t)
	x := pieceOf(1024, 1, "i-1")
	h.gives(x)
	did := func() bool {
		t.Helper()
		want := ovnlocal.State{VPCs: map[types.UID]ovnlocal.VPC{"v": {VPCStateSpec: v1alpha1.VPCStateSpec{NAT: v1alpha1.NATDedicated}, Endpoints: map[string]v1alpha1.EndpointSpec{
			"i-1": {VPC: "v", Addresses: []string{"10.0.0.1"}, Place: &v1alpha1.Place{Host: "c.h", Attachment: "1"}}}}}, Taps: map[string]string{"1": "tap-1"}}
		w := h.beginWays(t.Context(), &want, h.says)
		h.finishWays(t.Context(), w)
		return w.ports
	}
	if !did() {
		t.Error("it did not do what the provider says")
	}
	h.stays = errors.New("the connections do not end")
	h.gives()
	if did() {
		t.Error("the piece is not closed, and the host did what the provider says")
	}
	if len(h.rec.Ports.Open) != 1 {
		t.Error("it is not open in the record any more")
	}
	h.stays = nil
	h.says = nil
	if did() {
		t.Error("the provider says nothing, and the host did it")
	}
	h.gives()
	if !did() || len(h.rules) != 0 {
		t.Errorf("it is not closed: %v", h.rules)
	}
}

// Who has used half of its ports asks for more, and says how many it has. What it does not need for some time is closed.
func TestPiecesGrow(t *testing.T) {
	h := dedicatedHost(t)
	now := time.Now()
	look := func(all bool) { h.look(all, now) }
	needs := func(what string, has int32) {
		t.Helper()
		var want []v1alpha1.PortsNeed
		if has > 0 {
			want = []v1alpha1.PortsNeed{{Endpoint: "i-1", Family: "IPv4", Has: has}}
		}
		if !slices.Equal(h.asked, want) {
			t.Errorf("%s: it asks %+v, not %+v", what, h.asked, want)
		}
	}
	x, y := pieceOf(1024, 1, "i-1"), pieceOf(2048, 2, "i-1")
	h.gives(x)
	h.pass()
	h.opens("1", 1, 31)
	look(false)
	needs("31 of 64", 0)
	h.opens("1", 1, 1)
	look(false)
	needs("32 of 64", 64)
	if got := h.lacks("1"); got != "" {
		t.Errorf("it asked just now, and lacks %s", got)
	}
	h.pass()
	needs("after another pass", 64)
	look(false)
	needs("nobody answers", 64)
	if got := h.lacks("1"); got != v1alpha1.WayOutNoMoreBlocks {
		t.Errorf("nobody answers, and it lacks %q", got)
	}
	h.gives(x, y)
	h.pass()
	look(false)
	needs("with another one", 0)
	if got := h.lacks("1"); got != "" {
		t.Errorf("it has enough, and lacks %s", got)
	}

	// Now it needs nothing. One rests, and then it is closed.
	h.ends("1", 32)
	look(true)
	now = now.Add(h.cfg.NAT.Idle)
	look(true)
	look(true)
	h.translatedNow("one was not needed", x)
	h.closes("one was not needed", y)
	h.pass()
	h.translatedNow("the provider did not hear it yet", x)
	now = now.Add(2 * h.cfg.NAT.Idle)
	look(true)
	look(true)
	h.translatedNow("the last one stays", x)
}

// A piece that is about to be closed, as nobody needed it, is used again if somebody does. What is asked for then counts it.
func TestIdlePieceIsNeededAgain(t *testing.T) {
	h := dedicatedHost(t)
	now := time.Now()
	x, y := pieceOf(1024, 1, "i-1"), pieceOf(2048, 2, "i-1")
	h.gives(x, y)
	h.pass()
	h.opens("1", 1, 2) // the second one is not empty then, whichever that is
	h.look(true, now)
	h.look(true, now.Add(h.cfg.NAT.Idle))
	rests := slices.IndexFunc(h.rules, func(m nat.Mapping) bool { return m.Rests })
	if rests < 0 {
		t.Fatal("none rests")
	}
	h.opens("1", 1, 62)
	h.look(false, now.Add(h.cfg.NAT.Idle))
	if slices.ContainsFunc(h.rules, func(m nat.Mapping) bool { return m.Rests }) {
		t.Errorf("one still rests: %+v", h.rules)
	}
	if want := []v1alpha1.PortsNeed{{Endpoint: "i-1", Family: "IPv4", Has: 128}}; len(h.asked) > 0 && !slices.Equal(h.asked, want) {
		t.Errorf("it asks %+v", h.asked)
	}
}

// Why an interface does not get out.
func TestLacksPieces(t *testing.T) {
	h := dedicatedHost(t)
	x := pieceOf(1024, 1, "i-1")
	check := func(what string, want v1alpha1.WayOutReason) {
		t.Helper()
		h.pass()
		if got := h.lacks("1"); got != want {
			t.Errorf("%s: it lacks %q, not %q", what, got, want)
		}
	}
	check("no piece", v1alpha1.WayOutNoBlock)
	h.gives(x)
	check("a piece", "")
	h.gives(is(x, v1alpha1.PieceResting))
	check("one that rests", v1alpha1.WayOutNoBlock)
	h.gives(x)
	h.own = []netip.Addr{netip.MustParseAddr("10.0.0.1")}
	check("an address of the host", v1alpha1.WayOutHostAddress)
	if len(h.rules) != 0 || len(h.rec.Ports.Open) != 1 {
		t.Errorf("with an address of the host: %v is translated, and it has %v", h.rules, h.rec.Ports.Open)
	}
	h.own = nil
	check("its own address again", "")
	edge := h.hosts["edge"]
	edge.DroppedFor = []string{"x"}
	h.hosts["edge"] = edge
	check("the only forwarder is cut off", v1alpha1.WayOutNoForwarder)
	delete(h.hosts, "edge")
	check("no forwarder", v1alpha1.WayOutNoForwarder)
	if len(h.wants.Public.Forwarders) != 0 {
		t.Errorf("without a forwarder it sends to %v", h.wants.Public.Forwarders)
	}
}

// Both kinds on one host do not touch each other, and the last dedicated VPC takes all that was for it along.
func TestBothKinds(t *testing.T) {
	h := newWaysHost(t)
	h.dedicated = map[types.UID]bool{"d": true}
	h.hosts = map[string]v1alpha1.TunnelHostSpec{"c.h": {Number: 2}, "edge": {Forwarder: "edge", ForwarderNumber: 300}}
	h.gives()
	h.starts("2", "s")
	h.has("2")
	h.kernel.connect(h.from("2"), 1)
	h.starts("1", "d")
	h.gives(pieceOf(1024, 1, "i-1"))
	h.pass()
	if len(h.rules) != 2 || len(h.wants.VPCs) != 2 || len(h.wants.Dedicated) != 1 {
		t.Errorf("of both kinds the translator hears %+v", h.wants)
	}
	delete(h.vms, "1")
	h.has("2")
	if len(h.open) != 1 || len(h.wants.Dedicated) != 0 {
		t.Errorf("the other kind left, and the connections are %v, and the translator hears %+v", h.open, h.wants)
	}

	only := dedicatedHost(t)
	only.gives(pieceOf(1024, 1, "i-1"))
	only.translated("one", only.says.Pieces...)
	delete(only.vms, "1")
	only.gives()
	only.pass()
	only.pass()
	if only.before || only.rec.NAT != nil {
		t.Errorf("the last dedicated VPC left, and the table is there: %v, and %+v is on record", only.before, only.rec.NAT)
	}
	only.starts("1", "v")
	again := pieceOf(1024, 2, "i-1")
	only.gives(again)
	only.translated("another one later", again)
}

// A VPC goes over from the address of the host to public ones, and back, while its VM has connections. Each of these goes on by what it has, and what is new goes the new way.
func TestTurned(t *testing.T) {
	h := newWaysHost(t)
	h.gateways()
	h.starts("1", "v")
	h.has("1")
	host, x := h.rules[0].Block, pieceOf(1024, 1, "i-1")
	l, _ := piece{HostPiece: x}.lease()
	is := func(what string, open nat.Block, rests ...nat.Block) {
		t.Helper()
		if len(h.rules) != 1+len(rests) {
			t.Errorf("%s: %+v are translated", what, h.rules)
		}
		for _, m := range h.rules {
			if m.Public != (m.Block == l.Block) || m.Rests != (m.Block != open) || m.Rests && !slices.Contains(rests, m.Block) {
				t.Errorf("%s: %+v is translated", what, m)
			}
		}
		if only := open == l.Block && len(rests) == 0; only != (len(h.wants.Dedicated) > 0) {
			t.Errorf("%s: of VPCs that never leave by the host the translator hears %v", what, h.wants.Dedicated)
		}
		if h.kernel.connect(h.from("1"), 9); h.open[len(h.open)-1].by != open {
			t.Errorf("%s: a new connection goes by %s", what, h.open[len(h.open)-1].by)
		}
		h.open = h.open[:len(h.open)-1]
	}
	turn := func(public bool, all ...v1alpha1.HostPiece) (v1alpha1.WayOutStatus, ovnlocal.State) {
		h.dedicated = map[types.UID]bool{"v": public}
		h.gives(all...)
		h.pass()
		h.look(true, time.Now())
		return h.pass()
	}
	lacks := func(what string, says v1alpha1.WayOutStatus, want ...v1alpha1.WayOutReason) {
		t.Helper()
		var got []v1alpha1.WayOutReason
		for _, w := range says.Without {
			got = append(got, w.Reason)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: the host says that it lacks a way out: %v", what, got)
		}
	}

	h.opens("1", 7, 1)
	says, _ := turn(true)
	is("it has no piece yet, and goes on", host)
	lacks("it has no piece yet, and goes on", says)
	turn(true, x)
	is("it has a piece", l.Block, host)
	h.restart()
	turn(true, x)
	is("the agent started again", l.Block, host)
	h.opens("1", 8, 1)
	hosts := h.hosts
	h.hosts = map[string]v1alpha1.TunnelHostSpec{"c.h": {Number: 2}}
	says, _ = turn(true, x)
	is("nothing new goes by the host if all forwarders are gone", l.Block, host)
	lacks("all forwarders are gone", says, v1alpha1.WayOutNoForwarder)
	h.hosts = hosts

	_, want := turn(false, resting(x))
	is("it leaves by the host again", host, l.Block)
	if want.Public.Host.Number == 0 {
		t.Error("its last connections by the forwarders have no way")
	}
	turn(true, x)
	is("and by the piece again", l.Block, host)
	h.open = slices.DeleteFunc(h.open, func(c conn) bool { return c.by == host })
	turn(true, x)
	is("the last connection by the host is over", l.Block)
	turn(false, x) // the provider did not say yet that it rests
	is("it has a block of the host at once", h.rules[0].Block, l.Block)
	h.open = nil
	says, want = turn(false, resting(x))
	h.closes("the last connection by the piece is over", x)
	if len(h.rules) != 1 || h.rules[0].Public || want.Public.Host.Number != 0 {
		t.Errorf("%+v are translated, and the port to the forwarders is %+v", h.rules, want.Public.Host)
	}
	lacks("it is as before", says)
	turn(false, resting(x), pieceOf(2048, 2, "i-1"))
	if len(h.rules) != 1 {
		t.Errorf("who leaves by the host gets a piece: %+v", h.rules)
	}
	h.closes("one that it never had", x)

	// A VM that starts gets nothing of the host any more, whatever the provider has.
	delete(h.vms, "1")
	h.starts("1#2", "v")
	says, _ = turn(true)
	if len(h.rules) != 0 {
		t.Errorf("without a piece a new VM has %+v", h.rules)
	}
	lacks("a new one without a piece", says, v1alpha1.WayOutNoBlock)
}

func resting(x v1alpha1.HostPiece) v1alpha1.HostPiece { return is(x, v1alpha1.PieceResting) }

// What the metrics and the HostState say of the forwarders.
func TestForwarderMetrics(t *testing.T) {
	h := dedicatedHost(t)
	answer := []int32{300, 301}
	h.cfg.Look = func(context.Context, []int32, time.Duration) ([]int32, error) { return answer, nil }
	h.restart()
	is := func(what string, lines ...string) {
		t.Helper()
		h.pass()
		h.growWays(t.Context(), false, time.Now())
		for _, l := range []string{`forwarder_answers{forwarder="edge"} 1`, `forwarder_answers{forwarder="edge"} 0`, `forwarder_answers{forwarder="other"} 1`, `hash_policy_missing 1`, `hash_policy_missing 0`} {
			if said := strings.Contains(metricsOf(t, h.Node), "\nectobase_ovn_way_out_"+l+"\n"); said != slices.Contains(lines, l) {
				t.Errorf("%s: the metrics say %q: %v", what, l, said)
			}
		}
		if said := strings.Contains(h.wayOut.Message, "fib_multipath_hash_policy"); said != slices.Contains(lines, "hash_policy_missing 1") {
			t.Errorf("%s: the host says %q", what, h.wayOut.Message)
		}
	}
	h.byOne = true
	is("only one", `forwarder_answers{forwarder="edge"} 1`, `hash_policy_missing 0`)
	h.hosts["other"] = v1alpha1.TunnelHostSpec{Forwarder: "other", ForwarderNumber: 301}
	h.restart()
	is("two", `forwarder_answers{forwarder="edge"} 1`, `forwarder_answers{forwarder="other"} 1`, `hash_policy_missing 1`)
	h.byOne, answer = false, answer[1:]
	for range DefaultProbes.Failures {
		h.turnTo(t.Context(), answer)
	}
	is("one does not answer", `forwarder_answers{forwarder="edge"} 0`, `forwarder_answers{forwarder="other"} 1`, `hash_policy_missing 0`)
	clear(h.hosts)
	h.hosts["c.h"] = v1alpha1.TunnelHostSpec{Number: 2}
	is("none is there")
}

// metricsOf is all of them, each in a line.
func metricsOf(t *testing.T, c prometheus.Collector) string {
	t.Helper()
	r, s := prometheus.NewPedanticRegistry(), "\n"
	must(t, r.Register(c))
	all, err := r.Gather()
	must(t, err)
	for _, f := range all {
		for _, m := range f.Metric {
			s += f.GetName()
			for _, l := range m.Label {
				s += fmt.Sprintf("{%s=%q}", l.GetName(), l.GetValue())
			}
			s += fmt.Sprintf(" %v\n", m.GetGauge().GetValue())
		}
	}
	return s
}

// Who gets what leaves: each that answers, and all if none does.
func TestForwardersAnswer(t *testing.T) {
	n := &Node{cfg: Config{Probes: DefaultProbes}}
	all := []int32{300, 301, 302}
	to := func(what string, want ...int32) {
		t.Helper()
		var addresses []netip.Addr
		for _, f := range n.ways(all) {
			addresses = append(addresses, f.Address)
		}
		var right []netip.Addr
		for _, f := range want {
			right = append(right, dataplane.PublicAddress(f))
		}
		if !slices.Equal(addresses, right) {
			t.Errorf("%s: it sends to %v, not to %v", what, addresses, right)
		}
	}
	look := func(times int, answer ...int32) {
		for range times {
			n.hear(all, answer)
		}
	}
	to("nobody looked", all...)
	look(1, 300, 301)
	to("the first look counts at once", 300, 301)
	look(DefaultProbes.Failures-1, 300)
	to("one is missing twice", 300, 301)
	look(1, 300)
	to("one is missing three times", 300)
	look(DefaultProbes.Successes-1, all...)
	to("nine answers", 300)
	look(1, all...)
	to("ten answers", all...)
	look(DefaultProbes.Failures)
	to("nobody answers", all...)
	all = []int32{300, 302, 303}
	look(DefaultProbes.Successes, 300, 303)
	to("one is new, and one is gone", 300, 303)
}
