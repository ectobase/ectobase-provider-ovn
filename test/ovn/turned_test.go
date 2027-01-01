// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// TestTurned has a VPC leave by public addresses in place of the address of the host, and by the host again: that is what the operator does with shared NAT from a pool, and a
// customer with a NATGateway. Whatever the VMs have open goes on by what it has, and what is new goes the new way. Another VM has the same private addresses all the time.
func TestTurned(t *testing.T) {
	w := &ownWorld{edgeWorld: newEdgeWorld(t, false, natFlags(8, time.Second)...)}
	w.dump()
	w.x = w.host.guest(otherNetwork, "x", 11)
	y := w.host.guest(otherNetwork, "y", 12)
	w.says(true)
	for _, g := range []*vm{w.e, w.x, y} {
		g.getsOut()
	}
	w.settled(w.host)
	byHost, byPieces := own{publicOf("h1", true), publicOf("h1", false)}, own{public4, public6}
	of := func(g *vm, first int32, state v1alpha1.PieceState) []v1alpha1.HostPiece {
		all := pieces(1024)
		for i := range all {
			all[i].First, all[i].Giving, all[i].Endpoint, all[i].State = first, int64(first), types.UID(g.name), state
		}
		return all
	}
	ofX := func(state v1alpha1.PieceState) []v1alpha1.HostPiece { return of(w.x, 3072, state) }

	// What nobody answers is a connection as well, and no answer says so to the kernel.
	oneWay := w.x.socket(":0")
	silent := func(what string, want own) {
		t.Helper()
		for _, to := range []netip.Addr{server4, server6} {
			w.out.forget()
			_, err := oneWay.WriteToUDPAddrPort([]byte("?"), netip.AddrPortFrom(to, 1004))
			must(t, err)
			time.Sleep(200 * time.Millisecond)
			seen := w.out.seen(func(p packet) bool { return p.to == netip.AddrPortFrom(to, 1004) })
			if len(seen) != 1 || seen[0].from.Addr() != want.of(to.Is4()) {
				t.Errorf("%s: without an answer x leaves for %s as %+v", what, to, seen)
			}
		}
	}
	const body = "by which way?"
	goesBy := func(what string, g *vm, want own, public bool) {
		t.Helper()
		eventually(t, fmt.Sprintf("%s: %s leaves as %s and %s", what, g.ns, want.v4, want.v6), func() error {
			for _, to := range []netip.Addr{server4, server6} {
				if who, err := netip.ParseAddrPort(g.asks(to)); err != nil || who.Addr().Unmap() != want.of(to.Is4()) {
					return fmt.Errorf("%s hears from %s: %w", to, who, err)
				}
			}
			return nil
		})
		wire := sniff(t, "h1", "pub0", body) // each time, as the device goes with the last forwarder and comes again
		for _, to := range []netip.Addr{server4, server6} {
			_, err := g.socket(":0").WriteToUDPAddrPort([]byte(body), netip.AddrPortFrom(to, 1003))
			must(t, err)
		}
		time.Sleep(200 * time.Millisecond)
		if _, went := wire(); (went == 2) != public || went%2 != 0 {
			t.Errorf("%s: %d of 2 packets of %s leave by the forwarders", what, went, g.ns)
		}
	}

	silent("before", byHost)
	old, others, neighbour := w.pairs(w.x, byHost, false), w.pairs(w.e, byPieces, false), w.pairs(y, byHost, false)
	goOn := func(what string, more ...*pairs) {
		t.Helper()
		for _, p := range append([]*pairs{old, others, neighbour}, more...) {
			p.goOn(what)
		}
	}

	w.way(otherNetwork, v1alpha1.NATDedicated)
	w.settled(w.host)
	goOn("the VPC has no piece yet")
	goesBy("the VPC has no piece yet", w.x, byHost, false)
	if hs, err := w.host.state(); err != nil || lacks(hs, "x") != "" {
		t.Errorf("x gets out, and the host says that it does not: %s, %v", lacks(hs, "x"), err)
	}
	z := w.host.guest(otherNetwork, "z", 13)
	w.refused(z, v1alpha1.WayOutNoBlock) // a new one never has the address of the host

	w.has(slices.Concat(pieces(1024), ofX(v1alpha1.PieceOpen))...)
	goesBy("x has a piece", w.x, byPieces, true)
	goesBy("x has a piece", y, byHost, false)
	goOn("x has a piece")
	silent("x has a piece", byHost)
	w.x.leavesBy(3072)
	fresh := w.pairs(w.x, byPieces, false)

	w.host.kill()
	goOn("the agent is away", fresh)
	w.host.start()
	w.host.says("that it is ready", ready)
	w.settled(w.host)
	goOn("the agent started again", fresh)
	goesBy("the agent started again", w.x, byPieces, true)

	must(t, w.client.Delete(t.Context(), w.forwarder))
	must(t, w.client.Delete(t.Context(), w.tunnel))
	w.refused(w.x, v1alpha1.WayOutNoForwarder) // and not by the host
	old.goOn("there is no forwarder")
	neighbour.goOn("there is no forwarder")
	w.gives(false)
	w.says(true)
	goesBy("the forwarder is back", w.x, byPieces, true)
	goOn("the forwarder is back", fresh)

	// What they have open of each way is not for another one, whoever sends it.
	w.comesToNobody("both ways at once", public4, public6, w.x.v4, w.x.v6)

	w.way(otherNetwork, v1alpha1.NATShared)
	w.has(slices.Concat(pieces(1024), ofX(v1alpha1.PieceResting))...)
	w.settled(w.host)
	goesBy("the VPC leaves by the host again", w.x, byHost, false)
	goOn("the VPC leaves by the host again", fresh)
	z.getsOut()
	for _, p := range fresh.all {
		_, _ = p.vm.(*net.TCPConn).SetLinger(0), p.vm.Close() // a reset, so that the kernel forgets it soon
	}
	within(t, 4*time.Minute, "the last connection by the forwarders is over", func() error {
		for _, x := range ofX(v1alpha1.PieceOpen) {
			if !slices.Contains(w.hostPorts().Closed, v1alpha1.ClosedPiece{Address: x.Address, First: x.First, Giving: x.Giving}) {
				return fmt.Errorf("the host says %+v", w.hostPorts().Closed)
			}
		}
		return nil
	})
	w.has(pieces(1024)...)
	w.settled(w.host)
	goOn("only the host is left")

	// And once more, until nothing of x is left at the host.
	w.way(otherNetwork, v1alpha1.NATDedicated)
	w.has(slices.Concat(pieces(1024), of(w.x, 4096, v1alpha1.PieceOpen))...)
	goesBy("x has another piece", w.x, byPieces, true)
	goOn("x has another piece")
	for _, p := range old.all {
		_, _ = p.vm.(*net.TCPConn).SetLinger(0), p.vm.Close()
	}
	within(t, 4*time.Minute, "the last connection by the host is over", func() error {
		var r struct{ NAT nat.Record }
		b, err := os.ReadFile(filepath.Join(filepath.Dir(w.host.sock), "node.json"))
		if err := errors.Join(err, json.Unmarshal(b, &r)); err != nil {
			return err
		}
		for _, l := range r.NAT.Taken() {
			if l.Attachment == "x" {
				return fmt.Errorf("x has %+v", l)
			}
		}
		return nil
	})
	others.goOn("the last connection by the host is over")
	neighbour.goOn("the last connection by the host is over")
}
