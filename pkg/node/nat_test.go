// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// kernel is a Translator without a kernel. It checks that all it is told is in the record on the disk, that nothing it still translates is
// closed there, and that no connection of a VM that is there ends.
type kernel struct {
	t      *testing.T
	dir    string
	boot   string
	out    []netip.Addr
	own    []netip.Addr
	before bool
	rules  []nat.Mapping
	wants  nat.State // the last one
	closes bool      // the provider has a piece closed, so connections of a VM that is there may end
	fails  error
	stays  error           // the rules are written, and the connections do not end
	heard  func(nat.State) // for a test that waits
	takes  time.Duration   // how long the connections take to end
	ended  time.Duration   // when they had, the first time that it took long
	open   []conn
	whole  int // how often somebody counted all
}

// never are the VPCs of which nothing leaves by the host.
func never(of nat.State) []int {
	return slices.DeleteFunc(slices.Clone(of.VPCs), func(v int) bool {
		return slices.ContainsFunc(of.Mappings, func(m nat.Mapping) bool { return m.VPC == v && !m.Public })
	})
}

// conn is a connection to a destination, by a block.
type conn struct {
	from nat.From
	by   nat.Block
	to   int
}

func (k *kernel) Host(context.Context) (nat.Host, error) {
	return nat.Host{Out: k.out, Own: append(slices.Clone(k.out), k.own...)}, k.fails
}

func (k *kernel) Found(context.Context) (blocks []nat.Block, before bool, err error) {
	for _, m := range k.rules {
		blocks = append(blocks, m.Block)
	}
	return blocks, k.before, nil
}

func (k *kernel) Apply(_ context.Context, want nat.State) error {
	k.t.Helper()
	r, err := loadRecord(k.dir, k.boot)
	must(k.t, err)
	for _, m := range want.Mappings {
		piece := r != nil && slices.ContainsFunc(r.Ports.open(), func(x piece) bool {
			l, ok := x.lease()
			return ok && l.Block == m.Block && (l.Rests == m.Rests || m.Rests) && m.Public && m.In == (m.Whole() && !x.Coming)
		})
		if !piece && (r == nil || r.NAT == nil || !slices.ContainsFunc(r.NAT.Taken(), func(l nat.Lease) bool {
			return l.Block == m.Block && r.NAT.Numbers[l.VPC] == m.VPC && l.Rests == m.Rests
		})) {
			k.t.Errorf("%+v is translated, and the record on the disk does not have it", m)
		}
	}
	k.notClosed(r)
	if k.fails != nil {
		return k.fails
	}
	k.before, k.rules, k.wants = true, want.Mappings, want
	if k.heard != nil {
		k.heard(want)
	}
	if time.Sleep(k.takes); k.takes > 0 && k.ended == 0 {
		k.ended, err = uptime()
		must(k.t, err)
	}
	if k.stays != nil {
		return k.stays
	}
	k.open = slices.DeleteFunc(k.open, func(c conn) bool {
		by, there := false, false
		for _, m := range k.rules {
			by = by || m.From() == c.from && m.Block == c.by
			there = there || m.From() == c.from
		}
		if !by && there && !k.closes {
			k.t.Errorf("%+v ends, and its VM is there", c)
		}
		return !by
	})
	return nil
}

// notClosed: what the record says is closed, others may get, so none of it is translated any more.
func (k *kernel) notClosed(r *record) {
	k.t.Helper()
	if r == nil || r.Ports == nil {
		return
	}
	for _, m := range k.rules {
		is := func(address string, first int32) bool {
			return address == m.Address.String() && first == int32(m.First)
		}
		if slices.ContainsFunc(r.Ports.Closed, func(x v1alpha1.ClosedPiece) bool { return is(x.Address, x.First) }) &&
			!slices.ContainsFunc(r.Ports.Open, func(x piece) bool { return is(x.Address, x.First) }) {
			k.t.Errorf("the record on the disk says that %s is closed, and it is translated", m.Block)
		}
	}
}

// connect opens a connection as nftables would: the first free port of one of the blocks that take new ones. False: there is none.
func (k *kernel) connect(from nat.From, to int) bool {
	k.t.Helper()
	for _, m := range k.rules {
		if m.From() != from || m.Rests {
			continue
		}
		n := 0
		for _, c := range k.open {
			if c.by == m.Block && c.from != from {
				k.t.Fatalf("%+v goes by %s, and so does %+v", from, m.Block, c)
			}
			if c.by == m.Block && c.to == to {
				n++
			}
		}
		if n < m.Size() {
			k.open = append(k.open, conn{from, m.Block, to})
			return true
		}
	}
	return false
}

func (k *kernel) Busy(context.Context) (all []nat.From, err error) {
	for _, c := range k.open {
		if !slices.Contains(all, c.from) {
			all = append(all, c.from)
		}
	}
	return all, k.fails
}

func (k *kernel) Use(_ context.Context, of []nat.From) (nat.Use, error) {
	u, n := nat.Use{Most: map[nat.From]int{}, Open: map[nat.Block]int{}, Full: map[nat.Block]int{}}, map[conn]int{}
	if of == nil {
		k.whole++
	}
	for _, c := range k.open {
		if of != nil && !slices.Contains(of, c.from) {
			continue
		}
		u.Open[c.by]++
		n[c]++
		u.Full[c.by] = max(u.Full[c.by], n[c])
		c.by = nat.Block{}
		n[c]++
		u.Most[c.from] = max(u.Most[c.from], n[c])
	}
	return u, k.fails
}

func (k *kernel) Remove(ctx context.Context) error {
	err := k.Apply(ctx, nat.State{})
	k.before = k.before && err != nil
	return err
}

// waysHost is a Node of which only the way out works.
type waysHost struct {
	*Node
	*kernel
	cfg Config
	vms map[string]vmOfWays
	// isolated are the VPCs that have no way out.
	isolated map[types.UID]bool
	// dedicated are those that leave by pieces, and says what the provider gives of these.
	dedicated map[types.UID]bool
	says      *v1alpha1.HostPortsSpec
	hosts     map[string]v1alpha1.TunnelHostSpec
	between   func() // while the agent waits for OVN
	// comes are the VMs that are about to come with a live move.
	comes map[string]bool
}

type vmOfWays struct {
	vpc     types.UID
	address string
}

// newWaysHost is a host with two blocks, for IPv4 only.
func newWaysHost(t *testing.T) *waysHost {
	dir := t.TempDir()
	h := &waysHost{kernel: &kernel{t: t, dir: dir, boot: "one", out: []netip.Addr{netip.MustParseAddr("203.0.113.1")}}, vms: map[string]vmOfWays{}, isolated: map[types.UID]bool{}}
	h.cfg = Config{Host: "c.h", StateDir: dir, Taps: noOVN{map[string]bool{}}, BootID: func() (string, error) { return h.boot, nil }, Translator: h.kernel,
		NAT: nat.Config{Interface: "out", First: 40000, Last: 40127, StartPorts: 64, MaxPorts: 1024, VMsPerHost: 2, Wait: time.Hour, Idle: 5 * time.Minute}}
	h.restart()
	return h
}

func (h *waysHost) restart() {
	h.t.Helper()
	n, err := New(h.cfg)
	must(h.t, err)
	h.Node = n
}

// pass is what the agent does with each change, and what it says after it.
func (h *waysHost) pass() (v1alpha1.WayOutStatus, ovnlocal.State) {
	h.t.Helper()
	want := ovnlocal.State{VPCs: map[types.UID]ovnlocal.VPC{}, Taps: map[string]string{}, Hosts: h.hosts}
	for id, vm := range h.vms {
		if want.VPCs[vm.vpc].Endpoints == nil {
			v := ovnlocal.VPC{Endpoints: map[string]v1alpha1.EndpointSpec{}}
			if !h.isolated[vm.vpc] {
				v.NAT = v1alpha1.NATShared
			}
			if h.dedicated[vm.vpc] {
				v.NAT = v1alpha1.NATDedicated
			}
			want.VPCs[vm.vpc] = v
		}
		i, _, _ := strings.Cut(id, "#")
		at := &v1alpha1.Place{Host: "c.h", Attachment: id}
		if h.comes[id] {
			at = &v1alpha1.Place{Host: "a.h", Attachment: "there"}
			next := h.rec.clone()
			next.Attachments[id] = attachment{Context: ovncontext.Context{Interface: ovncontext.Numbered{UID: types.UID("i-" + i)}}, Moved: true}
			must(h.t, h.commitLocked(next))
		}
		want.VPCs[vm.vpc].Endpoints["i-"+i] = v1alpha1.EndpointSpec{VPC: vm.vpc, Addresses: []string{vm.address}, Place: at}
		want.Taps[id] = "tap-" + id
	}
	want.Public.Host = publicPort("c.h", want, byForwarder(h.says, h.rec.Ports))
	if w := h.beginWays(h.t.Context(), &want, h.says); w != nil {
		if h.between != nil {
			h.between()
		}
		h.finishWays(h.t.Context(), w)
	}
	if h.wayOut == nil {
		return v1alpha1.WayOutStatus{}, want
	}
	return *h.wayOut, want
}

// has checks which VMs have a block that is translated.
func (h *waysHost) has(ids ...string) {
	h.t.Helper()
	says, want := h.pass()
	for id, vm := range h.vms {
		number := h.rec.NAT.Numbers[vm.vpc]
		has := slices.ContainsFunc(h.rules, func(m nat.Mapping) bool { return m.VPC == number && m.Inner.String() == vm.address })
		lacks := slices.ContainsFunc(says.Without, func(w v1alpha1.WithoutWayOut) bool { return w.Attachment == id })
		if has != slices.Contains(ids, id) || lacks != (!has && !h.isolated[vm.vpc]) {
			h.t.Errorf("%s has a way out: %v. The host says that it has none: %v", id, has, lacks)
		}
		if has && want.VPCs[vm.vpc].WayOut != number || h.isolated[vm.vpc] && want.VPCs[vm.vpc].WayOut != 0 {
			h.t.Errorf("the VPC of %s has the port %d, not %d", id, want.VPCs[vm.vpc].WayOut, number)
		}
	}
}

// over ends all waits.
func (h *waysHost) over() {
	r := h.rec.NAT.Clone()
	r.Expire(1<<62, 0)
	must(h.t, h.keepWays(r, h.rec.Ports))
}

// starts a VM. After a # in its id is the number of the run, and what is before stays the same.
func (h *waysHost) starts(id string, vpc types.UID) {
	i, _, _ := strings.Cut(id, "#")
	h.vms[id] = vmOfWays{vpc, "10.0.0." + i}
}

// A block is free for others only once its rules and connections are gone, and the wait is over.
func TestBlockGoesOn(t *testing.T) {
	h := newWaysHost(t)
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	delete(h.vms, "1")
	h.starts("3", "w")
	h.fails = errors.New("nft does not work")
	if says, _ := h.pass(); !strings.Contains(says.Message, "nft does not work") {
		t.Errorf("the host says %q", says.Message)
	}
	if n := len(h.rec.NAT.Taken()); n != 2 {
		t.Errorf("the rules are as they were, and %d blocks are taken", n)
	}
	h.restart() // it knows nothing of the failure
	h.pass()
	h.fails = nil
	h.has("2") // the block waits for v
	h.restart()
	h.has("2")
	h.over()
	h.has("2", "3")
}

// A VM that starts again gets its block back at once. Another one waits, also of the same VPC, and gets one by itself.
func TestWhoGetsABlockAtOnce(t *testing.T) {
	h := newWaysHost(t)
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	was := h.rules
	delete(h.vms, "1")
	h.starts("3", "v")
	h.has("2")
	h.starts("1#2", "v")
	h.has("1#2", "2")
	for _, m := range was {
		if !slices.Contains(h.rules, m) {
			t.Errorf("%+v is not translated any more, but %+v", m, h.rules)
		}
	}
	delete(h.vms, "1#2")
	h.has("2")
	h.over()
	h.has("2", "3")
}

// The host lost its record, but not its rules: nobody gets anything before the wait is over.
func TestRecordIsLost(t *testing.T) {
	h := newWaysHost(t)
	h.starts("1", "v")
	h.has("1")
	h.dir = t.TempDir()
	h.cfg.StateDir = h.dir
	h.restart()
	h.has()
	if len(h.rules) > 0 {
		t.Errorf("%v is translated", h.rules)
	}
	h.over()
	h.has("1")
	// A new host has nothing to wait for.
	h = newWaysHost(t)
	h.starts("1", "v")
	h.has("1")
}

// The host starts again. Its kernel has forgotten everything, and only the record knows who had a block.
func TestWaysAfterAReboot(t *testing.T) {
	h := newWaysHost(t)
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	h.boot, h.before, h.rules, h.vms = "two", false, nil, map[string]vmOfWays{}
	h.restart()
	h.starts("3", "w")
	h.has()
	h.starts("4", "v")
	h.has()
	h.starts("1#2", "v")
	h.has("1#2")
	delete(h.vms, "4")
	h.over()
	h.has("1#2", "3")
}

func TestWaysSwitchedOff(t *testing.T) {
	h := newWaysHost(t)
	h.starts("1", "v")
	h.starts("2", "v")
	h.has("1", "2")
	on := h.cfg.NAT
	h.cfg.NAT = nat.DefaultConfig
	h.restart()
	// The disk is full for a moment: the next pass has to give the blocks back.
	h.Node.cfg.StateDir = filepath.Join(h.dir, "full")
	if h.pass(); !h.unsure {
		t.Error("nothing was written, and nobody tries again")
	}
	h.Node.cfg.StateDir = h.dir
	says, want := h.pass()
	if all := h.rec.NAT.Taken(); len(all) > 0 {
		t.Errorf("it is off, and these are taken: %v", all)
	}
	if h.before || len(h.rules) > 0 || want.VPCs["v"].WayOut != 0 || says.Message != "it is switched off" || len(says.Blocks) > 0 {
		t.Errorf("it is off, and there is %v, the port %d and %+v", h.rules, want.VPCs["v"].WayOut, says)
	}
	h.has() // and both are told so
	for _, w := range says.Without {
		if w.Reason != v1alpha1.WayOutNotOffered {
			t.Errorf("the reason is %s", w.Reason)
		}
	}
	// Who has no NATGateway is told nothing.
	h.isolated["v"] = true
	if h.pass(); h.wayOut != nil {
		t.Errorf("the host says %+v", h.wayOut)
	}
	h.isolated["v"] = false
	// On again: the waits go on.
	h.cfg.NAT, h.vms = on, map[string]vmOfWays{}
	h.restart()
	h.starts("3", "w")
	h.has()
	h.over()
	h.has("3")
	// Off, and all waits are over: the record is as before.
	h.cfg.NAT = nat.DefaultConfig
	h.restart()
	h.pass()
	h.over()
	if h.pass(); h.rec.NAT != nil {
		t.Errorf("the record is %+v", h.rec.NAT)
	}
}

func TestAddressesOfTheHost(t *testing.T) {
	h := newWaysHost(t)
	h.starts("1", "v")
	h.has("1")
	// An error while the host is asked changes nothing for who has a block.
	h.fails = errors.New("the kernel does not answer")
	if _, want := h.pass(); want.VPCs["v"].WayOut == 0 || len(h.rules) != 1 {
		t.Error("after an error the VPC has no way out any more")
	}
	h.fails = nil
	// The host has another address outside. The VM gets a block of that.
	h.out = []netip.Addr{netip.MustParseAddr("203.0.113.9")}
	h.has("1")
	if h.rules[0].Address != h.out[0] {
		t.Errorf("it is translated to %s, which is not the host's any more", h.rules[0].Address)
	}
	// Too few blocks: who has one keeps it.
	h.cfg.NAT.VMsPerHost = 3
	h.restart()
	h.starts("2", "v")
	h.has("1")
	if says, _ := h.pass(); !strings.Contains(says.Message, "vmsPerHost 2") {
		t.Errorf("the host says %q", says.Message)
	}
}

// As long as the connections of a VM do not end, its block is not free, and its wait does not begin. Else the wait may be over
// while the outside still reaches the VM that gets the block next.
func TestConnectionsDoNotEnd(t *testing.T) {
	h := newWaysHost(t)
	h.cfg.NAT.Wait = time.Second
	h.restart()
	h.vms["a"], h.vms["b"] = vmOfWays{"one", "10.0.0.5"}, vmOfWays{"one", "10.0.0.6"}
	h.has("a", "b")
	delete(h.vms, "a")
	delete(h.vms, "b")
	h.vms["c"] = vmOfWays{"two", "10.0.0.5"}
	h.stays = errors.New("the connections do not end")
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		h.has()
	}
	if n := len(h.rec.NAT.Taken()); n != 2 {
		t.Errorf("%d blocks are taken", n)
	}
	h.stays = nil
	h.takes = 3 * time.Second // longer than the wait, and than what is rounded up
	h.has()                   // the wait begins when they have ended
	h.takes = 0
	for _, l := range h.rec.NAT.Leases {
		if time.Duration(l.Freed)*time.Second < h.ended {
			t.Errorf("the wait of %s began before its connections had ended", l)
		}
	}
	time.Sleep(3 * time.Second)
	h.has("c")
}

// Only a VPC of which the provider says so gets out. When that comes, it is in effect at once, and when it goes, the rules
// and the port go with it, and the blocks wait as those of a VM that went.
func TestIsolatedVPC(t *testing.T) {
	h := newWaysHost(t)
	h.isolated["v"] = true
	h.starts("1", "v")
	h.starts("2", "w")
	h.has("2")
	if n := h.rec.NAT.Numbers["v"]; n != 0 {
		t.Errorf("it has the number %d", n)
	}
	h.isolated["v"] = false
	h.has("1", "2")
	h.isolated["v"] = true
	h.has("2")
	h.starts("3", "w")
	h.has("2") // the block waits
	h.isolated["v"] = false
	h.has("1", "2") // for whom it was
	h.isolated["v"] = true
	h.has("2")
	// The port goes also if the rules do not.
	h.isolated["w"], h.fails = true, errors.New("nft does not work")
	if _, want := h.pass(); want.VPCs["w"].WayOut != 0 {
		t.Error("it is isolated, and has a port")
	}
	h.isolated["w"], h.fails = false, nil
	h.has("2")
	h.over()
	h.has("2", "3")

	// One that this agent does not know is no way out either.
	want := ovnlocal.State{VPCs: map[types.UID]ovnlocal.VPC{"v": {VPCStateSpec: v1alpha1.VPCStateSpec{NAT: "Later"},
		Endpoints: map[string]v1alpha1.EndpointSpec{"i": {VPC: "v", Place: &v1alpha1.Place{Host: "c.h", Attachment: "a"}}}}}, Taps: map[string]string{"a": "tap-a"}}
	if all := h.leavers(want, nil); len(all) > 0 {
		t.Errorf("%+v gets out", all[0])
	}
}

// A host that has no address of a family for VMs, or does not forward it, says so to those that have a NATGateway.
func TestNotOffered(t *testing.T) {
	h := newWaysHost(t) // for IPv4 only
	h.starts("1", "v")
	h.vms["6"] = vmOfWays{"v", "fd00::6"}
	is := func(want ...v1alpha1.WithoutWayOut) {
		t.Helper()
		if says, _ := h.pass(); !slices.Equal(says.Without, want) {
			t.Errorf("the host says %+v, not %+v", says.Without, want)
		}
	}
	six := v1alpha1.WithoutWayOut{Endpoint: "i-6", Family: "IPv6", Attachment: "6", Reason: v1alpha1.WayOutNotOffered}
	is(six)
	was := h.out
	h.out, h.own = nil, was // it does not forward any more, and has its address
	is(v1alpha1.WithoutWayOut{Endpoint: "i-1", Family: "IPv4", Attachment: "1", Reason: v1alpha1.WayOutNotOffered}, six)
	h.out, h.own = was, nil
	is(six)
	h.fails = errors.New("the kernel does not answer") // then nobody knows
	is()
}
