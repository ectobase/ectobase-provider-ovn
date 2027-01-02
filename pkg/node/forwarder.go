// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
	"github.com/ectobase/ectobase-provider-ovn/pkg/vswitch"
)

// The agent of a forwarder. The provider's TunnelHosts and HostPorts say which host has which ports of a public address, and pkg/forward
// passes packets on by that. While it is well, it announces the addresses to the outside with routes, and answers the looks of the hosts.
//
// It asks each second whether its Forwarder is there, and which life of the store this is. After a restore it goes by the old table until
// it has read everything anew. If it has no Forwarder then, it stops at once: nobody waits for it, so ports may have gone to other hosts.

const (
	// askEvery is how often it asks for its Forwarder, and askFor how long an answer may take.
	askEvery, askFor = time.Second, 3 * time.Second
	// drainFor is how long it passes packets on after its Forwarder was deleted, as routers and hosts still send some. Probes.Check sees to it that the
	// hosts leave in that time.
	drainFor = 10 * time.Second
	// lookAt is at how many hosts it looks each time, beside the one that answered last.
	lookAt = 4
)

// Edge passes packets on (forward.Linux). One of Found, Write and Remove runs at a time, and the others at any.
type Edge interface {
	Found(ctx context.Context) (forward.Found, error)
	Write(ctx context.Context, want *forward.Table) (changed bool, err error)
	Settled(ctx context.Context) error
	There(ctx context.Context) (bool, error)
	Announce(ctx context.Context, ready bool, public []netip.Prefix) error
	Remove(ctx context.Context) error
	Hosts(ctx context.Context, numbers []int32, retry time.Duration) (int32, error)
	Router(ctx context.Context, h forward.Hop, retry time.Duration) error
	Routers() (map[bool][]forward.Hop, error)
	Needs(hops map[bool][]forward.Hop, families map[bool]bool) (missing, better []string)
	Dropped(ctx context.Context) (map[string]uint64, error)
	Cached(ctx context.Context) (vswitch.Cache, error)
}

// ForwarderConfig is what a ForwarderAgent needs.
type ForwarderConfig struct {
	// Name is that of its Forwarder.
	Name string
	// API is the provider's API server, with the forwarder's own certificate. Ask is the same, for short questions: an answer that does
	// not come must not keep the next question from a new connection.
	API client.WithWatch
	Ask client.Reader
	// CertFile has the certificate.
	CertFile string
	Edge     Edge
	// Connect returns the OVN of the machine. It is called again until it does.
	Connect func(ctx context.Context) (Local, error)
	// Node is the agent of the host, if the machine is one too. Then that one tells OVN of edge0. nil: this one does.
	Node *Node
	// Filled, Repair and Patience are as in Config.
	Filled           string
	Repair, Patience time.Duration
	// Probes are its looks. Default DefaultProbes.
	Probes Probes
	Log    logr.Logger
}

// known is what the agent knows of itself.
type known struct {
	life   string    // the last one that the store said, or ""
	object bool      // its Forwarder was there then
	table  string    // the life that the kernel's table is from, or "": there is none
	gone   time.Time // when it saw that it has no Forwarder. Zero: it has one, or does not know
}

type fate int

const (
	goesOn fate = iota
	drains      // it was deleted: it tells everybody, and passes on what still comes
	stops       // it passes nothing on
)

func (k known) fate(now time.Time) fate {
	switch {
	case k.object || k.life == "":
		return goesOn
	case k.table == k.life && now.Sub(k.gone) < drainFor:
		return drains
	default:
		return stops
	}
}

// steady is ready or not, and does not change with each look.
type steady struct {
	ready bool
	row   int // of looks that say something else
}

func (s *steady) look(good bool, p Probes) {
	if good == s.ready {
		s.row = 0
		return
	}
	s.row++
	if good && s.row >= p.Successes || !good && s.row >= p.Failures {
		s.ready, s.row = good, 0
	}
}

// some are the hosts to look at in this round: the one that answered last, and then some of the others in turn.
func some(all []int32, last int32, round int) []int32 {
	others := slices.DeleteFunc(slices.Clone(all), func(n int32) bool { return n == last })
	var now []int32
	if len(others) < len(all) {
		now = append(now, last)
	}
	if len(others) <= lookAt {
		return append(now, others...)
	}
	for i := range lookAt {
		now = append(now, others[(round*lookAt+i)%len(others)])
	}
	return now
}

// forwarderTable is the table for what the provider says, and what is wrong with it. A host that is dropped, or has no TunnelHost, has no
// entry.
func forwarderTable(life string, hosts []*v1alpha1.TunnelHost, ports []*v1alpha1.HostPorts, pools []*ovnv1alpha1.AddressPool) (*forward.Table, error) {
	numbers := map[string]int32{}
	for _, h := range hosts {
		if len(h.Spec.DroppedFor) == 0 && h.Spec.Number != 0 {
			numbers[h.Name] = h.Spec.Number
		}
	}
	var errs []error
	pieces, public, addresses := map[int32][]forward.Piece{}, []netip.Prefix{}, map[string]netip.Addr{}
	for _, p := range pools {
		for _, r := range p.Spec.Ranges {
			prefix, err := netip.ParsePrefix(r)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			public = append(public, prefix)
		}
	}
	for _, h := range ports {
		for _, p := range h.Spec.Pieces {
			a, seen := addresses[p.Address]
			if !seen {
				var err error
				if a, err = netip.ParseAddr(p.Address); err != nil {
					errs = append(errs, err)
					continue
				}
				addresses[p.Address] = a
				if !slices.ContainsFunc(public, func(p netip.Prefix) bool { return p.Contains(a) }) {
					public = append(public, netip.PrefixFrom(a, a.BitLen()))
				}
			}
			if number := numbers[h.Name]; number != 0 {
				pieces[number] = append(pieces[number], forward.Piece{Address: a, First: p.First, Ports: p.Ports, Giving: p.Giving, Open: p.State == v1alpha1.PieceOpen})
			}
		}
	}
	t, twice := forward.TableOf(life, pieces, public)
	if len(twice) > 0 {
		errs = append(errs, fmt.Errorf("two hosts have the ports %d of %s, so nobody gets them (and so with %d more)", twice[0].First, twice[0].Address, len(twice)-1))
	}
	return t, errors.Join(errs...)
}

// ForwarderAgent is the agent.
type ForwarderAgent struct {
	cfg   ForwarderConfig
	feeds *forwarderFeeds
	// work is for the kernel, ovn for OVN, and news for the status.
	work, ovn, news bell

	// asking is held while it asks: an answer from before a restore must not come after one from after it.
	asking sync.Mutex

	// edge is held while one of the methods of cfg.Edge runs that need it. With very many flows that takes seconds. Take it before the next ones.
	edge sync.Mutex

	// telling is held while it decides what the outside hears and says it. Take it before mu.
	telling sync.Mutex

	// mu is for what follows.
	mu      sync.Mutex
	k       known
	contact time.Time
	object  *ovnv1alpha1.Forwarder
	local   Local
	noOVN   error // why there is no local, or why the last state is not in effect
	began   time.Time
	port    ovnlocal.PublicPort
	hosts   map[string]v1alpha1.TunnelHostSpec // those that OVN has to have
	public  []netip.Prefix                     // what it announces
	numbers []int32                            // the hosts in the table
	applied *ovnv1alpha1.ForwarderTable
	flaw    string // what is wrong though it passes packets on
	late    bool   // a packet may still go by an older table. Only bring uses it
	s       steady
	reason  string // why it is not ready
	trouble string
	note    string // what would be better
}

// NewForwarder looks at what is in the kernel. It changes nothing yet.
func NewForwarder(ctx context.Context, cfg ForwarderConfig) (*ForwarderAgent, error) {
	for d, def := range map[*time.Duration]time.Duration{&cfg.Repair: 10 * time.Second, &cfg.Patience: 30 * time.Second} {
		if *d <= 0 {
			*d = def
		}
	}
	if cfg.Probes == (Probes{}) {
		cfg.Probes = DefaultProbes
	}
	f := &ForwarderAgent{cfg: cfg, work: make(bell, 1), ovn: make(bell, 1), news: make(bell, 1), began: time.Now(), contact: time.Now(),
		noOVN: errors.New("the agent is not connected to OVN yet"), reason: "Starting", trouble: "the agent starts",
		late: true} // the last agent may have ended before it knew
	f.feeds = &forwarderFeeds{follower: follower{api: cfg.API, changed: f.work.ring, orders: none, quick: true}}
	found, err := cfg.Edge.Found(ctx)
	if err != nil {
		return nil, err
	}
	if found.There {
		f.k.table = found.History
	}
	// What the last agent did goes on, until this one knows better.
	f.numbers, f.public, f.s.ready = found.Hosts, found.Announced, found.Answers
	f.port = found.Port
	return f, nil
}

// Run does the work until ctx ends. Then everything stays as it is.
func (f *ForwarderAgent) Run(ctx context.Context) {
	var wg sync.WaitGroup
	loops := []func(context.Context){f.askAlways, f.workAlways, f.lookAlways, f.reportAlways, f.connect}
	if f.cfg.Node == nil {
		loops = append(loops, f.ovnAlways)
	}
	for _, loop := range loops {
		wg.Go(func() { loop(ctx) })
	}
	wg.Wait()
}

// Port is that of edge0, for whoever tells OVN of it.
func (f *ForwarderAgent) Port() ovnlocal.PublicPort {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.port
}

func (f *ForwarderAgent) connect(ctx context.Context) {
	for {
		try, cancel := context.WithTimeout(ctx, f.cfg.Patience)
		l, err := f.cfg.Connect(try)
		cancel()
		f.mu.Lock()
		if f.noOVN = err; err == nil {
			f.local = l // else it may be a nil pointer, which is no nil Local
		}
		f.mu.Unlock()
		if err == nil {
			f.ovn.ring()
			return
		}
		if !wait(ctx, time.Second) {
			return
		}
	}
}

// askAlways asks which life of the store this is, and whether the Forwarder is there.
func (f *ForwarderAgent) askAlways(ctx context.Context) {
	said := ""
	for {
		err := f.ask(ctx)
		if err != nil && ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			f.cfg.Log.Error(err, "asking the provider for the Forwarder")
		} else if err == nil {
			said = ""
		}
		if !wait(ctx, askEvery) {
			return
		}
	}
}

func (f *ForwarderAgent) ask(ctx context.Context) error {
	f.asking.Lock()
	defer f.asking.Unlock()
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	h, o := &recordv1alpha1.History{}, &ovnv1alpha1.Forwarder{}
	if err := f.cfg.Ask.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h); err != nil {
		return err
	}
	// If the store is restored between the two, this one is of the new life, and the next round sees that.
	err := f.cfg.Ask.Get(ctx, client.ObjectKey{Name: f.cfg.Name}, o)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	was := f.k
	f.contact, f.k.life, f.k.object = time.Now(), h.Spec.ID, err == nil && o.DeletionTimestamp == nil
	switch {
	case f.k.object:
		f.k.gone, f.object = time.Time{}, o
	case f.k.gone.IsZero():
		f.k.gone, f.object = time.Now(), nil
		time.AfterFunc(drainFor, f.work.ring)
		f.cfg.Log.Info("the provider has no such Forwarder", "name", f.cfg.Name)
	}
	if was.life != f.k.life || was.object != f.k.object {
		f.work.ring()
	}
	f.news.ring()
	return nil
}

// edged calls f while nobody else writes to the Edge. Something that hangs ends after a while, and is tried again.
func (f *ForwarderAgent) edged(ctx context.Context, do func(context.Context) error) error {
	return f.alone(ctx, &f.edge, do)
}

// told is the same for what the outside hears.
func (f *ForwarderAgent) told(ctx context.Context, do func(context.Context) error) error {
	return f.alone(ctx, &f.telling, do)
}

func (f *ForwarderAgent) alone(ctx context.Context, held *sync.Mutex, do func(context.Context) error) error {
	held.Lock()
	defer held.Unlock()
	ctx, cancel := context.WithTimeout(ctx, f.cfg.Patience)
	defer cancel()
	return do(ctx)
}

// workAlways brings the kernel to what the provider says.
func (f *ForwarderAgent) workAlways(ctx context.Context) {
	repeat(ctx, f.work, min(f.cfg.Repair, time.Second), func(due bool) error {
		err := f.bring(ctx, due)
		if ctx.Err() != nil {
			return nil
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if flaw := text(err); flaw != f.flaw {
			if f.flaw = flaw; flaw != "" {
				f.cfg.Log.Info("the table is not as it should be", "why", flaw)
			}
			f.news.ring()
		}
		return err
	})
}

func text(err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(err.Error(), "\n", "; ") // of several
}

func (f *ForwarderAgent) bring(ctx context.Context, due bool) error {
	f.mu.Lock()
	k := f.k
	f.mu.Unlock()
	switch k.fate(time.Now()) {
	case drains:
		f.feeds.follow(ctx, "")
		return f.leave(ctx)
	case stops:
		f.feeds.follow(ctx, "")
		return f.stop(ctx)
	}
	if !k.object {
		return nil // it did not hear anything yet
	}
	f.feeds.follow(ctx, k.life)
	s := f.feeds.see()
	if s == nil {
		return nil
	}
	if s.changes != f.feeds.made { // else it only looks whether all is still there
		// The copies may have something from after a restore already. If this is still the same life now, they have not: so the table never is of two.
		if err := f.ask(ctx); err != nil {
			return err
		}
		f.mu.Lock()
		now := f.k
		f.mu.Unlock()
		if now.life != k.life || !now.object {
			return nil // ask rang
		}
		f.feeds.table, f.feeds.wrong = forwarderTable(k.life, s.hosts, s.ports, s.pools)
		f.feeds.made = s.changes
	} else if !due && f.feeds.done == s.changes {
		return f.feeds.wrong
	}
	table, wrong := f.feeds.table, f.feeds.wrong
	f.mu.Lock()
	port := ovnlocal.PublicPort{}
	hosts := map[string]v1alpha1.TunnelHostSpec{}
	for _, h := range s.hosts {
		if hosts[h.Name] = h.Spec; h.Spec.Forwarder == f.cfg.Name {
			port = ovnlocal.PublicPort{Number: h.Spec.ForwarderNumber, MTU: h.Spec.ForwarderMTU}
		}
	}
	if port.Number != 0 { // else it keeps what it had: after a restore the controller has to take it up again
		if port != f.port {
			f.port = port
			f.wakeOVN()
		}
	} else {
		wrong = errors.Join(wrong, fmt.Errorf("the controller did not give the Forwarder %s a TunnelHost yet", f.cfg.Name))
	}
	if !maps.EqualFunc(f.hosts, hosts, func(a, b v1alpha1.TunnelHostSpec) bool { return equality.Semantic.DeepEqual(a, b) }) {
		f.hosts = hosts
		f.ovn.ring()
	}
	f.mu.Unlock()

	began := time.Now()
	changed := false
	if err := f.edged(ctx, func(ctx context.Context) (err error) {
		changed, err = f.cfg.Edge.Write(ctx, table)
		f.late = f.late || changed || err != nil
		return err
	}); err != nil {
		return errors.Join(err, wrong)
	}
	// From here on new packets go by it, and so this forwarder may become ready. What the provider hears comes after that: others may get what somebody has lost.
	f.mu.Lock()
	if f.k.table != k.life {
		f.cfg.Log.Info("the whole table is in effect", "history", k.life, "entries", table.Entries(), "took", time.Since(began))
	}
	f.k.table, f.public, f.numbers = k.life, table.Public, table.Hosts()
	f.mu.Unlock()
	if f.late {
		ctx, cancel := context.WithTimeout(ctx, f.cfg.Patience)
		defer cancel()
		if err := f.cfg.Edge.Settled(ctx); err != nil {
			return errors.Join(fmt.Errorf("some packets may still go by an older table: %w", err), wrong)
		}
		f.late = false
	}
	f.feeds.done = s.changes
	f.mu.Lock()
	defer f.mu.Unlock()
	if changed {
		f.cfg.Log.V(1).Info("the table changed", "entries", table.Entries(), "took", time.Since(began))
	}
	if changed || f.applied == nil || f.applied.History != k.life {
		f.applied = &ovnv1alpha1.ForwarderTable{History: k.life, ResourceVersion: s.version}
		f.news.ring()
	}
	return wrong
}

// leave tells the outside and the hosts that it goes.
func (f *ForwarderAgent) leave(ctx context.Context) error {
	f.mu.Lock()
	f.s, f.reason, f.trouble = steady{}, "Deleted", "its Forwarder is deleted, and it passes on what still comes"
	public := f.public
	f.mu.Unlock()
	return f.told(ctx, func(ctx context.Context) error { return f.cfg.Edge.Announce(ctx, false, public) })
}

// stop passes nothing on from now on, and takes everything away.
func (f *ForwarderAgent) stop(ctx context.Context) error {
	f.mu.Lock()
	table, public := f.k.table, f.public
	f.s, f.reason, f.trouble, f.applied = steady{}, "NoForwarder", "there is no Forwarder "+f.cfg.Name, nil
	f.mu.Unlock()
	if table != "" {
		if err := f.edged(ctx, func(ctx context.Context) error {
			// Without entries nothing gets through. That comes first, and waits for nothing.
			_, err := f.cfg.Edge.Write(ctx, &forward.Table{History: table, Public: public})
			if errors.Is(err, forward.ErrNoDevice) {
				err = nil
			}
			return errors.Join(err, f.told(ctx, func(ctx context.Context) error { return f.cfg.Edge.Announce(ctx, false, nil) }))
		}); err != nil {
			return err
		}
	}
	f.mu.Lock()
	first := f.port != (ovnlocal.PublicPort{}) || f.hosts == nil || len(f.hosts) > 0
	f.port, f.hosts, f.numbers = ovnlocal.PublicPort{}, map[string]v1alpha1.TunnelHostSpec{}, nil
	f.mu.Unlock()
	if first {
		f.cfg.Log.Info("it passes nothing on any more", "why", "there is no Forwarder "+f.cfg.Name)
		f.wakeOVN()
	}
	if table == "" && !first {
		return nil
	}
	// Once OVN took edge0 away, the rest can go.
	if err := f.edged(ctx, f.cfg.Edge.Remove); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.k.table, f.public = "", nil
	return nil
}

func (f *ForwarderAgent) wakeOVN() {
	f.ovn.ring()
	if f.cfg.Node != nil {
		go f.cfg.Node.Again() // it may just ask for the port, and mu is held here
	}
}

// ovnAlways tells OVN of the hosts and of edge0.
func (f *ForwarderAgent) ovnAlways(ctx context.Context) {
	repeat(ctx, f.ovn, f.cfg.Repair, func(bool) error {
		f.mu.Lock()
		local, hosts, port := f.local, f.hosts, f.port
		f.mu.Unlock()
		if local == nil || hosts == nil {
			return nil // it did not hear anything yet
		}
		err := f.tell(ctx, local, ovnlocal.State{Hosts: hosts, Public: ovnlocal.Public{Forwarder: port}})
		if ctx.Err() != nil {
			return nil
		}
		f.mu.Lock()
		if text(err) != text(f.noOVN) {
			if f.noOVN = err; err != nil {
				f.cfg.Log.Error(err, "OVN does not have the last state")
			}
		}
		f.mu.Unlock()
		f.work.ring() // edge0 may be there now
		return err
	})
}

func (f *ForwarderAgent) tell(ctx context.Context, local Local, want ovnlocal.State) error {
	ctx, cancel := context.WithTimeout(ctx, f.cfg.Patience)
	defer cancel()
	_, err := local.Apply(ctx, want)
	if err := filled(ctx, f.cfg.Filled, local, err); err != nil {
		return err
	}
	return local.Settled(ctx)
}

// lookAlways looks whether all is well, and tells the outside and the hosts.
func (f *ForwarderAgent) lookAlways(ctx context.Context) {
	l := looks{f: f}
	tick := time.NewTicker(f.cfg.Probes.Period)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if err := l.round(ctx); err != nil && ctx.Err() == nil {
			f.cfg.Log.Error(err, "telling the outside whether this forwarder is ready")
		}
	}
}

type looks struct {
	f         *ForwarderAgent
	n         int
	last      int32 // the host that answered last
	hops      map[bool][]forward.Hop
	asked     time.Time // for hops
	announced time.Time
	told      []netip.Prefix
}

func (l *looks) round(ctx context.Context) error {
	f := l.f
	l.n++
	f.mu.Lock()
	k, local, noOVN, public, numbers := f.k, f.local, f.noOVN, f.public, f.numbers
	f.mu.Unlock()
	if k.fate(time.Now()) != goesOn {
		return nil // leave and stop did it
	}
	if local == nil && time.Since(f.began) < f.cfg.Patience && k.table != "" {
		// The agent just starts, and what the last one did goes on, if Open vSwitch did not lose it.
		soon, cancel := context.WithTimeout(ctx, f.cfg.Probes.Timeout)
		there, _ := f.cfg.Edge.There(soon)
		cancel()
		if there {
			return nil
		}
	}
	reason, trouble := l.look(ctx, k, local, noOVN, public, numbers)
	f.mu.Lock()
	was := f.s.ready
	f.s.look(trouble == "", f.cfg.Probes)
	ready := f.s.ready
	switch {
	case ready:
		reason, trouble = "Ready", f.note
	case trouble == "":
		reason, trouble = "Waiting", fmt.Sprintf("all is well, and it begins once it was so %d times in a row", f.cfg.Probes.Successes)
	}
	if reason != f.reason || trouble != f.trouble {
		f.reason, f.trouble = reason, trouble
		f.news.ring()
	}
	f.mu.Unlock()
	if ready != was {
		f.cfg.Log.Info("whether it is ready changed", "ready", ready, "why", trouble)
	}
	if ready == was && slices.Equal(public, l.told) && time.Since(l.announced) < f.cfg.Repair {
		return nil
	}
	return f.told(ctx, func(ctx context.Context) error {
		f.mu.Lock()
		k := f.k
		f.mu.Unlock()
		if k.fate(time.Now()) != goesOn { // meanwhile
			return nil
		}
		if err := f.cfg.Edge.Announce(ctx, ready, public); err != nil {
			return err
		}
		l.told, l.announced = public, time.Now()
		return nil
	})
}

// look says what is not well, or "".
func (l *looks) look(ctx context.Context, k known, local Local, noOVN error, public []netip.Prefix, numbers []int32) (reason, trouble string) {
	f := l.f
	if k.table == "" {
		why := "it did not read yet which host has which ports"
		if k.life != "" && !k.object {
			why = "there is no Forwarder " + f.cfg.Name
		}
		return "NoTable", why
	}
	ctx, cancel := context.WithTimeout(ctx, f.cfg.Probes.Timeout)
	defer cancel()
	families := map[bool]bool{}
	for _, p := range public {
		families[p.Addr().Is4()] = true
	}
	if l.hops == nil || time.Since(l.asked) > f.cfg.Repair {
		hops, err := f.cfg.Edge.Routers()
		if err != nil {
			return "NoNextRouter", text(err)
		}
		l.hops, l.asked = hops, time.Now()
	}
	// All at once, as each may take all of the time.
	var wg sync.WaitGroup
	var ovn, hosts, router, rules error
	wg.Go(func() {
		if local == nil {
			ovn = noOVN
			return
		}
		ovn = local.Answers(ctx)
	})
	if len(numbers) > 0 {
		wg.Go(func() {
			var who int32
			if who, hosts = f.cfg.Edge.Hosts(ctx, some(numbers, l.last, l.n), f.cfg.Probes.Retry); hosts == nil {
				l.last = who
			}
		})
	}
	wg.Go(func() { router = l.routers(ctx, families) })
	wg.Go(func() {
		there, err := f.cfg.Edge.There(ctx)
		if rules = err; err == nil && !there {
			rules = errors.New("its flows are not in Open vSwitch")
			f.work.ring()
		}
	})
	wg.Wait()
	if router != nil {
		l.hops = nil // the operator may have another one by now
	}
	missing, better := f.cfg.Edge.Needs(l.hops, families)
	f.mu.Lock()
	f.note = strings.Join(better, ", ")
	f.mu.Unlock()
	switch {
	case ovn != nil:
		return "OVNNotReady", text(ovn)
	case rules != nil:
		return "NoRules", text(rules)
	case len(missing) > 0:
		return "MachineNotReady", strings.Join(missing, ", ")
	case router != nil:
		return "NoNextRouter", text(router)
	case hosts != nil:
		return "NoHostAnswers", text(hosts)
	}
	return "", ""
}

// routers fails if a family has no next router that answers.
func (l *looks) routers(ctx context.Context, families map[bool]bool) error {
	type answer struct {
		v4  bool
		err error
	}
	n, answers := 0, make(chan answer)
	well, errs := map[bool]bool{}, []error{}
	for v4 := range families {
		if len(l.hops[v4]) == 0 {
			errs = append(errs, fmt.Errorf("there is no default route for %s", map[bool]string{true: "IPv4", false: "IPv6"}[v4]))
		}
		for _, h := range l.hops[v4] {
			n++
			go func() { answers <- answer{v4, l.f.cfg.Edge.Router(ctx, h, l.f.cfg.Probes.Retry)} }()
		}
	}
	failed := map[bool]error{}
	for range n {
		a := <-answers
		if a.err == nil {
			well[a.v4] = true
		} else {
			failed[a.v4] = errors.Join(failed[a.v4], a.err)
		}
	}
	for v4, err := range failed {
		if !well[v4] {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// reportAlways writes the status of the Forwarder when there is news.
func (f *ForwarderAgent) reportAlways(ctx context.Context) {
	said, last := "", time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.news:
		}
		wrote, err := f.report(ctx, time.Since(last) > f.cfg.Repair)
		if wrote {
			last = time.Now()
		}
		if err != nil && ctx.Err() == nil && err.Error() != said {
			said = err.Error()
			f.cfg.Log.Error(err, "telling the provider how this forwarder is")
		} else if err == nil {
			said = ""
		}
	}
}

// report writes what is not as the provider has it. That the table got newer within the same life is told now and then.
func (f *ForwarderAgent) report(ctx context.Context, all bool) (wrote bool, err error) {
	f.mu.Lock()
	o, applied := f.object, f.applied
	if o == nil || f.reason == "Starting" { // what the last agent said stays until this one knows
		f.mu.Unlock()
		return false, nil
	}
	ready := metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: f.reason}
	if f.s.ready {
		ready.Status = metav1.ConditionTrue
	}
	says := []string{f.trouble, f.flaw}
	if f.local != nil {
		says = append(says, text(f.noOVN))
	}
	ready.Message = strings.Join(slices.DeleteFunc(says, func(s string) bool { return s == "" }), "; ")
	f.mu.Unlock()

	was := o.Status
	conditions := slices.Clone(was.Conditions)
	changed := meta.SetStatusCondition(&conditions, ready)
	if applied == nil {
		applied = was.Applied
	}
	other := was.Applied == nil && applied != nil || was.Applied != nil && was.Applied.History != applied.History
	newer := applied != nil && was.Applied != nil && was.Applied.ResourceVersion != applied.ResourceVersion
	if !changed && !other && (!newer || !all) {
		return false, nil
	}
	// Only if it is still the same Forwarder: another one begins anew.
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": o.UID}, "status": map[string]any{"applied": applied, "conditions": conditions}})
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, askFor)
	defer cancel()
	to := &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: o.Name}}
	if err := f.cfg.API.Status().Patch(ctx, to, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return false, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.object != nil && f.object.UID == to.UID {
		f.object = to
	}
	return true, nil
}

// forwarderFeeds are copies of what the provider says to all forwarders. Only one goroutine uses them.
type forwarderFeeds struct {
	follower
	life                string
	hosts, ports, pools *feed
	table               *forward.Table
	wrong               error  // what is wrong with it
	made, done          uint64 // the changes that the table has, and those that the kernel has
}

// follow begins to read everything anew in another life of the store. "": it stops.
func (f *forwarderFeeds) follow(ctx context.Context, life string) {
	if life == f.life {
		return
	}
	for _, d := range []*feed{f.hosts, f.ports, f.pools} {
		if d != nil {
			d.stop()
		}
	}
	f.life, f.hosts, f.ports, f.pools = life, nil, nil, nil
	f.changes.Add(1)
	if life == "" {
		return
	}
	f.hosts = f.feed(ctx, "the TunnelHosts", &v1alpha1.TunnelHost{}, &v1alpha1.TunnelHostList{}, fields.Everything(), none)
	f.ports = f.feed(ctx, "the HostPorts", &v1alpha1.HostPorts{}, &v1alpha1.HostPortsList{}, fields.Everything(), none)
	f.pools = f.feed(ctx, "the AddressPools", &ovnv1alpha1.AddressPool{}, &ovnv1alpha1.AddressPoolList{}, fields.Everything(), none)
}

// seenByAll is all that the provider says to forwarders.
type seenByAll struct {
	changes uint64
	version string // the oldest one of the copies
	hosts   []*v1alpha1.TunnelHost
	ports   []*v1alpha1.HostPorts
	pools   []*ovnv1alpha1.AddressPool
}

// see returns nil if something is not read yet.
func (f *forwarderFeeds) see() *seenByAll {
	s := &seenByAll{}
	// As in follower.see: first the versions, then the number of changes, then the copies.
	for _, d := range []*feed{f.hosts, f.ports, f.pools} {
		if d == nil || d.version() == "" {
			return nil
		}
		if v := d.version(); s.version == "" || older(v, s.version) {
			s.version = v
		}
	}
	s.changes = f.changes.Load()
	s.hosts, s.ports, s.pools = objects[*v1alpha1.TunnelHost](f.hosts), objects[*v1alpha1.HostPorts](f.ports), objects[*ovnv1alpha1.AddressPool](f.pools)
	return s
}

func objects[T any](d *feed) []T {
	var all []T
	for _, o := range d.items.List() {
		all = append(all, o.(T))
	}
	return all
}
