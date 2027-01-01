// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/endpoints/request"

	"go.opendefense.cloud/kit/apiserver/resource"
	"go.opendefense.cloud/kit/apiserver/rest"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

func named(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "shop", Name: name} }

func subnet(name, vpc, v4, v6 string) *ovn.Subnet {
	return &ovn.Subnet{ObjectMeta: named(name), Spec: ovn.SubnetSpec{VPCRef: ovn.LocalReference{Name: vpc}, IPv4: v4, IPv6: v6}}
}

func address(name, subnet string) *ovn.IPAddress {
	return &ovn.IPAddress{ObjectMeta: named(name), Spec: ovn.IPAddressSpec{SubnetRef: ovn.LocalReference{Name: subnet}}}
}

// public is an address of a pool. Nobody asks for the pool here: an answer would tell that it is there.
func public(name string) *ovn.IPAddress {
	return &ovn.IPAddress{ObjectMeta: named(name), Spec: ovn.IPAddressSpec{PoolRef: ovn.LocalReference{Name: "internet"}}}
}

func tunnelHost(name, address string, dropped ...string) *dataplane.TunnelHost {
	return &dataplane.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplane.TunnelHostSpec{Address: address, DroppedFor: dropped}}
}

func TestChecks(t *testing.T) {
	other := subnet("elsewhere", "shop", "10.9.0.0/16", "")
	other.Namespace = "else"
	stored := []resource.Object{
		subnet("web", "shop", "10.0.1.0/24", "fd00:1::/64"), subnet("db", "shop", "10.0.2.0/24", ""), subnet("new", "shop", "10.0.3.0/24", ""), other,
		tunnelHost("a.h1", "192.0.2.1", "att"), tunnelHost("a.h2", "192.0.2.2"),
	}
	going := subnet("going", "shop", "10.0.9.0/24", "")
	going.DeletionTimestamp = &metav1.Time{Time: time.Unix(1, 0)}
	goingVPC := &ovn.VPC{ObjectMeta: named("old")}
	goingVPC.DeletionTimestamp = going.DeletionTimestamp
	stored = append(stored, going, goingVPC)
	for name, family := range map[string]ovn.IPFamily{"v4": ovn.IPv4, "v4-too": ovn.IPv4, "v6": ovn.IPv6} {
		a := public(name)
		a.Spec.Family = family
		stored = append(stored, a)
	}
	nic := func(names ...string) *ovn.NetworkInterface {
		return &ovn.NetworkInterface{ObjectMeta: named("x"), Spec: ovn.NetworkInterfaceSpec{SubnetRef: ovn.LocalReference{Name: "web"}, PublicAddresses: names}}
	}
	list := func(ctx context.Context, res string, sel fields.Selector) (runtime.Object, error) {
		lists := map[string]runtime.Object{"vpcs": &ovn.VPCList{}, "subnets": &ovn.SubnetList{}, "ipaddresses": &ovn.IPAddressList{}, "tunnelhosts": &dataplane.TunnelHostList{}}
		for _, o := range stored {
			_, fs, err := rest.GetAttrs(o)
			if err != nil {
				return nil, err
			}
			if o.GetGroupResource().Resource != res || o.GetObjectMeta().Namespace != request.NamespaceValue(ctx) || !sel.Matches(fs) {
				continue
			}
			switch o := o.(type) {
			case *ovn.VPC:
				l := lists[res].(*ovn.VPCList)
				l.Items = append(l.Items, *o)
			case *ovn.Subnet:
				l := lists[res].(*ovn.SubnetList)
				l.Items = append(l.Items, *o)
			case *ovn.IPAddress:
				l := lists[res].(*ovn.IPAddressList)
				l.Items = append(l.Items, *o)
			case *dataplane.TunnelHost:
				l := lists[res].(*dataplane.TunnelHostList)
				l.Items = append(l.Items, *o)
			}
		}
		return lists[res], nil
	}
	checks := &Checks{List: list, NamespaceActive: func(_ context.Context, name string) (bool, error) {
		if name == "unknown" || name == "" {
			return false, errors.New("central is away")
		}
		return name != "ending", nil
	}}
	in := func(ns string, s *ovn.Subnet) *ovn.Subnet { s.Namespace = ns; return s }
	const create, update = admission.Create, admission.Update
	for name, c := range map[string]struct {
		op       admission.Operation
		obj, old resource.Object
		want     string
	}{
		"a range of its own":                 {create, subnet("x", "shop", "10.0.4.0/24", "fd00:4::/64"), nil, ""},
		"the same range":                     {create, subnet("x", "shop", "10.0.1.0/24", ""), nil, "10.0.1.0/24 of the Subnet web"},
		"a range around it":                  {create, subnet("x", "shop", "10.0.0.0/16", ""), nil, "of the Subnet"},
		"a part of it":                       {create, subnet("x", "shop", "10.0.2.128/25", ""), nil, "of the Subnet db"},
		"the same range of IPv6":             {create, subnet("x", "shop", "10.0.4.0/24", "fd00:1::/64"), nil, "fd00:1::/64 of the Subnet web"},
		"the same range, another VPC":        {create, subnet("x", "test", "10.0.1.0/24", ""), nil, ""},
		"the same range, elsewhere":          {create, subnet("x", "shop", "10.9.1.0/24", ""), nil, ""},
		"a namespace that ends":              {create, in("ending", subnet("x", "shop", "10.0.4.0/24", "")), nil, "being deleted"},
		"a namespace nobody knows":           {create, in("unknown", subnet("x", "shop", "10.0.4.0/24", "")), nil, "central is away"},
		"in a VPC that goes":                 {create, subnet("x", "old", "10.0.4.0/24", ""), nil, "the VPC old is being deleted"},
		"an address of a subnet that goes":   {create, address("x", "going"), nil, "the Subnet going is being deleted"},
		"an interface in a subnet that goes": {create, &ovn.NetworkInterface{ObjectMeta: named("x"), Spec: ovn.NetworkInterfaceSpec{SubnetRef: ovn.LocalReference{Name: "going"}}}, nil, "the Subnet going is being deleted"},
		"an interface before its subnet":     {create, &ovn.NetworkInterface{ObjectMeta: named("x"), Spec: ovn.NetworkInterfaceSpec{SubnetRef: ovn.LocalReference{Name: "none"}}}, nil, ""},
		"an address, the same":               {create, address("x", "web"), nil, ""},
		"a public address of each family":    {create, nic("v4", "v6"), nil, ""},
		"two of one family":                  {create, nic("v4", "v4-too"), nil, "v4 and v4-too are both IPv4"},
		"one that is not there yet":          {create, nic("v4", "later"), nil, ""},
		"another one":                        {update, nic("v4-too", "v6"), nic("v4", "v6"), ""},
		"one more of the same family":        {update, nic("v4", "v4-too"), nic("v4"), "v4 and v4-too are both IPv4"},
		"two of one family, as before":       {update, nic("v4", "v4-too"), nic("v4", "v4-too"), ""},
		"an address of a pool":               {create, public("x"), nil, ""},
		"a pool, while central is away":      {create, &ovn.AddressPool{ObjectMeta: metav1.ObjectMeta{Name: "x"}}, nil, ""},
		"a new host":                         {create, tunnelHost("a.h3", "192.0.2.3"), nil, ""},
		"with the address of another":        {create, tunnelHost("a.h3", "192.0.2.2"), nil, ""},
		"with that of a dropped one":         {create, tunnelHost("a.h3", "192.0.2.1"), nil, "a.h1, which is dropped"},
		"a host moves there":                 {update, tunnelHost("a.h2", "192.0.2.1"), tunnelHost("a.h2", "192.0.2.2"), "a.h1, which is dropped"},
		"the dropped one, once more":         {update, tunnelHost("a.h1", "192.0.2.1", "att", "b"), tunnelHost("a.h1", "192.0.2.1", "att"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			some := c.obj
			var obj, old runtime.Object
			if c.obj != nil {
				obj = c.obj
			}
			if c.old != nil {
				some, old = c.old, c.old
			}
			gr, m := some.GetGroupResource(), some.GetObjectMeta()
			a := admission.NewAttributesRecord(obj, old, gr.WithVersion("v1alpha1").GroupVersion().WithKind("x"), m.Namespace, m.Name, gr.WithVersion("v1alpha1"), "", c.op, nil, false, nil)
			err := checks.Validate(context.Background(), a, nil)
			if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("want %q, got %v", c.want, err)
			}
		})
	}
}
