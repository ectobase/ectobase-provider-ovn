// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovncontext

import (
	"reflect"
	"strings"
	"testing"
)

var good = Context{
	Namespace: "shop",
	VPC:       Numbered{UID: "v", Number: 1000000, Name: "main"},
	Subnet:    Subnet{Numbered: Numbered{UID: "s", Number: 1000001, Name: "web"}, IPv4: "10.0.1.0/24", IPv6: "fd00::/64"},
	Interface: Numbered{UID: "i", Number: 2, Name: "web-1"},
	Addresses: []Address{{Name: "web-1-v4", Address: "10.0.1.5"}, {Name: "web-1-v6", Address: "fd00::5"}},
	Groups:    []string{"web", "ping"},
}

// The bytes are part of the contract: core compares them, for as long as a VM runs.
func TestContextRoundTrip(t *testing.T) {
	const want = `{"namespace":"shop","vpc":{"uid":"v","number":1000000,"name":"main"},` +
		`"subnet":{"uid":"s","number":1000001,"name":"web","ipv4":"10.0.1.0/24","ipv6":"fd00::/64"},"interface":{"uid":"i","number":2,"name":"web-1"},` +
		`"addresses":[{"name":"web-1-v4","address":"10.0.1.5"},{"name":"web-1-v6","address":"fd00::5"}],"groups":["web","ping"]}`
	b, err := good.Encode()
	if err != nil || string(b) != want {
		t.Fatalf("Encode = %s, %v, want %s", b, err, want)
	}
	if got, err := Decode(b); err != nil || !reflect.DeepEqual(got, good) {
		t.Fatalf("Decode = %+v, %v", got, err)
	}
}

func TestContextRefuses(t *testing.T) {
	b, err := good.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ old, now, want string }{
		{string(b), ``, "context"},
		{string(b), `{}`, "vpc"},
		{`"namespace":"shop"`, `"namespace":""`, "namespace"},
		{`"uid":"v"`, `"uid":""`, "vpc.uid"},
		{`"number":1000000`, `"number":5`, "vpc.number"},
		{`"name":"main"`, `"name":""`, "vpc.name"},
		{`"ipv4":"10.0.1.0/24"`, `"ipv4":"10.0.1.1/24"`, "subnet.ipv4"},
		{`"ipv4":"10.0.1.0/24","ipv6":"fd00::/64"`, `"ipv4":""`, "subnet"},
		{`"number":2`, `"number":1`, "interface.number"},
		{`"name":"web-1"`, `"name":"Web 1"`, "interface.name"},
		{`"name":"web-1-v4"`, `"name":""`, "addresses[0].name"},
		{`"address":"10.0.1.5"`, `"address":"10.0.1.05"`, "addresses"},
		{`"address":"10.0.1.5"`, `"address":"10.0.2.5"`, "addresses[0]"},
		{`"web","ping"`, `"web.x"`, "groups[0]"},
		{`"addresses":[`, `"mtu":1500,"addresses":[`, "mtu"},
	} {
		in := strings.Replace(string(b), c.old, c.now, 1)
		if in == string(b) {
			t.Fatalf("%s is not in %s", c.old, b)
		}
		if got, err := Decode([]byte(in)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %+v, %v", in, c.want, got, err)
		}
	}
	bad := good
	bad.Addresses = nil
	if b, err := bad.Encode(); err == nil {
		t.Errorf("a context that Decode refuses was encoded: %s", b)
	}
}
