// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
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

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

// TestManyPorts measures dedicated NAT through the programs: how long it takes from a host that says that a VM needs more ports until it has them, and
// what the controller and the API server need for it. Each host has 10 VMs with 10 pieces each. OVN_HOSTS=1000 is the size that we want.
func TestManyPorts(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a while")
	}
	hosts := 50
	if s := os.Getenv("OVN_HOSTS"); s != "" {
		hosts = must(strconv.Atoi(s))
	}
	const vpcs, vmsPerVPC, piecesPerVM = 2, 5, 10
	perAddress := 900
	addresses := (hosts*vmsPerVPC*piecesPerVM + perAddress - 1) / perAddress

	s := &site{scheme: controller.Scheme(), api: "../../internal/porttest/apiserver"}
	t.Cleanup(s.stop)
	s.start()
	s.controllerProgram(t)
	ctx := t.Context()
	central, err := client.New(s.admin, client.Options{Scheme: s.scheme})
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
	stop := s.leader(t)
	ours := s.controller(t)
	all := func(n int, f func(i int) error) {
		t.Helper()
		var wg sync.WaitGroup
		for w := range 32 {
			wg.Go(func() {
				for i := w; i < n; i += 32 {
					if err := f(i); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
	}
	pool := &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"198.51.100.0/24"}, Namespaces: &metav1.LabelSelector{}}}
	eventuallyOK(t, "there is a pool", func() error { return client.IgnoreAlreadyExists(ours.Create(ctx, pool.DeepCopy())) })
	at := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "default", Name: name} }
	var ids [vpcs]types.UID
	for v := range vpcs {
		name := fmt.Sprintf("vpc-%d", v)
		o := &ovnv1alpha1.VPC{ObjectMeta: at(name)}
		ok(t, ours.Create(ctx, o))
		g := &ovnv1alpha1.NATGateway{ObjectMeta: at(name), Spec: ovnv1alpha1.NATGatewaySpec{VPCRef: ovnv1alpha1.LocalReference{Name: name}, Type: ovnv1alpha1.NATGatewayDedicated}}
		for i := range addresses {
			a := &ovnv1alpha1.IPAddress{ObjectMeta: at(fmt.Sprintf("out-%d-%d", v, i)), Spec: ovnv1alpha1.IPAddressSpec{PoolRef: ovnv1alpha1.LocalReference{Name: "internet"}, Family: ovnv1alpha1.IPv4}}
			ok(t, ours.Create(ctx, a))
			g.Spec.Addresses = append(g.Spec.Addresses, a.Name)
		}
		ok(t, ours.Create(ctx, g))
		eventuallyOK(t, "the VPC has an ID", func() error {
			if err := ours.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil || o.Status.ID == "" {
				return fmt.Errorf("%+v %w", o.Status, err)
			}
			ids[v] = o.Status.ID
			return nil
		})
	}
	records := func(v int) (l []recordv1alpha1.AddressPorts) {
		o := &recordv1alpha1.AddressPortsList{}
		ok(t, ours.List(ctx, o))
		for _, a := range o.Items {
			if a.Spec.Object == fmt.Sprintf("NATGateway/default/vpc-%d", v) {
				l = append(l, a)
			}
		}
		return l
	}
	eventuallyOK(t, "each host and each address is there", func() error {
		l := &dataplanev1alpha1.HostPortsList{}
		if err := ours.List(ctx, l); err != nil || len(l.Items) != hosts || len(records(0))+len(records(1)) != vpcs*addresses {
			return fmt.Errorf("%d hosts, %d and %d addresses: %w", len(l.Items), len(records(0)), len(records(1)), err)
		}
		return nil
	})
	stop()

	// The state of a day with much to do, as if it had come about.
	vm := func(v, h, i int) string { return fmt.Sprintf("vm-%d-%d-%d", v, h, i) }
	all(vpcs*hosts*vmsPerVPC, func(i int) error {
		v, h, k := i%vpcs, i/vpcs/vmsPerVPC, i/vpcs%vmsPerVPC
		name, host := vm(v, h, k), "a."+hostNumber(h)
		holder := dataplane.HolderName(name, "eth0")
		if err := ours.Create(ctx, &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: holder}, Spec: recordv1alpha1.InterfaceRecordSpec{MachineID: name, Interface: "eth0",
			Runs: []recordv1alpha1.Run{{Attachment: "att-" + name, Epoch: 2, Host: host, NetworkInterface: types.UID(name), State: recordv1alpha1.RunPlaced}}}}); err != nil {
			return err
		}
		return ours.Create(ctx, &dataplanev1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.EndpointSpec{VPC: ids[v], Subnet: "s", Number: 2,
			Addresses: []string{fmt.Sprintf("10.0.%d.%d", h/50, h%50*5+k+1)}, Holder: holder, Place: &dataplanev1alpha1.Place{Host: host, Attachment: "att-" + name}}})
	})
	pieces := 0
	for v := range vpcs {
		l := records(v)
		next := 0
		for i := range l {
			for port := int32(1024); next < hosts*vmsPerVPC*piecesPerVM && len(l[i].Spec.Pieces) < perAddress; port += 64 {
				h, k := next%hosts, next/hosts%vmsPerVPC
				l[i].Spec.Given++
				l[i].Spec.Pieces = append(l[i].Spec.Pieces, recordv1alpha1.AddressPiece{First: port, Ports: 64, Giving: l[i].Spec.Given, Host: "a." + hostNumber(h), Endpoint: types.UID(vm(v, h, k))})
				next++
			}
			ok(t, ours.Update(ctx, &l[i]))
			pieces += len(l[i].Spec.Pieces)
		}
	}

	// Each host follows its own, and says every 4 s that it is there. Three forwarders follow all.
	ok(t, client.IgnoreAlreadyExists(ours.Create(ctx, cellCA("a", s.a))))
	type seen struct {
		mu    sync.Mutex
		ports map[types.UID]int32
		more  chan struct{}
	}
	saw := make([]*seen, hosts)
	apis := make([]client.WithWatch, hosts)
	follow := func(c client.WithWatch, opts []client.ListOption, on func(*dataplanev1alpha1.HostPorts)) error {
		l := &dataplanev1alpha1.HostPortsList{}
		if err := c.List(ctx, l, opts...); err != nil {
			return err
		}
		for i := range l.Items {
			on(&l.Items[i])
		}
		w, err := c.Watch(ctx, &dataplanev1alpha1.HostPortsList{}, append(opts, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: l.ResourceVersion, AllowWatchBookmarks: true}})...)
		if err != nil {
			return err
		}
		go func() {
			for e := range w.ResultChan() {
				if o, is := e.Object.(*dataplanev1alpha1.HostPorts); is && e.Type != watch.Bookmark {
					on(o)
				}
			}
		}()
		return nil
	}
	mapper := ours.RESTMapper()
	eventuallyOK(t, "a host gets in", func() error {
		c, err := client.New(s.server.config(hostPair(t, s.a, hostNumber(0))), client.Options{Scheme: s.scheme, Mapper: mapper})
		if err != nil {
			return err
		}
		return c.Get(ctx, client.ObjectKey{Name: "a." + hostNumber(0)}, &dataplanev1alpha1.HostPorts{})
	})
	all(hosts, func(h int) error {
		cfg := s.server.config(hostPair(t, s.a, hostNumber(h)))
		c, err := client.NewWithWatch(cfg, client.Options{Scheme: s.scheme, Mapper: mapper})
		if err != nil {
			return err
		}
		x := &seen{more: make(chan struct{}, 1)}
		saw[h], apis[h] = x, c
		return follow(c, []client.ListOption{client.MatchingFields{"metadata.name": "a." + hostNumber(h)}}, func(o *dataplanev1alpha1.HostPorts) {
			x.mu.Lock()
			x.ports = map[types.UID]int32{}
			for _, p := range o.Spec.Pieces {
				x.ports[p.Endpoint] += p.Ports
			}
			x.mu.Unlock()
			select {
			case x.more <- struct{}{}:
			default:
			}
		})
	})
	renewing, enough := context.WithCancel(ctx)
	defer enough()
	for h := range hosts {
		go func() {
			time.Sleep(time.Duration(h) * 4 * time.Second / time.Duration(hosts))
			for renewing.Err() == nil {
				hs := &dataplanev1alpha1.HostState{}
				if err := apis[h].Get(renewing, client.ObjectKey{Name: "a." + hostNumber(h)}, hs); err == nil {
					hs.Status.RenewTime, hs.Status.Ready, hs.Status.TunnelAddress = metav1.NowMicro(), true, fmt.Sprintf("10.1.%d.%d", h/250, h%250+1)
					_ = apis[h].Status().Update(renewing, hs)
				}
				time.Sleep(4 * time.Second)
			}
		}()
	}

	began := time.Now()
	stop = s.leader(t)
	defer stop()
	eventuallyOK(t, "each host has its pieces", func() error {
		sum := int32(0)
		for _, x := range saw {
			x.mu.Lock()
			for _, n := range x.ports {
				sum += n
			}
			x.mu.Unlock()
		}
		if sum != int32(pieces*64) {
			return fmt.Errorf("they have %d ports of %d", sum, pieces*64)
		}
		return nil
	})
	t.Logf("%d hosts, %d pieces of %d addresses: a new controller had told each host what it has after %v", hosts, pieces, vpcs*addresses, time.Since(began).Round(time.Millisecond))
	time.Sleep(10 * time.Second) // it does other things too when it starts
	server, ctl := s.server.cmd.Process.Pid, s.controllerPID
	report := func(what string, f func()) {
		a, b, start := cpu(server), cpu(ctl), time.Now()
		f()
		d := time.Since(start)
		share := func(pid int, was time.Duration) string {
			used := cpu(pid) - was
			return fmt.Sprintf("%v, %.0f%% of a core, %d MB", used.Round(10*time.Millisecond), 100*float64(used)/float64(d), rss(pid))
		}
		t.Logf("%s, in %v: the API server %s, the controller %s", what, d.Round(time.Millisecond), share(server, a), share(ctl, b))
	}
	report("nobody needs anything", func() { time.Sleep(10 * time.Second) })

	needs := func(v, h, k int) time.Duration {
		id := types.UID(vm(v, h, k))
		x := saw[h]
		x.mu.Lock()
		has := x.ports[id]
		x.mu.Unlock()
		start := time.Now()
		for {
			o := &dataplanev1alpha1.HostPorts{}
			err := apis[h].Get(ctx, client.ObjectKey{Name: "a." + hostNumber(h)}, o)
			if err == nil {
				o.Status.Needs = []dataplanev1alpha1.PortsNeed{{Endpoint: id, Family: "IPv4", Has: has}}
				err = apis[h].Status().Update(ctx, o)
			}
			if err == nil {
				break
			}
			if !apierrors.IsConflict(err) {
				t.Error(err)
				return 0
			}
		}
		for {
			x.mu.Lock()
			now := x.ports[id]
			x.mu.Unlock()
			if now > has {
				return time.Since(start)
			}
			select {
			case <-x.more:
			case <-time.After(20 * time.Second):
				o, e := &dataplanev1alpha1.HostPorts{}, &dataplanev1alpha1.Endpoint{}
				err := errors.Join(ours.Get(ctx, client.ObjectKey{Name: "a." + hostNumber(h)}, o), ours.Get(ctx, client.ObjectKey{Name: string(id)}, e))
				t.Errorf("%s on %s gets nothing: %+v %+v %v", id, hostNumber(h), o.Status, e.Spec, err)
				t.Logf("%+v", o.Spec.Pieces)
				return 0
			}
		}
	}
	show := func(what string, all []time.Duration) {
		slices.Sort(all)
		n := len(all)
		t.Logf("%s: half of them within %v, 99%% within %v, all within %v", what, all[n/2].Round(time.Millisecond), all[n*99/100].Round(time.Millisecond), all[n-1].Round(time.Millisecond))
	}
	report("one VM after the other needs more", func() {
		var each []time.Duration
		for i := range min(hosts, 50) {
			each = append(each, needs(i%vpcs, i, 0))
		}
		show("one VM at a time", each)
	})
	report("a VM on each host needs more at once", func() {
		each := make([]time.Duration, hosts)
		var wg sync.WaitGroup
		for h := range hosts {
			wg.Go(func() { each[h] = needs(h%vpcs, h, 1) })
		}
		wg.Wait()
		show("one VM on each host at once", each)
	})

	// How soon a forwarder knows that it has no object any more.
	f := &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: ovnv1alpha1.ForwarderSpec{Address: "192.0.2.1"}}
	ok(t, ours.Create(ctx, f))
	c, err := client.NewWithWatch(s.server.config(s.edge.Issue(t, "forwarder:edge")), client.Options{Scheme: s.scheme, Mapper: mapper})
	ok(t, err)
	w, err := c.Watch(ctx, &ovnv1alpha1.ForwarderList{}, client.MatchingFields{"metadata.name": "edge"}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: f.ResourceVersion}})
	ok(t, err)
	began = time.Now()
	ok(t, ours.Delete(ctx, f))
	for e := range w.ResultChan() {
		if e.Type == watch.Deleted {
			t.Logf("a forwarder with contact knows after %v that it has no object", time.Since(began).Round(time.Millisecond))
			break
		}
	}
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
