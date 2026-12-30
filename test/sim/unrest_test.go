// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/ectobase/ectobase/pkg/sim"
)

// TestUnrest runs those of core's scenarios in which most happens, while something of the provider dies every
// few seconds, wherever it is with its work: the controller, its API server, or the agent of a host.
func TestUnrest(t *testing.T) {
	// Without "deletion": it wants no Fence at all, and a cell makes one for a moment if a live move that is given up
	// has to wait for a controller that is starting again.
	names := chosen(t, []string{"lifecycle", "change", "between-cells", "cell-live", "cells-live", "two-tenants", "host-loss", "host-return", "host-reboot", "cell-loss"})
	// One that does not wait for the Lease of the one that died, or nothing would happen most of the time. How
	// another one takes over is in TestRestore.
	w := start(t, sim.Options{}, 1, "--leader-elect=false")
	calm := w.unrest()
	w.run(t, names)
	t.Logf("something died %d times", calm())
}

// unrest kills a program of the provider every few seconds, and starts it again, until calm is called, which says how often
// that was. The world needs a controller with --leader-elect=false.
func (w *world) unrest() (calm func() int) {
	ctx, cancel := context.WithCancel(context.Background())
	var all sync.WaitGroup
	kills := 0
	calm = func() int { cancel(); all.Wait(); return kills }
	w.t.Cleanup(func() { calm() })
	all.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second + rand.N(8*time.Second)):
			}
			var err error
			// The controller more often: it does nearly all that takes more than one write.
			switch n := rand.IntN(6); {
			case n < 4:
				w.controllers[0].kill()
				err = w.controllers[0].start()
			case n == 4:
				w.api.kill()
				err = w.api.start()
			default:
				hosts := w.wire.all()
				h := hosts[rand.IntN(len(hosts))]
				h.kill()
				err = h.run()
			}
			kills++
			if err != nil {
				w.t.Errorf("starting it again: %v", err)
				return
			}
		}
	})
	return calm
}
