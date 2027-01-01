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

// fewBlocks are so few of each family that VMs have to wait for one.
const fewBlocks = 4

// natConfig gives a host so many blocks of each family.
func natConfig(blocks int) nat.Config {
	return nat.Config{Interface: "out", First: 40000, Last: uint16(40000 + 64*blocks - 1), //nolint:gosec // few
		StartPorts: 64, MaxPorts: 256, VMsPerHost: 4, Wait: 20 * time.Second, Idle: 15 * time.Second}
}

// behind is how long OVN may have the old way out of a VPC while a VM already leaves by new pieces: the host opens those first, so that the VM does not wait for OVN.
// Each pass of the agent fails now and then here, and the next one comes some seconds later.
const behind = 20 * time.Second

// ways is the translator of a host, and what its kernel has of it. That outlives the agent, but not the host. What was
// seen of the blocks outlives both. All of it is below wire.mu.
//
// Each VM whose port is open sends all the time, to where the port of its VPC leads, by one connection or by as many as wire.needs says.
type ways struct {
	h       *host
	outside []netip.Addr

	applied bool
	rules   []nat.Mapping
	pieces  map[int]bool          // the VPCs that never leave by the addresses of the host
	turned  map[types.UID]bool    // the VPCs of which OVN knows that as well
	ahead   map[string]time.Time  // since when a VM leaves by pieces and OVN does not know it yet
	to      []nat.Forwarder       // where those go
	open    map[nat.Block]traffic // the connections by a block

	last   map[nat.Block]use
	back   int      // how often an interface got the block that waited for it
	broken []string // connections that ended, and whose interface has a way out all the same
}

// traffic is an interface with some connections to one destination.
type traffic struct {
	who  string
	n    int
	from nat.From
}

type use struct {
	who string
	at  time.Time
}

// byForwarder says whether a block of a VPC is of a public address, and not of the host: porttest.Net knows who may have that.
func (k *ways) byForwarder(vpc int, b nat.Block) bool { return k.pieces[vpc] || b.Whole() }

func newWays(h *host, n int) *ways {
	return &ways{h: h, outside: []netip.Addr{netip.MustParseAddr(fmt.Sprintf("203.0.113.%d", n)), netip.MustParseAddr(fmt.Sprintf("2001:db8::%d", n))},
		open: map[nat.Block]traffic{}, last: map[nat.Block]use{}, turned: map[types.UID]bool{}}
}

// offLocked: the host lost its power.
func (k *ways) offLocked() {
	k.endLocked(func(nat.Block) bool { return true })
	k.applied, k.rules, k.to = false, nil, nil
}

func (k *ways) endLocked(ends func(nat.Block) bool) {
	for b, t := range k.open {
		if ends(b) {
			k.last[b] = use{t.who, time.Now()}
			delete(k.open, b)
		}
	}
}

// rulesLocked is where the packets of an interface go.
func (k *ways) rulesLocked(vpc types.UID, a netip.Addr) (all []nat.Mapping) {
	for _, m := range k.rules {
		if number := k.h.sees.VPCs[vpc].WayOut; number != 0 && m.VPC == number && m.Inner == a {
			all = append(all, m)
		}
	}
	return all
}

// talkLocked has each VM send something, and checks by whose block that goes.
func (k *ways) talkLocked() (wrong []string) {
	by := map[nat.Block]string{}
	ahead := map[string]time.Time{}
	for uid, vpc := range k.h.sees.VPCs {
		if !k.pieces[vpc.WayOut] {
			delete(k.turned, uid)
		} else if vpc.NAT == dataplanev1alpha1.NATDedicated {
			k.turned[uid] = true
		}
		for name, e := range vpc.Endpoints {
			if k.h.open[name] == "" {
				continue
			}
			for _, s := range e.Addresses {
				rules := k.rulesLocked(uid, netip.MustParseAddr(s))
				if len(rules) == 0 {
					continue
				}
				// While it has an address of its own, every new connection goes by that.
				if i := slices.IndexFunc(rules, func(m nat.Mapping) bool { return m.Whole() }); i >= 0 {
					for j := range rules {
						rules[j].Rests = j != i
					}
				}
				// It opens what it needs, by the blocks that take new ones, or closes some of the first ones.
				// Now and then all connections of one that rests end by themselves, and new ones come in their place.
				more, had := max(1, k.h.wire.needs[name]), map[nat.Block]int{}
				for _, m := range rules {
					if had[m.Block] = k.open[m.Block].n; m.Rests && rand.IntN(20) == 0 {
						had[m.Block] = 0
					}
					more -= had[m.Block]
				}
				for _, m := range rules {
					b, open := m.Block, k.open[m.Block]
					n := max(had[b]+more, 0)
					if more > 0 && !m.Rests {
						n = min(n, max(b.Size(), had[b]))
					} else if more > 0 {
						n = had[b]
					}
					more -= n - had[b]
					if n == 0 && open.n > 0 && open.who == name {
						k.last[b] = use{name, time.Now()}
						delete(k.open, b)
					}
					if n == 0 {
						continue
					}
					// With an address of its own it gets out of any VPC.
					if is := map[bool]dataplanev1alpha1.NATType{true: dataplanev1alpha1.NATDedicated, false: dataplanev1alpha1.NATShared}[k.pieces[m.VPC]]; !m.Whole() && vpc.NAT != is {
						// Only on the way from the host to pieces, and only by ports that nobody else had just now. What leaves the other way, or gets no way out, is closed first.
						if ahead[name] = k.ahead[name]; ahead[name].IsZero() {
							ahead[name] = time.Now()
						}
						if vpc.NAT != dataplanev1alpha1.NATShared || k.turned[uid] || k.othersLocked(name, b) || time.Since(ahead[name]) > behind {
							wrong = append(wrong, fmt.Sprintf("%s: %s has %s, and the way out of its VPC is %q", k.h.name, name, b, vpc.NAT))
						}
					}
					if other := by[b]; other != "" {
						wrong = append(wrong, fmt.Sprintf("%s: %s and %s both have %s", k.h.name, name, other, b))
					}
					by[b] = name
					if open.n > 0 && open.who != name {
						wrong = append(wrong, fmt.Sprintf("%s: %s has %s, and connections of %s are open", k.h.name, name, b, open.who))
					}
					if was := k.last[b]; was.who != "" && !k.byForwarder(m.VPC, b) && time.Since(was.at) < natConfig(fewBlocks).Wait {
						if was.who != name {
							wrong = append(wrong, fmt.Sprintf("%s: %s has %s %s after %s", k.h.name, name, b, time.Since(was.at), was.who))
						} else if open.n == 0 {
							k.back++
						}
					}
					k.open[b], k.last[b] = traffic{name, n, m.From()}, use{name, time.Now()}
				}
			}
		}
	}
	k.ahead = ahead
	return wrong
}

// othersLocked says whether somebody else had one of these ports within the wait.
func (k *ways) othersLocked(name string, b nat.Block) bool {
	for other, was := range k.last {
		if was.who != name && other.Address == b.Address && other.First <= b.Last && b.First <= other.Last && time.Since(was.at) < portsWait {
			return true
		}
	}
	return false
}

// heldLocked checks that no interface that never needed much holds two blocks of a family: when it comes back, it gets the one that waits for it.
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
		_, grows := k.h.wire.needs[string(l.Interface)]
		if other, two := held[o]; two && !grows {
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
			wrong, h.ways.broken = append(wrong, h.ways.broken...), nil
			x.mu.Unlock()
			for _, m := range wrong {
				x.wrong("%s", m)
			}
		}
	})
}

func (k *ways) Host(context.Context) (nat.Host, error) {
	return nat.Host{Out: k.outside, Own: append([]netip.Addr{netip.MustParseAddr(k.h.cfg.TunnelAddress)}, k.outside...), Forwards6: true, ByPort: true}, nil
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
	blocks := map[nat.Block]bool{}
	for _, m := range want.Mappings {
		if blocks[m.Block] {
			x.wrong("%s: two of these are the same: %+v", k.h.name, want.Mappings)
		}
		blocks[m.Block] = true
	}
	x.mu.Lock()
	k.applied, k.rules, k.to, k.pieces = true, slices.Clone(want.Mappings), want.Public.Forwarders, map[int]bool{}
	for _, vpc := range want.Dedicated {
		k.pieces[vpc] = true
	}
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
	for b, t := range k.open {
		if b.Whole() {
			continue // an own address is closed at once, also if its VM is there
		}
		if there := slices.ContainsFunc(k.rules, func(m nat.Mapping) bool { return m.From() == t.from }); there && !blocks[b] {
			k.broken = append(k.broken, fmt.Sprintf("%s: %d connections of %s end, and it is there", b, t.n, t.who))
		}
	}
	k.endLocked(func(b nat.Block) bool { return !blocks[b] })
	return nil
}

func (k *ways) Busy(context.Context) (all []nat.From, err error) {
	k.h.wire.mu.Lock()
	defer k.h.wire.mu.Unlock()
	for _, t := range k.open {
		if t.n > 1 && !slices.Contains(all, t.from) {
			all = append(all, t.from)
		}
	}
	return all, nil
}

func (k *ways) Use(_ context.Context, of []nat.From) (nat.Use, error) {
	k.h.wire.mu.Lock()
	defer k.h.wire.mu.Unlock()
	u := nat.Use{Most: map[nat.From]int{}, Open: map[nat.Block]int{}}
	for b, t := range k.open {
		if of == nil || slices.Contains(of, t.from) {
			u.Open[b] = t.n
			u.Most[t.from] += t.n
		}
	}
	return u, nil
}

func (k *ways) Remove(ctx context.Context) error { return k.Apply(ctx, nat.State{}) }

// getsOutLocked says whether an interface has a way out with each of its addresses.
func (k *ways) getsOutLocked(name string) error {
	for uid, vpc := range k.h.sees.VPCs {
		e, there := vpc.Endpoints[name]
		if !there {
			continue
		}
		for _, s := range e.Addresses {
			if len(k.rulesLocked(uid, netip.MustParseAddr(s))) == 0 {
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
		if s == nil || s.Message != "" || len(s.Without) > 0 || len(s.Blocks) != 2 || slices.ContainsFunc(s.Blocks, func(b dataplanev1alpha1.WayOutBlocks) bool { return b.Total < fewBlocks || b.Free != b.Total }) {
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
				for b, t := range h.ways.open {
					if t.who == id {
						return fmt.Errorf("%s: %s is open", h.name, b)
					}
				}
			}
			return nil
		})
	}
}

// blocksOf is how many blocks an interface has on a host, of both families, and how many connections.
func (k *ways) blocksOfLocked(id string) (blocks, open int) {
	for uid, vpc := range k.h.sees.VPCs {
		if e, there := vpc.Endpoints[id]; there {
			for _, s := range e.Addresses {
				blocks += len(k.rulesLocked(uid, netip.MustParseAddr(s)))
			}
		}
	}
	for _, t := range k.open {
		if t.who == id {
			open += t.n
		}
	}
	return blocks, open
}

// TestWaysGrow: VMs need many ports now and few then, while programs of the provider and hosts die, and others start and move. Each
// has what it needs after a while, or the host says that there is no more. No connection of them ends for it, and at the end each
// has given back all but its first block. wire checks who has what.
func TestWaysGrow(t *testing.T) {
	w := start(t, sim.Options{Cells: 1, HostsPerCell: 2}, 1, "--leader-elect=false")
	calm := w.unrest()
	f := w.fleet("grows-")
	f.open()
	names := []string{"a", "b", "c"}
	f.start(names...)
	f.connected(names...)
	id := func(name string) string { return string(w.interfaceOf(f.machines[name]).Status.ID) }
	need := func(name string, n int) {
		w.wire.mu.Lock()
		defer w.wire.mu.Unlock()
		w.wire.needs[id(name)] = n
	}
	// has waits until the blocks and connections of a VM are as wanted.
	has := func(name, what string, ok func(blocks, open int, h *host) bool) {
		t.Helper()
		m, id := f.machines[name], id(name)
		w.until(name+" "+what, func(ctx context.Context) error {
			if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil {
				return err
			}
			for _, h := range w.wire.all() {
				if h.sim.Name() == m.Status.Host {
					w.wire.mu.Lock()
					blocks, open := h.ways.blocksOfLocked(id)
					w.wire.mu.Unlock()
					if !ok(blocks, open, h) {
						return fmt.Errorf("it has %d blocks and %d connections on %s", blocks, open, h.name)
					}
					return nil
				}
			}
			return errors.New("it runs nowhere")
		})
	}
	served, refused, moves := 0, 0, 0
	for began := time.Now(); time.Since(began) < 3*time.Minute; {
		for _, name := range names {
			n := []int{0, 40, 100, 200}[rand.IntN(4)]
			need(name, n)
			m := f.machines[name]
			has(name, fmt.Sprintf("has %d connections", n), func(blocks, open int, h *host) bool {
				if blocks >= 2 && open >= 2*max(n, 1) {
					served++
					return true
				}
				no, err := w.wire.lacks(t.Context(), m.Status.Host, id(name))
				if err == nil && no {
					refused++
				}
				return err == nil && no
			})
		}
		if rand.IntN(4) == 0 {
			moves++
			name := names[rand.IntN(len(names))]
			f.moves(name)
			f.connected(name)
		}
	}
	t.Logf("something died %d times, a VM had what it needed %d times, there was not enough %d times, and one moved %d times", calm(), served, refused, moves)
	if served == 0 || refused == 0 {
		t.Error("this tests little")
	}
	for _, name := range names {
		need(name, 10)
	}
	for _, name := range names {
		has(name, "gives back what it does not need", func(blocks, _ int, _ *host) bool { return blocks == 2 })
	}
	f.end()
}
