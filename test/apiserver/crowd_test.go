// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

// manyHosts is how many the tests have that measure public addresses and ports. OVN_HOSTS=1000 is the size that we want.
func manyHosts(t *testing.T) int {
	if testing.Short() {
		t.Skip("takes a while")
	}
	if s := os.Getenv("OVN_HOSTS"); s != "" {
		return must(strconv.Atoi(s))
	}
	return 50
}

// crowd is a provider of its own, as programs, with a cell a of many hosts that follow their HostPorts.
type crowd struct {
	*site
	t     *testing.T
	hosts int
	ours  client.Client // as the controller
	saw   []*seen
	apis  []client.WithWatch // as each host
	// applies has each host say too that it has done what it was told.
	applies bool
}

// seen is what a host was told last.
type seen struct {
	mu         sync.Mutex
	ports      map[types.UID]int32 // that are open, by endpoint or public load balancer
	next       chan struct{}       // closed with the next word
	last       string              // the version of it
	generation int64
	// checked is what it says of the targets of load balancers.
	checked []dataplanev1alpha1.Checked
}

func (x *seen) has(endpoint types.UID) int32 {
	n, _ := x.look(endpoint)
	return n
}

func (x *seen) look(endpoint types.UID) (ports int32, next chan struct{}) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.ports[endpoint], x.next
}

// newCrowd starts all of it, with another API server than the real one if program is set.
func newCrowd(t *testing.T, hosts int, program string) *crowd {
	k := &crowd{site: &site{scheme: controller.Scheme(), program: program}, t: t, hosts: hosts, saw: make([]*seen, hosts), apis: make([]client.WithWatch, hosts)}
	t.Cleanup(k.stop)
	k.start()
	k.controllerProgram(t)
	ctx := t.Context()
	central, err := client.New(k.admin, client.Options{Scheme: k.scheme})
	ok(t, err)
	for _, ns := range []string{runtimev1alpha1.ProviderNamespace, runtimev1alpha1.DefaultProviderLeaseNamespace} {
		ok(t, client.IgnoreAlreadyExists(central.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})))
	}
	cell := &computev1alpha1.ComputeCell{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	ok(t, central.Create(ctx, cell))
	for i := range hosts {
		cell.Status.Hosts = append(cell.Status.Hosts, computev1alpha1.CellHost{Name: hostNumber(i), UID: types.UID(hostNumber(i))})
	}
	ok(t, central.Status().Update(ctx, cell))
	k.ours = k.controller(t)
	return k
}

// all does something many times, 32 at once.
func (k *crowd) all(n int, f func(i int) error) {
	k.t.Helper()
	var wg sync.WaitGroup
	for w := range 32 {
		wg.Go(func() {
			for i := w; i < n; i += 32 {
				if err := f(i); err != nil {
					k.t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if k.t.Failed() {
		k.t.FailNow()
	}
}

// follow has each host follow its own HostPorts, and say every 4 s that it is there.
func (k *crowd) follow() {
	k.t.Helper()
	ctx, mapper := k.t.Context(), k.ours.RESTMapper()
	ok(k.t, client.IgnoreAlreadyExists(k.ours.Create(ctx, cellCA("a", k.a))))
	eventuallyOK(k.t, "a host gets in", func() error {
		c, err := client.New(k.server.config(hostPair(k.t, k.a, hostNumber(0))), client.Options{Scheme: k.scheme, Mapper: mapper})
		if err != nil {
			return err
		}
		return c.Get(ctx, client.ObjectKey{Name: "a." + hostNumber(0)}, &dataplanev1alpha1.HostPorts{})
	})
	k.all(k.hosts, func(h int) error {
		c, err := client.NewWithWatch(k.server.config(hostPair(k.t, k.a, hostNumber(h))), client.Options{Scheme: k.scheme, Mapper: mapper})
		if err != nil {
			return err
		}
		x := &seen{next: make(chan struct{})}
		k.saw[h], k.apis[h] = x, c
		return watchPorts(ctx, c, []client.ListOption{client.MatchingFields{"metadata.name": "a." + hostNumber(h)}}, func(o *dataplanev1alpha1.HostPorts, gone bool) {
			x.mu.Lock()
			x.ports, x.last, x.generation = map[types.UID]int32{}, o.ResourceVersion, o.Generation
			for _, p := range o.Spec.Pieces {
				if !gone && p.State == dataplanev1alpha1.PieceOpen {
					x.ports[cmp.Or(p.Endpoint, p.Balancer)] += p.Ports
				}
			}
			close(x.next)
			x.next = make(chan struct{})
			x.mu.Unlock()
		})
	})
	life := &recordv1alpha1.History{}
	ok(k.t, k.ours.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, life))
	for h := range k.hosts {
		go func() {
			time.Sleep(time.Duration(h) * 4 * time.Second / time.Duration(k.hosts))
			for ctx.Err() == nil {
				hs := &dataplanev1alpha1.HostState{}
				if err := k.apis[h].Get(ctx, client.ObjectKey{Name: "a." + hostNumber(h)}, hs); err == nil {
					hs.Status.RenewTime, hs.Status.Ready, hs.Status.TunnelAddress = metav1.NowMicro(), true, fmt.Sprintf("10.1.%d.%d", h/250, h%250+1)
					x := k.saw[h]
					x.mu.Lock()
					if hs.Status.Checked = x.checked; k.applies && x.last != "" {
						hs.Status.Applied, hs.Status.Ports = &dataplanev1alpha1.Version{History: life.Spec.ID, ResourceVersion: x.last}, x.generation
					}
					x.mu.Unlock()
					if err := k.apis[h].Status().Update(ctx, hs); err != nil && ctx.Err() == nil && !apierrors.IsConflict(err) {
						k.t.Logf("%s does not get through: %v", hs.Name, err)
					}
				}
				time.Sleep(4 * time.Second)
			}
		}()
	}
}

func watchPorts(ctx context.Context, c client.WithWatch, opts []client.ListOption, on func(o *dataplanev1alpha1.HostPorts, gone bool)) error {
	l := &dataplanev1alpha1.HostPortsList{}
	if err := c.List(ctx, l, opts...); err != nil {
		return err
	}
	for i := range l.Items {
		on(&l.Items[i], false)
	}
	w, err := c.Watch(ctx, &dataplanev1alpha1.HostPortsList{}, append(opts, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: l.ResourceVersion, AllowWatchBookmarks: true}})...)
	if err != nil {
		return err
	}
	go func() {
		for e := range w.ResultChan() {
			if o, is := e.Object.(*dataplanev1alpha1.HostPorts); is && e.Type != watch.Bookmark {
				on(o, e.Type == watch.Deleted)
			}
		}
	}()
	return nil
}

// open is how many ports all hosts together have.
func (k *crowd) open() (sum int64) {
	for _, x := range k.saw {
		sum += x.all()
	}
	return sum
}

func (x *seen) all() (sum int64) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, n := range x.ports {
		sum += int64(n)
	}
	return sum
}

// gets waits until a host is told that an endpoint has more ports than these.
func (k *crowd) gets(h int, endpoint types.UID, than int32) {
	k.t.Helper()
	for end := time.After(time.Minute); ; {
		has, next := k.saw[h].look(endpoint)
		if has > than {
			return
		}
		select {
		case <-next:
		case <-end:
			o, e := &dataplanev1alpha1.HostPorts{}, &dataplanev1alpha1.Endpoint{}
			ctx := k.t.Context()
			err := errors.Join(k.ours.Get(ctx, client.ObjectKey{Name: "a." + hostNumber(h)}, o), k.ours.Get(ctx, client.ObjectKey{Name: string(endpoint)}, e))
			k.t.Errorf("%s on %s gets nothing: %+v %+v %v", endpoint, hostNumber(h), o, e.Spec, err)
			return
		}
	}
}

// needs has a host say that a VM needs more ports with IPv4, and returns how long it takes until it has some. Of what it has, other are not for IPv4.
func (k *crowd) needs(h int, id types.UID, other int32) time.Duration {
	k.t.Helper()
	ctx, has, start := k.t.Context(), k.saw[h].has(id), time.Now()
	for {
		o := &dataplanev1alpha1.HostPorts{}
		err := k.apis[h].Get(ctx, client.ObjectKey{Name: "a." + hostNumber(h)}, o)
		if err == nil {
			o.Status.Needs = []dataplanev1alpha1.PortsNeed{{Endpoint: id, Family: "IPv4", Has: has - other}}
			err = k.apis[h].Status().Update(ctx, o)
		}
		if err == nil {
			break
		}
		if !apierrors.IsConflict(err) {
			k.t.Error(err)
			return 0
		}
	}
	k.gets(h, id, has)
	return time.Since(start)
}

// report says what the API server and the controller needed for something.
func (k *crowd) report(what string, f func()) {
	k.t.Helper()
	server, ctl := k.server.cmd.Process.Pid, k.controllerPID
	a, b, start := cpu(server), cpu(ctl), time.Now()
	f()
	d := time.Since(start)
	share := func(pid int, was time.Duration) string {
		used := cpu(pid) - was
		return fmt.Sprintf("%v, %.0f%% of a core, %d MB", used.Round(10*time.Millisecond), 100*float64(used)/float64(d), rss(pid))
	}
	k.t.Logf("%s, in %v: the API server %s, the controller %s", what, d.Round(time.Millisecond), share(server, a), share(ctl, b))
}

func (k *crowd) show(what string, all []time.Duration) {
	k.t.Helper()
	slices.Sort(all)
	n := len(all)
	k.t.Logf("%s: half of them within %v, 99%% within %v, all within %v", what, all[n/2].Round(time.Millisecond), all[n*99/100].Round(time.Millisecond), all[n-1].Round(time.Millisecond))
}

func eventuallyOK(t *testing.T, what string, f func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}

// cpu is what a process has used of it, and rss its memory in MB.
func cpu(pid int) time.Duration {
	b := must(os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)))
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return time.Duration(must(strconv.Atoi(f[11]))+must(strconv.Atoi(f[12]))) * 10 * time.Millisecond // of 100 a second, everywhere
}

func rss(pid int) int {
	for l := range strings.Lines(string(must(os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))))) {
		if s, is := strings.CutPrefix(l, "VmRSS:"); is {
			return must(strconv.Atoi(strings.Fields(s)[0])) / 1024
		}
	}
	return 0
}
