// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovncontext

import (
	"reflect"
	"strings"
	"testing"
)

var good = Context{VPC: Numbered{"v", 1000000}, Subnet: Numbered{"s", 1000001}, Interface: Numbered{"i", 2}, Addresses: []string{"10.0.1.5", "fd00::5"}}

// The bytes are part of the contract: core compares them, for as long as a VM runs.
func TestContextRoundTrip(t *testing.T) {
	const want = `{"vpc":{"uid":"v","number":1000000},"subnet":{"uid":"s","number":1000001},"interface":{"uid":"i","number":2},"addresses":["10.0.1.5","fd00::5"]}`
	b, err := good.Encode()
	if err != nil || string(b) != want {
		t.Fatalf("Encode = %s, %v, want %s", b, err, want)
	}
	if got, err := Decode(b); err != nil || !reflect.DeepEqual(got, good) {
		t.Fatalf("Decode = %+v, %v", got, err)
	}
}

func TestContextRefuses(t *testing.T) {
	for in, want := range map[string]string{
		``:   "context",
		`{}`: "vpc",
		`{"vpc":{"uid":"","number":1000000},"subnet":{"uid":"s","number":1000001},"interface":{"uid":"i","number":2},"addresses":["10.0.1.5"]}`:             "vpc.uid",
		`{"vpc":{"uid":"v","number":5},"subnet":{"uid":"s","number":1000001},"interface":{"uid":"i","number":2},"addresses":["10.0.1.5"]}`:                  "vpc.number",
		`{"vpc":{"uid":"v","number":1000000},"subnet":{"uid":"s","number":1000001},"interface":{"uid":"i","number":1},"addresses":["10.0.1.5"]}`:            "interface.number",
		`{"vpc":{"uid":"v","number":1000000},"subnet":{"uid":"s","number":1000001},"interface":{"uid":"i","number":2}}`:                                     "addresses",
		`{"vpc":{"uid":"v","number":1000000},"subnet":{"uid":"s","number":1000001},"interface":{"uid":"i","number":2},"addresses":["10.0.1.5"],"mtu":1500}`: "mtu",
	} {
		if c, err := Decode([]byte(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %+v, %v", in, want, c, err)
		}
	}
	bad := good
	bad.Interface.Number = 0
	if b, err := bad.Encode(); err == nil {
		t.Errorf("a context that Decode refuses was encoded: %s", b)
	}
}
