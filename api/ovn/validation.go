// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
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
	// unroutable has the ranges that no address outside is from: unusable, and in IPv6 those of the host itself,
	// of a single network and for multicast.
	unroutable = append(slices.Clone(unusable), netip.MustParsePrefix("::/8"), netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("ff00::/8"))
)

// What there may be at most, so that one object stays small. How much of it a host takes is
// another limit, which counts what the rules cost it.
const (
	MaxGroups = 16  // of an interface
	MaxRules  = 200 // of a group, in each direction
	MaxPorts  = 50  // of a rule
	MaxRanges = 100 // of a pool
	// MaxNATAddresses is how many public addresses a NATGateway may have.
	MaxNATAddresses = 64
	// MaxDNSServers is how many DNS servers a VPC may have: room for four of each family. Many guests ask only the first three.
	MaxDNSServers = 8

	MaxBalancerPorts = 16  // of a load balancer
	MaxTargets       = 250 // of a load balancer. The rest of those that it selects get nothing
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

// Validate checks the DNS servers.
func (o *VPC) Validate(context.Context) field.ErrorList {
	return ValidateDNSServers(o.Spec.DNSServers, specPath.Child("dnsServers"))
}

// ValidateUpdate keeps its ID. The spec can change.
func (o *VPC) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	return append(o.Validate(ctx), keepsID(o.Status.ID, old.(*VPC).Status.ID)...)
}

// ValidateDNSServers checks the DNS servers of a VPC, and not whether its VMs reach them.
func ValidateDNSServers(servers []string, path *field.Path) field.ErrorList {
	if n := len(servers); n > MaxDNSServers {
		return field.ErrorList{field.TooMany(path, n, MaxDNSServers)}
	}
	var errs field.ErrorList
	for i, s := range servers {
		switch a, _, err := ParseAddress(s); {
		case err != nil:
			errs = append(errs, field.Invalid(path.Index(i), s, err.Error()))
		case !a.IsGlobalUnicast() || slices.ContainsFunc(unusable, func(r netip.Prefix) bool { return r.Contains(a) }):
			errs = append(errs, field.Invalid(path.Index(i), s, "no server can have this address"))
		case slices.Contains(servers[:i], s):
			errs = append(errs, field.Duplicate(path.Index(i), s))
		}
	}
	return errs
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

// SelectableFields lets the provider list the addresses of a subnet or a pool.
func (o *IPAddress) SelectableFields() fields.Set {
	return fields.Set{"spec.subnetRef.name": o.Spec.SubnetRef.Name, "spec.poolRef.name": o.Spec.PoolRef.Name}
}

// Validate checks a new IPAddress alone, and not whether it is in the range of its subnet or pool.
func (o *IPAddress) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	subnet, pool := specPath.Child("subnetRef"), specPath.Child("poolRef")
	switch none := (LocalReference{}); {
	case o.Spec.SubnetRef == none && o.Spec.PoolRef == none:
		errs = append(errs, field.Required(subnet.Child("name"), "a subnetRef or a poolRef"))
	case o.Spec.PoolRef == none:
		errs = append(errs, validateRef(o.Spec.SubnetRef, subnet)...)
	case o.Spec.SubnetRef != none:
		errs = append(errs, field.Forbidden(pool, "a subnetRef or a poolRef, and not both"))
	default:
		errs = append(errs, validateRef(o.Spec.PoolRef, pool)...)
		if o.Spec.Ephemeral && !OffersPublicBalancers { // nothing else makes one
			errs = append(errs, field.Forbidden(specPath.Child("ephemeral"), "an address of a pool goes only when you delete it"))
		}
	}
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
	errs = append(errs, validateGroups(o.Spec.SecurityGroups)...)
	errs = append(errs, validateAddressNames(o.Spec.PublicAddresses, 2, specPath.Child("publicAddresses"))...)
	return append(errs, validateAddressNames(o.Spec.Addresses, 2, specPath.Child("addresses"))...)
}

// validateAddressNames checks the names of IPAddresses.
func validateAddressNames(names []string, most int, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	if n := len(names); n > most {
		return append(errs, field.TooMany(p, n, most))
	}
	for i, name := range names {
		for _, msg := range validation.IsDNS1123Subdomain(name) {
			errs = append(errs, field.Invalid(p.Index(i), name, "not the name of an IPAddress: "+msg))
		}
		if slices.Contains(names[:i], name) {
			errs = append(errs, field.Duplicate(p.Index(i), name))
		}
	}
	return errs
}

func validateGroups(groups []string) field.ErrorList {
	p := specPath.Child("securityGroups")
	if n := len(groups); n > MaxGroups {
		return field.ErrorList{field.TooMany(p, n, MaxGroups)}
	}
	var errs field.ErrorList
	for i, name := range groups {
		for _, msg := range validation.IsDNS1123Label(name) {
			errs = append(errs, field.Invalid(p.Index(i), name, "not the name of a SecurityGroup: "+msg))
		}
		if slices.Contains(groups[:i], name) {
			errs = append(errs, field.Duplicate(p.Index(i), name))
		}
	}
	return errs
}

// ValidateUpdate lets an interface be kept and get other groups and public addresses, and nothing else of the spec
// change. It never goes from one user straight to another: the provider takes it from the first once that one
// is off the network, and only then gives it to the next.
func (o *NetworkInterface) ValidateUpdate(_ context.Context, old runtime.Object) field.ErrorList {
	was := old.(*NetworkInterface)
	spec, before := o.Spec, was.Spec
	spec.Ephemeral, before.Ephemeral = false, false
	spec.SecurityGroups, before.SecurityGroups = nil, nil
	spec.PublicAddresses, before.PublicAddresses = nil, nil
	errs := append(apivalidation.ValidateImmutableField(spec, before, specPath), validateGroups(o.Spec.SecurityGroups)...)
	errs = append(errs, validateAddressNames(o.Spec.PublicAddresses, 2, specPath.Child("publicAddresses"))...)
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

// PrepareForCreate drops a status: only the provider writes one. A group has no finalizer: nobody has
// to wait for one that goes, as it allows nothing any more.
func (o *SecurityGroup) PrepareForCreate(context.Context) { o.Status = SecurityGroupStatus{} }

// SelectableFields lets the groups of a VPC be listed.
func (o *SecurityGroup) SelectableFields() fields.Set {
	return fields.Set{"spec.vpcRef.name": o.Spec.VPCRef.Name}
}

// ValidatePrefix checks the prefix of a rule. It may be any range, also that of the world.
func ValidatePrefix(s string, path *field.Path) field.ErrorList {
	if a, family, err := ParseAddress(s); err == nil {
		bits := map[IPFamily]int{IPv4: 32, IPv6: 128}[family]
		return field.ErrorList{field.Invalid(path, s, fmt.Sprintf("did you mean %s/%d?", a, bits))}
	}
	family := IPv4
	if strings.Contains(s, ":") {
		family = IPv6
	}
	if _, err := parseRange(s, family); err != nil {
		return field.ErrorList{field.Invalid(path, s, err.Error())}
	}
	return nil
}

// ValidatePorts checks the ports of a rule.
func ValidatePorts(ports []PortRange, path *field.Path) field.ErrorList {
	if n := len(ports); n > MaxPorts {
		return field.ErrorList{field.TooMany(path, n, MaxPorts)}
	}
	var errs field.ErrorList
	for i, r := range ports {
		p := path.Index(i)
		port, end := p.Child("port"), p.Child("endPort")
		switch r.Protocol {
		case "":
			errs = append(errs, field.Required(p.Child("protocol"), "TCP, UDP or ICMP"))
			continue
		case ProtocolICMP:
			if r.Port != 0 || r.EndPort != 0 {
				errs = append(errs, field.Forbidden(port, "ICMP has no ports"))
			}
			continue
		case ProtocolTCP, ProtocolUDP:
		default:
			errs = append(errs, field.NotSupported(p.Child("protocol"), r.Protocol, []Protocol{ProtocolTCP, ProtocolUDP, ProtocolICMP}))
			continue
		}
		switch {
		case r.Port < 0 || r.Port > 65535:
			errs = append(errs, field.Invalid(port, r.Port, "must be from 1 to 65535"))
		case r.EndPort != 0 && r.Port == 0:
			errs = append(errs, field.Required(port, "the first of the ports up to endPort"))
		case r.EndPort != 0 && (r.EndPort < r.Port || r.EndPort > 65535):
			errs = append(errs, field.Invalid(end, r.EndPort, "must be from port to 65535"))
		}
	}
	return errs
}

func validatePeer(o Peer, path *field.Path) field.ErrorList {
	switch {
	case o.Group == nil && o.Prefix == "":
		return field.ErrorList{field.Required(path, "a group or a prefix")}
	case o.Group != nil && o.Prefix != "":
		return field.ErrorList{field.Forbidden(path, "a group or a prefix, and not both")}
	case o.Group != nil:
		return validateRef(*o.Group, path.Child("group"))
	}
	return ValidatePrefix(o.Prefix, path.Child("prefix"))
}

// Validate checks a SecurityGroup alone, and not whether the groups that it names are there and of
// its VPC.
func (o *SecurityGroup) Validate(context.Context) field.ErrorList {
	errs := validateRef(o.Spec.VPCRef, specPath.Child("vpcRef"))
	for _, msg := range validation.IsDNS1123Label(o.Name) { // the hosts' object has it in its name
		errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), o.Name, msg))
	}
	in := specPath.Child("ingress")
	if n := len(o.Spec.Ingress); n > MaxRules {
		return append(errs, field.TooMany(in, n, MaxRules))
	}
	for i, r := range o.Spec.Ingress {
		errs = append(errs, validatePeer(r.From, in.Index(i).Child("from"))...)
		errs = append(errs, ValidatePorts(r.Ports, in.Index(i).Child("ports"))...)
	}
	if o.Spec.Egress == nil {
		return errs
	}
	out := specPath.Child("egress")
	if n := len(*o.Spec.Egress); n > MaxRules {
		return append(errs, field.TooMany(out, n, MaxRules))
	}
	for i, r := range *o.Spec.Egress {
		errs = append(errs, validatePeer(r.To, out.Index(i).Child("to"))...)
		errs = append(errs, ValidatePorts(r.Ports, out.Index(i).Child("ports"))...)
	}
	return errs
}

// ValidateUpdate lets the rules change, and not the VPC.
func (o *SecurityGroup) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	return append(o.Validate(ctx), apivalidation.ValidateImmutableField(o.Spec.VPCRef, old.(*SecurityGroup).Spec.VPCRef, specPath.Child("vpcRef"))...)
}

// PrepareForCreate drops a status: only the provider writes one. A load balancer has no finalizer: its
// addresses wait until no host has it any more.
func (o *LoadBalancer) PrepareForCreate(context.Context) { o.Status = LoadBalancerStatus{} }

// SelectableFields lets the load balancers of a VPC be listed.
func (o *LoadBalancer) SelectableFields() fields.Set {
	return fields.Set{"spec.vpcRef.name": o.Spec.VPCRef.Name}
}

// OffersPublicBalancers says whether a LoadBalancer may have a poolRef. Nothing passes packets on for it yet. Tests of what is there set it.
var OffersPublicBalancers = false

// Validate checks a LoadBalancer alone, and not whether its Subnet or its AddressPool and its addresses are there, and
// those of its VPC.
func (o *LoadBalancer) Validate(context.Context) field.ErrorList {
	errs := validateRef(o.Spec.VPCRef, specPath.Child("vpcRef"))
	subnet, pool, drain := specPath.Child("subnetRef"), specPath.Child("poolRef"), specPath.Child("drainSeconds")
	switch none := (LocalReference{}); {
	case o.Spec.PoolRef == none:
		errs = append(errs, validateRef(o.Spec.SubnetRef, subnet)...)
	case !OffersPublicBalancers:
		errs = append(errs, field.Forbidden(pool, "this version does not offer public load balancers yet"))
	case o.Spec.SubnetRef != none:
		errs = append(errs, field.Forbidden(pool, "a subnetRef or a poolRef, and not both"))
	default:
		errs = append(errs, validateRef(o.Spec.PoolRef, pool)...)
	}
	if s := o.Spec.DrainSeconds; s != nil && o.Spec.PoolRef.Name == "" {
		errs = append(errs, field.Forbidden(drain, "only one with a poolRef has it"))
	} else if s != nil {
		errs = append(errs, validateDrain(*s, drain)...)
	}
	for _, msg := range validation.IsDNS1123Label(o.Name) { // its IPAddresses have it in their names
		errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), o.Name, msg))
	}
	errs = append(errs, validateAddressNames(o.Spec.Addresses, 2, specPath.Child("addresses"))...)
	errs = append(errs, ValidateBalancerPorts(o.Spec.Ports, specPath.Child("ports"))...)
	targets := specPath.Child("targets")
	if s := o.Spec.Targets; len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0 {
		errs = append(errs, field.Required(targets, "the labels of the NetworkInterfaces"))
	}
	errs = append(errs, metav1validation.ValidateLabelSelector(&o.Spec.Targets, metav1validation.LabelSelectorValidationOptions{}, targets)...)
	if c := o.Spec.HealthCheck; c != nil {
		errs = append(errs, validatePort(c.Port, specPath.Child("healthCheck", "port"))...)
	}
	if a := o.Spec.SessionAffinity; a != "" && a != SessionAffinityClientIP {
		errs = append(errs, field.NotSupported(specPath.Child("sessionAffinity"), a, []SessionAffinity{SessionAffinityClientIP}))
	}
	return errs
}

// ValidateBalancerPorts checks the ports of a load balancer: each only once.
func ValidateBalancerPorts(ports []LoadBalancerPort, path *field.Path) field.ErrorList {
	switch n := len(ports); {
	case n == 0:
		return field.ErrorList{field.Required(path, "")}
	case n > MaxBalancerPorts:
		return field.ErrorList{field.TooMany(path, n, MaxBalancerPorts)}
	}
	var errs field.ErrorList
	for i, x := range ports {
		p := path.Index(i)
		if x.Protocol != ProtocolTCP && x.Protocol != ProtocolUDP {
			errs = append(errs, field.NotSupported(p.Child("protocol"), x.Protocol, []Protocol{ProtocolTCP, ProtocolUDP}))
		}
		errs = append(errs, validatePort(x.Port, p.Child("port"))...)
		if x.TargetPort != 0 {
			errs = append(errs, validatePort(x.TargetPort, p.Child("targetPort"))...)
		}
		if slices.ContainsFunc(ports[:i], func(o LoadBalancerPort) bool { return o.Protocol == x.Protocol && o.Port == x.Port }) {
			errs = append(errs, field.Duplicate(p, fmt.Sprintf("%s %d", x.Protocol, x.Port)))
		}
	}
	return errs
}

func validatePort(port int32, path *field.Path) field.ErrorList {
	if port < 1 || port > 65535 {
		return field.ErrorList{field.Invalid(path, port, "must be from 1 to 65535")}
	}
	return nil
}

// validateDrain checks for how long something goes on after it was taken away.
func validateDrain(seconds int32, path *field.Path) field.ErrorList {
	if seconds < 0 || seconds > 86400 {
		return field.ErrorList{field.Invalid(path, seconds, "must be from 0 to 86400")}
	}
	return nil
}

// ValidateUpdate lets the ports, the targets and how they are checked, chosen and drained change. Its addresses, and
// where they are from, stay.
func (o *LoadBalancer) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs, was := o.Validate(ctx), old.(*LoadBalancer).Spec
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.VPCRef, was.VPCRef, specPath.Child("vpcRef"))...)
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.SubnetRef, was.SubnetRef, specPath.Child("subnetRef"))...)
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.PoolRef, was.PoolRef, specPath.Child("poolRef"))...)
	return append(errs, apivalidation.ValidateImmutableField(o.Spec.Addresses, was.Addresses, specPath.Child("addresses"))...)
}

// PrepareForCreate drops a status: only the provider writes one. It has no finalizer: the ports that VMs had by it wait
// on their hosts.
func (o *NATGateway) PrepareForCreate(context.Context) { o.Status = NATGatewayStatus{} }

// SelectableFields lets those of a VPC be listed.
func (o *NATGateway) SelectableFields() fields.Set {
	return fields.Set{"spec.vpcRef.name": o.Spec.VPCRef.Name}
}

// Validate checks a NATGateway alone, and not whether its VPC is there or has another one.
func (o *NATGateway) Validate(context.Context) field.ErrorList {
	errs, p := validateRef(o.Spec.VPCRef, specPath.Child("vpcRef")), specPath.Child("type")
	types := []NATGatewayType{NATGatewayShared, NATGatewayDedicated}
	switch t := o.Spec.Type; {
	case t == "":
		return append(errs, field.Required(p, "Shared or Dedicated"))
	case !slices.Contains(types, t):
		return append(errs, field.NotSupported(p, t, types))
	}
	addresses, drain := specPath.Child("addresses"), specPath.Child("drainSeconds")
	if o.Spec.Type == NATGatewayShared {
		const why = "only the type Dedicated has it"
		if len(o.Spec.Addresses) > 0 {
			errs = append(errs, field.Forbidden(addresses, why))
		}
		if o.Spec.DrainSeconds != nil {
			errs = append(errs, field.Forbidden(drain, why))
		}
		return errs
	}
	if len(o.Spec.Addresses) == 0 {
		errs = append(errs, field.Required(addresses, "the names of IPAddresses of an AddressPool"))
	}
	if s := o.Spec.DrainSeconds; s != nil {
		errs = append(errs, validateDrain(*s, drain)...)
	}
	return append(errs, validateAddressNames(o.Spec.Addresses, MaxNATAddresses, addresses)...)
}

// ValidateUpdate lets the addresses and drainSeconds change.
func (o *NATGateway) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs, was := o.Validate(ctx), old.(*NATGateway).Spec
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.VPCRef, was.VPCRef, specPath.Child("vpcRef"))...)
	return append(errs, apivalidation.ValidateImmutableField(o.Spec.Type, was.Type, specPath.Child("type"))...)
}

// PrepareForCreate drops a status: only the provider writes one. The pool stays until every address was given back.
func (o *AddressPool) PrepareForCreate(context.Context) { o.Status = AddressPoolStatus{}; inUse(o) }

// Validate checks an AddressPool alone, and not whether another one has the same addresses.
func (o *AddressPool) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	p := specPath.Child("ranges")
	switch n := len(o.Spec.Ranges); {
	case n == 0:
		errs = append(errs, field.Required(p, "a range of IPv4 or IPv6 addresses"))
	case n > MaxRanges:
		return field.ErrorList{field.TooMany(p, n, MaxRanges)}
	}
	var before []netip.Prefix
	for i, s := range o.Spec.Ranges {
		if wrong := ValidatePrefix(s, p.Index(i)); len(wrong) > 0 {
			errs = append(errs, wrong...)
			continue
		}
		r := netip.MustParsePrefix(s)
		for _, u := range unroutable {
			if r.Overlaps(u) {
				errs = append(errs, field.Invalid(p.Index(i), s, fmt.Sprintf("%s cannot be used", u)))
			}
		}
		if other := slices.IndexFunc(before, r.Overlaps); other >= 0 && before[other] == r {
			errs = append(errs, field.Duplicate(p.Index(i), s))
		} else if other >= 0 {
			errs = append(errs, field.Invalid(p.Index(i), s, fmt.Sprintf("overlaps with %s", before[other])))
		}
		before = append(before, r)
	}
	if s := o.Spec.Namespaces; s != nil {
		errs = append(errs, metav1validation.ValidateLabelSelector(s, metav1validation.LabelSelectorValidationOptions{}, specPath.Child("namespaces"))...)
	}
	return errs
}

// ValidateUpdate lets all of it change.
func (o *AddressPool) ValidateUpdate(ctx context.Context, _ runtime.Object) field.ErrorList {
	return o.Validate(ctx)
}

// PrepareForCreate drops a status: only the forwarder writes one.
func (o *Forwarder) PrepareForCreate(context.Context) { o.Status = ForwarderStatus{} }

// Validate checks a Forwarder alone, and not whether another one is at the same place.
func (o *Forwarder) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	for _, msg := range validation.IsDNS1123Label(o.Name) {
		errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), o.Name, msg))
	}
	s := o.Spec
	switch {
	case s.Address == "" && s.Host == "":
		errs = append(errs, field.Required(specPath, "address or host"))
	case s.Address != "" && s.Host != "":
		errs = append(errs, field.Invalid(specPath, s.Address, "address or host, and not both"))
	case s.Host != "":
		if cell, host, _ := strings.Cut(s.Host, "."); cell == "" || host == "" {
			errs = append(errs, field.Invalid(specPath.Child("host"), s.Host, "must be <cell>.<host>"))
		}
	default:
		p := specPath.Child("address")
		a, _, err := ParseAddress(s.Address)
		if err != nil {
			return append(errs, field.Invalid(p, s.Address, err.Error()))
		}
		for _, u := range unroutable {
			if u.Contains(a) {
				errs = append(errs, field.Invalid(p, s.Address, fmt.Sprintf("%s cannot be used", u)))
			}
		}
	}
	return errs
}

// ValidateUpdate lets nothing change: at another place it is another one.
func (o *Forwarder) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs := append(o.Validate(ctx), apivalidation.ValidateImmutableField(o.Spec, old.(*Forwarder).Spec, specPath)...)
	if a := o.Status.Applied; a != nil {
		p := field.NewPath("status", "applied")
		if a.History == "" {
			errs = append(errs, field.Required(p.Child("history"), ""))
		}
		if _, err := resourceversion.CompareResourceVersion(a.ResourceVersion, a.ResourceVersion); err != nil {
			errs = append(errs, field.Invalid(p.Child("resourceVersion"), a.ResourceVersion, err.Error()))
		}
	}
	return errs
}
