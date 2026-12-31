// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package sim_test

import (
	"context"
	"fmt"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"
)

// TestRestore puts a backup into the provider's etcd that is older than some VMs, while they run. The user
// does nothing for it: the VMs get their network back, also those that the backup does not know, and what is
// gone since stays gone.
func TestRestore(t *testing.T) {
	w := start(t, sim.Options{}, 2)
	f, late := w.fleet("restore-"), w.fleet("late-")
	f.open()

	f.start("stays", "again", "leaves")
	f.connected("stays", "again", "leaves")
	late.start("isolated")
	late.connected("isolated")

	// The backup, and what it does not know.
	backup := w.backup()
	late.open() // the backup does not have it
	late.getsOut("isolated")
	f.power("again", computev1alpha1.PowerOff)
	w.until("the VM is off", func(ctx context.Context) error {
		m := f.machines["again"]
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(m), m); err != nil || m.Status.State == computev1alpha1.MachineStateRunning {
			return fmt.Errorf("%s: %w", m.Status.State, err)
		}
		return nil
	})
	f.power("again", computev1alpha1.PowerOn)
	f.gone(f.machines["leaves"])
	f.start("new")
	f.connected("stays", "again", "new")
	addresses := map[string][]string{}
	for _, name := range []string{"stays", "again", "new"} {
		addresses[name] = w.addresses(f.machines[name])
	}

	w.restore(backup)
	f.connected("stays", "again", "new")
	f.getsOut("stays")
	late.shut("isolated")
	late.connected("isolated")
	late.open()
	late.getsOut("isolated")
	for name, had := range addresses {
		if now := w.addresses(f.machines[name]); fmt.Sprint(now) != fmt.Sprint(had) {
			t.Errorf("the VM %s had the addresses %v, and has %v", name, had, now)
		}
	}
	f.start("later")
	f.connected("stays", "again", "new", "later")

	late.gone(late.machines["isolated"])
	late.gone(late.ns)
	f.end()
}
