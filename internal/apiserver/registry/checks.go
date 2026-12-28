// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package registry has what a write needs a look at other objects for, and the Leases.
package registry

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/internalversion"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/endpoints/request"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

// Checks refuses what does not fit the other objects. Two writes at the same moment may both
// get through, so the controller checks again.
type Checks struct {
	// List returns the objects of a kind as they are stored now: in the namespace of ctx, and
	// with the selector.
	List func(ctx context.Context, resource string, selector fields.Selector) (runtime.Object, error)
	// NamespaceActive says whether central has the namespace, and it is not being deleted. A
	// namespace that ends has its content deleted once, so nothing may come after that.
	NamespaceActive func(ctx context.Context, name string) (bool, error)
}

var _ admission.ValidationInterface = &Checks{}

// Handles says which writes are looked at.
func (c *Checks) Handles(o admission.Operation) bool { return o != admission.Connect }

// Validate looks at a write.
func (c *Checks) Validate(ctx context.Context, a admission.Attributes, _ admission.ObjectInterfaces) error {
	if a.GetSubresource() != "" {
		return nil
	}
	ctx = request.WithNamespace(ctx, a.GetNamespace())
	switch a.GetOperation() {
	case admission.Create:
		if a.GetResource().Group == ovn.GroupName {
			switch ok, err := c.NamespaceActive(ctx, a.GetNamespace()); {
			case err != nil:
				return apierrors.NewServiceUnavailable(fmt.Sprintf("central does not say whether the namespace %s is there: %v", a.GetNamespace(), err))
			case !ok:
				return admission.NewForbidden(a, fmt.Errorf("the namespace %s is not there, or is being deleted", a.GetNamespace()))
			}
		}
		switch o := a.GetObject().(type) {
		case *ovn.Subnet:
			return c.overlap(ctx, a, o)
		case *dataplane.TunnelHost:
			return c.dropped(ctx, a, o)
		}
	case admission.Update:
		if o, ok := a.GetObject().(*dataplane.TunnelHost); ok && o.Spec.Address != a.GetOldObject().(*dataplane.TunnelHost).Spec.Address {
			return c.dropped(ctx, a, o)
		}
	case admission.Delete:
		return c.unused(ctx, a)
	}
	return nil
}

// overlap refuses a Subnet that has addresses of another one in the same VPC.
func (c *Checks) overlap(ctx context.Context, a admission.Attributes, s *ovn.Subnet) error {
	all, err := c.List(ctx, "subnets", fields.OneTermEqualSelector("spec.vpcRef.name", s.Spec.VPCRef.Name))
	if err != nil {
		return err
	}
	for _, o := range all.(*ovn.SubnetList).Items {
		for _, r := range [][2]string{{s.Spec.IPv4, o.Spec.IPv4}, {s.Spec.IPv6, o.Spec.IPv6}} {
			mine, err1 := netip.ParsePrefix(r[0])
			other, err2 := netip.ParsePrefix(r[1])
			if err1 == nil && err2 == nil && mine.Overlaps(other) {
				return admission.NewForbidden(a, fmt.Errorf("%s overlaps with %s of the Subnet %s in the same VPC", mine, other, o.Name))
			}
		}
	}
	return nil
}

// dropped refuses the address of a host that the others drop: they would hear it again.
func (c *Checks) dropped(ctx context.Context, a admission.Attributes, h *dataplane.TunnelHost) error {
	all, err := c.List(ctx, "tunnelhosts", fields.Everything())
	if err != nil {
		return err
	}
	for _, o := range all.(*dataplane.TunnelHostList).Items {
		if o.Name != h.Name && o.Spec.Address == h.Spec.Address && len(o.Spec.DroppedFor) > 0 {
			return admission.NewForbidden(a, fmt.Errorf("%s is the address of %s, which is dropped", h.Spec.Address, o.Name))
		}
	}
	return nil
}

// unused refuses to delete what somebody needs. Whether an address or an interface is in use
// is in the object itself, and the store checks that it did not change meanwhile.
func (c *Checks) unused(ctx context.Context, a admission.Attributes) error {
	refuse := func(format string, args ...any) error { return admission.NewForbidden(a, fmt.Errorf(format, args...)) }
	switch o := a.GetOldObject().(type) {
	case *ovn.NetworkInterface:
		if u := o.Status.UsedBy; u != nil {
			return refuse("the %s %s uses it", u.Kind, u.Name)
		}
	case *ovn.IPAddress:
		if u := o.Status.UsedBy; u != nil {
			return refuse("the %s %s uses it", u.Kind, u.Name)
		}
	case *ovn.VPC:
		all, err := c.List(ctx, "subnets", fields.OneTermEqualSelector("spec.vpcRef.name", o.Name))
		if err != nil {
			return err
		}
		if l := all.(*ovn.SubnetList).Items; len(l) > 0 {
			return refuse("the Subnet %s is in it", l[0].Name)
		}
	case *ovn.Subnet:
		in := fields.OneTermEqualSelector("spec.subnetRef.name", o.Name)
		all, err := c.List(ctx, "networkinterfaces", in)
		if err != nil {
			return err
		}
		if l := all.(*ovn.NetworkInterfaceList).Items; len(l) > 0 {
			return refuse("the NetworkInterface %s is in it", l[0].Name)
		}
		if all, err = c.List(ctx, "ipaddresses", in); err != nil {
			return err
		}
		for _, i := range all.(*ovn.IPAddressList).Items {
			// That of the gateway goes with the subnet.
			if u := i.Status.UsedBy; u == nil || u.Kind != ovn.KindSubnet {
				return refuse("the IPAddress %s is of it", i.Name)
			}
		}
	}
	return nil
}

// listTimeout is for a look at other objects, so that a write does not hang.
const listTimeout = 10 * time.Second

// lister is a store.
type lister interface {
	List(ctx context.Context, options *internalversion.ListOptions) (runtime.Object, error)
}

// ListFrom is a Checks.List of stores, by the name of the resource.
func ListFrom[S lister](stores map[string]S) func(context.Context, string, fields.Selector) (runtime.Object, error) {
	return func(ctx context.Context, resource string, selector fields.Selector) (runtime.Object, error) {
		s, ok := stores[resource]
		if !ok {
			return nil, fmt.Errorf("there is no store of %s", resource)
		}
		ctx, cancel := context.WithTimeout(ctx, listTimeout)
		defer cancel()
		return s.List(ctx, &internalversion.ListOptions{FieldSelector: selector})
	}
}
