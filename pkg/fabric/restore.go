// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// Found is what central and the cells say of a Machine's interface after a restore.
type Found struct {
	MachineID, Interface string
	// Delegation and Prepared are what central gave to a cell, ended or not.
	Delegation, Prepared *subject.DelegationState
	// FencedUpTo is the highest epoch that is known to be over.
	FencedUpTo int64
	// Runs are the attachments that may be on the network, or were since the backup.
	Runs []FoundRun
}

// FoundRun is an attachment as its cell knows it.
type FoundRun struct {
	Attachment string
	Epoch      int64
	// Host is the name of the TunnelHost.
	Host string
	// Network is what the attachment's context has.
	Network ovncontext.Context
	// State is Placed for the active one, Target, or Closing for one that is over.
	State recordv1alpha1.RunState
}

// errNotYet: a Reopen has to be tried again.
var errNotYet = errors.New("ports of runs that are over are not all closed or cut off yet")

// Reopen makes the records what was found, and then serves (Reopen in the model). The History
// has another name by then, and is not served. A backup is behind: a run that it has may be
// over, and one that runs may be missing. So all that was not found is over, and nothing is
// served before each of those is closed or cut off again: a drop that came after the backup is
// lost as well. It can be repeated at any time, and has to be until it returns nil.
func (b *Backend) Reopen(ctx context.Context, found []Found) error {
	if err := b.leading(); err != nil {
		return err
	}
	h, err := b.history(ctx)
	switch {
	case err != nil:
		return err
	case h == nil:
		return errors.New("there is no History")
	case h.Spec.Served:
		return nil
	}
	all := &recordv1alpha1.InterfaceRecordList{}
	if err := b.cfg.Live.List(ctx, all); err != nil {
		return err
	}
	byName, names := map[string]Found{}, sets.New[string]()
	for _, o := range all.Items {
		names.Insert(o.Name)
	}
	for _, f := range found {
		name := dataplane.HolderName(f.MachineID, f.Interface)
		byName[name] = f
		names.Insert(name)
	}
	var entries []*entry
	for _, name := range sets.List(names) {
		e, err := b.change(ctx, name, func(e *entry) error { return e.restore(byName[name]) })
		if err != nil {
			return fmt.Errorf("interface %s: %w", name, err)
		}
		entries = append(entries, e)
	}
	left := 0
	for _, e := range entries {
		for _, r := range e.runs {
			if r.State != recordv1alpha1.RunClosing {
				continue
			}
			away, err := b.away(ctx, r)
			if err != nil {
				return err
			}
			if !away {
				left++
			}
		}
	}
	if left > 0 {
		return fmt.Errorf("%w: %d", errNotYet, left)
	}
	for _, e := range entries {
		for _, r := range byName[e.name()].Runs {
			if r.State == recordv1alpha1.RunClosing {
				continue
			}
			// In use: a cell asked for the end of one of two VMs, and did not say so. Nothing is
			// served then, as to choose would cut off a VM that runs.
			if err := b.take(ctx, e.name(), r.Network.Interface.UID, &r.Network); err != nil {
				return fmt.Errorf("network interface %s of %s: %w", r.Network.Interface.UID, e.name(), err)
			}
			if err := b.tend(ctx, e.name(), r.Network.Interface.UID, &r.Network); err != nil {
				return err
			}
		}
	}
	// No Endpoint may name a run that is over once it is served: when that run left the record,
	// nobody would know any more that its port has to stay closed.
	for _, e := range entries {
		if err := b.ReconcileInterface(ctx, e.name()); err != nil {
			return err
		}
	}
	h.Spec.Served = true
	return b.cfg.Client.Update(ctx, h)
}

// restore makes the record what was found. Nothing found: all of it is over.
func (e *entry) restore(f Found) error {
	was := e.st
	st := &subject.SubjectState{Version: subject.SubjectStateVersion, Delegation: f.Delegation, Prepared: f.Prepared, FencedUpTo: f.FencedUpTo, Holders: map[string]subject.HolderState{}}
	if was != nil {
		st.FencedUpTo = max(st.FencedUpTo, was.FencedUpTo)
		st.LiftedUpTo = was.LiftedUpTo
		if st.Delegation == nil && was.Delegation != nil {
			d := *was.Delegation
			d.Ended = true
			st.Delegation = &d
			st.FencedUpTo = max(st.FencedUpTo, d.UpToEpoch)
		}
	}
	live := func(id string) bool {
		return slices.ContainsFunc(f.Runs, func(r FoundRun) bool { return r.Attachment == id && r.State != recordv1alpha1.RunClosing })
	}
	runs := slices.DeleteFunc(e.runs, func(r recordv1alpha1.Run) bool { return r.State == recordv1alpha1.RunTarget && !live(r.Attachment) })
	for i := range runs {
		if !live(runs[i].Attachment) {
			runs[i].State = recordv1alpha1.RunClosing
			st.FencedUpTo = max(st.FencedUpTo, runs[i].Epoch)
		}
	}
	for _, r := range f.Runs {
		switch r.State {
		case recordv1alpha1.RunPlaced:
			// Who comes back may ask for it as active one, or as the target that it was.
			st.Active, st.ActiveID = r.Epoch, r.Attachment
			st.Holders[r.Attachment] = subject.HolderState{Epoch: r.Epoch, Mode: subject.Active, Promoted: true}
		case recordv1alpha1.RunTarget:
			st.Target, st.TargetID = r.Epoch, r.Attachment
			st.Holders[r.Attachment] = subject.HolderState{Epoch: r.Epoch, Mode: subject.MigrationTarget}
		case recordv1alpha1.RunClosing:
			st.FencedUpTo = max(st.FencedUpTo, r.Epoch)
		}
		if !slices.ContainsFunc(runs, func(o recordv1alpha1.Run) bool { return o.Attachment == r.Attachment }) {
			runs = append(runs, recordv1alpha1.Run{Attachment: r.Attachment, Epoch: r.Epoch, Host: r.Host, NetworkInterface: r.Network.Interface.UID, State: r.State})
		}
	}
	if _, err := subject.LoadRecord(e.name(), st); err != nil {
		return err
	}
	for _, r := range f.Runs {
		if r.State != recordv1alpha1.RunClosing && r.Epoch <= st.FencedUpTo {
			return fmt.Errorf("attachment %s runs at epoch %d, and everything up to %d is over", r.Attachment, r.Epoch, st.FencedUpTo)
		}
	}
	e.st, e.runs = st, runs
	return nil
}
