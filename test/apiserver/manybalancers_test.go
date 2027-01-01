// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// lists are the public load balancers as a forwarder is told of them.
type lists struct {
	mu   sync.Mutex
	all  map[types.UID]dataplanev1alpha1.BalancerStateSpec
	next chan struct{} // closed with the next word
}

func (l *lists) say(o *dataplanev1alpha1.BalancerState, gone bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.all[types.UID(o.Name)] = o.Spec; gone {
		delete(l.all, types.UID(o.Name))
	}
	close(l.next)
	l.next = make(chan struct{})
}

// until waits until something is true of a load balancer.
func (l *lists) until(t *testing.T, b types.UID, what string, f func(dataplanev1alpha1.BalancerStateSpec) bool) {
	t.Helper()
	for end := time.After(2 * time.Minute); ; {
		l.mu.Lock()
		s, next := l.all[b], l.next
		l.mu.Unlock()
		if f(s) {
			return
		}
		select {
		case <-next:
		case <-end:
			t.Errorf("%s: %s is told as %+v", what, b, s)
			return
		}
	}
}

func (k *crowd) lists(ctx context.Context) *lists {
	k.t.Helper()
	l := &lists{all: map[types.UID]dataplanev1alpha1.BalancerStateSpec{}, next: make(chan struct{})}
	c, err := client.NewWithWatch(k.server.config(k.controllerPair(k.t)), client.Options{Scheme: k.scheme})
	ok(k.t, err)
	w, err := c.Watch(ctx, &dataplanev1alpha1.BalancerStateList{}, client.MatchingFields{"spec.public": "true"})
	ok(k.t, err)
	go func() {
		for e := range w.ResultChan() {
			if o, is := e.Object.(*dataplanev1alpha1.BalancerState); is && e.Type != watch.Bookmark {
				l.say(o, e.Type == watch.Deleted)
			}
		}
	}()
	return l
}

// TestManyBalancers measures 1,000 public load balancers with two targets each through the programs, and a host that is lost with 50 of these targets,
// each of another load balancer. Who watches them sees what a forwarder would.
func TestManyBalancers(t *testing.T) {
	hosts := manyHosts(t)
	const many, vms, lost, perVPC = 1000, 2000, 50, 100
	k := newCrowd(t, hosts, "../../internal/porttest/apiserver")
	k.applies = true
	ctx, ours := t.Context(), k.ours
	stop := k.leader(t)
	at := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "default", Name: name} }
	in := func(what string, i int) string { return fmt.Sprintf("%s-%d", what, i) }
	eventuallyOK(t, "there is a pool", func() error {
		return client.IgnoreAlreadyExists(ours.Create(ctx, &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"2001:db8:f::/112"}, Namespaces: &metav1.LabelSelector{}}}))
	})
	ok(t, ours.Create(ctx, &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: ovnv1alpha1.ForwarderSpec{Address: "192.0.2.1"}}))
	vpcs, subnets := make([]*ovnv1alpha1.VPC, vms/perVPC), make([]*ovnv1alpha1.Subnet, vms/perVPC)
	for v := range vpcs {
		vpcs[v] = &ovnv1alpha1.VPC{ObjectMeta: at(in("vpc", v))}
		subnets[v] = &ovnv1alpha1.Subnet{ObjectMeta: at(in("subnet", v)), Spec: ovnv1alpha1.SubnetSpec{VPCRef: ovnv1alpha1.LocalReference{Name: in("vpc", v)}, IPv4: "10.0.0.0/24", IPv6: "fd00:0:0:1::/64"}}
		ok(t, ours.Create(ctx, vpcs[v]))
		ok(t, ours.Create(ctx, subnets[v]))
		ok(t, ours.Create(ctx, &ovnv1alpha1.SecurityGroup{ObjectMeta: at(in("clients", v)), Spec: ovnv1alpha1.SecurityGroupSpec{VPCRef: ovnv1alpha1.LocalReference{Name: in("vpc", v)},
			Ingress: []ovnv1alpha1.IngressRule{{From: ovnv1alpha1.Peer{Prefix: "::/0"}}}}}))
	}
	// The VMs 2n and 2n+1 are for the load balancer n. Of the first 50, one is on the first host, and all others are on the others.
	hostOf := func(i int) int {
		if i%2 == 0 && i < 2*lost {
			return 0
		}
		return 1 + i%(hosts-1)
	}
	label := func(i int) map[string]string { return map[string]string{"app": in("app", i/2)} }
	k.all(vms, func(i int) error {
		n := &ovnv1alpha1.NetworkInterface{ObjectMeta: at(in("vm", i)), Spec: ovnv1alpha1.NetworkInterfaceSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: in("subnet", i/perVPC)}, SecurityGroups: []string{in("clients", i/perVPC)}}}
		n.Labels = label(i)
		return ours.Create(ctx, n)
	})
	nics := make([]*ovnv1alpha1.NetworkInterface, vms)
	waitAll(t, "each interface is ready", func() error {
		for i := range nics {
			if nics[i] == nil {
				n := &ovnv1alpha1.NetworkInterface{}
				if err := ours.Get(ctx, client.ObjectKey{Namespace: "default", Name: in("vm", i)}, n); err != nil || !meta.IsStatusConditionTrue(n.Status.Conditions, ovnv1alpha1.ConditionReady) {
					return fmt.Errorf("%s: %+v %w", n.Name, n.Status, err)
				}
				nics[i] = n
			}
		}
		return nil
	})
	stop()
	for v := range vpcs {
		ok(t, ours.Get(ctx, client.ObjectKeyFromObject(vpcs[v]), vpcs[v]))
		ok(t, ours.Get(ctx, client.ObjectKeyFromObject(subnets[v]), subnets[v]))
	}
	attachment := func(i, run int) string { return fmt.Sprintf("att-%d.%d", i, run) }
	// runs is what the provider writes when a VM is started on a host, or when it was there and core takes it to be off: host -1.
	runs := func(i, run, host int) error {
		// The controller writes both too, and then the provider tries again.
		if err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			r := &recordv1alpha1.InterfaceRecord{}
			if err := ours.Get(ctx, client.ObjectKey{Name: dataplane.HolderName(in("vm", i), "eth0")}, r); err != nil {
				return err
			}
			for k := range r.Spec.Runs {
				r.Spec.Runs[k].State = recordv1alpha1.RunClosing // its host did not say that it closed the port
			}
			if host >= 0 {
				r.Spec.Runs = append(r.Spec.Runs, recordv1alpha1.Run{Attachment: attachment(i, run), Epoch: int64(run), Host: "a." + hostNumber(host), NetworkInterface: nics[i].Status.ID, State: recordv1alpha1.RunPlaced})
			}
			return ours.Update(ctx, r)
		}); err != nil {
			return err
		}
		return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			e := &dataplanev1alpha1.Endpoint{}
			if err := ours.Get(ctx, client.ObjectKey{Name: string(nics[i].Status.ID)}, e); err != nil {
				return err
			}
			if e.Spec.Place = nil; host >= 0 {
				e.Spec.Place = &dataplanev1alpha1.Place{Host: "a." + hostNumber(host), Attachment: attachment(i, run)}
			}
			return ours.Update(ctx, e)
		})
	}
	k.all(vms, func(i int) error {
		holder := dataplane.HolderName(in("vm", i), "eth0")
		if err := ours.Create(ctx, &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: holder}, Spec: recordv1alpha1.InterfaceRecordSpec{MachineID: in("vm", i), Interface: "eth0"}}); err != nil {
			return err
		}
		if err := ours.Create(ctx, &dataplanev1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: string(nics[i].Status.ID)}, Spec: dataplanev1alpha1.EndpointSpec{VPC: vpcs[i/perVPC].Status.ID, Subnet: subnets[i/perVPC].Status.ID,
			Number: int32(i%perVPC + 2), Addresses: nics[i].Status.Addresses, Holder: holder}}); err != nil { //nolint:gosec // few
			return err
		}
		return runs(i, 2, hostOf(i))
	})
	for h := range hosts { // no cell is connected, so nobody else makes them
		ok(t, ours.Create(ctx, &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: "a." + hostNumber(h)}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: fmt.Sprintf("10.1.%d.%d", h/250, h%250+1)}}))
	}
	k.follow()
	// The checks of each host find all its targets well.
	passes := func(i, run, host int) {
		x := k.saw[host]
		x.mu.Lock()
		defer x.mu.Unlock()
		x.checked = append(slices.Clone(x.checked), dataplanev1alpha1.Checked{Endpoint: nics[i].Status.ID, Attachment: attachment(i, run), Healthy: []dataplanev1alpha1.Check{{Family: "IPv6", Protocol: "TCP", Port: 8443}}})
	}
	for i := range vms {
		passes(i, 2, hostOf(i))
	}
	l := k.lists(ctx)
	stop = k.leader(t)
	defer func() { stop() }()
	time.Sleep(10 * time.Second) // it does other things too when it starts
	k.report("there is no load balancer", func() { time.Sleep(10 * time.Second) })

	target := func(i int) func(dataplanev1alpha1.BalancerTarget) bool {
		return func(x dataplanev1alpha1.BalancerTarget) bool { return x.Endpoint == nics[i].Status.ID && !x.Leaving }
	}
	serves := func(s dataplanev1alpha1.BalancerStateSpec, i int, host int) bool {
		at := slices.IndexFunc(s.Targets, target(i))
		return at >= 0 && len(s.Targets[at].Healthy) > 0 && s.Targets[at].Host == "a."+hostNumber(host)
	}
	ids := make([]types.UID, many)
	// each does something with so many, and shows how long it took from the first one until each was told.
	each := func(what string, n int, do func(i int) error, told func(i int)) {
		t.Helper()
		began, took := time.Now(), make([]time.Duration, n)
		k.all(n, do)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { told(i); took[i] = time.Since(began) })
		}
		wg.Wait()
		k.show(what, took)
	}
	k.report("1,000 load balancers are made at once", func() {
		each("until the forwarders are told two healthy targets, and their hosts the address", many, func(i int) error {
			b := &ovnv1alpha1.LoadBalancer{ObjectMeta: at(in("lb", i)), Spec: ovnv1alpha1.LoadBalancerSpec{VPCRef: ovnv1alpha1.LocalReference{Name: in("vpc", 2*i/perVPC)}, PoolRef: ovnv1alpha1.LocalReference{Name: "internet"},
				Ports: []ovnv1alpha1.LoadBalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}}, Targets: metav1.LabelSelector{MatchLabels: label(2 * i)}}}
			err := ours.Create(ctx, b)
			ids[i] = b.UID
			return err
		}, func(i int) {
			l.until(t, ids[i], "it is made", func(s dataplanev1alpha1.BalancerStateSpec) bool {
				return serves(s, 2*i, hostOf(2*i)) && serves(s, 2*i+1, hostOf(2*i+1))
			})
			k.gets(hostOf(2*i), ids[i], 0)
			k.gets(hostOf(2*i+1), ids[i], 0)
		})
	})
	available := func() error {
		all := &ovnv1alpha1.LoadBalancerList{}
		if err := ours.List(ctx, all); err != nil {
			return err
		}
		says := map[string]int{}
		for _, b := range all.Items {
			if c := meta.FindStatusCondition(b.Status.Conditions, ovnv1alpha1.ConditionReady); c != nil {
				says[c.Reason]++
			}
		}
		if says["Available"] != many {
			return fmt.Errorf("%v of %d", says, many)
		}
		return nil
	}
	waitAll(t, "each is available", available)
	k.report("each has two targets, and nothing happens", func() { time.Sleep(20 * time.Second) })

	change := func(i int, labels map[string]string) error {
		for {
			n := &ovnv1alpha1.NetworkInterface{}
			if err := ours.Get(ctx, client.ObjectKeyFromObject(nics[i]), n); err != nil {
				return err
			}
			n.Labels = labels
			if err := ours.Update(ctx, n); err == nil || !apierrors.IsConflict(err) {
				return err
			}
		}
	}
	k.report("one target after the other leaves, and comes back", func() {
		var leave, come []time.Duration
		for i := many; i < many+50; i++ {
			for _, labels := range []map[string]string{nil, label(i)} {
				began := time.Now()
				ok(t, change(i, labels))
				l.until(t, ids[i/2], "its label changed", func(s dataplanev1alpha1.BalancerStateSpec) bool {
					return slices.ContainsFunc(s.Targets, target(i)) == (labels != nil)
				})
				if d := time.Since(began); labels == nil {
					leave = append(leave, d)
				} else {
					come = append(come, d)
				}
			}
		}
		k.show("one leaves", leave)
		k.show("one comes back", come)
	})

	// The host is lost: core takes its VMs to be off, and says so to the provider. Then they run on other hosts.
	k.report("50 targets of one host are off", func() {
		each("until the forwarders are told", lost, func(i int) error { return runs(2*i, 2, -1) }, func(i int) {
			l.until(t, ids[i], "its host is lost", func(s dataplanev1alpha1.BalancerStateSpec) bool {
				return !slices.ContainsFunc(s.Targets, func(x dataplanev1alpha1.BalancerTarget) bool {
					return target(2*i)(x) && (x.Host != "" || len(x.Healthy) > 0)
				})
			})
		})
	})
	next := func(i int) int { return 1 + (i+7)%(hosts-1) }
	k.report("they run on other hosts, which check them every 4 s", func() {
		each("until the new hosts have the address, and the forwarders are told that the targets are healthy there", lost, func(i int) error {
			passes(2*i, 3, next(i))
			return runs(2*i, 3, next(i))
		}, func(i int) {
			l.until(t, ids[i], "it runs again", func(s dataplanev1alpha1.BalancerStateSpec) bool { return serves(s, 2*i, next(i)) })
			k.gets(next(i), ids[i], 0)
		})
	})
	waitAll(t, "each is available", available)

	// Another controller leads.
	stop()
	ok(t, ours.DeleteAllOf(ctx, &dataplanev1alpha1.HostPorts{}))
	eventuallyOK(t, "no host knows anything", func() error {
		if n := k.open(); n != 0 {
			return fmt.Errorf("%d ports", n)
		}
		return nil
	})
	began := time.Now()
	stop = k.leader(t)
	waitAll(t, "each host has its addresses", func() error {
		for i := range vms {
			h := hostOf(i)
			if h == 0 {
				h = next(i / 2)
			}
			if k.saw[h].has(ids[i/2]) == 0 {
				return fmt.Errorf("the host of %d has nothing", i)
			}
		}
		return nil
	})
	t.Logf("%d hosts, %d load balancers: a new controller had told each host what it has after %v", hosts, many, time.Since(began).Round(time.Millisecond))
	k.report("the 10 s after that", func() { time.Sleep(10 * time.Second) })
}
