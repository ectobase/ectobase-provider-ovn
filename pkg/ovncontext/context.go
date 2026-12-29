// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package ovncontext is what an attachment carries through core, which does not look into it:
// NetworkAttachment status.context. The controller makes it, and the host gets it with Attach.
// It never changes. What may change is in the state that the hosts follow.
//
// It has what a restore of the provider's store has to know of a running VM: the numbers and
// addresses that it uses, and what the objects need that were made after the backup, to be made
// again. No attachment is written again, so all of that is in it from the start. AttachResponse.binding stays empty, as the host that an attachment
// is on is in the Commit itself.
package ovncontext

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

// Numbered is a VPC, a Subnet or a NetworkInterface, with its number in the tunnels. UID is the
// one that the hosts know it by (status.id).
type Numbered struct {
	UID    types.UID `json:"uid"`
	Number int32     `json:"number"`
	Name   string    `json:"name"`
}

// Subnet is the Subnet, with its ranges.
type Subnet struct {
	Numbered
	IPv4 string `json:"ipv4,omitempty"`
	IPv6 string `json:"ipv6,omitempty"`
}

// Address is an address of the interface, and the name of its IPAddress.
type Address struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// Context is the network of an interface of a VM. Its MAC follows from the numbers (dataplane.MAC).
type Context struct {
	// Namespace is that of the Machine, and of all that is named here.
	Namespace string   `json:"namespace"`
	VPC       Numbered `json:"vpc"`
	Subnet    Subnet   `json:"subnet"`
	// Interface is the NetworkInterface, with its number in the subnet.
	Interface Numbered `json:"interface"`
	// Addresses are its addresses, at most one of each family.
	Addresses []Address `json:"addresses"`
	// Groups are the names of its SecurityGroups at the time. They may change since: this is for an interface
	// that a restore lost. An agent that does not know the field refuses the attachment, so it opens nothing.
	Groups []string `json:"groups,omitempty"`
}

// IPs are the addresses alone.
func (c Context) IPs() []string {
	var ips []string
	for _, a := range c.Addresses {
		ips = append(ips, a.Address)
	}
	return ips
}

func (c Context) validate() error {
	var errs field.ErrorList
	named := func(name string, p *field.Path) {
		for _, msg := range validation.IsDNS1123Subdomain(name) {
			errs = append(errs, field.Invalid(p, name, msg))
		}
	}
	named(c.Namespace, field.NewPath("namespace"))
	check := func(name string, n Numbered, number func(int32, *field.Path) field.ErrorList) {
		p := field.NewPath(name)
		if n.UID == "" {
			errs = append(errs, field.Required(p.Child("uid"), ""))
		}
		errs = append(errs, number(n.Number, p.Child("number"))...)
		named(n.Name, p.Child("name"))
	}
	check("vpc", c.VPC, dataplane.ValidateNumber)
	check("subnet", c.Subnet.Numbered, dataplane.ValidateNumber)
	check("interface", c.Interface, dataplane.ValidatePort)
	errs = append(errs, ovn.ValidateRanges(c.Subnet.IPv4, c.Subnet.IPv6, field.NewPath("subnet"))...)
	p := field.NewPath("addresses")
	errs = append(errs, dataplane.ValidateAddresses(c.IPs(), p)...)
	for i, a := range c.Addresses {
		named(a.Name, p.Index(i).Child("name"))
		ip, _ := netip.ParseAddr(a.Address)
		if !slices.ContainsFunc([]string{c.Subnet.IPv4, c.Subnet.IPv6}, func(s string) bool {
			r, err := netip.ParsePrefix(s)
			return err == nil && r.Contains(ip)
		}) {
			errs = append(errs, field.Invalid(p.Index(i).Child("address"), a.Address, "is not in the subnet"))
		}
	}
	for i, g := range c.Groups {
		for _, msg := range validation.IsDNS1123Label(g) {
			errs = append(errs, field.Invalid(field.NewPath("groups").Index(i), g, msg))
		}
	}
	return errs.ToAggregate()
}

// Encode returns c as JSON, the same bytes each time. Core compares them, so the form must
// stay what it is.
func (c Context) Encode() ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("context: %w", err)
	}
	return json.Marshal(c)
}

// Decode reads what Encode wrote.
func Decode(b []byte) (Context, error) {
	var c Context
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return Context{}, fmt.Errorf("context: %w", err)
	}
	if err := c.validate(); err != nil {
		return Context{}, fmt.Errorf("context: %w", err)
	}
	return c, nil
}
