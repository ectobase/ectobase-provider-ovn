// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"net/netip"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// wholeOf is an open whole address.
func wholeOf(address string, giving int64, endpoint string) v1alpha1.HostPiece {
	return v1alpha1.HostPiece{Address: address, Ports: dataplane.AllPorts, Giving: giving, Endpoint: types.UID(endpoint), State: v1alpha1.PieceOpen}
}

// gateways has the host know of a forwarder.
func (h *waysHost) gateways() {
	h.hosts = map[string]v1alpha1.TunnelHostSpec{"c.h": {Number: 2}, "edge": {Forwarder: "edge", ForwarderNumber: 300}}
	h.gives()
	h.pass() // else the host started again, and what it had is closed
}

// gets checks whether new connections from outside get in by an address.
func (h *waysHost) gets(what, address string, want bool) {
	h.t.Helper()
	got := false
	for _, m := range h.rules {
		got = got || m.In && m.Address.String() == address
	}
	if got != want {
		h.t.Errorf("%s: new connections get in by %s: %v", what, address, got)
	}
}

// A VM in a VPC of each kind gets an address of its own, and loses it again. All connections by another way go on with it, and new ones take it.
func TestOwnAddress(t *testing.T) {
	const a = "198.51.100.9"
	x := wholeOf(a, 1, "i-1")
	t.Run("isolated", func(t *testing.T) {
		h := newWaysHost(t)
		h.gateways()
		h.isolated["v"] = true
		h.starts("1", "v")
		h.starts("2", "v")
		if h.pass(); len(h.rules) > 0 {
			t.Fatalf("an isolated VPC has a way out: %v", h.rules)
		}
		h.gives(x)
		says, want := h.pass()
		h.translatedNow("it is given", x)
		h.gets("it is given", a, true)
		if len(h.wants.Dedicated) != 1 || want.VPCs["v"].WayOut == 0 || want.Public.Host.Number == 0 || len(says.Without) > 0 {
			t.Errorf("the translator hears %+v, the VPC has the port %d, and the host %+v, and says %+v", h.wants, want.VPCs["v"].WayOut, want.Public.Host, says)
		}
		h.gives(is(x, v1alpha1.PieceClosing))
		h.translated("it is taken")
		h.closes("it is taken", x)
		if _, want := h.pass(); want.VPCs["v"].WayOut != 0 {
			t.Error("the isolated VPC still has a port to the host")
		}
	})
	t.Run("shared", func(t *testing.T) {
		h := newWaysHost(t)
		h.gateways()
		h.starts("1", "v")
		h.starts("2", "v")
		h.has("1", "2")
		h.kernel.connect(h.from("1"), 1)
		now := time.Now()
		h.gives(x)
		h.has("1", "2")
		if len(h.open) != 1 || len(h.wants.Dedicated) != 0 || len(h.rules) != 3 {
			t.Errorf("it is given: the connections are %v, and the translator hears %+v", h.open, h.wants)
		}
		h.gets("it is given", a, true)
		h.look(true, now)
		h.look(true, now.Add(h.cfg.NAT.Idle))
		h.look(true, now.Add(h.cfg.NAT.Idle))
		if len(h.rules) != 3 || len(h.asked) > 0 {
			t.Errorf("its block has a connection, and there are %v, and it asks %v", h.rules, h.asked)
		}
		h.ends("1", 1)
		for i := 2; i < 6; i++ {
			h.look(true, now.Add(time.Duration(i)*h.cfg.NAT.Idle))
		}
		if len(h.rules) != 2 {
			t.Errorf("it does not need its block, and there are %v", h.rules)
		}
		h.gives()
		h.pass()
		h.over()
		h.has("1", "2") // by a block again
		h.gets("it is taken", a, false)
	})
	t.Run("the block still rests", func(t *testing.T) {
		h := newWaysHost(t)
		h.gateways()
		h.starts("1", "v")
		h.has("1")
		h.kernel.connect(h.from("1"), 1)
		h.gives(x)
		h.pass()
		now := time.Now()
		h.look(true, now)
		h.look(true, now.Add(h.cfg.NAT.Idle))
		if !h.rules[0].Rests && !h.rules[1].Rests {
			t.Fatalf("no block rests: %v", h.rules)
		}
		h.gives()
		h.pass()
		if len(h.rules) != 1 || h.rules[0].Rests || len(h.open) != 1 {
			t.Errorf("without the address, there are %v, and the connections %v", h.rules, h.open)
		}
	})
	t.Run("dedicated", func(t *testing.T) {
		h := dedicatedHost(t)
		p := pieceOf(1024, 2, "i-1")
		h.gives(p, x)
		h.translated("both are given", p, x)
		h.gets("both are given", a, true)
		if got := h.lacks("1"); got != "" {
			t.Errorf("it lacks %s", got)
		}
		h.gives(x)
		h.translated("only its own", x)
		if got := h.lacks("1"); got != "" {
			t.Errorf("without ports of the NATGateway it lacks %s", got)
		}
	})
}

// With a live move, the address is here before the VM: the connections of the VM go by it, and no new ones get in. On the switch they do.
func TestOwnAddressComes(t *testing.T) {
	const a = "198.51.100.9"
	h := newWaysHost(t)
	h.gateways()
	h.comes = map[string]bool{"1": true}
	h.starts("1", "v")
	x := wholeOf(a, 2, "i-1")
	if h.pass(); len(h.rules) > 0 {
		t.Errorf("it is not here, and it has %v", h.rules)
	}
	rests := is(x, v1alpha1.PieceResting)
	h.gives(rests)
	h.says.Restored = true
	h.translated("it comes, and the address is of a backup")
	h.gives(rests, pieceOf(1024, 3, "i-1"))
	h.translated("it comes", rests)
	h.gets("it comes", a, false)
	h.gives(x)
	h.translated("the address is open before the host knows that the VM is here", x)
	h.gets("the address is open before the host knows that the VM is here", a, false)
	h.closes("the address is open before the host knows that the VM is here")
	h.gives(rests)
	h.pass()
	h.comes = nil
	h.between = func() { h.gets("it is here, and OVN is still at work", a, true) }
	h.pass()
	h.between = nil
	h.gets("it is here, and the address rests", a, true)
	h.gives(x)
	h.pass()
	h.gets("it is here", a, true)
	// The provider says nothing while it comes.
	h.comes = map[string]bool{"1": true}
	h.gives()
	h.pass()
	h.gives(is(wholeOf(a, 3, "i-1"), v1alpha1.PieceResting))
	h.pass()
	h.says = nil
	h.pass()
	h.gets("it comes, and the provider is away", a, false)
	h.comes = nil
	h.pass()
	h.gets("it is here, and the provider is away", a, true)
	h.gives()
	h.pass()
	// The move failed, and the VM stays where it was.
	h.comes = map[string]bool{"1": true}
	h.gives(rests)
	h.pass()
	h.gives()
	h.translated("it does not come")
	// It goes to another host, and the agent closes the address without being asked.
	h = newWaysHost(t)
	h.gateways()
	h.starts("1", "v")
	h.gives(x)
	h.pass()
	h.comes = map[string]bool{"1": true}
	h.pass()
	h.closes("it is not here any more", x)
	h.gets("it is not here any more", a, false)
}

// Of two VMs of one host only one has an address, even if the provider said otherwise. An address that the host never had is not opened after a restore.
func TestOwnAddressOfTwo(t *testing.T) {
	const a = "198.51.100.9"
	h := newWaysHost(t)
	h.gateways()
	h.isolated["v"], h.isolated["w"] = true, true
	h.vms["1"], h.vms["2"] = vmOfWays{"v", "10.0.0.5"}, vmOfWays{"w", "10.0.0.5"}
	h.gives(wholeOf(a, 1, "i-1"), wholeOf(a, 2, "i-2"))
	h.translated("two have it", wholeOf(a, 1, "i-1"))
	if h.rules[0].VPC != h.rec.NAT.Numbers["v"] {
		t.Errorf("it is that of %+v", h.rules[0])
	}
	part := pieceOf(1024, 3, "i-2")
	part.Address = a
	h.dedicated, h.isolated = map[types.UID]bool{"w": true}, map[types.UID]bool{"v": true}
	h.gives(part, wholeOf(a, 1, "i-1"))
	h.translated("another one has ports of it", wholeOf(a, 1, "i-1"))

	h.gives(wholeOf(a, 1, "i-1"), wholeOf("198.51.100.10", 1, "i-2"))
	h.says.Restored = true
	h.translated("after a restore", wholeOf(a, 1, "i-1"))

	h.own = []netip.Addr{netip.MustParseAddr("10.0.0.5")}
	h.translated("the host has the address of the VM")
	h.own = nil
	h.restart()
	h.translated("the agent starts again", wholeOf(a, 1, "i-1"))
	if (nat.Block{Last: 65535}).Size() != int(dataplane.AllPorts) {
		t.Error("a whole block is not all ports")
	}
}
