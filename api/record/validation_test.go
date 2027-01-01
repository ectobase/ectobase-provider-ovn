// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

func wants(t *testing.T, errs field.ErrorList, want string) {
	t.Helper()
	switch {
	case want == "" && len(errs) > 0:
		t.Errorf("refused: %v", errs)
	case want != "" && !strings.Contains(errs.ToAggregate().Error(), want):
		t.Errorf("want %q, got %v", want, errs)
	}
}

func record(runs ...Run) *InterfaceRecord {
	r := &InterfaceRecord{Spec: InterfaceRecordSpec{MachineID: "m", Interface: "eth0", Runs: runs}}
	r.Name = "m.eth0"
	return r
}

func run(id string, epoch int64, s RunState) Run {
	return Run{Attachment: id, Epoch: epoch, Host: "c.h", NetworkInterface: "n", State: s}
}

func TestInterfaceRecord(t *testing.T) {
	ctx := context.Background()
	wants(t, record().Validate(ctx), "")
	wants(t, record(run("a", 1, RunPlaced), run("b", 2, RunTarget), run("z", 0, RunClosing)).Validate(ctx), "")
	wants(t, record(run("a", 1, RunPlaced), run("b", 2, RunPlaced)).Validate(ctx), "two are Placed")
	wants(t, record(run("a", 1, RunTarget), run("b", 2, RunTarget)).Validate(ctx), "two are Target")
	wants(t, record(run("a", 1, RunPlaced), run("a", 2, RunTarget)).Validate(ctx), "Duplicate")
	wants(t, record(run("a", 1, "Closed")).Validate(ctx), "Unsupported")
	wants(t, record(run("", 1, RunPlaced)).Validate(ctx), "attachment: Required")
	wants(t, record(Run{Attachment: "a", Host: "h", State: RunPlaced}).Validate(ctx), "host")
	wants(t, record(Run{Attachment: "a", Host: "c.h", State: RunPlaced}).Validate(ctx), "networkInterface: Required")
	bad := record()
	bad.Name = "m"
	wants(t, bad.Validate(ctx), "metadata.name")
}

// The places that a run had are not forgotten before its host closed the port.
func TestInterfaceRecordUpdate(t *testing.T) {
	for name, c := range map[string]struct {
		old, now *InterfaceRecord
		want     string
	}{
		"a commit":                 {record(), record(run("a", 1, RunPlaced)), ""},
		"a move":                   {record(run("a", 1, RunPlaced)), record(run("a", 1, RunPlaced), run("b", 2, RunTarget)), ""},
		"its promotion":            {record(run("a", 1, RunPlaced), run("b", 2, RunTarget)), record(run("a", 1, RunClosing), run("b", 2, RunPlaced)), ""},
		"the host closed it":       {record(run("a", 1, RunClosing), run("b", 2, RunPlaced)), record(run("b", 2, RunPlaced)), ""},
		"the source is forgotten":  {record(run("a", 1, RunPlaced), run("b", 2, RunTarget)), record(run("b", 2, RunPlaced)), "is Placed"},
		"a target that is over":    {record(run("b", 2, RunTarget)), record(), ""},
		"a run is back":            {record(run("a", 1, RunClosing)), record(run("a", 1, RunPlaced)), "from Closing to Placed"},
		"a placed one is a target": {record(run("a", 1, RunPlaced)), record(run("a", 1, RunTarget)), "from Placed to Target"},
		"it changes its host":      {record(run("a", 1, RunPlaced)), record(Run{Attachment: "a", Epoch: 1, Host: "c.x", State: RunPlaced}), "immutable"},
		"it changes its epoch":     {record(run("a", 1, RunPlaced)), record(run("a", 2, RunPlaced)), "immutable"},
		"it changes its interface": {record(run("a", 1, RunPlaced)), record(Run{Attachment: "a", Epoch: 1, Host: "c.h", NetworkInterface: "o", State: RunPlaced}), "immutable"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.now.ValidateUpdate(context.Background(), c.old), c.want) })
	}
}

func claim(scope, value, owner string) *Claim {
	c := &Claim{Spec: ClaimSpec{Scope: scope, Value: value, Owner: owner, Object: "Subnet/shop/web"}}
	c.Name = ClaimName(scope, value)
	return c
}

func TestClaim(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ scope, value, name string }{
		{ScopeNumbers, "1000000", "numbers.1000000"},
		{PortScope("5d0c"), "2", "ports-5d0c.2"},
		{ScopePorts, "32767", "public-ports.32767"},
		{AddressScope("5d0c"), "10.0.1.5", "addresses-5d0c.10.0.1.5"},
		{ScopePublic, "198.51.100.7", "public.198.51.100.7"},
		{AddressScope("5d0c"), "fd00::5", "addresses-5d0c.fd00-0000-0000-0000-0000-0000-0000-0005"},
	} {
		got := claim(c.scope, c.value, "o")
		if got.Name != c.name {
			t.Errorf("ClaimName(%s, %s) = %s, want %s", c.scope, c.value, got.Name, c.name)
		}
		wants(t, got.Validate(ctx), "")
	}
	bad := claim(ScopeNumbers, "1000000", "o")
	bad.Name = "numbers.1000001"
	wants(t, bad.Validate(ctx), "metadata.name")
	wants(t, claim(ScopeNumbers, "1000000", "").Validate(ctx), "spec.owner: Required")
	wants(t, claim(ScopeNumbers, "7", "o").Validate(ctx), "spec.value")
	wants(t, claim(PortScope("s"), "40000", "o").Validate(ctx), "spec.value")
	wants(t, claim(ScopePorts, "1", "o").Validate(ctx), "spec.value")
	wants(t, claim(AddressScope("s"), "fd00:0::5", "o").Validate(ctx), "spec.value")
	wants(t, claim(ScopePublic, "7", "o").Validate(ctx), "spec.value")
	wants(t, claim("other", "5", "o").Validate(ctx), "spec.scope")
	of := func(object string) *Claim {
		c := claim(ScopePorts, "2", "o")
		c.Spec.Object = object
		return c
	}
	wants(t, of("Forwarder//edge-1").Validate(ctx), "") // is in no namespace
	for _, object := range []string{"", "Forwarder/edge-1", "/shop/web", "Subnet/shop/", "Subnet/shop/web/x"} {
		wants(t, of(object).Validate(ctx), "spec.object")
	}

	old := claim(ScopeNumbers, "1000000", "o")
	freed := old.DeepCopy()
	freed.Spec.FreedAt = &dataplane.Version{History: "x", ResourceVersion: "5"}
	wants(t, freed.ValidateUpdate(ctx, old), "")
	wants(t, old.ValidateUpdate(ctx, freed), "immutable")
	// Another owner makes a claim of its own, once this one is gone.
	wants(t, claim(ScopeNumbers, "1000000", "p").ValidateUpdate(ctx, freed), "immutable")
}

func TestHistory(t *testing.T) {
	ctx := context.Background()
	h := func(id string, served bool) *History {
		h := &History{Spec: HistorySpec{ID: id, Served: served}}
		h.Name = HistoryName
		return h
	}
	wants(t, h("x", true).Validate(ctx), "")
	wants(t, h("", true).Validate(ctx), "spec.id: Required")
	other := h("x", true)
	other.Name = "y"
	wants(t, other.Validate(ctx), "metadata.name")
	wants(t, h("x", true).ValidateUpdate(ctx, h("x", false)), "")
	wants(t, h("y", false).ValidateUpdate(ctx, h("x", true)), "")
	wants(t, h("y", true).ValidateUpdate(ctx, h("x", true)), "spec.served")
}
