// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

var (
	namePath = field.NewPath("metadata", "name")
	specPath = field.NewPath("spec")
)

// ScopeNumbers is the scope of the numbers of routers and switches.
const ScopeNumbers = "numbers"

// ScopePorts is the scope of the numbers of the ports in the switch public: those of hosts and those of forwarders.
const ScopePorts = "public-ports"

// ScopePublic is the scope of all public addresses, whichever AddressPool has them: so none has two owners.
const ScopePublic = "public"

const portScope, addressScope = "ports-", "addresses-"

// PortScope is the scope of the numbers of a subnet's interfaces.
func PortScope(subnet types.UID) string { return portScope + string(subnet) }

// AddressScope is the scope of the addresses of a subnet.
func AddressScope(subnet types.UID) string { return addressScope + string(subnet) }

// ClaimName is the name of the claim of a value. An IPv6 address is written out in it, with
// dashes, as a name has no colons.
func ClaimName(scope, value string) string { return scope + "." + inName(value) }

func inName(value string) string {
	if a, err := netip.ParseAddr(value); err == nil && a.Is6() {
		return strings.ReplaceAll(a.StringExpanded(), ":", "-")
	}
	return value
}

func validateOwner(owner, object string) field.ErrorList {
	var errs field.ErrorList
	if owner == "" {
		errs = append(errs, field.Required(specPath.Child("owner"), ""))
	}
	if parts := strings.Split(object, "/"); len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		errs = append(errs, field.Invalid(specPath.Child("object"), object, "must be <kind>/<namespace>/<name>, the namespace empty for what is in none"))
	}
	return errs
}

// ClaimObject is Claim.spec.object.
func ClaimObject(kind, namespace, name string) string { return kind + "/" + namespace + "/" + name }

// SelectableFields lets the provider list the claims of a scope.
func (o *Claim) SelectableFields() fields.Set { return fields.Set{"spec.scope": o.Spec.Scope} }

// Validate checks a Claim.
func (o *Claim) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	if want := ClaimName(o.Spec.Scope, o.Spec.Value); o.Name != want {
		errs = append(errs, field.Invalid(namePath, o.Name, "must be "+want))
	}
	errs = append(errs, validateOwner(o.Spec.Owner, o.Spec.Object)...)
	p := specPath.Child("value")
	number := func(check func(int32, *field.Path) field.ErrorList) {
		n, err := strconv.ParseInt(o.Spec.Value, 10, 32)
		if err != nil || strconv.FormatInt(n, 10) != o.Spec.Value {
			errs = append(errs, field.Invalid(p, o.Spec.Value, "must be a number"))
			return
		}
		errs = append(errs, check(int32(n), p)...)
	}
	switch s := o.Spec.Scope; {
	case s == ScopeNumbers:
		number(dataplane.ValidateNumber)
	case s == ScopePorts, strings.HasPrefix(s, portScope):
		number(dataplane.ValidatePort)
	case s == ScopePublic, strings.HasPrefix(s, addressScope):
		if _, _, err := ovn.ParseAddress(o.Spec.Value); err != nil {
			errs = append(errs, field.Invalid(p, o.Spec.Value, err.Error()))
		}
	default:
		errs = append(errs, field.Invalid(specPath.Child("scope"), s, "is not known"))
	}
	if v := o.Spec.FreedAt; v != nil {
		errs = append(errs, dataplane.ValidateVersion(*v, specPath.Child("freedAt"))...)
	}
	return errs
}

// ValidateUpdate lets a value be given back. Who wants it then has to wait until the claim is gone.
func (o *Claim) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	spec, before := o.Spec, old.(*Claim).Spec
	if spec.FreedAt != nil {
		before.FreedAt = spec.FreedAt
	}
	return append(o.Validate(ctx), apivalidation.ValidateImmutableField(spec, before, specPath)...)
}

// Validate checks an InterfaceRecord.
func (o *InterfaceRecord) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	if want := dataplane.HolderName(o.Spec.MachineID, o.Spec.Interface); o.Name != want || o.Spec.MachineID == "" || o.Spec.Interface == "" {
		errs = append(errs, field.Invalid(namePath, o.Name, "must be <machineID>.<interface>"))
	}
	states, ids := map[RunState]bool{}, map[string]bool{}
	for i, r := range o.Spec.Runs {
		p := specPath.Child("runs").Index(i)
		if r.Attachment == "" {
			errs = append(errs, field.Required(p.Child("attachment"), ""))
		}
		if ids[r.Attachment] {
			errs = append(errs, field.Duplicate(p.Child("attachment"), r.Attachment))
		}
		errs = append(errs, dataplane.ValidateHostName(r.Host, p.Child("host"))...)
		if r.NetworkInterface == "" {
			errs = append(errs, field.Required(p.Child("networkInterface"), ""))
		}
		switch r.State {
		case RunTarget, RunPlaced:
			if states[r.State] {
				errs = append(errs, field.Invalid(p.Child("state"), r.State, fmt.Sprintf("two are %s", r.State)))
			}
		case RunClosing:
		default:
			errs = append(errs, field.NotSupported(p.Child("state"), r.State, []RunState{RunTarget, RunPlaced, RunClosing}))
		}
		ids[r.Attachment], states[r.State] = true, true
	}
	return errs
}

// next has the states that a run may go to.
var next = map[RunState]map[RunState]bool{
	RunTarget:  {RunTarget: true, RunPlaced: true, RunClosing: true},
	RunPlaced:  {RunPlaced: true, RunClosing: true},
	RunClosing: {RunClosing: true},
}

// ValidateUpdate keeps every place that a run had until its host closed the port: a run goes
// from the record only when it was Closing, and Closing is never taken back. A Target may go at
// once, as its port was never open.
func (o *InterfaceRecord) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	was := old.(*InterfaceRecord)
	errs := o.Validate(ctx)
	now := map[string]int{}
	for i, r := range o.Spec.Runs {
		now[r.Attachment] = i
	}
	for _, w := range was.Spec.Runs {
		i, ok := now[w.Attachment]
		if !ok {
			if w.State == RunPlaced {
				errs = append(errs, field.Forbidden(specPath.Child("runs"), fmt.Sprintf("%s is Placed, so it cannot go: its port may be open", w.Attachment)))
			}
			continue
		}
		r, p := o.Spec.Runs[i], specPath.Child("runs").Index(i)
		if !next[w.State][r.State] {
			errs = append(errs, field.Invalid(p.Child("state"), r.State, fmt.Sprintf("cannot go from %s to %s", w.State, r.State)))
		}
		errs = append(errs, apivalidation.ValidateImmutableField(r.Host, w.Host, p.Child("host"))...)
		errs = append(errs, apivalidation.ValidateImmutableField(r.Epoch, w.Epoch, p.Child("epoch"))...)
		errs = append(errs, apivalidation.ValidateImmutableField(r.NetworkInterface, w.NetworkInterface, p.Child("networkInterface"))...)
	}
	return errs
}

// Validate checks the History.
func (o *History) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	if o.Name != HistoryName {
		errs = append(errs, field.Invalid(namePath, o.Name, "must be "+HistoryName))
	}
	if o.Spec.ID == "" {
		errs = append(errs, field.Required(specPath.Child("id"), ""))
	}
	return errs
}

// ValidateUpdate keeps a new history from being served at once.
func (o *History) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	was := old.(*History)
	errs := o.Validate(ctx)
	if o.Spec.ID != was.Spec.ID && o.Spec.Served {
		errs = append(errs, field.Invalid(specPath.Child("served"), true, "a new history is served only once the controller knows what central says"))
	}
	return errs
}

// AddressPortsName is the name of the AddressPorts of a public address.
func AddressPortsName(address string) string { return inName(address) }

// balancers says whether the address is one of a load balancer.
func (s *AddressPortsSpec) balancers() bool { return strings.HasPrefix(s.Object, "LoadBalancer/") }

// whole says whether all pieces have all ports: the address is one of VMs of their own, and then a VPC owns it, or of a load balancer.
func (s *AddressPortsSpec) whole() bool { return strings.HasPrefix(s.Object, "VPC/") || s.balancers() }

// Validate checks an AddressPorts.
func (o *AddressPorts) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	if want := AddressPortsName(o.Spec.Address); o.Name != want {
		errs = append(errs, field.Invalid(namePath, o.Name, "must be "+want))
	}
	if _, _, err := ovn.ParseAddress(o.Spec.Address); err != nil {
		errs = append(errs, field.Invalid(specPath.Child("address"), o.Spec.Address, err.Error()))
	}
	errs = append(errs, validateOwner(o.Spec.Owner, o.Spec.Object)...)
	taken, givings := map[int32]bool{}, map[int64]bool{}
	open := map[string]bool{} // hosts with the whole address that did not close it
	for i, x := range o.Spec.Pieces {
		p := specPath.Child("pieces").Index(i)
		errs = append(errs, dataplane.ValidateHostName(x.Host, p.Child("host"))...)
		if x.Endpoint == "" {
			errs = append(errs, field.Required(p.Child("endpoint"), ""))
		} else if o.Spec.balancers() && string(x.Endpoint) != o.Spec.Owner {
			errs = append(errs, field.Invalid(p.Child("endpoint"), x.Endpoint, "must be spec.owner, the load balancer"))
		}
		switch g := p.Child("giving"); {
		case x.Giving < 1 || x.Giving > o.Spec.Given:
			errs = append(errs, field.Invalid(g, x.Giving, fmt.Sprintf("must be from 1 to spec.given, %d", o.Spec.Given)))
		case givings[x.Giving]:
			errs = append(errs, field.Duplicate(g, x.Giving))
		}
		givings[x.Giving] = true
		if wrong := dataplane.ValidatePiece(x.First, x.Ports, p); len(wrong) > 0 {
			errs = append(errs, wrong...)
			continue
		}
		whole := x.Ports == dataplane.AllPorts
		if whole != o.Spec.whole() {
			errs = append(errs, field.Invalid(p.Child("ports"), x.Ports, fmt.Sprintf("must be %d if the address is of a VPC or a LoadBalancer, and less if not", dataplane.AllPorts)))
			continue
		}
		if whole {
			if open[x.Host] && !x.Waits {
				errs = append(errs, field.Invalid(p, x.First, "the host has the address already, and did not close it"))
			}
			open[x.Host] = open[x.Host] || !x.Waits
			continue
		}
		twice := false
		for at := x.First; at < x.First+x.Ports; at += dataplane.SmallestPiece {
			twice, taken[at] = twice || taken[at], true
		}
		if twice {
			errs = append(errs, field.Invalid(p, x.First, "another piece has some of these ports"))
		}
	}
	return errs
}

// ValidateUpdate keeps the ports of a piece from everybody else until it has waited: it goes only once it waits, and that is a write of
// its own. In the same write only the interface that had it gets some of these ports, on the same host. A whole address
// waits only for other owners, and this object keeps it from those.
func (o *AddressPorts) ValidateUpdate(ctx context.Context, old runtime.Object) field.ErrorList {
	errs, was, pieces := o.Validate(ctx), old.(*AddressPorts).Spec, specPath.Child("pieces")
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.Owner, was.Owner, specPath.Child("owner"))...)
	errs = append(errs, apivalidation.ValidateImmutableField(o.Spec.Object, was.Object, specPath.Child("object"))...)
	if o.Spec.Given < was.Given {
		errs = append(errs, field.Invalid(specPath.Child("given"), o.Spec.Given, fmt.Sprintf("it was %d already", was.Given)))
	}
	now, had := map[int64]int{}, map[int32]AddressPiece{} // by giving, and by each part of the grid
	for i, x := range o.Spec.Pieces {
		now[x.Giving] = i
	}
	before := map[int64]bool{}
	for _, w := range was.Pieces {
		before[w.Giving] = true
		i, there := now[w.Giving]
		if !there {
			if !w.Waits {
				errs = append(errs, field.Forbidden(pieces, fmt.Sprintf("giving %d does not wait, so it cannot go: its ports may be open", w.Giving)))
			}
			for at := w.First; at < w.First+w.Ports; at += dataplane.SmallestPiece {
				had[at] = w
			}
			continue
		}
		x, p := o.Spec.Pieces[i], pieces.Index(i)
		if w.Waits && !x.Waits {
			errs = append(errs, field.Invalid(p.Child("waits"), false, "it is closed: it can only be given anew"))
		}
		if x.Waits = w.Waits; x != w {
			errs = append(errs, field.Invalid(p, x.Giving, "this giving was another piece"))
		}
	}
	for i, x := range o.Spec.Pieces {
		if before[x.Giving] {
			continue
		}
		if x.Giving <= was.Given {
			errs = append(errs, field.Invalid(pieces.Index(i).Child("giving"), x.Giving, fmt.Sprintf("a new one is above %d", was.Given)))
		}
		for at := x.First; !o.Spec.whole() && at < x.First+x.Ports && at < dataplane.AllPorts; at += dataplane.SmallestPiece {
			if w, ok := had[at]; ok && (w.Endpoint != x.Endpoint || w.Host != x.Host) {
				errs = append(errs, field.Forbidden(pieces.Index(i), fmt.Sprintf("the ports of giving %d are not free yet", w.Giving)))
				break
			}
		}
	}
	return errs
}
