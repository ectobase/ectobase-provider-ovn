// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package porttest has what dedicated NAT needs around the controller, for its tests: hosts that open and close pieces of public
// addresses, forwarders, and an outside that answers. There are no packets. But who gets what is as on the wire, and each of them
// goes only by what it knows itself: a forwarder that hears nothing any more goes by its old table for ever. So a packet for the wrong VM
// is found, whoever made the mistake.
//
// All VMs use the first port of each piece and talk to the same place. So whenever ports went to somebody else too early, the
// answer for one VM fits a connection of the other. Of an own address (a whole piece) they all use the same port, and who has one takes also what it
// does not know. There, only VMs of another VPC are wrong (Together): inside a VPC an address goes on without a wait.
//
// So it is for the addresses of load balancers: a forwarder sends a packet to the target that it was for, as long as its list has that, and else to a
// healthy one. The host takes it only for a target that is there and in its own list, and while it has the address.
package porttest

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// Net is what connects them: the fabric, and the outside.
type Net struct {
	mu         sync.Mutex
	hosts      []*Host
	forwarders []*Forwarder
	flows      map[flow]time.Time
	late       time.Duration
	wrong      []string
	told       map[string]bool
	unknown    int
	vpc        map[types.UID]string
}

// flow is what the outside knows of a connection. vm is for the test alone: nobody can see it in a packet.
type flow struct {
	address string
	port    int32
	vm      types.UID
}

// New is a net in which an answer may come this much later than what it answers.
func New(late time.Duration) *Net {
	return &Net{flows: map[flow]time.Time{}, late: late, told: map[string]bool{}, vpc: map[types.UID]string{}}
}

// Together says that these VMs are in one VPC.
func (n *Net) Together(vpc string, vms ...types.UID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, vm := range vms {
		n.vpc[vm] = vpc
	}
}

// Reaches is the VM that somebody outside reaches at its own address by a forwarder, or nobody.
func (n *Net) Reaches(forwarder, address string) types.UID {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, f := range n.forwarders {
		if to, number, ok := f.finds(address, ownPort); ok && f.Name == forwarder {
			for _, h := range n.hosts {
				if !h.off && h.address == to && h.number == number && h.knows(f) {
					if x, there := h.conn(address, ownPort); there && x.State == dataplanev1alpha1.PieceOpen {
						return x.Endpoint
					}
					return ""
				}
			}
		}
	}
	return ""
}

// Serves are the targets to which a forwarder sends new connections to a load balancer, and those of them that do not get them.
func (n *Net) Serves(forwarder, address string) (to, lost []types.UID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, f := range n.forwarders {
		b := f.balancer(address)
		if f.Name != forwarder || b == nil {
			continue
		}
		for _, t := range b.Targets {
			if healthy(t, address) && f.hostOf(t) != nil {
				if to = append(to, t.Endpoint); !n.delivers(f, address, t) {
					lost = append(lost, t.Endpoint)
				}
			}
		}
	}
	return to, lost
}

// Goes says whether a packet of an open connection to a target of a load balancer gets there by a forwarder.
func (n *Net) Goes(forwarder, address string, target types.UID) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, f := range n.forwarders {
		if b := f.balancer(address); f.Name == forwarder && b != nil {
			for _, t := range b.Targets {
				if t.Endpoint == target {
					return n.delivers(f, address, t)
				}
			}
		}
	}
	return false
}

// delivers says whether a target gets what a forwarder sends it.
func (n *Net) delivers(f *Forwarder, address string, t dataplanev1alpha1.BalancerTarget) bool {
	th := f.hostOf(t)
	return th != nil && slices.ContainsFunc(n.hosts, func(h *Host) bool {
		return !h.off && h.address == th.Spec.Address && h.number == th.Spec.Number && h.knows(f) && h.takes(address, t.Endpoint)
	})
}

func healthy(t dataplanev1alpha1.BalancerTarget, address string) bool {
	return !t.Leaving && slices.ContainsFunc(t.Healthy, func(c dataplanev1alpha1.Check) bool { return c.Family == dataplanev1alpha1.FamilyOf(address) })
}

// ownPort is the one that all use of an own address.
const ownPort = 443

func port(x dataplanev1alpha1.HostPiece) int32 { return max(x.First, ownPort) }

// Wrong are the packets that reached a VM that they were not for.
func (n *Net) Wrong() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.wrong)
}

// Unknown is how many answers a host dropped, as they belong to no connection that it knows.
func (n *Net) Unknown() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.unknown
}

// Sends says whether a forwarder has anything for a host at an address with a number.
func (n *Net) Sends(forwarder, address string, number int32) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, f := range n.forwarders {
		for _, th := range f.hosts {
			if s := f.ports[th.Name]; f.Name == forwarder && th.Spec.Address == address && th.Spec.Number == number && s != nil && len(s.Spec.Pieces) > 0 {
				return true
			}
		}
	}
	return false
}

// Late has the outside forget what it could still answer, and from now on an answer may come this much later.
func (n *Net) Late(d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.flows, n.late = map[flow]time.Time{}, d
}

// Talk has each VM send by each of its pieces and each forwarder, and the outside answer all that it knows by each forwarder.
func (n *Net) Talk(now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, h := range n.hosts {
		for _, x := range h.held {
			vms := []types.UID{x.Endpoint}
			if x.Balancer != "" {
				vms = nil
				for vm := range h.here {
					if h.takes(x.Address, vm) {
						vms = append(vms, vm)
					}
				}
			}
			for _, f := range n.forwarders {
				if h.knows(f) && f.lets(h, x.Address, port(x)) {
					for _, vm := range vms {
						n.flows[flow{x.Address, port(x), vm}] = now
					}
				}
			}
		}
	}
	for to, at := range n.flows {
		if now.Sub(at) > n.late {
			delete(n.flows, to)
			continue
		}
		for _, f := range n.forwarders {
			n.answer(f, to)
		}
	}
}

func (n *Net) answer(f *Forwarder, to flow) {
	address, number, ok := f.finds(to.address, to.port)
	if !ok {
		if b := f.balancer(to.address); b != nil && to.port == ownPort {
			i := slices.IndexFunc(b.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return t.Endpoint == to.vm })
			if i < 0 {
				i = slices.IndexFunc(b.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return healthy(t, to.address) })
			}
			if i >= 0 && n.delivers(f, to.address, b.Targets[i]) {
				n.check(f, to, b.Targets[i].Endpoint, b.Targets[i].Host)
			}
		}
		return
	}
	for _, h := range n.hosts {
		if h.off || h.address != address || h.number != number || !h.knows(f) {
			continue
		}
		x, known := h.conn(to.address, to.port)
		if !known {
			n.unknown++
			continue
		}
		n.check(f, to, x.Endpoint, h.Name)
	}
}

// check notes a packet that reached a VM that it was not for.
func (n *Net) check(f *Forwarder, to flow, vm types.UID, host string) {
	if vm == to.vm || to.port == ownPort && n.vpc[vm] != "" && n.vpc[vm] == n.vpc[to.vm] {
		return
	}
	what := fmt.Sprintf("forwarder %s sent what is for %s at %s port %d to %s on %s", f.Name, to.vm, to.address, to.port, vm, host)
	if !n.told[what] {
		n.told[what], n.wrong = true, append(n.wrong, what)
	}
}

// Passes says whether a VM on a host gets out by a forwarder and hears back, by one address of that family at least.
func (n *Net) Passes(h *Host, vm types.UID, v4 bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, x := range h.held {
		for _, f := range n.forwarders {
			if x.Endpoint != vm || is4(x.Address) != v4 || !h.knows(f) || !f.lets(h, x.Address, port(x)) {
				continue
			}
			if address, number, ok := f.finds(x.Address, port(x)); ok && address == h.address && number == h.number {
				return true
			}
		}
	}
	return false
}

func is4(a string) bool { return slices.Contains([]byte(a), '.') }

// Host is the part of a host's agent that is about public addresses, and what it has in the kernel.
type Host struct {
	Name string

	n       *Net
	address string
	number  int32
	off     bool
	// ran: the machine was not started again since the last look, so held is all that is open.
	ran    bool
	held   map[string]dataplanev1alpha1.HostPiece
	closed []dataplanev1alpha1.ClosedPiece
	known  map[string]int32                                  // the forwarders by tunnel address, and the numbers of their ports
	lists  map[types.UID]dataplanev1alpha1.BalancerStateSpec // the public load balancers, by name
	here   map[types.UID]bool                                // the VMs that are on the network here
	hungry map[types.UID]bool
	idle   map[types.UID]bool
	empty  map[types.UID]bool
}

// Host is a new one at a tunnel address.
func (n *Net) Host(name, address string) *Host {
	n.mu.Lock()
	defer n.mu.Unlock()
	h := &Host{n: n, Name: name, address: address, ran: true, held: map[string]dataplanev1alpha1.HostPiece{}, hungry: map[types.UID]bool{}, idle: map[types.UID]bool{}, empty: map[types.UID]bool{}}
	n.hosts = append(n.hosts, h)
	return h
}

func key(x dataplanev1alpha1.HostPiece) string {
	return fmt.Sprintf("%s %d %d", x.Address, x.First, x.Giving)
}

// Off is a machine without power: all that was open is gone.
func (h *Host) Off() {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.off, h.ran, h.held, h.closed, h.number = true, false, map[string]dataplanev1alpha1.HostPiece{}, nil, 0
}

// Has is for a host whose real agent runs, which does not call Step: its number, the forwarders that it sends to and hears, by their tunnel addresses with
// the numbers of their ports, and the pieces by which a VM may send, or still has connections. By a whole one somebody outside gets in only if it is open.
func (h *Host) Has(number int32, known map[string]int32, pieces []dataplanev1alpha1.HostPiece) {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.off, h.number, h.known, h.held = false, number, known, map[string]dataplanev1alpha1.HostPiece{}
	for _, x := range pieces {
		h.held[key(x)] = x
	}
}

// Balances is for a host like that of Has: the load balancers that it knows, and the VMs that are on the network there.
func (h *Host) Balances(lists map[types.UID]dataplanev1alpha1.BalancerStateSpec, here map[types.UID]bool) {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.lists, h.here = lists, here
}

// takes says whether the host has the address for a load balancer with this target, and the target is there.
func (h *Host) takes(address string, target types.UID) bool {
	for _, x := range h.held {
		if b, known := h.lists[x.Balancer]; x.Address == address && known && h.here[target] &&
			slices.ContainsFunc(b.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return t.Endpoint == target }) {
			return true
		}
	}
	return false
}

// On is that machine again.
func (h *Host) On() {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.off = false
}

// Hungry has a VM need more all the time, or no more.
func (h *Host) Hungry(vm types.UID, needs bool) {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.hungry[vm] = needs
}

// Idle has the host close what a VM has beyond its first piece.
func (h *Host) Idle(vm types.UID, is bool) {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.idle[vm] = is
}

// Empty has the connections of a VM by all ports that rest end, so the host closes those.
func (h *Host) Empty(vm types.UID) {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	h.empty[vm] = true
}

// Held are the pieces that are open, by address and port.
func (h *Host) Held() []dataplanev1alpha1.HostPiece {
	h.n.mu.Lock()
	defer h.n.mu.Unlock()
	return slices.SortedFunc(maps.Values(h.held), func(a, b dataplanev1alpha1.HostPiece) int {
		return cmp.Or(cmp.Compare(a.Address, b.Address), cmp.Compare(a.First, b.First))
	})
}

// Keeps begins to watch that a VM never loses all of its ports. What it returns ends that, and says so.
func (h *Host) Keeps(vm types.UID) (end func(t testing.TB)) {
	stop, ended, lost := make(chan struct{}), make(chan struct{}), 0
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			if !slices.ContainsFunc(h.Held(), func(x dataplanev1alpha1.HostPiece) bool { return x.Endpoint == vm }) {
				lost++
			}
		}
	}()
	return func(t testing.TB) {
		t.Helper()
		close(stop)
		<-ended
		if lost > 0 {
			t.Errorf("%s had no ports on %s, and its connections ended", vm, h.Name)
		}
	}
}

func (h *Host) conn(address string, port int32) (dataplanev1alpha1.HostPiece, bool) {
	for _, x := range h.held {
		if x.Balancer == "" && x.Address == address && x.First <= port && port < x.First+x.Ports {
			return x, true
		}
	}
	return dataplanev1alpha1.HostPiece{}, false
}

// knows: a host sends to and hears only machines that are forwarders, and that nobody drops.
func (h *Host) knows(f *Forwarder) bool {
	number, ok := h.known[f.address]
	return !h.off && ok && number == f.number && number != 0
}

// Step is one look at the state, before the host says that it has applied it. here are the VMs that are on the network at the host. An error
// is that it has not, also if there is no HostPorts for it.
func (h *Host) Step(ctx context.Context, c client.Client, here map[types.UID]bool) (int64, error) {
	s, all := &dataplanev1alpha1.HostPorts{}, &dataplanev1alpha1.TunnelHostList{}
	if err := c.Get(ctx, client.ObjectKey{Name: h.Name}, s); err != nil {
		return 0, err
	}
	if err := c.List(ctx, all); err != nil {
		return 0, err
	}
	lists, err := balancers(ctx, c)
	if err != nil {
		return 0, err
	}
	h.n.mu.Lock()
	h.lists, h.here = lists, here
	h.apply(s, all.Items, here)
	was := s.Status.DeepCopy()
	s.Status = dataplanev1alpha1.HostPortsStatus{Needs: h.needs(), Closed: slices.Clone(h.closed)}
	h.n.mu.Unlock()
	if fmt.Sprint(*was) == fmt.Sprint(s.Status) {
		return s.Generation, nil
	}
	return s.Generation, client.IgnoreNotFound(c.Status().Update(ctx, s))
}

// balancers are the public ones.
func balancers(ctx context.Context, c client.Client) (map[types.UID]dataplanev1alpha1.BalancerStateSpec, error) {
	l, all := &dataplanev1alpha1.BalancerStateList{}, map[types.UID]dataplanev1alpha1.BalancerStateSpec{}
	err := c.List(ctx, l, client.MatchingFields{"spec.public": "true"})
	for _, b := range l.Items {
		all[types.UID(b.Name)] = b.Spec
	}
	return all, err
}

func (h *Host) apply(s *dataplanev1alpha1.HostPorts, all []dataplanev1alpha1.TunnelHost, here map[types.UID]bool) {
	h.known, h.number = map[string]int32{}, 0
	for _, th := range all {
		if th.Name == h.Name {
			h.number = th.Spec.Number
		}
		if th.Spec.Forwarder != "" {
			h.known[th.Spec.Address] = th.Spec.ForwarderNumber
		}
	}
	want := map[string]dataplanev1alpha1.HostPiece{}
	for _, x := range s.Spec.Pieces {
		want[key(x)] = x
	}
	is := func(x dataplanev1alpha1.HostPiece) dataplanev1alpha1.ClosedPiece {
		return dataplanev1alpha1.ClosedPiece{Address: x.Address, First: x.First, Giving: x.Giving}
	}
	h.closed = slices.DeleteFunc(h.closed, func(c dataplanev1alpha1.ClosedPiece) bool {
		return !slices.ContainsFunc(s.Spec.Pieces, func(x dataplanev1alpha1.HostPiece) bool { return is(x) == c })
	})
	if !h.ran { // nothing of before is open, and nobody knows which of these it had
		for _, x := range s.Spec.Pieces {
			h.closed = append(h.closed, is(x))
		}
		h.ran = true
	}
	first := map[string]bool{}
	runs := func(x dataplanev1alpha1.HostPiece) bool { return x.Balancer != "" || here[x.Endpoint] }
	for _, k := range slices.Sorted(maps.Keys(h.held)) {
		x := h.held[k]
		w, there := want[k]
		family := fmt.Sprint(x.Endpoint, is4(x.Address))
		if there && w.State != dataplanev1alpha1.PieceClosing && runs(x) && (!h.idle[x.Endpoint] || !first[family]) &&
			(!h.empty[x.Endpoint] || w.State != dataplanev1alpha1.PieceResting || w.Ports == dataplane.AllPorts) {
			h.held[k], first[family] = w, true
			continue
		}
		delete(h.held, k)
		if there {
			h.closed = append(h.closed, is(x))
		}
	}
	for k, x := range want {
		if _, has := h.held[k]; has || slices.Contains(h.closed, is(x)) {
			continue
		}
		switch {
		case x.State == dataplanev1alpha1.PieceClosing:
			h.closed = append(h.closed, is(x))
		case x.State == dataplanev1alpha1.PieceOpen && !s.Spec.Restored && runs(x):
			h.held[k] = x
		}
	}
}

func (h *Host) needs() (all []dataplanev1alpha1.PortsNeed) {
	for _, v4 := range []bool{true, false} {
		has := map[types.UID]int32{}
		for _, x := range h.held {
			if h.hungry[x.Endpoint] && is4(x.Address) == v4 {
				has[x.Endpoint] += x.Ports
			}
		}
		for _, vm := range slices.Sorted(maps.Keys(has)) {
			all = append(all, dataplanev1alpha1.PortsNeed{Endpoint: vm, Family: map[bool]string{true: "IPv4", false: "IPv6"}[v4], Has: has[vm]})
		}
	}
	return all
}

// Forwarder is a machine that goes by its table alone. It asks nobody.
type Forwarder struct {
	Name string

	n       *Net
	address string
	number  int32
	stopped bool
	life    string
	hosts   []dataplanev1alpha1.TunnelHost
	ports   map[string]*dataplanev1alpha1.HostPorts
	lists   map[types.UID]dataplanev1alpha1.BalancerStateSpec
}

// Forwarder is a new one at a tunnel address. It has no table yet.
func (n *Net) Forwarder(name, address string) *Forwarder {
	n.mu.Lock()
	defer n.mu.Unlock()
	f := &Forwarder{n: n, Name: name, address: address}
	n.forwarders = append(n.forwarders, f)
	return f
}

// Step is one look at the state. Whoever does not call it has a forwarder that is cut off from the API, and passes packets on.
func (f *Forwarder) Step(ctx context.Context, c client.Client) error {
	own, h := &ovnv1alpha1.Forwarder{}, &recordv1alpha1.History{}
	err := c.Get(ctx, client.ObjectKey{Name: f.Name}, own)
	if apierrors.IsNotFound(err) {
		f.n.mu.Lock()
		f.stopped, f.hosts, f.ports, f.lists = true, nil, nil, nil
		f.n.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	if err := c.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h); err != nil || !h.Spec.Served {
		return err
	}
	hosts, ports := &dataplanev1alpha1.TunnelHostList{}, &dataplanev1alpha1.HostPortsList{}
	if err := c.List(ctx, hosts); err != nil {
		return err
	}
	if err := c.List(ctx, ports); err != nil {
		return err
	}
	lists, err := balancers(ctx, c)
	if err != nil {
		return err
	}
	f.n.mu.Lock()
	f.lists = lists
	f.stopped, f.life, f.hosts, f.ports, f.number = false, h.Spec.ID, hosts.Items, map[string]*dataplanev1alpha1.HostPorts{}, 0
	for i := range ports.Items {
		f.ports[ports.Items[i].Name] = &ports.Items[i]
	}
	for _, th := range hosts.Items {
		if th.Spec.Forwarder == f.Name {
			f.number = th.Spec.ForwarderNumber
		}
	}
	f.n.mu.Unlock()
	if a := own.Status.Applied; a != nil && a.History == h.Spec.ID && a.ResourceVersion == hosts.ResourceVersion {
		return nil
	}
	own.Status.Applied = &ovnv1alpha1.ForwarderTable{History: h.Spec.ID, ResourceVersion: hosts.ResourceVersion}
	return client.IgnoreNotFound(c.Status().Update(ctx, own))
}

// Stopped says whether it learned that it has no object.
func (f *Forwarder) Stopped() bool {
	f.n.mu.Lock()
	defer f.n.mu.Unlock()
	return f.stopped
}

// Life is that of the store which its table is of.
func (f *Forwarder) Life() string {
	f.n.mu.Lock()
	defer f.n.mu.Unlock()
	return f.life
}

// lets says whether it passes on what a host sends from these ports.
func (f *Forwarder) lets(h *Host, address string, port int32) bool {
	for _, th := range f.hosts {
		if th.Spec.Address == h.address && th.Spec.Number == h.number && h.number != 0 && len(th.Spec.DroppedFor) == 0 {
			return owns(f.ports[th.Name], address, port)
		}
	}
	return false
}

// balancer is the one with an address, unless an interface has that alone.
func (f *Forwarder) balancer(address string) *dataplanev1alpha1.BalancerStateSpec {
	if _, _, ok := f.finds(address, ownPort); ok {
		return nil
	}
	for _, b := range f.lists {
		if slices.Contains(b.Addresses, address) {
			return &b
		}
	}
	return nil
}

// hostOf is that of a target, if nobody drops it.
func (f *Forwarder) hostOf(t dataplanev1alpha1.BalancerTarget) *dataplanev1alpha1.TunnelHost {
	for i := range f.hosts {
		if th := &f.hosts[i]; t.Host != "" && th.Name == t.Host && len(th.Spec.DroppedFor) == 0 && th.Spec.Number != 0 {
			return th
		}
	}
	return nil
}

// finds is where it sends what comes from outside, but for a load balancer. A whole address is at the host where it is open, and of several at that with the highest giving.
func (f *Forwarder) finds(address string, port int32) (to string, number int32, ok bool) {
	last := int64(-1)
	for _, th := range f.hosts {
		if len(th.Spec.DroppedFor) > 0 || th.Spec.Number == 0 || f.ports[th.Name] == nil {
			continue
		}
		for _, x := range f.ports[th.Name].Spec.Pieces {
			whole := x.Ports == dataplane.AllPorts
			if x.Balancer == "" && x.Address == address && x.First <= port && port < x.First+x.Ports && x.Giving > last && (!whole || x.State == dataplanev1alpha1.PieceOpen) {
				to, number, ok, last = th.Spec.Address, th.Spec.Number, true, x.Giving
			}
		}
	}
	return to, number, ok
}

func owns(s *dataplanev1alpha1.HostPorts, address string, port int32) bool {
	return s != nil && slices.ContainsFunc(s.Spec.Pieces, func(x dataplanev1alpha1.HostPiece) bool {
		return x.Address == address && x.First <= port && port < x.First+x.Ports
	})
}

// Check says what is wrong in the state itself: ports that two have at the same time, of which one record has to know, and numbers that two
// machines have.
func Check(ctx context.Context, c client.Client) error {
	ports, records, hosts := &dataplanev1alpha1.HostPortsList{}, &recordv1alpha1.AddressPortsList{}, &dataplanev1alpha1.TunnelHostList{}
	for _, l := range []client.ObjectList{ports, records, hosts} { // the record last, and it only ever has more than the hosts
		if err := c.List(ctx, l); err != nil {
			return err
		}
	}
	type at struct {
		address string
		cell    int32
	}
	who, numbers := map[at]string{}, map[int32]string{}
	alone, shared := map[string]string{}, map[string]string{} // several hosts may have a whole address, but then nobody has some of its ports
	for _, s := range ports.Items {
		for _, x := range s.Spec.Pieces {
			if of := map[bool]map[string]string{true: alone, false: shared}[x.Ports == dataplane.AllPorts]; of[x.Address] == "" {
				of[x.Address] = s.Name
			}
			if a, b := alone[x.Address], shared[x.Address]; a != "" && b != "" {
				return fmt.Errorf("%s has all of %s, and %s some of its ports", a, x.Address, b)
			}
			if x.Ports == dataplane.AllPorts {
				continue
			}
			for i := x.First; i < x.First+x.Ports; i += dataplane.SmallestPiece {
				if other, taken := who[at{x.Address, i}]; taken {
					return fmt.Errorf("%s port %d is at %s and at %s", x.Address, i, other, s.Name)
				}
				who[at{x.Address, i}] = s.Name
			}
		}
	}
	for _, th := range hosts.Items {
		for _, number := range []int32{th.Spec.Number, th.Spec.ForwarderNumber} {
			if other, taken := numbers[number]; taken && number != 0 {
				return fmt.Errorf("%s and %s have the number %d", other, th.Name, number)
			}
			numbers[number] = th.Name
		}
	}
	return nil
}
