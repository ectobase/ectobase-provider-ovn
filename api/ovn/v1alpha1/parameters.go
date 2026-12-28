// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/util/validation"
)

// InterfaceParameters is what an interface of a Machine may say in attachment.parameters.
// The Machine's API does not know its form, so a mistake shows in the Machine's status.
type InterfaceParameters struct {
	// Addresses are the names of IPAddresses that the interface gets, at most one of each
	// family. For a family without one it gets a free address.
	// +optional
	// +listType=set
	Addresses []string `json:"addresses,omitempty"`
}

// DecodeInterfaceParameters reads the parameters of an interface. Fields that it does not
// know, or that are written in another way, are an error. Nothing at all is fine.
func DecodeInterfaceParameters(b []byte) (InterfaceParameters, error) {
	var p InterfaceParameters
	if len(b) == 0 {
		return p, nil
	}
	// encoding/json takes a field in any case, so the names are checked by hand.
	var names map[string]json.RawMessage
	if err := json.Unmarshal(b, &names); err != nil {
		return p, fmt.Errorf("parameters of the interface: %w", err)
	}
	for name := range names {
		if name != "addresses" {
			return p, fmt.Errorf("parameters of the interface: %q is not known", name)
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(&p); err != nil {
		return p, fmt.Errorf("parameters of the interface: %w", err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return p, errors.New("parameters of the interface: there is more after them")
	}
	if len(p.Addresses) > 2 {
		return p, errors.New("parameters of the interface: at most two addresses, one of each family")
	}
	for i, a := range p.Addresses {
		if len(validation.IsDNS1123Subdomain(a)) > 0 {
			return p, fmt.Errorf("parameters of the interface: %q is not the name of an IPAddress", a)
		}
		if i > 0 && a == p.Addresses[0] {
			return p, fmt.Errorf("parameters of the interface: %q is there twice", a)
		}
	}
	return p, nil
}
