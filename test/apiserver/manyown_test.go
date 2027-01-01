// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// TestManyOwnAddresses measures public addresses of single interfaces through the programs, with 10 VMs for each host that have one each: from the
// change of an interface until its host is told that the address is open there. The first host has a tenth of all VMs. A Subnet has 100 of them, and a
// VPC 1,000.
func TestManyOwnAddresses(t *testing.T) {
	hosts := manyHosts(t)
	const perHost = 10
	k := newCrowd(t, hosts, "../../internal/porttest/apiserver")
	k.applies = true
	ctx, ours, vms := t.Context(), k.ours, hosts*perHost
	stop := k.leader(t)
	at := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "default", Name: name} }
	pool := &ovnv1alpha1.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "internet"}, Spec: ovnv1alpha1.AddressPoolSpec{Ranges: []string{"2001:db8:f::/112"}, Namespaces: &metav1.LabelSelector{}}}
	eventuallyOK(t, "there is a pool", func() error { return client.IgnoreAlreadyExists(ours.Create(ctx, pool.DeepCopy())) })
	const perSubnet, perVPC = 100, 1000
	in := func(what string, i int) string { return fmt.Sprintf("%s-%d", what, i) }
	vpcs := make([]*ovnv1alpha1.VPC, (vms+perVPC-1)/perVPC)
	for v := range vpcs {
		vpcs[v] = &ovnv1alpha1.VPC{ObjectMeta: at(in("vpc", v))}
		ok(t, ours.Create(ctx, vpcs[v]))
	}
	for i := 0; i < vms; i += perSubnet {
		ok(t, ours.Create(ctx, &ovnv1alpha1.Subnet{ObjectMeta: at(in("subnet", i/perSubnet)), Spec: ovnv1alpha1.SubnetSpec{
			VPCRef: ovnv1alpha1.LocalReference{Name: in("vpc", i/perVPC)}, IPv4: fmt.Sprintf("10.0.%d.0/24", i/perSubnet)}}))
	}
	ok(t, ours.Create(ctx, &ovnv1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Spec: ovnv1alpha1.ForwarderSpec{Address: "192.0.2.1"}}))
	name := func(i int) string { return fmt.Sprintf("vm-%05d", i) }
	crowded := vms / 10
	hostOf := func(i int) int {
		if i >= vms-crowded {
			return 0
		}
		return i % hosts
	}
	began := time.Now()
	k.all(vms, func(i int) error {
		if err := ours.Create(ctx, &ovnv1alpha1.IPAddress{ObjectMeta: at("own-" + name(i)), Spec: ovnv1alpha1.IPAddressSpec{PoolRef: ovnv1alpha1.LocalReference{Name: "internet"}, Family: ovnv1alpha1.IPv6}}); err != nil {
			return err
		}
		return ours.Create(ctx, &ovnv1alpha1.NetworkInterface{ObjectMeta: at(name(i)), Spec: ovnv1alpha1.NetworkInterfaceSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: in("subnet", i/perSubnet)}}})
	})
	ids := make([]types.UID, vms)
	waitAll(t, "each interface and each address is ready", func() error {
		nics, addresses := &ovnv1alpha1.NetworkInterfaceList{}, &ovnv1alpha1.IPAddressList{}
		if err := ours.List(ctx, nics); err != nil {
			return err
		}
		if err := ours.List(ctx, addresses); err != nil {
			return err
		}
		ready := 0
		for _, a := range addresses.Items {
			if a.Spec.PoolRef.Name != "" && meta.IsStatusConditionTrue(a.Status.Conditions, ovnv1alpha1.ConditionReady) {
				ready++
			}
		}
		for i := range nics.Items {
			if n := &nics.Items[i]; meta.IsStatusConditionTrue(n.Status.Conditions, ovnv1alpha1.ConditionReady) {
				ready++
				var k int
				if _, err := fmt.Sscanf(n.Name, "vm-%d", &k); err != nil {
					return err
				}
				ids[k] = n.Status.ID
			}
		}
		if ready != 2*vms {
			return fmt.Errorf("%d are ready of %d", ready, 2*vms)
		}
		return nil
	})
	t.Logf("%d interfaces and public addresses are ready after %v", 2*vms, time.Since(began).Round(time.Millisecond))
	stop()
	for _, v := range vpcs {
		ok(t, ours.Get(ctx, client.ObjectKeyFromObject(v), v))
	}
	k.all(vms, func(i int) error { // as if they had been started
		id, host := string(ids[i]), "a."+hostNumber(hostOf(i))
		holder := dataplane.HolderName(name(i), "eth0")
		if err := ours.Create(ctx, &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: holder}, Spec: recordv1alpha1.InterfaceRecordSpec{MachineID: name(i), Interface: "eth0",
			Runs: []recordv1alpha1.Run{{Attachment: "att-" + name(i), Epoch: 2, Host: host, NetworkInterface: ids[i], State: recordv1alpha1.RunPlaced}}}}); err != nil {
			return err
		}
		return ours.Create(ctx, &dataplanev1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: id}, Spec: dataplanev1alpha1.EndpointSpec{VPC: vpcs[i/perVPC].Status.ID, Subnet: "s", Number: 2,
			Addresses: []string{fmt.Sprintf("10.0.%d.%d", i/250, i%250+1)}, Holder: holder, Place: &dataplanev1alpha1.Place{Host: host, Attachment: "att-" + name(i)}}})
	})
	k.follow()
	stop = k.leader(t)
	defer func() { stop() }()
	time.Sleep(10 * time.Second) // it does other things too when it starts
	k.report("nobody has a public address", func() { time.Sleep(10 * time.Second) })

	change := func(i int, public ...string) error {
		for {
			n := &ovnv1alpha1.NetworkInterface{}
			if err := ours.Get(ctx, client.ObjectKey{Namespace: "default", Name: name(i)}, n); err != nil {
				return err
			}
			n.Spec.PublicAddresses = public
			if err := ours.Update(ctx, n); err == nil || !apierrors.IsConflict(err) {
				return err
			}
		}
	}
	single := min(hosts, 50)
	k.report("one VM after the other gets an address", func() {
		var each []time.Duration
		for i := range single {
			began := time.Now()
			ok(t, change(i, "own-"+name(i)))
			k.gets(hostOf(i), ids[i], 0)
			each = append(each, time.Since(began))
		}
		k.show("one VM at a time", each)
	})
	k.report("all others get one at once", func() {
		began, each := time.Now(), make([]time.Duration, vms-single)
		var wg sync.WaitGroup
		for i := range each {
			wg.Go(func() {
				k.gets(hostOf(i+single), ids[i+single], 0)
				each[i] = time.Since(began)
			})
		}
		k.all(len(each), func(i int) error { return change(i+single, "own-"+name(i+single)) })
		t.Logf("all interfaces were changed after %v", time.Since(began).Round(time.Millisecond))
		wg.Wait()
		k.show("all others at once, from the first change on", each)
	})
	began = time.Now()
	waitAll(t, "each says that its address is open", func() error {
		l := &ovnv1alpha1.NetworkInterfaceList{}
		if err := ours.List(ctx, l); err != nil {
			return err
		}
		says := map[string]int{}
		for _, n := range l.Items {
			if c := meta.FindStatusCondition(n.Status.Conditions, ovnv1alpha1.ConditionPublicAddresses); c != nil {
				says[c.Reason]++
			}
		}
		if says["Available"] != vms {
			return fmt.Errorf("%v of %d", says, vms)
		}
		return nil
	})
	t.Logf("%v later each says that its address is open", time.Since(began).Round(time.Millisecond))
	k.report("each VM has one, and nothing happens", func() { time.Sleep(10 * time.Second) })

	stop()
	ok(t, ours.DeleteAllOf(ctx, &dataplanev1alpha1.HostPorts{}))
	eventuallyOK(t, "no host knows anything", func() error {
		if n := k.open(); n != 0 {
			return fmt.Errorf("%d ports", n)
		}
		return nil
	})
	began = time.Now()
	stop = k.leader(t)
	first := time.Duration(0)
	waitAll(t, "each host has its addresses", func() error {
		if first == 0 && k.saw[0].all() >= int64(crowded)*int64(dataplane.AllPorts) {
			first = time.Since(began)
		}
		if n := k.open(); n != int64(vms)*int64(dataplane.AllPorts) {
			return fmt.Errorf("they have %d ports of %d", n, int64(vms)*int64(dataplane.AllPorts))
		}
		return nil
	})
	t.Logf("%d hosts, %d own addresses: a new controller had told each host what it has after %v, and the one with %d of them after %v",
		hosts, vms, time.Since(began).Round(time.Millisecond), crowded, first.Round(time.Millisecond))
	k.report("the 10 s after that", func() { time.Sleep(10 * time.Second) })
}

// waitAll is eventuallyOK for what takes long with many.
func waitAll(t *testing.T, what string, f func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(10 * time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}
