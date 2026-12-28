// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"strings"
	"testing"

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

func meta(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "shop", Name: name} }

func subnet(name, vpc, v4, v6 string) *ovn.Subnet {
	return &ovn.Subnet{ObjectMeta: meta(name), Spec: ovn.SubnetSpec{VPCRef: ovn.LocalReference{Name: vpc}, IPv4: v4, IPv6: v6}}
}

func address(name, subnet, usedBy string) *ovn.IPAddress {
	a := &ovn.IPAddress{ObjectMeta: meta(name), Spec: ovn.IPAddressSpec{SubnetRef: ovn.LocalReference{Name: subnet}}}
	if usedBy != "" {
		a.Status.UsedBy = &ovn.AddressUser{Kind: usedBy, Name: "u"}
	}
	return a
}

func iface(name, subnet string, used bool) *ovn.NetworkInterface {
	i := &ovn.NetworkInterface{ObjectMeta: meta(name), Spec: ovn.NetworkInterfaceSpec{SubnetRef: ovn.LocalReference{Name: subnet}}}
	if used {
		i.Status.UsedBy = &ovn.InterfaceUser{Kind: "Machine", Name: "web-1"}
	}
	return i
}

func tunnelHost(name, address string, dropped ...string) *dataplane.TunnelHost {
	return &dataplane.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplane.TunnelHostSpec{Address: address, DroppedFor: dropped}}
}

func TestChecks(t *testing.T) {
	other := subnet("elsewhere", "shop", "10.9.0.0/16", "")
	other.Namespace = "else"
	stored := []resource.Object{
		subnet("web", "shop", "10.0.1.0/24", "fd00:1::/64"), subnet("db", "shop", "10.0.2.0/24", ""), subnet("new", "shop", "10.0.3.0/24", ""), other,
		address("web-gw", "web", "Subnet"), address("db-1", "db", ""), address("new-gw", "new", "Subnet"), iface("web-1", "web", false),
		tunnelHost("a.h1", "192.0.2.1", "att"), tunnelHost("a.h2", "192.0.2.2"),
	}
	list := func(ctx context.Context, res string, sel fields.Selector) (runtime.Object, error) {
		lists := map[string]runtime.Object{"subnets": &ovn.SubnetList{}, "ipaddresses": &ovn.IPAddressList{}, "networkinterfaces": &ovn.NetworkInterfaceList{}, "tunnelhosts": &dataplane.TunnelHostList{}}
		for _, o := range stored {
			_, fs, err := rest.GetAttrs(o)
			if err != nil {
				return nil, err
			}
			if o.GetGroupResource().Resource != res || o.GetObjectMeta().Namespace != request.NamespaceValue(ctx) || !sel.Matches(fs) {
				continue
			}
			switch o := o.(type) {
			case *ovn.Subnet:
				l := lists[res].(*ovn.SubnetList)
				l.Items = append(l.Items, *o)
			case *ovn.IPAddress:
				l := lists[res].(*ovn.IPAddressList)
				l.Items = append(l.Items, *o)
			case *ovn.NetworkInterface:
				l := lists[res].(*ovn.NetworkInterfaceList)
				l.Items = append(l.Items, *o)
			case *dataplane.TunnelHost:
				l := lists[res].(*dataplane.TunnelHostList)
				l.Items = append(l.Items, *o)
			}
		}
		return lists[res], nil
	}
	checks := &Checks{List: list, NamespaceActive: func(_ context.Context, name string) (bool, error) {
		if name == "unknown" {
			return false, errors.New("central is away")
		}
		return name != "ending", nil
	}}
	in := func(ns string, s *ovn.Subnet) *ovn.Subnet { s.Namespace = ns; return s }
	const create, update, del = admission.Create, admission.Update, admission.Delete
	for name, c := range map[string]struct {
		op       admission.Operation
		obj, old resource.Object
		want     string
	}{
		"a range of its own":           {create, subnet("x", "shop", "10.0.4.0/24", "fd00:4::/64"), nil, ""},
		"the same range":               {create, subnet("x", "shop", "10.0.1.0/24", ""), nil, "10.0.1.0/24 of the Subnet web"},
		"a range around it":            {create, subnet("x", "shop", "10.0.0.0/16", ""), nil, "of the Subnet"},
		"a part of it":                 {create, subnet("x", "shop", "10.0.2.128/25", ""), nil, "of the Subnet db"},
		"the same range of IPv6":       {create, subnet("x", "shop", "10.0.4.0/24", "fd00:1::/64"), nil, "fd00:1::/64 of the Subnet web"},
		"the same range, another VPC":  {create, subnet("x", "test", "10.0.1.0/24", ""), nil, ""},
		"the same range, elsewhere":    {create, subnet("x", "shop", "10.9.1.0/24", ""), nil, ""},
		"a namespace that ends":        {create, in("ending", subnet("x", "shop", "10.0.4.0/24", "")), nil, "being deleted"},
		"a namespace nobody knows":     {create, in("unknown", subnet("x", "shop", "10.0.4.0/24", "")), nil, "central is away"},
		"an address, the same":         {create, address("x", "web", ""), nil, ""},
		"a VPC with subnets":           {del, nil, &ovn.VPC{ObjectMeta: meta("shop")}, "the Subnet"},
		"an empty VPC":                 {del, nil, &ovn.VPC{ObjectMeta: meta("test")}, ""},
		"a subnet with an interface":   {del, nil, subnet("web", "shop", "", ""), "the NetworkInterface web-1"},
		"a subnet with an address":     {del, nil, subnet("db", "shop", "", ""), "the IPAddress db-1"},
		"a subnet with a gateway only": {del, nil, subnet("new", "shop", "", ""), ""},
		"an address in use":            {del, nil, address("x", "web", "NetworkInterface"), "the NetworkInterface u uses it"},
		"a gateway":                    {del, nil, address("x", "web", "Subnet"), "the Subnet u uses it"},
		"an address":                   {del, nil, address("x", "web", ""), ""},
		"an interface in use":          {del, nil, iface("x", "web", true), "the Machine web-1 uses it"},
		"an interface":                 {del, nil, iface("x", "web", false), ""},
		"a new host":                   {create, tunnelHost("a.h3", "192.0.2.3"), nil, ""},
		"with the address of another":  {create, tunnelHost("a.h3", "192.0.2.2"), nil, ""},
		"with that of a dropped one":   {create, tunnelHost("a.h3", "192.0.2.1"), nil, "a.h1, which is dropped"},
		"a host moves there":           {update, tunnelHost("a.h2", "192.0.2.1"), tunnelHost("a.h2", "192.0.2.2"), "a.h1, which is dropped"},
		"the dropped one, once more":   {update, tunnelHost("a.h1", "192.0.2.1", "att", "b"), tunnelHost("a.h1", "192.0.2.1", "att"), ""},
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
