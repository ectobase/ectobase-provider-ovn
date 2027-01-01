// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
)

const (
	// tablesWait is how long nobody gets ports after the state is served again, at most, if a forwarder does not come back. A host with contact has closed what
	// the backup does not give it long before.
	tablesWait = 30 * time.Second
	// forwarderLeaves is how long the hosts still know a forwarder that was deleted. It takes its routes back at once, and passes packets on
	// for 10 s more.
	forwarderLeaves = 15 * time.Second
)

// oldTable is for an alert: nobody waits for such a forwarder any more, and it may send to the wrong host.
var oldTable = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "ectobase_ovn_forwarder_old_table", Help: "1 while a forwarder goes by a table from before the last restore."}, []string{"forwarder"})

func init() { metrics.Registry.MustRegister(oldTable) }

// tables says whether each forwarder that the store knows has a table of this life of it. After a restore, a table from before may send
// to a host what is for a VM on another one by now, and let out what that host still has. So nobody gets ports until all of them
// have the new one, for tablesWait at most. No host is asked: with the new table, a forwarder has no way for one that is not done yet.
//
// Nothing is remembered: each new leader looks once, and if there was no restore, they all have it. A forwarder that says nothing of its
// table has none yet.
type tables struct {
	log *slog.Logger

	mu   sync.Mutex
	life string
	old  sets.Set[string]
	done chan struct{} // closed once nobody has to wait any more
	over bool
}

// load reads them, before anybody asks.
func (t *tables) load(ctx context.Context, live client.Reader) error {
	h, fs := &recordv1alpha1.History{}, &ovnv1alpha1.ForwarderList{}
	if err := live.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h); err != nil {
		return err
	}
	if err := live.List(ctx, fs); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.life, t.old, t.done = h.Spec.ID, sets.New[string](), make(chan struct{})
	for _, f := range fs.Items {
		t.set(f.Name, f.Status.Applied)
	}
	t.look() // once all are in
	return nil
}

// note is what a forwarder says of its table. Nil: it has none, or is gone.
func (t *tables) note(forwarder string, has *ovnv1alpha1.ForwarderTable) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.set(forwarder, has)
	t.look()
}

func (t *tables) set(forwarder string, has *ovnv1alpha1.ForwarderTable) {
	if has != nil && has.History != t.life {
		t.old.Insert(forwarder)
		oldTable.WithLabelValues(forwarder).Set(1)
		return
	}
	t.old.Delete(forwarder)
	if has == nil {
		oldTable.DeleteLabelValues(forwarder)
	} else {
		oldTable.WithLabelValues(forwarder).Set(0)
	}
}

func (t *tables) look() {
	if len(t.old) == 0 && !t.over {
		t.over = true
		close(t.done)
	}
}

// wait says whether nobody may get ports yet.
func (t *tables) wait() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.over
}

// end returns once that is over.
func (t *tables) end(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-t.done:
		return
	case <-time.After(tablesWait):
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.over {
		t.log.Warn("ports are given out, although forwarders have a table from before the restore: stop them, or delete their Forwarder", "forwarders", sets.List(t.old))
		t.over = true
		close(t.done)
	}
}

// reconcileForwarder tells the hosts of a forwarder, by its TunnelHost or by that of the host that it is on, and takes that back.
func (n *network) reconcileForwarder(ctx context.Context, name string) (time.Duration, error) {
	f, there, err := get(ctx, n.c, "", name, &ovnv1alpha1.Forwarder{})
	if err != nil {
		return 0, err
	}
	n.tables.note(name, f.Status.Applied)
	has := &dataplanev1alpha1.TunnelHostList{}
	if err := n.c.List(ctx, has, client.MatchingFields{isA: name}); err != nil { // each change of one is an event
		return 0, err
	}
	is := has.Items
	if !there {
		if len(is) == 0 {
			n.leaving.Delete(name)
			return 0, nil
		}
		since, _ := n.leaving.LoadOrStore(name, time.Now())
		if left := time.Until(since.(time.Time).Add(forwarderLeaves)); left > 0 {
			return left, nil
		}
		for _, th := range is {
			if err := n.backend.EndForwarder(ctx, th.Name, name, n.leads); err != nil {
				return 0, err
			}
		}
		n.leaving.Delete(name)
		return 0, nil
	}
	n.leaving.Delete(name)
	at := f.Spec.Host
	if at == "" {
		at = name
	}
	number := int32(0)
	for _, th := range is {
		if th.Name == at {
			number = th.Spec.ForwarderNumber // also of one that was deleted and made anew
		} else if err := n.backend.EndForwarder(ctx, th.Name, name, n.leads); err != nil { // it was made anew somewhere else
			return 0, err
		}
	}
	if number == 0 {
		if number, err = n.number(ctx, record.ScopePorts, f.UID, objectKey(kindForwarder, client.ObjectKeyFromObject(f)), "", claims.PortNumbers); err != nil {
			return 0, err
		}
	}
	_, err = n.backend.SetForwarder(ctx, at, name, f.Spec.Address, number, n.mtu, n.leads) // a host without a TunnelHost gets one, and that is an event
	return 0, err
}

// hostNumber is that of a host in the switch public (fabric.Config.Number).
func (n *network) hostNumber(ctx context.Context, hs *dataplanev1alpha1.HostState) (int32, error) {
	return n.number(ctx, record.ScopePorts, hs.UID, objectKey(kindHost, client.ObjectKeyFromObject(hs)), "", claims.PortNumbers)
}

// numberUsed says whether a machine has a number of the switch public, or gets it.
func (n *network) numberUsed(ctx context.Context, c *recordv1alpha1.Claim, kind, name string) (bool, error) {
	owner := types.UID(c.Spec.Owner)
	number, err := strconv.ParseInt(c.Spec.Value, 10, 32)
	if err != nil {
		return true, fmt.Errorf("claim %s: %w", c.Name, err)
	}
	if kind == kindHost {
		if hs, there, err := get(ctx, n.live, "", name, &dataplanev1alpha1.HostState{}); err != nil || there && hs.UID == owner {
			return true, err
		}
	} else if f, there, err := get(ctx, n.live, "", name, &ovnv1alpha1.Forwarder{}); err != nil || there && f.UID == owner {
		return true, err
	}
	all := &dataplanev1alpha1.TunnelHostList{}
	if err := n.live.List(ctx, all); err != nil {
		return true, err
	}
	return slices.ContainsFunc(all.Items, func(th dataplanev1alpha1.TunnelHost) bool {
		return th.Spec.Number == int32(number) || th.Spec.ForwarderNumber == int32(number)
	}), nil
}
