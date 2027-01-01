// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// TestManyPorts measures dedicated NAT through the programs: how long it takes from a host that says that a VM needs more ports until it has them, and
// what the controller and the API server need for it. Each host has 10 VMs with 10 pieces each. OVN_HOSTS=1000 is the size that we want.
func TestManyPorts(t *testing.T) {
	hosts := manyHosts(t)
	const vpcs, vmsPerVPC, piecesPerVM = 2, 5, 10
	perAddress := 900
	addresses := (hosts*vmsPerVPC*piecesPerVM + perAddress - 1) / perAddress

	k := newCrowd(t, hosts, "")
	ctx, ours, all := t.Context(), k.ours, k.all
	stop := k.leader(t)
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
		v, h, n := i%vpcs, i/vpcs/vmsPerVPC, i/vpcs%vmsPerVPC
		name, host := vm(v, h, n), "a."+hostNumber(h)
		holder := dataplane.HolderName(name, "eth0")
		if err := ours.Create(ctx, &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: holder}, Spec: recordv1alpha1.InterfaceRecordSpec{MachineID: name, Interface: "eth0",
			Runs: []recordv1alpha1.Run{{Attachment: "att-" + name, Epoch: 2, Host: host, NetworkInterface: types.UID(name), State: recordv1alpha1.RunPlaced}}}}); err != nil {
			return err
		}
		return ours.Create(ctx, &dataplanev1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.EndpointSpec{VPC: ids[v], Subnet: "s", Number: 2,
			Addresses: []string{fmt.Sprintf("10.0.%d.%d", h/50, h%50*5+n+1)}, Holder: holder, Place: &dataplanev1alpha1.Place{Host: host, Attachment: "att-" + name}}})
	})
	pieces := 0
	for v := range vpcs {
		l := records(v)
		next := 0
		for i := range l {
			for port := int32(1024); next < hosts*vmsPerVPC*piecesPerVM && len(l[i].Spec.Pieces) < perAddress; port += 64 {
				h, n := next%hosts, next/hosts%vmsPerVPC
				l[i].Spec.Given++
				l[i].Spec.Pieces = append(l[i].Spec.Pieces, recordv1alpha1.AddressPiece{First: port, Ports: 64, Giving: l[i].Spec.Given, Host: "a." + hostNumber(h), Endpoint: types.UID(vm(v, h, n))})
				next++
			}
			ok(t, ours.Update(ctx, &l[i]))
			pieces += len(l[i].Spec.Pieces)
		}
	}

	k.follow()
	began := time.Now()
	stop = k.leader(t)
	defer stop()
	eventuallyOK(t, "each host has its pieces", func() error {
		sum := k.open()
		if sum != int64(pieces*64) {
			return fmt.Errorf("they have %d ports of %d", sum, pieces*64)
		}
		return nil
	})
	t.Logf("%d hosts, %d pieces of %d addresses: a new controller had told each host what it has after %v", hosts, pieces, vpcs*addresses, time.Since(began).Round(time.Millisecond))
	time.Sleep(10 * time.Second) // it does other things too when it starts
	k.report("nobody needs anything", func() { time.Sleep(10 * time.Second) })

	needs := func(v, h, n int) time.Duration {
		id := types.UID(vm(v, h, n))
		has := k.saw[h].has(id)
		start := time.Now()
		for {
			o := &dataplanev1alpha1.HostPorts{}
			err := k.apis[h].Get(ctx, client.ObjectKey{Name: "a." + hostNumber(h)}, o)
			if err == nil {
				o.Status.Needs = []dataplanev1alpha1.PortsNeed{{Endpoint: id, Family: "IPv4", Has: has}}
				err = k.apis[h].Status().Update(ctx, o)
			}
			if err == nil {
				break
			}
			if !apierrors.IsConflict(err) {
				t.Error(err)
				return 0
			}
		}
		k.gets(h, id, has)
		return time.Since(start)
	}
	k.report("one VM after the other needs more", func() {
		var each []time.Duration
		for i := range min(hosts, 50) {
			each = append(each, needs(i%vpcs, i, 0))
		}
		k.show("one VM at a time", each)
	})
	k.report("a VM on each host needs more at once", func() {
		each := make([]time.Duration, hosts)
		var wg sync.WaitGroup
		for h := range hosts {
			wg.Go(func() { each[h] = needs(h%vpcs, h, 1) })
		}
		wg.Wait()
		k.show("one VM on each host at once", each)
	})

	// How soon a forwarder knows that it has no object any more.
	f := &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: ovnv1alpha1.ForwarderSpec{Address: "192.0.2.1"}}
	ok(t, ours.Create(ctx, f))
	c, err := client.NewWithWatch(k.server.config(k.edge.Issue(t, "forwarder:edge")), client.Options{Scheme: k.scheme, Mapper: ours.RESTMapper()})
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
