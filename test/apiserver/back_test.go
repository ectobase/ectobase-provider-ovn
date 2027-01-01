// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
)

// TestHostsComeBack restores the store under all hosts at once: how long it takes until each has read it anew and said so, while all of them ask the
// server that just started. The controller gives ports away again 30 s after the state is served (tablesWait), and a host has to be done by then.
// A host asks for the History as the agent does, and then opens the same watches. OVN_HOSTS=1000 is the size that we want, OVN_AWAY=120
// how many seconds the server is away, and OVN_ROUNDS how many times.
func TestHostsComeBack(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a while")
	}
	number := func(name string, def int) int {
		if s := os.Getenv(name); s != "" {
			return must(strconv.Atoi(s))
		}
		return def
	}
	n, away, rounds := number("OVN_HOSTS", 100), time.Duration(number("OVN_AWAY", 15))*time.Second, number("OVN_ROUNDS", 1)
	s := &site{scheme: controller.Scheme()}
	t.Cleanup(s.stop)
	s.start()
	ctx, ours := t.Context(), s.controller(t)
	history := &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: "life-0"}}
	lives := func(c client.Client, id string) {
		t.Helper()
		if id != "life-0" {
			ok(t, c.Delete(ctx, history))
		}
		history = &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: id}}
		ok(t, c.Create(ctx, history))
		history.Spec.Served = true
		ok(t, c.Update(ctx, history))
	}
	lives(ours, "life-0")
	var all []client.Object
	for v := range manyVPCs {
		vpc := types.UID(fmt.Sprintf("many-%d", v))
		all = append(all, &dataplanev1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(vpc)}, Spec: dataplanev1alpha1.VPCStateSpec{Number: 1000000, MTU: 1400,
			Subnets: []dataplanev1alpha1.SubnetState{{UID: "s", Number: 1000001, IPv4: "10.0.0.0/16"}}}})
		for i := range endpointsPerVPC {
			all = append(all, endpoint(fmt.Sprintf("many-%d-%d", v, i), vpc, fmt.Sprintf("10.0.1.%d", i+2), "a.x"))
		}
	}
	for i := range n {
		name := "a." + hostNumber(i)
		ports := &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: name}}
		for k := range 100 {
			ports.Spec.Pieces = append(ports.Spec.Pieces, dataplanev1alpha1.HostPiece{Address: fmt.Sprintf("198.51.100.%d", i%250), First: int32(1024 + 64*k), Ports: 64, Giving: int64(k + 1), Endpoint: types.UID(fmt.Sprintf("vm-%d-%d", i, k/10)), State: dataplanev1alpha1.PieceOpen})
		}
		all = append(all, ports, &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.HostStateSpec{VPCs: vpcsOf(i)}},
			&dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: fmt.Sprintf("10.1.%d.%d", i/250, i%250+1)}})
	}
	for i := range 3 {
		all = append(all, &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("e%d", i)}, Spec: ovnv1alpha1.ForwarderSpec{Address: fmt.Sprintf("192.0.2.%d", i+1)}})
	}
	var making sync.WaitGroup
	for w := range 32 {
		making.Go(func() {
			for i := w; i < len(all); i += 32 {
				if err := ours.Create(ctx, all[i]); err != nil {
					t.Error(err)
				}
			}
		})
	}
	making.Wait()
	ok(t, ours.Create(ctx, cellCA("a", s.a)))
	if t.Failed() {
		t.FailNow()
	}

	type ready struct {
		who, life string
		at        time.Time
	}
	said := make(chan ready, n+3)
	for i := range n {
		name, c := "a."+hostNumber(i), s.comesBack(t, hostPair(t, s.a, hostNumber(i)))
		c.watches = append(watchesOf(i), plane+"/hostports?"+watchFrom+"metadata.name%3D"+name)
		c.done = func(ctx context.Context, life string) error {
			hs := &dataplanev1alpha1.HostState{}
			if err := c.api.Get(ctx, client.ObjectKey{Name: name}, hs); err != nil {
				return err
			}
			hs.Status.Applied = &dataplanev1alpha1.Version{History: life, ResourceVersion: hs.ResourceVersion}
			if err := c.api.Status().Update(ctx, hs); err != nil {
				return err
			}
			said <- ready{name, life, time.Now()}
			return nil
		}
		go c.follow(ctx)
	}
	for i := range 3 {
		name, c := fmt.Sprintf("e%d", i), s.comesBack(t, s.edge.Issue(t, fmt.Sprintf("forwarder:e%d", i)))
		c.watches = []string{plane + "/hostports?" + watchFrom, plane + "/tunnelhosts?" + watchFrom}
		c.done = func(_ context.Context, life string) error {
			said <- ready{name, life, time.Now()}
			return nil
		}
		go c.follow(ctx)
	}
	wait := func(life string, began time.Time) (hosts, forwarders []time.Duration) {
		t.Helper()
		for end := time.After(3 * time.Minute); len(hosts) < n || len(forwarders) < 3; {
			select {
			case r := <-said:
				switch {
				case r.life != life:
				case r.who[1] == '.':
					hosts = append(hosts, r.at.Sub(began).Round(10*time.Millisecond))
				default:
					forwarders = append(forwarders, r.at.Sub(began).Round(10*time.Millisecond))
				}
			case <-end:
				t.Fatalf("%d of %d hosts and %d forwarders are back", len(hosts), n, len(forwarders))
			}
		}
		slices.Sort(hosts)
		slices.Sort(forwarders)
		return hosts, forwarders
	}
	wait("life-0", time.Now())
	for round := range rounds {
		s.server.stop()
		// The store gets its new life where no host sees it.
		r := s.serve(t, s.etcd.URL.String(), "central.kubeconfig")
		there, err := client.New(r.config(s.controllerPair(t)), client.Options{Scheme: s.scheme})
		ok(t, err)
		lives(there, fmt.Sprintf("life-%d", round+1))
		r.stop()
		time.Sleep(away)
		began := time.Now()
		s.server = s.serveAt(t, s.server.port, s.etcd.URL.String(), "central.kubeconfig")
		up := time.Since(began).Round(10 * time.Millisecond)
		hosts, forwarders := wait(history.Spec.ID, began)
		pid := s.server.cmd.Process.Pid
		t.Logf("%d hosts, and the server was away for %v: it was ready after %v. Half of the hosts were done after %v, 99%% after %v, all after %v, and the 3 forwarders after %v. That took the server %v of CPU, and it has %d MB",
			n, away, up, hosts[n/2], hosts[n*99/100], hosts[n-1], forwarders, cpu(pid), rss(pid))
		if hosts[n-1] > 20*time.Second {
			t.Errorf("the last host needed %v, and others get its ports after 30 s", hosts[n-1])
		}
	}
}

// comer is a host or a forwarder that follows the store.
type comer struct {
	api     client.WithWatch
	http    *http.Client
	url     string
	watches []string
	done    func(ctx context.Context, life string) error
}

func (s *site) comesBack(t *testing.T, p pkitest.Pair) *comer {
	api, err := client.NewWithWatch(s.server.config(p), client.Options{Scheme: s.scheme, Mapper: node.Mapper()})
	ok(t, err)
	return &comer{api: api, http: s.http(t, &p).http, url: s.server.url}
}

// follow reads the History as the agent does. With each new life it opens all watches anew.
func (c *comer) follow(ctx context.Context) {
	stop, life := func() {}, ""
	// Also one that is listed: then it is not in the store yet.
	look := func(o any) {
		h, is := o.(*recordv1alpha1.History)
		if !is || h.Spec.ID == life {
			return
		}
		stop()
		life = h.Spec.ID
		var all context.Context
		all, stop = context.WithCancel(ctx) //nolint:gosec // the next life calls it
		go c.read(all, life)
	}
	raw := func(o metav1.ListOptions) *client.ListOptions {
		if o.ResourceVersion == "0" {
			o.ResourceVersion, o.ResourceVersionMatch = "", ""
		}
		return &client.ListOptions{Raw: &o}
	}
	var listed atomic.Bool
	r := cache.NewReflectorWithOptions(&cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			l := &recordv1alpha1.HistoryList{}
			listed.Store(true)
			err := c.api.List(ctx, l, raw(o), client.MatchingFields{"metadata.name": recordv1alpha1.HistoryName})
			return l, err
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			if o.SendInitialEvents == nil && !listed.Swap(false) {
				return nil, apierrors.NewResourceExpired("it is read again") // as the agent: a restored store is at an older version
			}
			return c.api.Watch(ctx, &recordv1alpha1.HistoryList{}, raw(o), client.MatchingFields{"metadata.name": recordv1alpha1.HistoryName})
		},
	}, &recordv1alpha1.History{}, looked{cache.NewStore(cache.MetaNamespaceKeyFunc), look}, cache.ReflectorOptions{Backoff: node.HistoryBackoff()})
	r.RunWithContext(ctx)
}

// looked calls look with each object that gets in.
type looked struct {
	cache.Store
	look func(o any)
}

func (l looked) Add(o any) error    { l.look(o); return l.Store.Add(o) }
func (l looked) Update(o any) error { l.look(o); return l.Store.Update(o) }
func (l looked) Replace(all []any, version string) error {
	for _, o := range all {
		l.look(o)
	}
	return l.Store.Replace(all, version)
}

// read opens all watches, and says so once each has sent what there is. It keeps nothing: 1,000 hosts are in one process here.
func (c *comer) read(ctx context.Context, life string) {
	var all sync.WaitGroup
	for _, w := range c.watches {
		var once sync.Once
		all.Add(1)
		go func() {
			for pause := 800 * time.Millisecond; ctx.Err() == nil; pause = min(2*pause, 30*time.Second) {
				_ = c.watch(ctx, w, func() { once.Do(all.Done) })
				select {
				case <-ctx.Done():
				case <-time.After(pause):
				}
			}
			once.Do(all.Done)
		}()
	}
	all.Wait()
	for ctx.Err() == nil && c.done(ctx, life) != nil {
		time.Sleep(time.Second)
	}
}

func (c *comer) watch(ctx context.Context, path string, synced func()) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, resp.Status)
	}
	for in := bufio.NewReaderSize(resp.Body, 4096); ; {
		event, err := in.ReadBytes('\n')
		if err != nil {
			return err
		}
		if bytes.Contains(event, []byte(`"k8s.io/initial-events-end":"true"`)) {
			synced()
		}
	}
}
