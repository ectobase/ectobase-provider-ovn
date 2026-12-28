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

func record(token int64, runs ...Run) *InterfaceRecord {
	r := &InterfaceRecord{Spec: InterfaceRecordSpec{MachineID: "m", Interface: "eth0", Runs: runs, LeaderToken: token}}
	r.Name = "m.eth0"
	return r
}

func run(id string, epoch int64, s RunState) Run {
	return Run{Attachment: id, Epoch: epoch, Host: "c.h", State: s}
}

func TestInterfaceRecord(t *testing.T) {
	ctx := context.Background()
	wants(t, record(1).Validate(ctx), "")
	wants(t, record(1, run("a", 1, RunPlaced), run("b", 2, RunTarget), run("z", 0, RunClosing)).Validate(ctx), "")
	wants(t, record(1, run("a", 1, RunPlaced), run("b", 2, RunPlaced)).Validate(ctx), "two are Placed")
	wants(t, record(1, run("a", 1, RunTarget), run("b", 2, RunTarget)).Validate(ctx), "two are Target")
	wants(t, record(1, run("a", 1, RunPlaced), run("a", 2, RunTarget)).Validate(ctx), "Duplicate")
	wants(t, record(1, run("a", 1, "Closed")).Validate(ctx), "Unsupported")
	wants(t, record(1, run("", 1, RunPlaced)).Validate(ctx), "attachment: Required")
	wants(t, record(1, Run{Attachment: "a", Host: "h", State: RunPlaced}).Validate(ctx), "host")
	bad := record(1)
	bad.Name = "m"
	wants(t, bad.Validate(ctx), "metadata.name")
}

// The places that a run had are not forgotten before its host closed the port.
func TestInterfaceRecordUpdate(t *testing.T) {
	for name, c := range map[string]struct {
		old, now *InterfaceRecord
		want     string
	}{
		"a commit":                   {record(1), record(1, run("a", 1, RunPlaced)), ""},
		"a move":                     {record(1, run("a", 1, RunPlaced)), record(1, run("a", 1, RunPlaced), run("b", 2, RunTarget)), ""},
		"its promotion":              {record(1, run("a", 1, RunPlaced), run("b", 2, RunTarget)), record(1, run("a", 1, RunClosing), run("b", 2, RunPlaced)), ""},
		"the host closed it":         {record(1, run("a", 1, RunClosing), run("b", 2, RunPlaced)), record(1, run("b", 2, RunPlaced)), ""},
		"a new leader":               {record(1), record(2), ""},
		"the source is forgotten":    {record(1, run("a", 1, RunPlaced), run("b", 2, RunTarget)), record(1, run("b", 2, RunPlaced)), "is not Closing"},
		"a target is forgotten":      {record(1, run("b", 2, RunTarget)), record(1), "is not Closing"},
		"a run is back":              {record(1, run("a", 1, RunClosing)), record(1, run("a", 1, RunPlaced)), "from Closing to Placed"},
		"a placed one is a target":   {record(1, run("a", 1, RunPlaced)), record(1, run("a", 1, RunTarget)), "from Placed to Target"},
		"it changes its host":        {record(1, run("a", 1, RunPlaced)), record(1, Run{Attachment: "a", Epoch: 1, Host: "c.x", State: RunPlaced}), "immutable"},
		"it changes its epoch":       {record(1, run("a", 1, RunPlaced)), record(1, run("a", 2, RunPlaced)), "immutable"},
		"a leader that was replaced": {record(2), record(1), "spec.leaderToken"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.now.ValidateUpdate(context.Background(), c.old), c.want) })
	}
}

func claim(scope, value, owner string) *Claim {
	c := &Claim{Spec: ClaimSpec{Scope: scope, Value: value, Owner: owner}}
	c.Name = ClaimName(scope, value)
	return c
}

func TestClaim(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ scope, value, name string }{
		{ScopeNumbers, "1000000", "numbers.1000000"},
		{PortScope("5d0c"), "2", "ports-5d0c.2"},
		{AddressScope("5d0c"), "10.0.1.5", "addresses-5d0c.10.0.1.5"},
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
	wants(t, claim(AddressScope("s"), "fd00:0::5", "o").Validate(ctx), "spec.value")
	wants(t, claim("other", "5", "o").Validate(ctx), "spec.scope")

	old := claim(ScopeNumbers, "1000000", "o")
	freed := old.DeepCopy()
	freed.Spec.FreedAt = &dataplane.Version{History: "x", ResourceVersion: "5"}
	wants(t, freed.ValidateUpdate(ctx, old), "")
	wants(t, old.ValidateUpdate(ctx, freed), "")
	// Another owner makes a claim of its own, once this one is gone.
	wants(t, claim(ScopeNumbers, "1000000", "p").ValidateUpdate(ctx, freed), "immutable")
}

func TestHistory(t *testing.T) {
	ctx := context.Background()
	h := func(id string, served bool, token int64) *History {
		h := &History{Spec: HistorySpec{ID: id, Served: served, LeaderToken: token}}
		h.Name = HistoryName
		return h
	}
	wants(t, h("x", true, 1).Validate(ctx), "")
	wants(t, h("", true, 1).Validate(ctx), "spec.id: Required")
	other := h("x", true, 1)
	other.Name = "y"
	wants(t, other.Validate(ctx), "metadata.name")
	wants(t, h("x", true, 2).ValidateUpdate(ctx, h("x", false, 1)), "")
	wants(t, h("x", true, 1).ValidateUpdate(ctx, h("x", true, 2)), "spec.leaderToken")
	wants(t, h("y", false, 1).ValidateUpdate(ctx, h("x", true, 1)), "")
	wants(t, h("y", true, 1).ValidateUpdate(ctx, h("x", true, 1)), "spec.served")
}
