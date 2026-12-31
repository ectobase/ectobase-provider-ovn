// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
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

// ScopePublic is the scope of all public addresses, whichever AddressPool has them: so none has two owners.
const ScopePublic = "public"

const portScope, addressScope = "ports-", "addresses-"

// PortScope is the scope of the numbers of a subnet's interfaces.
func PortScope(subnet types.UID) string { return portScope + string(subnet) }

// AddressScope is the scope of the addresses of a subnet.
func AddressScope(subnet types.UID) string { return addressScope + string(subnet) }

// ClaimName is the name of the claim of a value. An IPv6 address is written out in it, with
// dashes, as a name has no colons.
func ClaimName(scope, value string) string {
	if a, err := netip.ParseAddr(value); err == nil && a.Is6() {
		value = strings.ReplaceAll(a.StringExpanded(), ":", "-")
	}
	return scope + "." + value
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
	if o.Spec.Owner == "" {
		errs = append(errs, field.Required(specPath.Child("owner"), ""))
	}
	if parts := strings.Split(o.Spec.Object, "/"); len(parts) != 3 || slices.Contains(parts, "") {
		errs = append(errs, field.Invalid(specPath.Child("object"), o.Spec.Object, "must be <kind>/<namespace>/<name>"))
	}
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
	case strings.HasPrefix(s, portScope):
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
