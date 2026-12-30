// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"slices"
	"strings"
)

// FamilyOf is the family of an address.
func FamilyOf(address string) string {
	if strings.Contains(address, ":") {
		return "IPv6"
	}
	return "IPv4"
}

// CheckOf is what a target has to pass to get the connections of a port at one of the addresses.
func (s *BalancerStateSpec) CheckOf(address string, p BalancerPort) Check {
	if s.CheckPort != 0 {
		return Check{Family: FamilyOf(address), Protocol: "TCP", Port: s.CheckPort}
	}
	return Check{Family: FamilyOf(address), Protocol: p.Protocol, Port: p.TargetPort}
}

// ChecksOf are all that a target with these addresses has to pass, each once.
func (s *BalancerStateSpec) ChecksOf(target []string) (all []Check) {
	for _, a := range s.Addresses {
		if !slices.ContainsFunc(target, func(t string) bool { return FamilyOf(t) == FamilyOf(a) }) {
			continue
		}
		for _, p := range s.Ports {
			if c := s.CheckOf(a, p); !slices.Contains(all, c) {
				all = append(all, c)
			}
		}
	}
	return all
}
