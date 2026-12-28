// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

var (
	specPath   = field.NewPath("spec")
	statusPath = field.NewPath("status")

	// ula has the IPv6 ranges that everybody may choose from.
	ula = netip.MustParsePrefix("fd00::/8")
	// unusable has the IPv4 ranges that mean something else to every guest.
	unusable = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/3"),
	}
)

// Gateway is the gateway's address in a range: the first one.
func Gateway(r netip.Prefix) netip.Addr { return r.Masked().Addr().Next() }

// Overlap says whether two subnets have an address in common, so that they cannot be in one
// VPC. A range that is empty or wrong overlaps with nothing.
func Overlap(a, b SubnetSpec) bool {
	return overlap(a.IPv4, b.IPv4) || overlap(a.IPv6, b.IPv6)
}

func overlap(a, b string) bool {
	p, err := netip.ParsePrefix(a)
	if err != nil {
		return false
	}
	q, err := netip.ParsePrefix(b)
	return err == nil && p.Overlaps(q)
}

// ValidateRanges checks the ranges of a subnet: ipv4 and ipv6 below path.
func ValidateRanges(ipv4, ipv6 string, path *field.Path) field.ErrorList {
	if ipv4 == "" && ipv6 == "" {
		return field.ErrorList{field.Required(path, "a subnet has ipv4, ipv6 or both")}
	}
	var errs field.ErrorList
	if ipv4 != "" {
		p := path.Child("ipv4")
		if r, err := parseRange(ipv4, IPv4); err != nil {
			errs = append(errs, field.Invalid(p, ipv4, err.Error()))
		} else if r.Bits() < 8 || r.Bits() > 29 {
			errs = append(errs, field.Invalid(p, ipv4, "must be from /8 to /29"))
		} else {
			for _, u := range unusable {
				if r.Overlaps(u) {
					errs = append(errs, field.Invalid(p, ipv4, fmt.Sprintf("%s cannot be used", u)))
				}
			}
		}
	}
	if ipv6 != "" {
		p := path.Child("ipv6")
		if r, err := parseRange(ipv6, IPv6); err != nil {
			errs = append(errs, field.Invalid(p, ipv6, err.Error()))
		} else if r.Bits() != 64 || !ula.Contains(r.Addr()) {
			errs = append(errs, field.Invalid(p, ipv6, fmt.Sprintf("must be a /64 in %s", ula)))
		}
	}
	return errs
}

func parseRange(s string, family IPFamily) (netip.Prefix, error) {
	r, err := netip.ParsePrefix(s)
	if err != nil || familyOf(r.Addr()) != family {
		return r, fmt.Errorf("not a range of %s addresses", family)
	}
	if r.Masked().String() != s {
		return r, fmt.Errorf("did you mean %s?", r.Masked())
	}
	return r, nil
}

// familyOf is the family of an address, and "" for one that is neither.
func familyOf(a netip.Addr) IPFamily {
	switch {
	case a.Is4():
		return IPv4
	case a.Is6() && !a.Is4In6() && a.Zone() == "":
		return IPv6
	}
	return ""
}

// ParseAddress reads an address in its shortest form.
func ParseAddress(s string) (netip.Addr, IPFamily, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || familyOf(a) == "" {
		return a, "", fmt.Errorf("not an address")
	}
	if a.String() != s {
		return a, "", fmt.Errorf("did you mean %s?", a)
	}
	return a, familyOf(a), nil
}

func validateRef(r LocalReference, path *field.Path) field.ErrorList {
	if r.Name == "" {
		return field.ErrorList{field.Required(path.Child("name"), "")}
	}
	var errs field.ErrorList
	for _, msg := range validation.IsDNS1123Subdomain(r.Name) {
		errs = append(errs, field.Invalid(path.Child("name"), r.Name, msg))
	}
	return errs
}

// Validate has nothing to check: a VPC has no spec.
func (o *VPC) Validate(context.Context) field.ErrorList { return nil }

// ValidateUpdate keeps its ID.
func (o *VPC) ValidateUpdate(_ context.Context, old runtime.Object) field.ErrorList {
	return keepsID(o.Status.ID, old.(*VPC).Status.ID)
}

// keepsID checks that an ID that is there stays.
func keepsID(now, was types.UID) field.ErrorList {
	if was == "" {
		return nil
	}
	return apivalidation.ValidateImmutableField(now, was, statusPath.Child("id"))
}

// PrepareForCreate drops a status: only the provider writes one. The object stays until nobody
// uses it.
func (o *VPC) PrepareForCreate(context.Context) { o.Status = VPCStatus{}; inUse(o) }

// inUse adds the finalizer.
func inUse(o metav1.Object) {
	if f := o.GetFinalizers(); !slices.Contains(f, Finalizer) {
		o.SetFinalizers(append(f, Finalizer))
	}
}

// PrepareForCreate drops a status: only the provider writes one.
func (o *Subnet) PrepareForCreate(context.Context) { o.Status = SubnetStatus{}; inUse(o) }

// SelectableFields lets the provider list the subnets of a VPC.
func (o *Subnet) SelectableFields() fields.Set {
	return fields.Set{"spec.vpcRef.name": o.Spec.VPCRef.Name}
}

// Validate checks a new Subnet alone. Whether it overlaps with another one is up to the
// caller (Overlap).
func (o *Subnet) Validate(context.Context) field.ErrorList {
	return append(validateRef(o.Spec.VPCRef, specPath.Child("vpcRef")), ValidateRanges(o.Spec.IPv4, o.Spec.IPv6, specPath)...)
}

// ValidateUpdate keeps the spec and the ID as they are.
func (o *Subnet) ValidateUpdate(_ context.Context, old runtime.Object) field.ErrorList {
	was := old.(*Subnet)
	return append(apivalidation.ValidateImmutableField(o.Spec, was.Spec, specPath), keepsID(o.Status.ID, was.Status.ID)...)
}

// PrepareForCreate drops a status, and takes the family from the address.
func (o *IPAddress) PrepareForCreate(context.Context) {
	o.Status = IPAddressStatus{}
	inUse(o)
	if o.Spec.Family == "" {
		if _, family, err := ParseAddress(o.Spec.Address); err == nil {
			o.Spec.Family = family
		}
	}
}

// SelectableFields lets the provider list the addresses of a subnet.
func (o *IPAddress) SelectableFields() fields.Set {
	return fields.Set{"spec.subnetRef.name": o.Spec.SubnetRef.Name}
}

// Validate checks a new IPAddress alone, and not whether it is in the range of its subnet.
func (o *IPAddress) Validate(context.Context) field.ErrorList {
	errs := validateRef(o.Spec.SubnetRef, specPath.Child("subnetRef"))
	familyPath, addressPath := specPath.Child("family"), specPath.Child("address")
	var family IPFamily
	if s := o.Spec.Address; s != "" {
		var err error
		if _, family, err = ParseAddress(s); err != nil {
			errs = append(errs, field.Invalid(addressPath, s, err.Error()))
		}
	}
	switch f := o.Spec.Family; f {
	case "":
		errs = append(errs, field.Required(familyPath, "IPv4 or IPv6, if there is no address"))
	case IPv4, IPv6:
		if family != "" && family != f {
			errs = append(errs, field.Invalid(addressPath, o.Spec.Address, fmt.Sprintf("not an %s address", f)))
		}
	default:
		errs = append(errs, field.NotSupported(familyPath, f, []IPFamily{IPv4, IPv6}))
	}
	return errs
}

// ValidateUpdate lets an address be kept, and nothing else of the spec change. An address
// that was given stays the same.
func (o *IPAddress) ValidateUpdate(_ context.Context, old runtime.Object) field.ErrorList {
	was := old.(*IPAddress)
	spec, before := o.Spec, was.Spec
	spec.Ephemeral, before.Ephemeral = false, false
	errs := apivalidation.ValidateImmutableField(spec, before, specPath)
	if o.Spec.Ephemeral && !was.Spec.Ephemeral {
		errs = append(errs, field.Invalid(specPath.Child("ephemeral"), true, "an address that is kept does not become ephemeral again. Delete it instead"))
	}
	p := statusPath.Child("address")
	switch now := o.Status.Address; {
	case now == was.Status.Address:
	case was.Status.Address != "":
		errs = append(errs, field.Invalid(p, now, "an address never changes"))
	default:
		if _, family, err := ParseAddress(now); err != nil || family != o.Spec.Family || (o.Spec.Address != "" && now != o.Spec.Address) {
			errs = append(errs, field.Invalid(p, now, "not the address that the spec asks for"))
		}
	}
	return errs
}

// PrepareForCreate drops a status: only the provider writes one.
func (o *NetworkInterface) PrepareForCreate(context.Context) {
	o.Status = NetworkInterfaceStatus{}
	inUse(o)
}

// SelectableFields lets the provider list the interfaces of a subnet.
func (o *NetworkInterface) SelectableFields() fields.Set {
	return fields.Set{"spec.subnetRef.name": o.Spec.SubnetRef.Name}
}

// Validate checks a new NetworkInterface alone, and not whether its addresses are there, of
// its subnet and of two families.
func (o *NetworkInterface) Validate(context.Context) field.ErrorList {
	errs := validateRef(o.Spec.SubnetRef, specPath.Child("subnetRef"))
	p := specPath.Child("addresses")
	if n := len(o.Spec.Addresses); n > 2 {
		errs = append(errs, field.TooMany(p, n, 2))
	}
	for i, name := range o.Spec.Addresses {
		for _, msg := range validation.IsDNS1123Subdomain(name) {
			errs = append(errs, field.Invalid(p.Index(i), name, "not the name of an IPAddress: "+msg))
		}
		if slices.Contains(o.Spec.Addresses[:i], name) {
			errs = append(errs, field.Duplicate(p.Index(i), name))
		}
	}
	return errs
}

// ValidateUpdate lets an interface be kept, and nothing else of the spec change. It never
// goes from one user straight to another: the provider takes it from the first once that one
// is off the network, and only then gives it to the next.
func (o *NetworkInterface) ValidateUpdate(_ context.Context, old runtime.Object) field.ErrorList {
	was := old.(*NetworkInterface)
	spec, before := o.Spec, was.Spec
	spec.Ephemeral, before.Ephemeral = false, false
	errs := apivalidation.ValidateImmutableField(spec, before, specPath)
	if o.Spec.Ephemeral && !was.Spec.Ephemeral {
		errs = append(errs, field.Invalid(specPath.Child("ephemeral"), true, "an interface that is kept does not become ephemeral again. Delete it instead"))
	}
	errs = append(errs, keepsID(o.Status.ID, was.Status.ID)...)
	p, families := statusPath.Child("addresses"), map[IPFamily]bool{}
	for i, s := range o.Status.Addresses {
		_, family, err := ParseAddress(s)
		switch {
		case err != nil:
			errs = append(errs, field.Invalid(p.Index(i), s, err.Error()))
		case families[family]:
			errs = append(errs, field.Invalid(p.Index(i), s, fmt.Sprintf("there is another %s address", family)))
		}
		families[family] = true
	}
	for _, s := range was.Status.Addresses {
		if !slices.Contains(o.Status.Addresses, s) {
			errs = append(errs, field.Invalid(p, o.Status.Addresses, s+" is missing: an address never changes"))
		}
	}
	p = statusPath.Child("usedBy")
	if u := o.Status.UsedBy; u != nil {
		if u.Kind != KindMachine {
			errs = append(errs, field.NotSupported(p.Child("kind"), u.Kind, []string{KindMachine}))
		}
		for name, v := range map[string]string{"name": u.Name, "uid": string(u.UID), "interface": u.Interface} {
			if v == "" {
				errs = append(errs, field.Required(p.Child(name), ""))
			}
		}
		if w := was.Status.UsedBy; w != nil && *w != *u {
			errs = append(errs, field.Forbidden(p, fmt.Sprintf("%s %s uses it", w.Kind, w.Name)))
		}
	}
	return errs
}
