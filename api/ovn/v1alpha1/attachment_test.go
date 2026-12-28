// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"strings"
	"testing"
)

func TestValidateAttachment(t *testing.T) {
	for name, c := range map[string]struct{ group, kind, parameters, want string }{
		"an interface":       {GroupName, "NetworkInterface", "", ""},
		"a subnet":           {GroupName, "Subnet", "", ""},
		"no parameters":      {GroupName, "Subnet", "null", ""},
		"empty parameters":   {GroupName, "Subnet", " {}\n", ""},
		"parameters":         {GroupName, "Subnet", `{"addresses":["web-1"]}`, "make a NetworkInterface"},
		"with an interface":  {GroupName, "NetworkInterface", `{"a":1}`, "attachment.parameters has to be empty"},
		"another kind":       {GroupName, "VPC", "", "a NetworkInterface or a Subnet"},
		"nothing":            {"", "", "", "attachment.ref"},
		"the Subnet of evpn": {"evpn.ectobase.dev", "Subnet", "", `of "ovn.ectobase.dev"`},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateAttachment(c.group, c.kind, []byte(c.parameters))
			if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
				t.Errorf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestNewInterface(t *testing.T) {
	user := InterfaceUser{Kind: KindMachine, Name: "web-1", UID: "7a1c", Interface: "eth0"}
	other := user
	other.UID = "9f00"
	if n := NewInterface("shop", "web", user); n.Name != "7a1c.eth0" || n.Namespace != "shop" {
		t.Errorf("%s/%s", n.Namespace, n.Name)
	}
	for name, c := range map[string]struct {
		change func(*NetworkInterface)
		want   bool
	}{
		"just made":                  {func(*NetworkInterface) {}, true},
		"in use":                     {func(n *NetworkInterface) { n.Status.UsedBy = &user }, true},
		"in use, and kept":           {func(n *NetworkInterface) { n.Spec.Ephemeral, n.Status.UsedBy = false, &user }, true},
		"somebody else's":            {func(n *NetworkInterface) { n.Status.UsedBy = &other }, false},
		"one that a user keeps":      {func(n *NetworkInterface) { n.Spec.Ephemeral = false }, false},
		"one with chosen addresses":  {func(n *NetworkInterface) { n.Spec.Addresses = []string{"web-1"} }, false},
		"in another subnet":          {func(n *NetworkInterface) { n.Spec.SubnetRef.Name = "db" }, false},
		"in use in the other subnet": {func(n *NetworkInterface) { n.Spec.SubnetRef.Name, n.Status.UsedBy = "db", &user }, false},
	} {
		t.Run(name, func(t *testing.T) {
			n := NewInterface("shop", "web", user)
			c.change(n)
			if got := n.IsFor("web", user); got != c.want {
				t.Errorf("IsFor = %v", got)
			}
		})
	}
}
