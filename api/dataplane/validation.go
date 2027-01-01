// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"

	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

var (
	specPath   = field.NewPath("spec")
	statusPath = field.NewPath("status")
)

// ReachedBy says whether has, what a host applied, is v or a later one of the same history.
func (v Version) ReachedBy(has *Version) bool {
	if has == nil || has.History != v.History {
		return false
	}
	c, err := resourceversion.CompareResourceVersion(has.ResourceVersion, v.ResourceVersion)
	return err == nil && c >= 0
}

// ValidateVersion checks a Version.
func ValidateVersion(v Version, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	if v.History == "" {
		errs = append(errs, field.Required(path.Child("history"), ""))
	}
	if _, err := resourceversion.CompareResourceVersion(v.ResourceVersion, v.ResourceVersion); err != nil {
		errs = append(errs, field.Invalid(path.Child("resourceVersion"), v.ResourceVersion, err.Error()))
	}
	return errs
}

// ValidateNumber checks the number of a router or a switch.
func ValidateNumber(n int32, path *field.Path) field.ErrorList {
	return between(n, FirstNumber, LastNumber, path)
}

// ValidatePort checks the number of an interface.
func ValidatePort(n int32, path *field.Path) field.ErrorList {
	return between(n, FirstPort, LastPort, path)
}

func between(n, first, last int32, path *field.Path) field.ErrorList {
	if n < first || n > last {
		return field.ErrorList{field.Invalid(path, n, fmt.Sprintf("must be from %d to %d", first, last))}
	}
	return nil
}

// ValidateAddresses checks the addresses of an interface: one of each family at most.
func ValidateAddresses(addresses []string, path *field.Path) field.ErrorList {
	if len(addresses) == 0 {
		return field.ErrorList{field.Required(path, "")}
	}
	var errs field.ErrorList
	seen := map[ovn.IPFamily]bool{}
	for i, s := range addresses {
		_, family, err := ovn.ParseAddress(s)
		switch {
		case err != nil:
			errs = append(errs, field.Invalid(path.Index(i), s, err.Error()))
		case seen[family]:
			errs = append(errs, field.Invalid(path.Index(i), s, fmt.Sprintf("there is another %s address", family)))
		}
		seen[family] = true
	}
	return errs
}

// ValidateHostName checks the name of a host, <cell>.<host>.
func ValidateHostName(name string, path *field.Path) field.ErrorList {
	if _, _, ok := SplitHostName(name); !ok {
		return field.ErrorList{field.Invalid(path, name, "must be <cell>.<host>")}
	}
	return nil
}

// validateSet checks that nothing is empty or there twice.
func validateSet[T comparable](set []T, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	var empty T
	seen := make(map[T]bool, len(set))
	for i, s := range set {
		switch {
		case s == empty:
			errs = append(errs, field.Required(path.Index(i), ""))
		case seen[s]:
			errs = append(errs, field.Duplicate(path.Index(i), s))
		}
		seen[s] = true
	}
	return errs
}

func required(s types.UID, path *field.Path) field.ErrorList {
	if s == "" {
		return field.ErrorList{field.Required(path, "")}
	}
	return nil
}

// Validate checks a VPCState.
func (o *VPCState) Validate(context.Context) field.ErrorList {
	errs := ValidateNumber(o.Spec.Number, specPath.Child("number"))
	// IPv6 needs 1280 everywhere.
	errs = append(errs, between(o.Spec.MTU, minMTU, maxMTU, specPath.Child("mtu"))...)
	if nat := o.Spec.NAT; nat != "" && nat != NATShared && nat != NATDedicated {
		errs = append(errs, field.NotSupported(specPath.Child("nat"), nat, []NATType{NATShared, NATDedicated}))
	}
	errs = append(errs, ovn.ValidateDNSServers(o.Spec.DNSServers, specPath.Child("dnsServers"))...)
	numbers, uids := map[int32]bool{o.Spec.Number: true}, map[types.UID]bool{}
	for i, s := range o.Spec.Subnets {
		p := specPath.Child("subnets").Index(i)
		errs = append(errs, required(s.UID, p.Child("uid"))...)
		errs = append(errs, ValidateNumber(s.Number, p.Child("number"))...)
		errs = append(errs, ovn.ValidateRanges(s.IPv4, s.IPv6, p)...)
		if uids[s.UID] {
			errs = append(errs, field.Duplicate(p.Child("uid"), s.UID))
		}
		if numbers[s.Number] {
			errs = append(errs, field.Duplicate(p.Child("number"), s.Number))
		}
		uids[s.UID], numbers[s.Number] = true, true
	}
	return errs
}

// ValidateUpdate lets subnets come and go. None changes.
func (o *VPCState) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	was := old.(*VPCState)
	errs := append(o.Validate(ctx), apivalidation.ValidateImmutableField(o.Spec.Number, was.Spec.Number, specPath.Child("number"))...)
	for i, s := range o.Spec.Subnets {
		if j := slices.IndexFunc(was.Spec.Subnets, func(w SubnetState) bool { return w.UID == s.UID }); j >= 0 {
			errs = append(errs, apivalidation.ValidateImmutableField(s, was.Spec.Subnets[j], specPath.Child("subnets").Index(i))...)
		}
	}
	return errs
}

// SelectableFields lets a host follow the Endpoints of a VPC.
func (o *Endpoint) SelectableFields() fields.Set { return fields.Set{"spec.vpc": string(o.Spec.VPC)} }

// Validate checks an Endpoint.
func (o *Endpoint) Validate(context.Context) field.ErrorList {
	errs := required(o.Spec.VPC, specPath.Child("vpc"))
	errs = append(errs, required(o.Spec.Subnet, specPath.Child("subnet"))...)
	errs = append(errs, ValidatePort(o.Spec.Number, specPath.Child("number"))...)
	errs = append(errs, ValidateAddresses(o.Spec.Addresses, specPath.Child("addresses"))...)
	errs = append(errs, validateSet(o.Spec.Groups, specPath.Child("groups"))...)
	if o.Spec.Holder == "" {
		errs = append(errs, field.Required(specPath.Child("holder"), ""))
	}
	if pl := o.Spec.Place; pl != nil {
		p := specPath.Child("place")
		errs = append(errs, ValidateHostName(pl.Host, p.Child("host"))...)
		if pl.Attachment == "" {
			errs = append(errs, field.Required(p.Child("attachment"), ""))
		}
	}
	return errs
}

// ValidateUpdate lets the place and the groups change, and the holder of one that is nowhere.
func (o *Endpoint) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	spec, before := o.Spec, old.(*Endpoint).Spec
	errs := o.Validate(ctx)
	if spec.Holder != before.Holder && before.Place != nil {
		errs = append(errs, field.Forbidden(specPath.Child("holder"), before.Holder+" still has a place"))
	}
	spec.Place, before.Place = nil, nil
	spec.Holder, before.Holder = "", ""
	spec.Groups, before.Groups = nil, nil
	return append(errs, apivalidation.ValidateImmutableField(spec, before, specPath)...)
}

// GroupStateName is the name of the GroupState of a group.
func GroupStateName(vpc types.UID, group string) string { return string(vpc) + "." + group }

// SelectableFields lets a host follow the GroupStates of a VPC.
func (o *GroupState) SelectableFields() fields.Set { return fields.Set{"spec.vpc": string(o.Spec.VPC)} }

// Validate checks a GroupState.
func (o *GroupState) Validate(context.Context) field.ErrorList {
	errs := required(o.Spec.VPC, specPath.Child("vpc"))
	if o.Spec.Group == "" {
		errs = append(errs, field.Required(specPath.Child("group"), ""))
	}
	if want := GroupStateName(o.Spec.VPC, o.Spec.Group); o.Name != want {
		errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), o.Name, "must be "+want))
	}
	errs = append(errs, validateRules(o.Spec.Ingress, specPath.Child("ingress"))...)
	if len(o.Spec.Egress) > 0 && !o.Spec.LimitsEgress {
		errs = append(errs, field.Required(specPath.Child("limitsEgress"), "there are rules for it"))
	}
	return append(errs, validateRules(o.Spec.Egress, specPath.Child("egress"))...)
}

func validateRules(rules []GroupRule, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	for i, r := range rules {
		p := path.Index(i)
		if (r.Group == "") == (r.Prefix == "") {
			errs = append(errs, field.Invalid(p, r.Group, "a group or a prefix, and not both"))
		} else if r.Prefix != "" {
			errs = append(errs, ovn.ValidatePrefix(r.Prefix, p.Child("prefix"))...)
		}
		ports := make([]ovn.PortRange, 0, len(r.Ports))
		for _, x := range r.Ports {
			ports = append(ports, ovn.PortRange{Protocol: ovn.Protocol(x.Protocol), Port: x.Port, EndPort: x.EndPort})
		}
		errs = append(errs, ovn.ValidatePorts(ports, p.Child("ports"))...)
	}
	return errs
}

// ValidateUpdate lets the rules change. Its name keeps the rest as it is.
func (o *GroupState) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	return append(o.Validate(ctx), apivalidation.ValidateImmutableField(o.Spec.VPC, old.(*GroupState).Spec.VPC, specPath.Child("vpc"))...)
}

// SelectableFields lets a host follow the BalancerStates of a VPC, and a forwarder the public ones.
func (o *BalancerState) SelectableFields() fields.Set {
	return fields.Set{"spec.vpc": string(o.Spec.VPC), "spec.public": strconv.FormatBool(o.Spec.Public)}
}

// Validate checks a BalancerState.
func (o *BalancerState) Validate(context.Context) field.ErrorList {
	errs := required(o.Spec.VPC, specPath.Child("vpc"))
	if !o.Spec.Public {
		errs = append(errs, required(o.Spec.Subnet, specPath.Child("subnet"))...)
	} else if o.Spec.Subnet != "" {
		errs = append(errs, field.Forbidden(specPath.Child("subnet"), "public addresses are of no Subnet"))
	}
	errs = append(errs, ValidateAddresses(o.Spec.Addresses, specPath.Child("addresses"))...)
	ports := make([]ovn.LoadBalancerPort, 0, len(o.Spec.Ports))
	for _, p := range o.Spec.Ports {
		ports = append(ports, ovn.LoadBalancerPort{Protocol: ovn.Protocol(p.Protocol), Port: p.Port, TargetPort: p.TargetPort})
	}
	errs = append(errs, ovn.ValidateBalancerPorts(ports, specPath.Child("ports"))...)
	if o.Spec.CheckPort != 0 {
		errs = append(errs, between(o.Spec.CheckPort, 1, 65535, specPath.Child("checkPort"))...)
	}
	for i, s := range o.Spec.Sources {
		p := specPath.Child("sources").Index(i)
		errs = append(errs, required(s.Subnet, p.Child("subnet"))...)
		errs = append(errs, ValidateAddresses(s.Addresses, p.Child("addresses"))...)
	}
	targets := specPath.Child("targets")
	if n := len(o.Spec.Targets); n > MaxPlaces {
		errs = append(errs, field.TooMany(targets, n, MaxPlaces))
	}
	seen := map[types.UID]bool{}
	for i, t := range o.Spec.Targets {
		if t.Endpoint != "" && seen[t.Endpoint] {
			errs = append(errs, field.Duplicate(targets.Index(i).Child("endpoint"), t.Endpoint))
		}
		seen[t.Endpoint] = true
		errs = append(errs, validateSet(t.Healthy, targets.Index(i).Child("healthy"))...)
		errs = append(errs, t.validatePublic(o.Spec.Public, targets.Index(i))...)
	}
	return errs
}

// validatePublic checks what a target has only in a public load balancer.
func (t *BalancerTarget) validatePublic(public bool, p *field.Path) field.ErrorList {
	if !public {
		if t.Host != "" || t.MAC != "" || t.Leaving {
			return field.ErrorList{field.Forbidden(p, "only a target of a public one has host, mac and leaving")}
		}
		return nil
	}
	errs := required(t.Endpoint, p.Child("endpoint"))
	switch mac, err := net.ParseMAC(t.MAC); {
	case t.Host == "" && t.MAC == "":
	case t.Host == "" || t.MAC == "":
		errs = append(errs, field.Invalid(p, t.MAC, "host and mac, or none of them"))
	default:
		errs = append(errs, ValidateHostName(t.Host, p.Child("host"))...)
		if err != nil || mac.String() != t.MAC {
			errs = append(errs, field.Invalid(p.Child("mac"), t.MAC, "not a MAC"))
		}
	}
	if len(t.Healthy) > 0 && (t.Leaving || t.Host == "") {
		errs = append(errs, field.Forbidden(p.Child("healthy"), "one that is leaving, or on no host, gets no new connection"))
	}
	return errs
}

// ValidateUpdate lets the ports and the targets change.
func (o *BalancerState) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs, was := o.Validate(ctx), old.(*BalancerState).Spec
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.VPC, was.VPC, specPath.Child("vpc"))...)
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.Subnet, was.Subnet, specPath.Child("subnet"))...)
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.Public, was.Public, specPath.Child("public"))...)
	return append(errs, apivalidation.ValidateImmutableField(o.Spec.Addresses, was.Addresses, specPath.Child("addresses"))...)
}

// The MTUs that a VPC and a forwarder can have. IPv6 needs the least one.
const minMTU, maxMTU = 1280, 9000

// Validate checks a TunnelHost.
func (o *TunnelHost) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	if f := o.Spec.Forwarder; f != "" {
		for _, msg := range validation.IsDNS1123Label(f) {
			errs = append(errs, field.Invalid(specPath.Child("forwarder"), f, msg))
		}
	}
	if o.Name != o.Spec.Forwarder {
		if _, _, ok := SplitHostName(o.Name); !ok {
			errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), o.Name, "must be <cell>.<host>, or spec.forwarder"))
		}
	}
	n, f := o.Spec.Number, o.Spec.ForwarderNumber
	if n != 0 {
		errs = append(errs, ValidatePort(n, specPath.Child("number"))...)
		if o.Name == o.Spec.Forwarder {
			errs = append(errs, field.Forbidden(specPath.Child("number"), "that is for a host, and a forwarder alone has only forwarderNumber"))
		}
	}
	switch p := specPath.Child("forwarderNumber"); {
	case o.Spec.Forwarder == "" && f != 0:
		errs = append(errs, field.Forbidden(p, "it is no forwarder"))
	case o.Spec.Forwarder != "":
		errs = append(errs, ValidatePort(f, p)...)
		if f == n {
			errs = append(errs, field.Duplicate(p, f))
		}
	}
	switch p := specPath.Child("forwarderMTU"); {
	case o.Spec.Forwarder != "":
		errs = append(errs, between(o.Spec.ForwarderMTU, minMTU, maxMTU, p)...)
	case o.Spec.ForwarderMTU != 0:
		errs = append(errs, field.Forbidden(p, "it is no forwarder"))
	}
	if _, _, err := ovn.ParseAddress(o.Spec.Address); err != nil {
		errs = append(errs, field.Invalid(specPath.Child("address"), o.Spec.Address, err.Error()))
	}
	return append(errs, validateSet(o.Spec.DroppedFor, specPath.Child("droppedFor"))...)
}

// ValidateUpdate lets a host be dropped for more, or be taken back in. It cannot be taken
// back for some of them: whoever clears the list has to know all that is in it. Its
// address changes only while it takes part, or in the write that takes it back in. Its number never does, and that of
// its forwarder only with the forwarder.
func (o *TunnelHost) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs, was := o.Validate(ctx), old.(*TunnelHost).Spec
	if was.Number != 0 {
		errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.Number, was.Number, specPath.Child("number"))...)
	}
	if was.ForwarderNumber != 0 && o.Spec.Forwarder != "" {
		errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.ForwarderNumber, was.ForwarderNumber, specPath.Child("forwarderNumber"))...)
	}
	if len(o.Spec.DroppedFor) == 0 {
		return errs
	}
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.Address, was.Address, specPath.Child("address"))...)
	for _, a := range was.DroppedFor {
		if !slices.Contains(o.Spec.DroppedFor, a) {
			errs = append(errs, field.Invalid(specPath.Child("droppedFor"), o.Spec.DroppedFor, fmt.Sprintf("%s is missing: they go all at once", a)))
		}
	}
	return errs
}

// Validate checks a HostState.
func (o *HostState) Validate(context.Context) field.ErrorList {
	errs := ValidateHostName(o.Name, field.NewPath("metadata", "name"))
	errs = append(errs, validateSet(o.Spec.VPCs, specPath.Child("vpcs"))...)
	errs = append(errs, validateSet(o.Spec.Close, specPath.Child("close"))...)
	if v := o.Spec.CatchUp; v != nil {
		errs = append(errs, ValidateVersion(*v, specPath.Child("catchUp"))...)
	}
	errs = append(errs, validateSet(o.Status.Closed, statusPath.Child("closed"))...)
	errs = append(errs, validateLeftOut(o.Status.LeftOut, statusPath.Child("leftOut"))...)
	errs = append(errs, validateSet(o.Status.Refused, statusPath.Child("refused"))...)
	checked, seen := statusPath.Child("checked"), map[types.UID]bool{}
	for i, c := range o.Status.Checked {
		p := checked.Index(i)
		errs = append(errs, required(c.Endpoint, p.Child("endpoint"))...)
		if c.Attachment == "" {
			errs = append(errs, field.Required(p.Child("attachment"), ""))
		}
		if seen[c.Endpoint] {
			errs = append(errs, field.Duplicate(p.Child("endpoint"), c.Endpoint))
		}
		seen[c.Endpoint] = true
		errs = append(errs, validateSet(c.Healthy, p.Child("healthy"))...)
	}
	if w := o.Status.WayOut; w != nil {
		errs = append(errs, w.validate(statusPath.Child("wayOut"))...)
	}
	if a := o.Status.TunnelAddress; a != "" {
		if _, _, err := ovn.ParseAddress(a); err != nil {
			errs = append(errs, field.Invalid(statusPath.Child("tunnelAddress"), a, err.Error()))
		}
	}
	if v := o.Status.Applied; v != nil {
		errs = append(errs, ValidateVersion(*v, statusPath.Child("applied"))...)
	}
	return errs
}

func (w *WayOutStatus) validate(path *field.Path) field.ErrorList {
	var errs field.ErrorList
	var families []string
	for _, b := range w.Blocks {
		families = append(families, b.Family)
	}
	errs = append(errs, validateSet(families, path.Child("blocks"))...)
	seen := map[WithoutWayOut]bool{}
	for i, o := range w.Without {
		p := path.Child("without").Index(i)
		errs = append(errs, required(o.Endpoint, p.Child("endpoint"))...)
		for name, v := range map[string]string{"family": o.Family, "attachment": o.Attachment, "reason": string(o.Reason)} {
			if v == "" {
				errs = append(errs, field.Required(p.Child(name), ""))
			}
		}
		if k := (WithoutWayOut{Endpoint: o.Endpoint, Family: o.Family}); seen[k] {
			errs = append(errs, field.Duplicate(p.Child("endpoint"), o.Endpoint))
		} else {
			seen[k] = true
		}
	}
	return errs
}

func validateLeftOut(all []LeftOut, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	seen := map[string]bool{}
	for i, l := range all {
		p := path.Index(i)
		if l.Group == "" {
			errs = append(errs, field.Required(p.Child("group"), ""))
		} else if seen[l.Group] {
			errs = append(errs, field.Duplicate(p.Child("group"), l.Group))
		}
		seen[l.Group] = true
		errs = append(errs, validateSet(l.Peers, p.Child("peers"))...)
	}
	return errs
}

// ValidateUpdate checks the same.
func (o *HostState) ValidateUpdate(ctx context.Context, _ runtime.Object) field.ErrorList {
	return o.Validate(ctx)
}

// ValidatePiece checks the ports of a piece: a power of two, on the grid of its own size, or all of them.
func ValidatePiece(first, ports int32, path *field.Path) field.ErrorList {
	if first == 0 && ports == AllPorts {
		return nil
	}
	if errs := between(ports, SmallestPiece, LargestPiece, path.Child("ports")); len(errs) > 0 {
		return errs
	}
	if ports&(ports-1) != 0 {
		return field.ErrorList{field.Invalid(path.Child("ports"), ports, "must be a power of two")}
	}
	p := path.Child("first")
	if first%ports != 0 {
		return field.ErrorList{field.Invalid(p, first, fmt.Sprintf("must be a multiple of the ports, %d", ports))}
	}
	return between(first, FirstPublicPort, 65536-ports, p)
}

func validateAddress(address string, path *field.Path) field.ErrorList {
	if _, _, err := ovn.ParseAddress(address); err != nil {
		return field.ErrorList{field.Invalid(path, address, err.Error())}
	}
	return nil
}

func validateGiving(n int64, path *field.Path) field.ErrorList {
	if n < 1 {
		return field.ErrorList{field.Invalid(path, n, "must be a number from 1 on")}
	}
	return nil
}

// Validate checks a HostPorts.
func (o *HostPorts) Validate(context.Context) field.ErrorList {
	errs := ValidateHostName(o.Name, field.NewPath("metadata", "name"))
	states := []PieceState{PieceOpen, PieceResting, PieceClosing}
	type cell struct {
		address string
		at      int32
	}
	taken := map[cell]bool{}                            // the grid, as a forwarder has it
	some, whole := map[string]bool{}, map[string]bool{} // addresses with a piece, and with a whole one
	for i, x := range o.Spec.Pieces {
		p := specPath.Child("pieces").Index(i)
		errs = append(errs, validateAddress(x.Address, p.Child("address"))...)
		errs = append(errs, validateGiving(x.Giving, p.Child("giving"))...)
		switch {
		case x.Balancer == "":
			errs = append(errs, required(x.Endpoint, p.Child("endpoint"))...)
		case x.Endpoint != "":
			errs = append(errs, field.Forbidden(p.Child("balancer"), "endpoint or balancer, and not both"))
		case x.Ports != AllPorts:
			errs = append(errs, field.Invalid(p.Child("ports"), x.Ports, fmt.Sprintf("a load balancer has all of them, %d", AllPorts)))
		}
		if !slices.Contains(states, x.State) {
			errs = append(errs, field.NotSupported(p.Child("state"), x.State, states))
		}
		if wrong := ValidatePiece(x.First, x.Ports, p); len(wrong) > 0 {
			errs = append(errs, wrong...)
			continue
		}
		all := x.Ports == AllPorts
		twice := whole[x.Address] || all && some[x.Address]
		some[x.Address], whole[x.Address] = true, all || whole[x.Address]
		for at := x.First; !all && at < x.First+x.Ports; at += SmallestPiece {
			twice = twice || taken[cell{x.Address, at}]
			taken[cell{x.Address, at}] = true
		}
		if twice {
			errs = append(errs, field.Invalid(p, x.First, "another piece has some of these ports"))
		}
	}
	type need struct {
		endpoint types.UID
		family   string
	}
	needs := map[need]bool{}
	for i, n := range o.Status.Needs {
		p := statusPath.Child("needs").Index(i)
		errs = append(errs, required(n.Endpoint, p.Child("endpoint"))...)
		if n.Family != string(ovn.IPv4) && n.Family != string(ovn.IPv6) {
			errs = append(errs, field.NotSupported(p.Child("family"), n.Family, []ovn.IPFamily{ovn.IPv4, ovn.IPv6}))
		}
		if n.Has < SmallestPiece {
			errs = append(errs, field.Invalid(p.Child("has"), n.Has, "the first ports come by themselves"))
		}
		if k := (need{n.Endpoint, n.Family}); needs[k] {
			errs = append(errs, field.Duplicate(p, n.Endpoint))
		} else {
			needs[k] = true
		}
	}
	closed := map[ClosedPiece]bool{}
	for i, c := range o.Status.Closed {
		p := statusPath.Child("closed").Index(i)
		errs = append(errs, validateAddress(c.Address, p.Child("address"))...)
		errs = append(errs, validateGiving(c.Giving, p.Child("giving"))...)
		if closed[c] {
			errs = append(errs, field.Duplicate(p, c.First))
		}
		closed[c] = true
	}
	return errs
}

// ValidateUpdate lets pieces come and go, as they can be made again from the AddressPorts. What a giving is stays, and an order to
// close too: the host may have done it.
func (o *HostPorts) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs := o.Validate(ctx)
	type giving struct {
		address string
		n       int64
	}
	was := map[giving]HostPiece{}
	for _, x := range old.(*HostPorts).Spec.Pieces {
		was[giving{x.Address, x.Giving}] = x
	}
	for i, x := range o.Spec.Pieces {
		w, ok := was[giving{x.Address, x.Giving}]
		if !ok {
			continue
		}
		p := specPath.Child("pieces").Index(i)
		if w.State == PieceClosing && x.State != PieceClosing {
			errs = append(errs, field.Invalid(p.Child("state"), x.State, "it is Closing, and may be closed already"))
		}
		if w.State = x.State; w != x {
			errs = append(errs, field.Invalid(p, x.Giving, "this giving was another piece"))
		}
	}
	return errs
}
