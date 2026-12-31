// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/pkg/sim"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// natConfig gives a host 4 blocks of each family, so few that VMs have to wait for one.
func natConfig() nat.Config {
	return nat.Config{Interface: "out", First: 40000, Last: 40255, PortsPerVM: 64, VMsPerHost: 4, Wait: 20 * time.Second}
}

// ways is the translator of a host, and what its kernel has of it. That outlives the agent, but not the host. What was
// seen of the blocks outlives both. All of it is below wire.mu.
//
// Each VM whose port is open sends all the time, to where the port of its VPC leads.
type ways struct {
	h       *host
	outside []netip.Addr

	applied bool
	rules   []nat.Mapping
	open    map[nat.Block]string // the interface that has connections by a block

	last map[nat.Block]use
	back int // how often an interface got the block that waited for it
}

type use struct {
	who string
	at  time.Time
}

func newWays(h *host, n int) *ways {
	return &ways{h: h, outside: []netip.Addr{netip.MustParseAddr(fmt.Sprintf("203.0.113.%d", n)), netip.MustParseAddr(fmt.Sprintf("2001:db8::%d", n))},
		open: map[nat.Block]string{}, last: map[nat.Block]use{}}
}

// offLocked: the host lost its power.
func (k *ways) offLocked() {
	k.endLocked(func(nat.Block) bool { return true })
	k.applied, k.rules = false, nil
}

func (k *ways) endLocked(ends func(nat.Block) bool) {
	for b, who := range k.open {
		if ends(b) {
			k.last[b] = use{who, time.Now()}
			delete(k.open, b)
		}
	}
}

// ruleLocked is where the packets of an interface go.
func (k *ways) ruleLocked(vpc types.UID, a netip.Addr) (nat.Block, bool) {
	for _, m := range k.rules {
		if number := k.h.sees.VPCs[vpc].WayOut; number != 0 && m.VPC == number && m.Inner == a {
			return m.Block, true
		}
	}
	return nat.Block{}, false
}

// talkLocked has each VM send something, and checks by whose block that goes.
func (k *ways) talkLocked() (wrong []string) {
	by := map[nat.Block]string{}
	for uid, vpc := range k.h.sees.VPCs {
		for name, e := range vpc.Endpoints {
			if k.h.open[name] == "" {
				continue
			}
			for _, s := range e.Addresses {
				b, goes := k.ruleLocked(uid, netip.MustParseAddr(s))
				if !goes {
					continue
				}
				if vpc.NAT != dataplanev1alpha1.NATShared {
					wrong = append(wrong, fmt.Sprintf("%s: %s has %s, and its VPC is isolated", k.h.name, name, b))
				}
				if other := by[b]; other != "" {
					wrong = append(wrong, fmt.Sprintf("%s: %s and %s both have %s", k.h.name, name, other, b))
				}
				by[b] = name
				other, open := k.open[b]
				if open && other != name {
					wrong = append(wrong, fmt.Sprintf("%s: %s has %s, and connections of %s are open", k.h.name, name, b, other))
				}
				if was := k.last[b]; was.who != "" && time.Since(was.at) < natConfig().Wait {
					if was.who != name {
						wrong = append(wrong, fmt.Sprintf("%s: %s has %s %s after %s", k.h.name, name, b, time.Since(was.at), was.who))
					} else if !open {
						k.back++
					}
				}
				k.open[b], k.last[b] = name, use{name, time.Now()}
			}
		}
	}
	return wrong
}

// heldLocked checks that no interface holds two blocks of a family: when it comes back, it gets the one that waits for it.
func (k *ways) heldLocked() (wrong []string) {
	var rec struct {
		NAT *nat.Record `json:"nat"`
	}
	b, err := os.ReadFile(filepath.Join(k.h.state, "node.json"))
	if err != nil || json.Unmarshal(b, &rec) != nil || rec.NAT == nil {
		return nil
	}
	type of struct {
		who types.UID
		v4  bool
	}
	held := map[of]nat.Lease{}
	for _, l := range rec.NAT.Leases {
		if l.Interface == "" {
			continue // anybody's, or found and unknown
		}
		o := of{l.Interface, l.Address.Is4()}
		if other, two := held[o]; two {
			wrong = append(wrong, fmt.Sprintf("%s: %s holds two blocks: %+v and %+v", k.h.name, l.Interface, other, l))
		}
		held[o] = l
	}
	return wrong
}

// traffic is what the VMs send.
func (x *wire) traffic(ctx context.Context) {
	every(ctx, 50*time.Millisecond, func() {
		for _, h := range x.all() {
			x.mu.Lock()
			wrong := append(h.ways.talkLocked(), h.ways.heldLocked()...)
			x.mu.Unlock()
			for _, m := range wrong {
				x.wrong("%s", m)
			}
		}
	})
}

func (k *ways) Host(context.Context) (nat.Host, error) {
	return nat.Host{Out: k.outside, Own: append([]netip.Addr{netip.MustParseAddr(k.h.cfg.TunnelAddress)}, k.outside...)}, nil
}

func (k *ways) Found(context.Context) (blocks []nat.Block, before bool, err error) {
	k.h.wire.mu.Lock()
	defer k.h.wire.mu.Unlock()
	for _, m := range k.rules {
		blocks = append(blocks, m.Block)
	}
	for b := range k.open {
		blocks = append(blocks, b)
	}
	return blocks, k.applied, nil
}

// Apply is not one step: the agent may die in between, or something may fail.
func (k *ways) Apply(ctx context.Context, want nat.State) error {
	x := k.h.wire
	type inner struct {
		vpc int
		a   netip.Addr
	}
	blocks, inners := map[nat.Block]bool{}, map[inner]bool{}
	for _, m := range want.Mappings {
		if blocks[m.Block] || inners[inner{m.VPC, m.Inner}] {
			x.wrong("%s: two of these are the same: %+v", k.h.name, want.Mappings)
		}
		blocks[m.Block], inners[inner{m.VPC, m.Inner}] = true, true
	}
	x.mu.Lock()
	k.applied, k.rules = true, slices.Clone(want.Mappings)
	x.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(rand.N(100 * time.Millisecond)):
	}
	if rand.IntN(20) == 0 {
		return errors.New("something failed")
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if ctx.Err() != nil { // the host has no power any more
		return ctx.Err()
	}
	k.endLocked(func(b nat.Block) bool { return !blocks[b] })
	return nil
}

func (k *ways) Full(context.Context) ([]nat.Mapping, error) { return nil, nil }

func (k *ways) Remove(ctx context.Context) error { return k.Apply(ctx, nat.State{}) }

// getsOutLocked says whether an interface has a way out with each of its addresses.
func (k *ways) getsOutLocked(name string) error {
	for uid, vpc := range k.h.sees.VPCs {
		e, there := vpc.Endpoints[name]
		if !there {
			continue
		}
		for _, s := range e.Addresses {
			if _, goes := k.ruleLocked(uid, netip.MustParseAddr(s)); !goes {
				return fmt.Errorf("%s has no way out of %s from %s", name, k.h.name, s)
			}
		}
		return nil
	}
	return fmt.Errorf("%s does not know %s", k.h.name, name)
}

// lacks says whether a host reports that an interface has no way out.
func (x *wire) lacks(ctx context.Context, host, name string) (bool, error) {
	for _, h := range x.all() {
		if h.sim.Name() == host {
			host = h.name
		}
	}
	hs := &dataplanev1alpha1.HostState{}
	if err := x.w.ours.Get(ctx, client.ObjectKey{Name: host}, hs); err != nil {
		return false, err
	}
	if hs.Status.WayOut == nil {
		return false, fmt.Errorf("%s says nothing of a way out", host)
	}
	return slices.ContainsFunc(hs.Status.WayOut.Without, func(l dataplanev1alpha1.WithoutWayOut) bool { return string(l.Endpoint) == name }), nil
}

// unused says which blocks of the hosts are not free.
func (x *wire) unused(hosts []dataplanev1alpha1.HostState) (left []string) {
	for _, hs := range hosts {
		s := hs.Status.WayOut
		if s == nil || s.Message != "" || len(s.Without) > 0 || len(s.Blocks) != 2 || slices.ContainsFunc(s.Blocks, func(b dataplanev1alpha1.WayOutBlocks) bool { return b.Total != 4 || b.Free != b.Total }) {
			left = append(left, fmt.Sprintf("the ways out of %s: %+v", hs.Name, s))
		}
	}
	return left
}

// TestWaysOut: on hosts with few blocks, new VMs come in place of old ones again and again, while programs of the provider die. The blocks
// of the old ones still wait, so new ones have to wait too, and then get one by themselves. All blocks go from one VPC to the other, and
// back. Then a VM moves away and comes back, and its block has waited for it. wire checks everything else, here and in all
// other tests.
func TestWaysOut(t *testing.T) {
	w := start(t, sim.Options{Cells: 1, HostsPerCell: 2}, 1, "--leader-elect=false")
	calm := w.unrest()
	restless, quiet := w.fleet("restless-"), w.fleet("quiet-")
	restless.open()
	quiet.open()
	round := 0
	others := func(goes, comes *fleet) {
		round++
		old, ids := slices.Collect(maps.Values(goes.machines)), []string{}
		for _, m := range old {
			ids = append(ids, string(w.interfaceOf(m).Status.ID)) // it goes with the VM
		}
		for _, m := range old {
			w.ok(w.central.Delete(t.Context(), m))
		}
		w.closed(ids)
		clear(goes.machines)
		fresh := []string{fmt.Sprint("a", round), fmt.Sprint("b", round), fmt.Sprint("c", round)}
		comes.start(fresh...)
		comes.connected(fresh...)
		for _, name := range fresh {
			comes.getsOut(name)
		}
		for _, m := range old {
			goes.gone(m)
		}
	}
	for i := range 6 {
		others(restless, restless)
		if i == 3 {
			quiet.start("q")
			quiet.connected("q")
			quiet.getsOut("q")
		}
	}
	quiet.gone(quiet.machines["q"])
	delete(quiet.machines, "q")
	for range 2 {
		others(restless, quiet)
		others(quiet, restless)
	}
	t.Logf("something died %d times", calm())
	quiet.gone(quiet.ns)
	last := fmt.Sprint("a", round)
	back := func() (n int) {
		for _, h := range w.wire.all() {
			w.wire.mu.Lock()
			n += h.ways.back
			w.wire.mu.Unlock()
		}
		return n
	}
	before := back()
	for range 4 {
		restless.moves(last)
		restless.connected(last)
		restless.getsOut(last)
	}
	if n := back() - before; n == 0 {
		t.Error("no block waited for its interface when that came back, so this tests nothing")
	} else {
		t.Logf("%d blocks waited for their interface", n)
	}
	restless.end()
}

// closed waits until no host has a port open for these interfaces. Their blocks wait from then on.
func (w *world) closed(ids []string) {
	w.t.Helper()
	w.until("their ports are closed", func(context.Context) error {
		w.wire.mu.Lock()
		defer w.wire.mu.Unlock()
		for _, h := range w.wire.hosts {
			for _, id := range ids {
				if h.open[id] != "" {
					return fmt.Errorf("%s has a port on %s", id, h.name)
				}
			}
		}
		return nil
	})
}

// getsOut waits until a VM has a block, which connected does not ask for.
func (f *fleet) getsOut(name string) {
	f.w.t.Helper()
	m := f.machines[name]
	id := string(f.w.interfaceOf(m).Status.ID)
	f.w.until(name+" gets out", func(ctx context.Context) error {
		if err := f.w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
			return err
		}
		for _, h := range f.w.wire.all() {
			if h.sim.Name() == m.Status.Host {
				f.w.wire.mu.Lock()
				defer f.w.wire.mu.Unlock()
				return h.ways.getsOutLocked(id)
			}
		}
		return errors.New("it runs nowhere")
	})
}

// TestIsolated: two VPCs have VMs on the same hosts. One gets out all the time. The other one is isolated, gets a way out, and
// loses it, again and again, while programs of the provider die. Its VMs run on.
func TestIsolated(t *testing.T) {
	w := start(t, sim.Options{Cells: 1, HostsPerCell: 2}, 1, "--leader-elect=false")
	calm := w.unrest()
	always, now := w.fleet("always-"), w.fleet("now-and-then-")
	always.open()
	for _, f := range []*fleet{always, now} {
		f.start("a", "b")
		f.connected("a", "b") // of the second one it says that nobody gets out
	}
	round := 0
	for began := time.Now(); time.Since(began) < 2*time.Minute; round++ {
		always.getsOut("a")
		always.getsOut("b")
		now.open()
		now.getsOut("a")
		now.getsOut("b")
		w.until("the NATGateway is deleted", func(ctx context.Context) error { // the API server may have died just now
			return client.IgnoreNotFound(w.central.Delete(ctx, gateway(now.ns.Name)))
		})
		now.shut("a", "b")
		now.connected("a", "b")
		always.connected("a", "b")
	}
	t.Logf("%d times it was open, and something died %d times", round, calm())
	// Of two, one goes: nothing changes for the VMs.
	now.open()
	now.getsOut("a")
	second := gateway(now.ns.Name)
	second.Name = "second"
	w.ok(w.central.Create(t.Context(), second))
	w.ok(w.central.Delete(t.Context(), gateway(now.ns.Name)))
	w.until("the second one counts", func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(second), second); err != nil || !meta.IsStatusConditionTrue(second.Status.Conditions, ovnv1alpha1.ConditionReady) {
			return fmt.Errorf("it says %+v: %w", second.Status, err)
		}
		return nil
	})
	now.getsOut("a")
	now.gone(second)
	now.shut("a", "b")
	for _, m := range now.machines {
		now.gone(m)
	}
	now.gone(now.ns)
	always.end()
}

// shut waits until these VMs have no way out and no connection to the outside any more.
func (f *fleet) shut(names ...string) {
	f.w.t.Helper()
	for _, name := range names {
		id := string(f.w.interfaceOf(f.machines[name]).Status.ID)
		f.w.until(name+" is isolated", func(context.Context) error {
			f.w.wire.mu.Lock()
			defer f.w.wire.mu.Unlock()
			for _, h := range f.w.wire.hosts {
				for uid, vpc := range h.sees.VPCs {
					if _, there := vpc.Endpoints[id]; there && (vpc.NAT != "" || vpc.WayOut != 0) {
						return fmt.Errorf("%s: %s has %q, and the port %d", h.name, uid, vpc.NAT, vpc.WayOut)
					}
				}
				for b, who := range h.ways.open {
					if who == id {
						return fmt.Errorf("%s: %s is open", h.name, b)
					}
				}
			}
			return nil
		})
	}
}
