// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package ovncontext is what an attachment carries through core, which does not look into it:
// NetworkAttachment status.context. The controller makes it, and the host gets it with Attach.
// It never changes. What may change is in the state that the hosts follow.
//
// It has what a restore of the provider's store has to know of a running VM: the numbers and
// addresses that it uses. AttachResponse.binding stays empty, as the host that an attachment
// is on is in the Commit itself.
package ovncontext

import (
	"bytes"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

// Numbered is a VPC or a Subnet, with its number in the tunnels.
type Numbered struct {
	UID    types.UID `json:"uid"`
	Number int32     `json:"number"`
}

// Context is the network of an interface. Its MAC follows from the numbers (dataplane.MAC).
type Context struct {
	VPC    Numbered `json:"vpc"`
	Subnet Numbered `json:"subnet"`
	// Number is that of the interface in the subnet.
	Number int32 `json:"number"`
	// Addresses are its addresses, at most one of each family.
	Addresses []string `json:"addresses"`
}

func (c Context) validate() error {
	var errs field.ErrorList
	for name, n := range map[string]Numbered{"vpc": c.VPC, "subnet": c.Subnet} {
		p := field.NewPath(name)
		if n.UID == "" {
			errs = append(errs, field.Required(p.Child("uid"), ""))
		}
		errs = append(errs, dataplane.ValidateNumber(n.Number, p.Child("number"))...)
	}
	errs = append(errs, dataplane.ValidatePort(c.Number, field.NewPath("number"))...)
	errs = append(errs, dataplane.ValidateAddresses(c.Addresses, field.NewPath("addresses"))...)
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
