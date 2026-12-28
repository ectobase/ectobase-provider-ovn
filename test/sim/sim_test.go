// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ectobase/ectobase/pkg/sim"
	"github.com/ectobase/ectobase/pkg/sim/scenarios"
	"github.com/ectobase/ectobase/pkg/simtest"
)

func (w *world) fixture() scenarios.Fixture {
	return scenarios.Fixture{Network: w.network, Holdings: w.wire.holdings}
}

// special are the needs of the scenarios that have an environment of their own, or that are about a part of
// core that is simulated.
var special = []scenarios.Need{scenarios.ThreeCells, scenarios.FourHosts, scenarios.DefaultTimings, scenarios.BlockByAddress, scenarios.SimulatedProvider}

// leftOut are scenarios that do not fit a network of ours.
var leftOut = []string{
	"cell-full-plugins-out", // it breaks the simulated network plugin, and its VM has ours
	"provider-out-briefly",  // the simulator stops the provider, and it cannot stop ours: TestUnrest does
	// They start a VM on a host that is just back, and do not wait until the network takes the host too. The VM
	// starts there all the same, but the cell gives it back once before.
	"fence-ends", "place-lost",
}

func named(wanted func([]scenarios.Need) bool) []string {
	var names []string
	for _, s := range scenarios.All() {
		if wanted(s.Needs) && !slices.Contains(leftOut, s.Name) {
			names = append(names, s.Name)
		}
	}
	return names
}

func needs(n scenarios.Need) []string {
	return named(func(all []scenarios.Need) bool { return slices.Contains(all, n) })
}

// TestScenarios are core's scenarios, with VMs that have an interface of ours.
func TestScenarios(t *testing.T) {
	t.Parallel()
	names := named(func(all []scenarios.Need) bool {
		return !slices.ContainsFunc(all, func(n scenarios.Need) bool { return slices.Contains(special, n) })
	})
	const parts = 3 // each in a simulator of its own, at once
	for i := range parts {
		var part []string
		for j := i; j < len(names); j += parts {
			part = append(part, names[j])
		}
		t.Run(fmt.Sprintf("part %d", i+1), func(t *testing.T) { run(t, part, sim.Options{}) })
	}
}

// TestCutOff: the hosts of a cell that is cut off from central have no way to us either, while their VMs run on.
func TestCutOff(t *testing.T) {
	names := chosen(t, []string{"central-disconnection", "cell-loss", "source-cell-lost", "machine-gone"})
	w := start(t, sim.Options{}, 1)
	w.wire.cells.Store(true)
	w.run(t, names)
}

func TestThreeCells(t *testing.T) {
	run(t, needs(scenarios.ThreeCells), sim.Options{Cells: 3, HostsPerCell: 1})
}

func TestFourHosts(t *testing.T) {
	run(t, needs(scenarios.FourHosts), sim.Options{Cells: 1, HostsPerCell: 4})
}

// TestByAddress: the storage cuts a lost host off by its addresses.
func TestByAddress(t *testing.T) {
	run(t, needs(scenarios.BlockByAddress), sim.Options{BlockByAddress: true})
}

func run(t *testing.T, names []string, o sim.Options) {
	names = chosen(t, names)
	start(t, o, 1).run(t, names)
}

// chosen are those of the names that SCENARIO has, or all without one.
func chosen(t *testing.T, names []string) []string {
	if only := strings.Fields(os.Getenv("SCENARIO")); len(only) > 0 {
		names = slices.DeleteFunc(names, func(name string) bool { return !slices.Contains(only, name) })
	}
	if len(names) == 0 {
		t.Skip("none of its scenarios is chosen")
	}
	return names
}

func (w *world) run(t *testing.T, names []string) {
	simtest.Run(t, w.env, scenarios.Options{Fixture: w.fixture(), Scenarios: names, Mandatory: names})
	w.until("nothing is left of the VMs and their networks", w.wire.nothing)
}
