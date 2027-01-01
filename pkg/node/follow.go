// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	backoff "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// follower keeps copies of what the provider tells this host: its HostState, the History, all
// TunnelHosts, its HostPorts, and for each VPC of the HostState its VPCState, its Endpoints, its GroupStates and its BalancerStates.
type follower struct {
	host string
	api  client.WithWatch
	// changed is called after each change, orders after each one of the own HostState.
	changed, orders func()
	// quick: it asks a server that does not answer again within 2 seconds, and not only after up to a minute.
	quick bool
	// changes counts what changed in the copies.
	changes atomic.Uint64

	mu         sync.Mutex
	history    string // that the feeds below were started in
	histories  *feed
	own, hosts *feed
	ports      *feed                  // the own HostPorts
	vpcs       map[types.UID][4]*feed // VPCState, Endpoints, GroupStates and BalancerStates
}

// Mapper knows the kinds that a host or a forwarder reads, so that the agent starts without asking the API server.
func Mapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	for _, k := range []string{"HostState", "TunnelHost", "VPCState", "Endpoint", "GroupState", "BalancerState"} {
		m.Add(v1alpha1.SchemeGroupVersion.WithKind(k), meta.RESTScopeRoot)
	}
	// Its plural is the same, which the mapper does not guess.
	ports := v1alpha1.SchemeGroupVersion.WithResource("hostports")
	m.AddSpecific(v1alpha1.SchemeGroupVersion.WithKind("HostPorts"), ports, ports, meta.RESTScopeRoot)
	for _, k := range []string{"Forwarder", "AddressPool"} {
		m.Add(ovnv1alpha1.SchemeGroupVersion.WithKind(k), meta.RESTScopeRoot)
	}
	m.Add(recordv1alpha1.SchemeGroupVersion.WithKind("History"), meta.RESTScopeRoot)
	return m
}

// HistoryBackoff is how often a host asks for the History while the API server is away: every 5 to 10 s. After a restore, everything waits
// for that. client-go would ask only every 30 to 60 s, and the controller gives others the ports that the host may still have after 30 s.
func HistoryBackoff() *backoff.Backoff {
	return &backoff.Backoff{Duration: 800 * time.Millisecond, Cap: 5 * time.Second, Steps: 10, Factor: 2, Jitter: 1}
}

// feed is a list and a watch, kept up by client-go. It begins with the present state, from the store:
// the API server refuses a host anything that may be older.
type feed struct {
	what string
	ctx  context.Context
	stop context.CancelFunc
	// read begins another copy.
	read func() copied
	copied
	// asked is the last catchUp for which this was read again, and reading says that it still is.
	asked   string
	reading bool
}

// copied is a copy that a feed goes by, and what keeps it up.
type copied struct {
	items cache.Store
	r     *cache.Reflector
	end   context.CancelFunc
}

// version is up to where the copy is, or "" if it is not there yet. Read it before the items: they are at
// least as new.
func (c copied) version() string { return c.r.LastSyncResourceVersion() }

// counted says when something in a store changes.
type counted struct {
	cache.Store
	changed func()
}

func (c counted) Add(o any) error { return c.put(o, c.Store.Add) }

func (c counted) Update(o any) error { return c.put(o, c.Store.Update) }

func (c counted) put(o any, put func(any) error) error {
	old, had, _ := c.Get(o)
	err := put(o)
	// The host writes the status itself, every few seconds.
	before, ok := old.(*v1alpha1.HostState)
	if now, is := o.(*v1alpha1.HostState); had && ok && is && before.UID == now.UID && equality.Semantic.DeepEqual(before.Spec, now.Spec) {
		return err
	}
	// It also writes that of its HostPorts.
	if before, ok := old.(*v1alpha1.HostPorts); had && ok {
		if now, is := o.(*v1alpha1.HostPorts); is && before.UID == now.UID && equality.Semantic.DeepEqual(before.Spec, now.Spec) {
			return err
		}
	}
	c.changed()
	return err
}

func (c counted) Delete(o any) error {
	defer c.changed()
	return c.Store.Delete(o)
}

func (c counted) Replace(all []any, version string) error {
	defer c.changed()
	return c.Store.Replace(all, version)
}

func (f *follower) feed(ctx context.Context, what string, one client.Object, list client.ObjectList, only fields.Selector, also func()) *feed {
	ctx, stop := context.WithCancel(ctx)
	// A restored store is at an older version. A watch that goes on from where it was would say nothing until
	// the store is there again, maybe days later. So the History, which says that it is another life, is read
	// each time.
	_, anew := one.(*recordv1alpha1.History)
	var listed atomic.Bool
	options := func(o metav1.ListOptions) *client.ListOptions {
		if o.ResourceVersion == "0" { // "any version will do"
			o.ResourceVersion, o.ResourceVersionMatch = "", ""
		}
		return &client.ListOptions{FieldSelector: only, Raw: &o}
	}
	from := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			l := list.DeepCopyObject().(client.ObjectList)
			listed.Store(true)
			return l, f.api.List(ctx, l, options(o))
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			if first := o.SendInitialEvents != nil || listed.Swap(false); anew && !first {
				return nil, apierrors.NewResourceExpired("it is read again")
			}
			return f.api.Watch(ctx, list.DeepCopyObject().(client.ObjectList), options(o))
		},
	}
	opts := cache.ReflectorOptions{Name: what}
	if anew {
		opts.Backoff = HistoryBackoff()
	}
	if f.quick {
		opts.Backoff = &backoff.Backoff{Duration: 500 * time.Millisecond, Cap: 2 * time.Second, Steps: 10, Factor: 2, Jitter: 0.2}
	}
	read := func() copied {
		ctx, end := context.WithCancel(ctx)
		items := cache.NewStore(cache.MetaNamespaceKeyFunc)
		r := cache.NewReflectorWithOptions(from, one, counted{items, func() {
			f.changes.Add(1)
			also()
			f.changed()
		}}, opts)
		go r.RunWithContext(ctx)
		return copied{items, r, end}
	}
	return &feed{what: what, ctx: ctx, stop: stop, read: read, copied: read()}
}

func named(name string) fields.Selector { return fields.OneTermEqualSelector("metadata.name", name) }

func none() {}

// run starts the feeds that do not depend on a VPC.
func (f *follower) run(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.histories = f.feed(ctx, "the History", &recordv1alpha1.History{}, &recordv1alpha1.HistoryList{}, named(recordv1alpha1.HistoryName), f.orders)
	f.vpcs = map[types.UID][4]*feed{}
}

// historyID is the present life of the store, or "".
func (f *follower) historyID() string {
	for _, o := range f.histories.items.List() {
		return o.(*recordv1alpha1.History).Spec.ID
	}
	return ""
}

// hostState returns the own HostState, or nil.
func (f *follower) hostState() *v1alpha1.HostState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hostStateLocked()
}

// feedsLocked are all but that of the History.
func (f *follower) feedsLocked() []*feed {
	var all []*feed
	if f.own != nil {
		all = append(all, f.own, f.hosts, f.ports)
	}
	for _, v := range f.vpcs {
		all = append(all, v[:]...)
	}
	return all
}

func (f *follower) hostStateLocked() *v1alpha1.HostState {
	if f.own == nil {
		return nil
	}
	for _, o := range f.own.items.List() {
		return o.(*v1alpha1.HostState)
	}
	return nil
}

// hostPorts returns the own HostPorts, or nil.
func (f *follower) hostPorts() *v1alpha1.HostPorts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hostPortsLocked()
}

func (f *follower) hostPortsLocked() *v1alpha1.HostPorts {
	if f.ports == nil {
		return nil
	}
	for _, o := range f.ports.items.List() {
		return o.(*v1alpha1.HostPorts)
	}
	return nil
}

// tend starts and stops feeds, so that they fit the History and the VPCs of the HostState.
func (f *follower) tend(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// In another life of the store the versions begin again, and what was read before says nothing
	// about it. So everything is read again.
	if id := f.historyID(); id != "" && id != f.history {
		for _, old := range f.feedsLocked() {
			old.stop()
		}
		f.history, f.vpcs = id, map[types.UID][4]*feed{}
		f.own = f.feed(ctx, "the HostState", &v1alpha1.HostState{}, &v1alpha1.HostStateList{}, named(f.host), f.orders)
		f.hosts = f.feed(ctx, "the TunnelHosts", &v1alpha1.TunnelHost{}, &v1alpha1.TunnelHostList{}, fields.Everything(), none)
		f.ports = f.feed(ctx, "the HostPorts", &v1alpha1.HostPorts{}, &v1alpha1.HostPortsList{}, named(f.host), none)
	}
	var want []types.UID
	if hs := f.hostStateLocked(); hs != nil {
		want = hs.Spec.VPCs
	}
	for uid, feeds := range f.vpcs {
		if !slices.Contains(want, uid) {
			for _, d := range feeds {
				d.stop()
			}
			delete(f.vpcs, uid)
		}
	}
	for _, uid := range want {
		if _, there := f.vpcs[uid]; !there {
			of := fields.OneTermEqualSelector("spec.vpc", string(uid))
			f.vpcs[uid] = [4]*feed{
				f.feed(ctx, "the VPCState "+string(uid), &v1alpha1.VPCState{}, &v1alpha1.VPCStateList{}, named(string(uid)), none),
				f.feed(ctx, "the Endpoints of VPC "+string(uid), &v1alpha1.Endpoint{}, &v1alpha1.EndpointList{}, of, none),
				f.feed(ctx, "the groups of VPC "+string(uid), &v1alpha1.GroupState{}, &v1alpha1.GroupStateList{}, of, none),
				f.feed(ctx, "the load balancers of VPC "+string(uid), &v1alpha1.BalancerState{}, &v1alpha1.BalancerStateList{}, of, none),
			}
		}
	}
}

// catchUpLocked reads again what is older than up. A watch on which nothing happens says only about once a minute how far it is, and
// until then the host would get no VM.
func (f *follower) catchUpLocked(up *v1alpha1.Version) {
	if up == nil || up.History != f.history {
		return
	}
	for _, d := range f.feedsLocked() {
		if d.version() != "" && older(d.version(), up.ResourceVersion) && d.asked != up.ResourceVersion && !d.reading {
			d.asked, d.reading = up.ResourceVersion, true
			go f.readAgain(d)
		}
	}
}

// readAgain begins a new copy, and goes by it once it is there. The old one counts until then. That the store is at some version does
// not say that our old watch is: it may still bring what came before that. The new one begins where its list ends.
func (f *follower) readAgain(d *feed) {
	c := d.read()
	for c.version() == "" {
		if !wait(d.ctx, 20*time.Millisecond) {
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d.reading = false
	defer f.changed()                    // what was asked for meanwhile is looked at then
	if older(c.version(), d.version()) { // it got further by itself meanwhile
		c.end()
		return
	}
	d.end()
	d.copied = c
	f.changes.Add(1) // so that nothing counts as applied before it is
	f.orders()
}

// seen is what the provider says, all of it.
type seen struct {
	changes uint64
	// version is the oldest one of the copies: at least up to there it is all in here.
	version v1alpha1.Version
	close   []string
	uid     types.UID
	vpcs    map[types.UID]ovnlocal.VPC
	hosts   map[string]v1alpha1.TunnelHostSpec
	// ports are the pieces of this host. Nil: the provider has no HostPorts for it.
	ports *v1alpha1.HostPortsSpec
	// portsAt is the generation of these.
	portsAt int64
	// missing are the VPCs that are not read yet.
	missing []types.UID
}

// dropped says whether the provider says that this host is dropped for an attachment.
func (s *seen) dropped(host, attachment string) bool {
	return slices.Contains(s.hosts[host].DroppedFor, attachment)
}

// see returns what the provider says, or an error if something is not read yet, but for VPCs.
func (f *follower) see() (*seen, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.own == nil {
		return nil, errors.New("the provider's API did not say its History yet")
	}
	s := &seen{version: v1alpha1.Version{History: f.history}, vpcs: map[types.UID]ovnlocal.VPC{}, hosts: map[string]v1alpha1.TunnelHostSpec{}}
	// First the versions, then the number of changes, then the copies: so each is at least as new as
	// what is said of it.
	for _, d := range f.feedsLocked() {
		v := d.version()
		if v == "" {
			if d == f.own || d == f.hosts || d == f.ports {
				return nil, fmt.Errorf("the provider's API did not say %s yet", d.what)
			}
			continue
		}
		if older(v, s.version.ResourceVersion) || s.version.ResourceVersion == "" {
			s.version.ResourceVersion = v
		}
	}
	for uid, d := range f.vpcs {
		if slices.ContainsFunc(d[:], func(d *feed) bool { return d.version() == "" }) {
			s.missing = append(s.missing, uid)
		}
	}
	s.changes = f.changes.Load()
	hs := f.hostStateLocked()
	if hs == nil {
		return nil, fmt.Errorf("there is no HostState %s yet", f.host)
	}
	f.catchUpLocked(hs.Spec.CatchUp)
	s.close, s.uid = hs.Spec.Close, hs.UID
	for _, uid := range hs.Spec.VPCs {
		if _, there := f.vpcs[uid]; !there {
			s.missing = append(s.missing, uid) // tend did not see it yet
		}
	}
	for _, o := range f.hosts.items.List() {
		h := o.(*v1alpha1.TunnelHost)
		s.hosts[h.Name] = h.Spec
	}
	if p := f.hostPortsLocked(); p != nil {
		s.ports, s.portsAt = &p.Spec, p.Generation
	}
	for uid, d := range f.vpcs {
		if slices.Contains(s.missing, uid) {
			continue
		}
		for _, o := range d[0].items.List() {
			vpc := ovnlocal.VPC{VPCStateSpec: o.(*v1alpha1.VPCState).Spec, Endpoints: map[string]v1alpha1.EndpointSpec{}, Groups: map[string]v1alpha1.GroupStateSpec{}, Balancers: map[types.UID]v1alpha1.BalancerStateSpec{}}
			for _, o := range d[1].items.List() {
				e := o.(*v1alpha1.Endpoint)
				vpc.Endpoints[e.Name] = e.Spec
			}
			for _, o := range d[2].items.List() {
				g := o.(*v1alpha1.GroupState)
				vpc.Groups[g.Spec.Group] = g.Spec
			}
			for _, o := range d[3].items.List() {
				b := o.(*v1alpha1.BalancerState)
				vpc.Balancers[types.UID(b.Name)] = b.Spec
			}
			s.vpcs[uid] = vpc
		}
	}
	return s, nil
}

// older says whether a is an older version than b.
func older(a, b string) bool {
	n, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && n < 0
}

func uids(all []types.UID) string {
	var s []string
	for _, u := range all {
		s = append(s, string(u))
	}
	slices.Sort(s)
	return strings.Join(s, ", ")
}
