// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package node is the agent of a host. It follows what the provider says, has ovnlocal bring the host's
// OVN to it, says what is in effect and which ports are closed, and is the NetworkPlugin that core
// attaches the interfaces of VMs with.
//
// Attach makes a tap that is closed. It opens when the Endpoint of the interface names this host and this
// attachment, which comes with the watch. An order to close a port waits for nothing of all that.
package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Local is the OVN of the host (ovnlocal.Local).
type Local interface {
	Apply(ctx context.Context, want ovnlocal.State) (ovnlocal.Mistakes, error)
	Filled(ctx context.Context) error
	Settled(ctx context.Context) error
	Unlimited(ctx context.Context) (string, error)
	Close(ctx context.Context, attachment, tap string) error
	Health(ctx context.Context) ([]v1alpha1.Checked, error)
	Answers(ctx context.Context) error
}

// Taps are the agent's taps. Their names begin with TapPrefix.
type Taps interface {
	// Ensure makes a tap, down, unless it is there.
	Ensure(name string, mtu int32) error
	Delete(name string) error
	List() ([]string, error)
	// InUse says whether a VM has it open.
	InUse(name string) (bool, error)
}

// Config is what a Node needs.
type Config struct {
	// Host is the name of the HostState and the TunnelHost: <cell>.<host>.
	Host string
	// TunnelAddress is where the other hosts send to.
	TunnelAddress string
	// StateDir has node.json. It has to outlive the agent.
	StateDir string
	// API is the provider's API server, with the host's own certificate.
	API client.WithWatch
	// Connect returns the OVN of the host. It is called again until it does.
	Connect func(ctx context.Context) (Local, error)
	Taps    Taps
	// Table keeps the host's table of connections as it should be (ConnectionTable). It is called again and again. nil:
	// leave it alone.
	Table func() error
	// Connections is how full that table is, for the metrics (Connections). nil: they do not say.
	Connections func() (taken, all int, err error)
	// Filled is a file that is made once OVN's databases have everything, or "". If they began empty,
	// ovn-controller may start only then: else it takes away the flows of running VMs. The file has to
	// go with the databases.
	Filled string
	// NAT says how VMs get out of their VPCs, and Translator does it. nil: they do not.
	NAT        nat.Config
	Translator nat.Translator
	// Renew is how often the host gives a sign of life. It has to be well below the time without contact
	// after which the provider gives a host up.
	Renew time.Duration
	// Repair is how often everything is compared and corrected when nothing changes.
	Repair time.Duration
	Limits Limits
	// Help is for how long a VM that came with a live move gets help for its open TCP connections (ovnlocal.Help).
	// Default 5 minutes.
	Help time.Duration
	// Patience is how long OVN and Open vSwitch have to follow a change. After that the host says that
	// it is not ready, and tries again.
	Patience time.Duration
	// Look asks the forwarders with these numbers whether they answer through the tunnel, and returns those that do. After
	// retry it asks those again that did not. It is called again and again. nil: all of them count as well.
	Look func(ctx context.Context, forwarders []int32, retry time.Duration) ([]int32, error)
	// Probes are these looks. Default DefaultProbes.
	Probes Probes
	// Forwarder says which port edge0 has, if this machine is a forwarder too. nil: it is none.
	Forwarder func() ovnlocal.PublicPort
	// BootID names this boot of the host. Default: the kernel's.
	BootID func() (string, error)
	Log    logr.Logger
}

// Limits are how much a VM may send through each of its interfaces: a base for each of its vCPUs, up to a
// ceiling. A base of 0 is no limit.
type Limits struct {
	MbitsPerVCPU, MbitsMax       int // a second
	KpacketsPerVCPU, KpacketsMax int // 1000 packets, a second
	ConnectionsPerVCPU           int
	ConnectionsMax               int
}

// DefaultLimits limit the bandwidth and the connections. With a limit, the kernel walks through all connections
// of a VM for each new one, so the ceiling is not higher. They do not limit packets: a limit that protects the host from a flood of
// new flows would slow down a busy VM too (docs/how-it-works/limits.md).
var DefaultLimits = Limits{MbitsPerVCPU: 1000, MbitsMax: 10_000, ConnectionsPerVCPU: 8000, ConnectionsMax: 32_000}

// Check says what is wrong with them.
func (l Limits) Check() error {
	for _, k := range [][2]int{{l.MbitsPerVCPU, l.MbitsMax}, {l.KpacketsPerVCPU, l.KpacketsMax}, {l.ConnectionsPerVCPU, l.ConnectionsMax}} {
		if k[0] < 0 || k[0] > k[1] && k[0] != 0 {
			return fmt.Errorf("a limit of %d for each vCPU needs a ceiling of at least that, and it is %d", k[0], k[1])
		}
		if k[1] > ovnlocal.MaxLimit {
			return fmt.Errorf("a ceiling of %d is more than Open vSwitch can count: %d", k[1], ovnlocal.MaxLimit)
		}
	}
	return nil
}

// of is the limit of a VM. One whose vCPUs are not known counts as one with a single vCPU.
func (l Limits) of(milliCPU int64) ovnlocal.Limit {
	if milliCPU <= 0 {
		milliCPU = 1000
	}
	rate := func(base, ceiling int) int {
		if base == 0 {
			return 0
		}
		return int(max(1, min(int64(base)*milliCPU/1000, int64(ceiling)))) // 0 would be no limit
	}
	return ovnlocal.Limit{Mbits: rate(l.MbitsPerVCPU, l.MbitsMax), Kpackets: rate(l.KpacketsPerVCPU, l.KpacketsMax), Connections: rate(l.ConnectionsPerVCPU, l.ConnectionsMax)}
}

// bell wakes a loop up. Rung many times, it wakes it once.
type bell chan struct{}

func (b bell) ring() {
	select {
	case b <- struct{}{}:
	default:
	}
}

// effect is a state that the kernel goes by.
type effect struct {
	changes, taps uint64
	vpcs          map[types.UID]ovnlocal.VPC
	broken        map[types.UID]error // those of vpcs that could not be written
	// ports: the host has all that its HostPorts says, and nothing else of that kind. portsAt is their generation.
	ports   bool
	portsAt int64
}

// Node is the agent.
type Node struct {
	networkpluginv1alpha1.UnimplementedNetworkPluginServer
	cfg    Config
	follow *follower

	work, orders, news bell

	// mu is for what follows. It is never held while OVN or the API server is waited for.
	mu    sync.Mutex
	local Local
	noOVN error // why there is no local
	rec   *record
	// lost says why there is no record of this boot, though the host has taps of it.
	lost error
	// taps counts the changes of the record that Apply has to see.
	taps    uint64
	effect  *effect
	applied *v1alpha1.Version
	// trouble is why the host is not ready.
	trouble string
	// starts is until when the agent may take to find out how the host is. Zero: it has.
	starts time.Time
	// flaw is what is wrong with single VPCs or VMs. The host is ready all the same.
	flaw string
	// leftOut are the rules of groups that are not in effect here, and refused the load balancers.
	leftOut []v1alpha1.LeftOut
	refused []types.UID
	// checked is which health checks the VMs of this host pass.
	checked []v1alpha1.Checked
	// wayOut is what there is to say of the way out. waysKnown: what was translated before the agent started is in the record.
	wayOut    *v1alpha1.WayOutStatus
	counts    []wayCounts     // the same in numbers, for each family
	by        map[string]bool // the forwarders, and whether each answers
	waysKnown bool
	// blocks is for what follows, and is held while blocks of ports are given out, taken back and translated. It is not held while
	// OVN is waited for: then VMs may need more too. Take it before mu.
	blocks sync.Mutex
	// way is the last pass that gave out blocks. unsure: what is translated may not be what the record says.
	way    *ways
	unsure bool
	// looked is what the looks at the connections found, and blind why the last one found nothing.
	looked map[side]look
	shares map[nat.Block]int // of new connections, for those that have several blocks
	blind  error
	// answers is how the forwarders answer, by their numbers. Nil: nobody looked yet.
	answers map[int32]*steady
	// asked are the interfaces that need more pieces. Also for mu.
	asked []v1alpha1.PortsNeed
	// turned is closed, and replaced, when effect or trouble changes.
	turned chan struct{}
	// closing are the orders to close that are being carried out.
	closing map[string]bool
	// unclosed is why pieces that have to be closed may still be open, or nil.
	unclosed error
	// over are attachments that were closed, and that the record keeps from every later State.
	over []string
	// begun is the UID of the HostState, once a state is in effect in which this host is dropped for it: so
	// it closed each port which that state does not name.
	begun types.UID
}

// New reads the record. It changes nothing on the host yet.
func New(cfg Config) (*Node, error) {
	for d, def := range map[*time.Duration]time.Duration{&cfg.Renew: 4 * time.Second, &cfg.Repair: 10 * time.Second, &cfg.Patience: 30 * time.Second, &cfg.Help: 5 * time.Minute} {
		if *d <= 0 {
			*d = def
		}
	}
	if cfg.Probes == (Probes{}) {
		cfg.Probes = DefaultProbes
	}
	if cfg.BootID == nil {
		cfg.BootID = bootID
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	n := &Node{
		cfg: cfg, work: make(bell, 1), orders: make(bell, 1), news: make(bell, 1),
		trouble: "the agent starts", noOVN: errors.New("the agent is not connected to OVN yet"), turned: make(chan struct{}), closing: map[string]bool{},
		starts: time.Now().Add(cfg.Patience),
	}
	n.follow = &follower{host: cfg.Host, api: cfg.API, changed: n.work.ring, orders: n.orders.ring}
	boot, err := cfg.BootID()
	if err != nil {
		return nil, err
	}
	if n.rec, err = loadRecord(cfg.StateDir, boot); err != nil {
		return nil, err
	}
	if n.rec == nil {
		// A first start, or the record is gone. Then a tap may be that of a running VM, and nobody knows
		// whether its port was ordered to close.
		n.rec = newRecord(boot)
		switch taps, err := cfg.Taps.List(); {
		case err != nil:
			return nil, err
		case len(taps) > 0:
			n.lost = fmt.Errorf("%s is gone, and the host has the taps %s: move its VMs away and restart the host", recordFile(cfg.StateDir), strings.Join(taps, ", "))
			n.trouble = n.lost.Error()
		default:
			err = n.rec.save(cfg.StateDir)
			if err != nil {
				return nil, err
			}
		}
	}
	return n, nil
}

// Run does the work until ctx ends. Then everything on the host stays as it is.
func (n *Node) Run(ctx context.Context) {
	n.follow.run(ctx)
	var wg sync.WaitGroup
	for _, loop := range []func(context.Context){n.connect, n.obeyAlways, n.applyAlways, n.growAlways, n.lookAlways, n.checkAlways, n.reportAlways} {
		wg.Go(func() { loop(ctx) })
	}
	wg.Wait()
}

// wait returns false if ctx ended before d.
func wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (n *Node) connect(ctx context.Context) {
	for {
		try, cancel := context.WithTimeout(ctx, n.cfg.Patience)
		l, err := n.cfg.Connect(try)
		cancel()
		if err == nil {
			n.mu.Lock()
			n.local = l
			n.mu.Unlock()
			n.work.ring()
			n.orders.ring()
			return
		}
		n.mu.Lock()
		n.noOVN = err
		n.mu.Unlock()
		if !wait(ctx, time.Second) {
			return
		}
	}
}

// ovn returns the OVN of the host, if it is there yet.
func (n *Node) ovn() (Local, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.local == nil {
		return nil, n.noOVN
	}
	return n.local, nil
}

// say sets why the host is not ready, or "".
func (n *Node) say(trouble string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.lost != nil {
		trouble = n.lost.Error()
	}
	if trouble == "" {
		n.starts = time.Time{}
	}
	if trouble == n.trouble {
		return
	}
	if n.trouble = trouble; trouble != "" {
		n.cfg.Log.Info("not ready", "reason", trouble)
	} else {
		n.cfg.Log.Info("ready")
	}
	n.turnLocked()
	n.news.ring()
}

// startsLocked is how long the agent may still take to find out how the host is. Until then it says nothing of that: what the last
// agent set up works on. After a reboot nothing does, but then no VM runs either, and one that comes waits in Attach.
func (n *Node) startsLocked() time.Duration {
	if n.lost != nil {
		return 0
	}
	return time.Until(n.starts)
}

// ready says why the host is not ready. While the agent starts, it finds that out first: core takes a No for its answer until it asks
// again, and a cell without another host gives a VM away for it.
func (n *Node) ready(ctx context.Context) error {
	for {
		n.mu.Lock()
		trouble, turned, left := n.trouble, n.turned, n.startsLocked()
		n.mu.Unlock()
		if trouble == "" {
			return nil
		}
		if left <= 0 || ctx.Err() != nil {
			return errors.New(trouble)
		}
		select {
		case <-turned:
		case <-ctx.Done():
		case <-time.After(left):
		}
	}
}

func (n *Node) turnLocked() {
	close(n.turned)
	n.turned = make(chan struct{})
}

// commitLocked writes a changed record to the disk, and then goes by it.
func (n *Node) commitLocked(next *record) error {
	if hs := n.follow.hostState(); hs != nil { // else nobody knows what is ordered
		next.tidy(hs.Spec.Close)
	}
	if reflect.DeepEqual(next, n.rec) {
		return nil
	}
	if n.lost == nil { // else the next start would take it for the whole record
		if err := next.save(n.cfg.StateDir); err != nil {
			return fmt.Errorf("writing the agent's record: %w", err)
		}
	}
	n.rec = next
	return nil
}

// obeyAlways carries out the orders to close.
func (n *Node) obeyAlways(ctx context.Context) {
	for {
		n.follow.tend(ctx)
		n.obey(ctx)
		n.work.ring()
		select {
		case <-ctx.Done():
			return
		case <-n.orders:
		}
	}
}

func (n *Node) obey(ctx context.Context) {
	hs := n.follow.hostState()
	if hs == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.local == nil {
		return
	}
	for _, id := range hs.Spec.Close {
		// The UID of the HostState is no attachment: see begun.
		if types.UID(id) != hs.UID && !n.rec.Closed[id] && !n.closing[id] {
			n.closing[id] = true
			go n.close(ctx, n.local, id)
		}
	}
	n.news.ring()
}

// close closes a port for good, also one that the agent does not know, and writes that down before it says
// so. It tries until it did.
func (n *Node) close(ctx context.Context, local Local, id string) {
	for pause := 50 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		try, cancel := context.WithTimeout(ctx, n.cfg.Patience)
		err := local.Close(try, id, TapName(id))
		cancel()
		if err == nil {
			n.mu.Lock()
			next := n.rec.clone()
			next.Closed[id] = true
			if err = n.commitLocked(next); err == nil {
				delete(n.closing, id)
				n.over = append(n.over, id)
				n.taps++
			}
			n.mu.Unlock()
		}
		if err == nil {
			n.cfg.Log.Info("closed for good", "attachment", id)
			n.news.ring()
			n.work.ring()
			return
		}
		n.cfg.Log.Error(err, "closing a port", "attachment", id)
		if !wait(ctx, pause) {
			return
		}
	}
}

// applyAlways brings OVN to what the provider says: after each change, and every now and then.
func (n *Node) applyAlways(ctx context.Context) {
	repeat(ctx, n.work, n.cfg.Repair, func(due bool) error {
		if due {
			n.compare()
		}
		err := n.apply(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			n.say(err.Error())
			return err
		}
		n.say("")
		// Until what the provider took from this host is closed, it waits for that. The VMs of the host do not.
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.unclosed
	})
}

// compare has the next apply look at everything, also if nothing changed.
func (n *Node) compare() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.taps++
}

// Again has everything looked at now. The forwarder of this machine calls it when its port changed.
func (n *Node) Again() {
	n.compare()
	n.work.ring()
}

// repeat calls f after each ring, and when it is due: every so often, and a second after an error. Rings do not put that
// off: core repeats its calls, and each of them rings, also if nothing changed.
func repeat(ctx context.Context, b bell, every time.Duration, f func(due bool) error) {
	next := time.Now().Add(every)
	for {
		due := false
		select {
		case <-ctx.Done():
			return
		case <-b:
		case <-time.After(time.Until(next)):
			due, next = true, time.Now().Add(every)
		}
		if err := f(due); err != nil {
			if soon := time.Now().Add(min(time.Second, every)); soon.Before(next) {
				next = soon
			}
			// It will not get better within the same moment.
			if !wait(ctx, 100*time.Millisecond) {
				return
			}
		}
	}
}

// filled lets ovn-controller start once OVN's databases have everything. err is that of Apply. Without a bridge there is no flow that
// could get lost, and ovn-controller is who makes it: so it does not wait for the ports.
func filled(ctx context.Context, file string, local Local, err error) error {
	if file == "" || err != nil && !errors.Is(err, ovnlocal.ErrNoBridge) {
		return err
	}
	if not := local.Filled(ctx); not != nil {
		return errors.Join(err, not)
	}
	return errors.Join(err, os.WriteFile(file, nil, 0o600))
}

// apply brings OVN to what the provider says, unless it is there already, and waits until it is in effect.
func (n *Node) apply(ctx context.Context) error {
	local, err := n.ovn()
	if err != nil {
		return err
	}
	s, err := n.follow.see()
	if err != nil {
		return err
	}
	n.mu.Lock()
	want, taps, done, err := n.wantLocked(s)
	n.mu.Unlock()
	if err != nil || done {
		return err
	}
	w := n.beginWays(ctx, &want, s.ports)
	all := ctx
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Patience)
	defer cancel()
	wrong, err := local.Apply(ctx, want)
	n.mu.Lock()
	n.over = slices.Delete(n.over, 0, len(want.Over))
	if err == nil {
		err = n.helpedLocked(want, wrong)
	}
	n.mu.Unlock()
	if err := filled(ctx, n.cfg.Filled, local, err); err != nil {
		return err
	}
	if err := local.Settled(ctx); err != nil {
		return err
	}
	n.finishWays(all, w)
	unlimited, err := local.Unlimited(ctx)
	if err != nil {
		return err
	}
	if n.cfg.Table != nil {
		// The VMs go on without it, but may find the table full.
		if err := n.cfg.Table(); err != nil {
			unlimited = strings.TrimPrefix(unlimited+"; the table of connections is not as it should be: "+err.Error(), "; ")
		}
	}
	n.mu.Lock()
	// What the provider got wrong with a VPC is that VPC's. It has nothing left that the provider took back
	// (ovnlocal.Mistakes), so the version counts as applied: else one VPC would keep all others from
	// getting an address or a number again, and this host from being taken back in.
	n.effect = &effect{changes: s.changes, taps: taps, vpcs: want.VPCs, broken: wrong.VPCs, ports: w.ports, portsAt: s.portsAt}
	if len(s.missing) > 0 { // whose interfaces may have some of them
		n.effect.portsAt = 0
	}
	if n.unclosed = nil; !w.ports && s.ports != nil {
		n.unclosed = cmp.Or(w.err, errors.New("the public ports of this host are not as the provider says"))
	}
	if flaw := flawOf(wrong, unlimited); flaw != n.flaw {
		n.flaw = flaw
		n.cfg.Log.Info("what is wrong with single VPCs or VMs", "now", flaw)
	}
	if !equality.Semantic.DeepEqual(n.leftOut, wrong.LeftOut) {
		n.leftOut = wrong.LeftOut
		n.cfg.Log.Info("what of the groups stays closed, as it needs too many flows", "now", n.leftOut)
	}
	if !slices.Equal(n.refused, wrong.Refused) {
		n.refused = wrong.Refused
		n.cfg.Log.Info("the load balancers that refuse the VMs of this host, as they need too many flows", "now", n.refused)
	}
	if slices.Contains(s.close, string(s.uid)) && s.dropped(n.cfg.Host, string(s.uid)) {
		n.begun = s.uid
	}
	n.turnLocked()
	n.mu.Unlock()
	n.advance(s)
	n.news.ring()
	return n.sweep()
}

func flawOf(m ovnlocal.Mistakes, unlimited string) string {
	var all []string
	for _, uid := range slices.Sorted(maps.Keys(m.VPCs)) {
		all = append(all, fmt.Sprintf("VPC %s cannot be written, so it gets nothing new here: %v", uid, m.VPCs[uid]))
	}
	if m.Ports != nil {
		all = append(all, m.Ports.Error())
	}
	if unlimited != "" {
		all = append(all, unlimited)
	}
	return strings.Join(all, "; ")
}

// wantLocked is what OVN has to have. done: it does, and nothing changed since.
func (n *Node) wantLocked(s *seen) (want ovnlocal.State, taps uint64, done bool, err error) {
	if n.lost != nil {
		return want, 0, false, n.lost
	}
	if a := n.rec.Applied; a != nil && a.History == s.version.History && older(s.version.ResourceVersion, a.ResourceVersion) {
		return want, 0, false, fmt.Errorf("the provider's API is at version %s, and this host has been at %s of the same history: was its store restored from a backup without saying so?", s.version.ResourceVersion, a.ResourceVersion)
	}
	if e := n.effect; e != nil && e.changes == s.changes && e.taps == n.taps && len(s.missing) == 0 {
		return want, 0, true, nil
	}
	want = ovnlocal.State{VPCs: s.vpcs, Hosts: s.hosts, Taps: map[string]string{}, Limits: map[string]ovnlocal.Limit{}, Moved: map[string]ovnlocal.Help{}, Over: slices.Clone(n.over)}
	for _, uid := range s.missing {
		// At the start its rows may be there, of the time before. Later it is as it was, or not there yet.
		if n.effect == nil {
			return want, 0, false, fmt.Errorf("the provider's API did not say everything yet: the VPCs %s are missing", uids(s.missing))
		}
		if v, there := n.effect.vpcs[uid]; there {
			want.VPCs[uid] = v
		}
	}
	want.Public.Host = publicPort(n.cfg.Host, want, byForwarder(s.ports, n.rec.Ports))
	if n.cfg.Forwarder != nil {
		want.Public.Forwarder = n.cfg.Forwarder()
	}
	for id, a := range n.rec.Attachments {
		// The order may be here before the agent began with it, and an Endpoint that still names the
		// attachment comes from another watch.
		if a.MTU > 0 && !n.rec.Closed[id] && !slices.Contains(s.close, id) {
			want.Taps[id], want.Limits[id] = TapName(id), n.cfg.Limits.of(a.MilliCPU)
		}
	}
	return want, n.taps, false, errors.Join(n.helpLocked(want), n.ensureTapsLocked())
}

// helpLocked says of each VM that came with a live move whether its open connections get help. The time
// begins when its port opens.
func (n *Node) helpLocked(want ovnlocal.State) error {
	now, err := uptime()
	if err != nil {
		return err
	}
	next := n.rec
	for id, a := range n.rec.Attachments {
		if !a.Moved || want.Taps[id] == "" {
			continue
		}
		if a.HelpUntil == 0 {
			if p := want.VPCs[a.Context.VPC.UID].Endpoints[string(a.Context.Interface.UID)].Place; p == nil || p.Host != n.cfg.Host || p.Attachment != id {
				continue
			}
			if next == n.rec {
				next = n.rec.clone()
			}
			a.HelpUntil = int64((now + n.cfg.Help).Seconds())
			next.Attachments[id] = a
		}
		switch {
		case int64(now.Seconds()) >= a.HelpUntil:
			want.Moved[id] = ovnlocal.HelpOver
		case a.Helped:
			want.Moved[id] = ovnlocal.HelpGoesOn
		default:
			want.Moved[id] = ovnlocal.HelpBegins
		}
	}
	return n.commitLocked(next)
}

// helpedLocked notes that OVN had the help. From then on only OVN's database knows whether it goes on.
func (n *Node) helpedLocked(want ovnlocal.State, wrong ovnlocal.Mistakes) error {
	next := n.rec
	for id, h := range want.Moved {
		a, there := n.rec.Attachments[id]
		if h != ovnlocal.HelpBegins || !there || wrong.VPCs[a.Context.VPC.UID] != nil {
			continue
		}
		if next == n.rec {
			next = n.rec.clone()
		}
		a.Helped = true
		next.Attachments[id] = a
	}
	return n.commitLocked(next)
}

// ensureTapsLocked makes taps again that somebody deleted.
func (n *Node) ensureTapsLocked() error {
	have, err := n.cfg.Taps.List()
	if err != nil {
		return err
	}
	var errs []error
	for id, a := range n.rec.Attachments {
		if a.MTU > 0 && !slices.Contains(have, TapName(id)) {
			errs = append(errs, n.cfg.Taps.Ensure(TapName(id), a.MTU))
		}
	}
	return errors.Join(errs...)
}

// sweep deletes taps of ours that no attachment has, but for one that a VM has open. Their ports are
// closed.
func (n *Node) sweep() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	taps, err := n.cfg.Taps.List()
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for id := range n.rec.Attachments {
		ours[TapName(id)] = true
	}
	var errs []error
	for _, tap := range taps {
		if ours[tap] {
			continue
		}
		used, err := n.cfg.Taps.InUse(tap)
		if err == nil && !used {
			n.cfg.Log.Info("deleting a tap that nobody has", "tap", tap)
			err = n.cfg.Taps.Delete(tap)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// advance notes the version of s as applied, if s is what is in effect.
func (n *Node) advance(s *seen) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if e := n.effect; e == nil || e.changes != s.changes || !e.ports || len(s.missing) > 0 || n.lost != nil {
		return
	}
	if a := n.applied; a != nil && a.History == s.version.History && !older(a.ResourceVersion, s.version.ResourceVersion) {
		return
	}
	next := n.rec.clone()
	next.Applied = &s.version
	if err := n.commitLocked(next); err != nil {
		n.cfg.Log.Error(err, "the applied version")
		return
	}
	n.applied = &s.version
}

// checkEvery is how often the agent looks at the health of the targets. OVN checks them once a second.
const checkEvery = 500 * time.Millisecond

// checkAlways reads which targets of load balancers are healthy, and rings when that changes.
func (n *Node) checkAlways(ctx context.Context) {
	for wait(ctx, checkEvery) {
		local, err := n.ovn()
		if err != nil {
			continue
		}
		now, err := local.Health(ctx)
		if err != nil {
			continue // OVN is away, and applyAlways says so. What was said last stays.
		}
		n.mu.Lock()
		if !equality.Semantic.DeepEqual(n.checked, now) {
			n.checked = now
			n.news.ring()
		}
		n.mu.Unlock()
	}
}

// reportAlways writes the status of the own HostState: as a sign of life, and at once when there is news.
func (n *Node) reportAlways(ctx context.Context) {
	tick := time.NewTicker(n.cfg.Renew)
	defer tick.Stop()
	said := ""
	for {
		if err := errors.Join(n.report(ctx), n.reportPorts(ctx)); err != nil && ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			n.cfg.Log.Error(err, "telling the provider how this host is")
		} else if err == nil {
			said = ""
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-n.news:
		}
	}
}

func (n *Node) report(ctx context.Context) error {
	hs := n.follow.hostState()
	if hs == nil {
		return errors.New("the provider has no HostState for this host yet, or did not say so")
	}
	// A watch on which nothing happens says now and then how far it is.
	if s, err := n.follow.see(); err == nil {
		n.advance(s)
	}
	n.mu.Lock()
	closed := []string{}
	for _, id := range hs.Spec.Close {
		if n.rec.Closed[id] || n.begun == hs.UID && id == string(hs.UID) {
			closed = append(closed, id)
		}
	}
	// A field that is missing stays what it is.
	var wayOut map[string]any
	if w := n.wayOut; w != nil {
		wayOut = map[string]any{"blocks": w.Blocks, "message": w.Message, "without": w.Without}
	}
	status := map[string]any{
		"renewTime": metav1.NowMicro(), "tunnelAddress": n.cfg.TunnelAddress, "closed": closed,
		"applied": n.applied, "ready": n.trouble == "", "message": cmp.Or(n.trouble, n.flaw),
		"leftOut": n.leftOut, "refused": n.refused, "checked": n.checked, "wayOut": wayOut,
	}
	if e := n.effect; e != nil && e.ports {
		status["ports"] = e.portsAt
	}
	if n.trouble != "" && n.startsLocked() > 0 { // what the last agent said stays, as it is still so: what it applied is in OVN
		delete(status, "applied")
		delete(status, "ready")
		delete(status, "message")
	}
	n.mu.Unlock()
	// Only if it is still the same HostState: another one begins anew.
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": hs.UID}, "status": status})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, n.cfg.Renew)
	defer cancel()
	to := &v1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: hs.Name}}
	return n.cfg.API.Status().Patch(ctx, to, client.RawPatch(types.MergePatchType, patch))
}
