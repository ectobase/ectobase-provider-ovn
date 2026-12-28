// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"slices"
	"strings"
	"testing"
)

func TestInterfaceParameters(t *testing.T) {
	for in, want := range map[string][]string{
		``:                                nil,
		`{}`:                              nil,
		`{"addresses":["web-1"]}`:         {"web-1"},
		`{"addresses":["web-1","web-6"]}`: {"web-1", "web-6"},
	} {
		if p, err := DecodeInterfaceParameters([]byte(in)); err != nil || !slices.Equal(p.Addresses, want) {
			t.Errorf("%s: %+v, %v", in, p, err)
		}
	}
	for in, want := range map[string]string{
		`{"address":"web-1"}`:           "address",
		`{"Addresses":["web-1"]}`:       "Addresses",
		`{"addresses":["10.0.1.5/24"]}`: "name of an IPAddress",
		`{"addresses":["a","a"]}`:       "twice",
		`{"addresses":["a","b","c"]}`:   "at most two",
		`{"addresses":[""]}`:            "name of an IPAddress",
		`[]`:                            "parameters",
		`{} {}`:                         "parameters",
	} {
		if p, err := DecodeInterfaceParameters([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %+v, %v", in, want, p, err)
		}
	}
}
