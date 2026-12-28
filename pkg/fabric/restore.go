// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation/field"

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
	// FencedUpTo is the highest epoch that a Fence was asked for.
	FencedUpTo int64
	// Runs are the attachments whose Commit was answered: those that are there, and those that
	// are over since the backup, as far as anybody still knows them.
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
	// State is Target for the target of a live move, and Placed for one that is to be the active
	// one: from when the cell wrote that down, and not from when its Promote was answered.
	State recordv1alpha1.RunState
	// Over: the cell asked for its end, or wrote down that it will. Not that this was answered.
	Over bool
}

// Held is an attachment that does not get what its cell says that it has. All others are
// served.
type Held struct {
	// Interface is the name of the InterfaceRecord, and Attachment may be empty if it is about
	// all of it.
	Interface, Attachment string
	Reason                string
}

// errNotYet: a Reopen has to be tried again.
var errNotYet = errors.New("ports of runs that are over are not all closed or cut off yet")

// Reopen makes the records what was found, and then serves (Reopen in the model). The History
// has another name by then, and is not served. A backup is behind: a run that it has may be
// over, and one that runs may be missing. So all that was not found is over, and nothing is
// served before each of those is closed or cut off again: a drop that came after the backup is
// lost as well. It can be repeated at any time, and has to be until its error is nil.
//
// An error is only what goes away by itself: a host that did not close its ports yet, which ends
// with its drop, or a store that does not answer. What is wrong with one interface is in the
// answer, and holds nobody else.
func (b *Backend) Reopen(ctx context.Context, found []Found) ([]Held, error) {
	if err := b.leading(); err != nil {
		return nil, err
	}
	h, err := b.history(ctx)
	switch {
	case err != nil:
		return nil, err
	case h == nil:
		return nil, errors.New("there is no History")
	case h.Spec.Served:
		return nil, nil
	}
	all := &recordv1alpha1.InterfaceRecordList{}
	if err := b.cfg.Live.List(ctx, all); err != nil {
		return nil, err
	}
	var held []Held
	hold := func(name, attachment, reason string) {
		held = append(held, Held{Interface: name, Attachment: attachment, Reason: reason})
		b.cfg.Log.Error("after a restore an interface is not what its cell says", "interface", name, "attachment", attachment, "reason", reason)
	}
	byName, names, claims := map[string]Found{}, sets.New[string](), map[types.UID]sets.Set[string]{}
	old := map[string]*entry{}
	for i := range all.Items {
		name := all.Items[i].Name
		names.Insert(name)
		old[name], _ = decode(&all.Items[i]) // the runs are enough of one that cannot be decoded
	}
	for _, f := range found {
		name := dataplane.HolderName(f.MachineID, f.Interface)
		if f.MachineID == "" || f.Interface == "" {
			hold(name, "", "it has no name")
			continue
		}
		byName[name] = f
		names.Insert(name)
		for _, r := range f.Runs {
			if nic := r.Network.Interface.UID; !r.Over && r.State == recordv1alpha1.RunPlaced {
				claims[nic] = claims[nic].Union(sets.New(name))
			}
		}
	}
	twice, err := claimedTwice(sets.List(names), old, byName)
	if err != nil {
		return nil, err
	}
	var entries []*entry
	for _, name := range sets.List(names) {
		var wrong error
		e, err := b.write(ctx, name, true, func(e *entry) (err error) {
			wrong, err = e.restore(byName[name], twice)
			return err
		})
		if apierrors.IsInvalid(err) && old[name] == nil {
			hold(name, "", err.Error()) // nothing of it is on record, and its Commits are refused too
			continue
		}
		if err != nil {
			return held, fmt.Errorf("interface %s: %w", name, err)
		}
		if wrong != nil {
			hold(name, "", wrong.Error())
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
				return held, err
			}
			if !away {
				left++
			}
		}
	}
	for _, e := range entries {
		for _, r := range byName[e.name()].Runs {
			if r.Over {
				continue
			}
			nic := r.Network.Interface.UID
			o, known := e.run(r.Attachment)
			if !known {
				hold(e.name(), r.Attachment, fmt.Sprintf("it cannot be on record: %v", r.check()))
				continue
			}
			if o.State == recordv1alpha1.RunClosing {
				reason := fmt.Sprintf("it is over: a later one was the active one, or it was fenced (up to epoch %d)", e.st.FencedUpTo)
				if all := claims[nic].Clone().Delete(e.name()); len(all) > 0 {
					reason = fmt.Sprintf("network interface %s is also said to be that of %s, and both cannot be: it lost it", nic, sets.List(all))
				}
				hold(e.name(), r.Attachment, reason)
				continue
			}
			if left > 0 {
				continue
			}
			err := b.take(ctx, e.name(), nic, &r.Network)
			if err == nil {
				err = b.tend(ctx, e.name(), nic, &r.Network)
			}
			if errors.Is(err, errInUse) || apierrors.IsInvalid(err) {
				hold(e.name(), r.Attachment, err.Error()) // the next Commit tries it again
			} else if err != nil {
				return held, err
			}
		}
	}
	if left > 0 {
		return held, fmt.Errorf("%w: %d", errNotYet, left)
	}
	// No Endpoint may name a run that is over once it is served: when that run left the record,
	// nobody would know any more that its port has to stay closed.
	for _, e := range entries {
		if err := b.ReconcileInterface(ctx, e.name()); err != nil {
			return held, err
		}
	}
	h.Spec.Served = true
	return held, b.cfg.Client.Update(ctx, h)
}

// claimedTwice are the attachments of two VMs that both have one network interface, by what was
// found. That cannot be, so one of the cells is wrong. To choose could cut off the VM that is
// right, and leave the wrong one: both lose it (Contested in the model), and the next run of
// either gets it, once both are away.
func claimedTwice(names []string, old map[string]*entry, found map[string]Found) (sets.Set[string], error) {
	first, twice := map[types.UID]string{}, sets.New[string]()
	for _, name := range names {
		e := old[name]
		if e == nil {
			e = &entry{obj: &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: name}}}
		}
		if _, err := e.restore(found[name], nil); err != nil {
			return nil, err
		}
		for _, r := range e.runs {
			if r.State != recordv1alpha1.RunPlaced {
				continue
			}
			if o, taken := first[r.NetworkInterface]; taken {
				twice.Insert(r.Attachment, o)
			} else {
				first[r.NetworkInterface] = r.Attachment
			}
		}
	}
	return twice, nil
}

func add[T cmp.Ordered](s []T, v T) []T {
	if slices.Contains(s, v) {
		return s
	}
	s = append(s, v)
	slices.Sort(s)
	return s
}

// check checks what a record has of a run.
func (r FoundRun) check() error {
	if errs := dataplane.ValidateHostName(r.Host, field.NewPath("host")); len(errs) > 0 {
		return errs.ToAggregate()
	}
	if r.Attachment == "" || r.Epoch < 1 {
		return fmt.Errorf("attachment %q at epoch %d", r.Attachment, r.Epoch)
	}
	_, err := r.Network.Encode()
	return err
}

// restore makes the record what was found. Nothing found: all of it is over. What the record
// says goes first: a run that it has as Closing is over, and one that it has as Placed had its
// port open. Those in twice are over too. It returns what of f could not be.
func (e *entry) restore(f Found, twice sets.Set[string]) (wrong, err error) {
	was, runs, live, opened := e.st, slices.Clone(e.runs), sets.New[string](), sets.New[string]()
	for _, r := range runs {
		// Closing with the mark of a target is from a Reopen before this one (below).
		if r.State == recordv1alpha1.RunPlaced || r.State == recordv1alpha1.RunClosing && (was == nil || !slices.Contains(was.ReleasedTargets, r.Epoch)) {
			opened.Insert(r.Attachment)
		}
	}
	st := &subject.SubjectState{Version: subject.SubjectStateVersion, Delegation: f.Delegation, Prepared: f.Prepared, FencedUpTo: f.FencedUpTo, Holders: map[string]subject.HolderState{}}
	if was != nil {
		st.FencedUpTo, st.LiftedUpTo = max(st.FencedUpTo, was.FencedUpTo), was.LiftedUpTo
		st.ReleasedIDs, st.ReleasedTargets = slices.Clone(was.ReleasedIDs), slices.Clone(was.ReleasedTargets)
		if st.Delegation == nil && was.Delegation != nil {
			d := *was.Delegation
			d.Ended = true
			st.Delegation = &d
		}
	}
	if d := st.Delegation; d != nil && d.Ended {
		st.FencedUpTo = max(st.FencedUpTo, d.UpToEpoch)
	}
	for _, r := range f.Runs {
		i := slices.IndexFunc(runs, func(o recordv1alpha1.Run) bool { return o.Attachment == r.Attachment })
		switch {
		case i < 0 && r.check() != nil:
			continue
		case i < 0:
			i = len(runs)
			runs = append(runs, recordv1alpha1.Run{Attachment: r.Attachment, Epoch: r.Epoch, Host: r.Host, NetworkInterface: r.Network.Interface.UID, State: r.State})
		case runs[i].State == recordv1alpha1.RunTarget:
			runs[i].State = r.State
		}
		if r.State == recordv1alpha1.RunPlaced {
			opened.Insert(r.Attachment)
		}
		if !r.Over && runs[i].State != recordv1alpha1.RunClosing && !twice.Has(r.Attachment) && !released(was, r.Attachment, r.Epoch) {
			live.Insert(r.Attachment)
		}
	}
	// A run that was to be the active one is over for good, and so is each before it, whatever the
	// cell of that says: it may not have heard of the move yet.
	for _, r := range runs {
		if opened.Has(r.Attachment) && !live.Has(r.Attachment) {
			st.FencedUpTo = max(st.FencedUpTo, r.Epoch)
		}
	}
	last := func(state recordv1alpha1.RunState) (l recordv1alpha1.Run) {
		for _, r := range runs {
			if r.State == state && live.Has(r.Attachment) && r.Epoch > max(st.FencedUpTo, l.Epoch) {
				l = r
			}
		}
		return l
	}
	if r := last(recordv1alpha1.RunPlaced); r.Epoch > 0 {
		// Who comes back may ask for it as active one, or as the target that it was.
		st.Active, st.ActiveID = r.Epoch, r.Attachment
		st.Holders[r.Attachment] = subject.HolderState{Epoch: r.Epoch, Mode: subject.Active, Promoted: true}
	}
	if r := last(recordv1alpha1.RunTarget); r.Epoch > st.Active {
		st.Target, st.TargetID = r.Epoch, r.Attachment
		st.Holders[r.Attachment] = subject.HolderState{Epoch: r.Epoch, Mode: subject.MigrationTarget}
	}
	for i, r := range runs {
		if r.Attachment == st.ActiveID || r.Attachment == st.TargetID {
			continue
		}
		runs[i].State = recordv1alpha1.RunClosing
		if r.Epoch < st.Active {
			st.FencedUpTo = max(st.FencedUpTo, r.Epoch)
		} else if r.Epoch > st.FencedUpTo {
			// A target of which nobody knows that it was to be the active one. The runs before it
			// go on, so only this one is over (cutOff). Its port was most likely never open.
			st.ReleasedIDs, st.ReleasedTargets = add(st.ReleasedIDs, r.Attachment), add(st.ReleasedTargets, r.Epoch)
		}
	}
	if _, wrong = subject.LoadRecord(e.name(), st); wrong != nil {
		// Only what central says of the delegation is left to be wrong. The VM keeps its place, with
		// the delegation of the backup. If there is none, only central can end it.
		if st.Delegation, st.Prepared = nil, nil; was != nil {
			st.Delegation, st.Prepared = was.Delegation, was.Prepared
		}
		if _, err = subject.LoadRecord(e.name(), st); err != nil {
			st.Delegation, st.Prepared = nil, nil
			_, err = subject.LoadRecord(e.name(), st)
		}
	}
	e.st, e.runs = st, runs
	return wrong, err
}
