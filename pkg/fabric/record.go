// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/subject"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// writes is how often a write is tried again when somebody else was first.
const writes = 10

// errUndecodable: what an InterfaceRecord fences is unknown.
var errUndecodable = errors.New("the InterfaceRecord cannot be decoded")

// entry is an InterfaceRecord, decoded.
type entry struct {
	obj  *recordv1alpha1.InterfaceRecord
	st   *subject.SubjectState
	runs []recordv1alpha1.Run
}

func (e *entry) name() string { return e.obj.Name }

// decode reads what the record says of the epochs. If it cannot, the entry has only the runs.
func decode(o *recordv1alpha1.InterfaceRecord) (*entry, error) {
	e := &entry{obj: o, runs: slices.Clone(o.Spec.Runs)}
	if o.Spec.Subject == nil {
		return e, nil
	}
	st := &subject.SubjectState{}
	err := json.Unmarshal(o.Spec.Subject.Raw, st)
	if err == nil {
		_, err = subject.LoadRecord(o.Name, st)
	}
	if err != nil {
		return e, fmt.Errorf("%w: %s: %w", errUndecodable, o.Name, err)
	}
	e.st = st
	return e, nil
}

// read reads a record from the store. One that is not there is empty.
func (b *Backend) read(ctx context.Context, name string) (*entry, error) {
	o := &recordv1alpha1.InterfaceRecord{}
	switch err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, o); {
	case apierrors.IsNotFound(err):
		id, iface, _ := strings.Cut(name, ".")
		o = &recordv1alpha1.InterfaceRecord{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: recordv1alpha1.InterfaceRecordSpec{MachineID: id, Interface: iface}}
	case err != nil:
		return nil, err
	}
	return decode(o)
}

// change is the one way to write a record: fn changes what was read, the states of the runs
// follow from it (settle), and the write is on the version read. fn is called again if somebody
// else was first. Its error is returned as it is, and then nothing is written.
func (b *Backend) change(ctx context.Context, name string, fn func(*entry) error) (*entry, error) {
	return b.write(ctx, name, false, fn)
}

// write is change, and repairs a record that cannot be decoded if it may: fn gets the runs then,
// and has to know the epochs from elsewhere.
func (b *Backend) write(ctx context.Context, name string, repair bool, fn func(*entry) error) (*entry, error) {
	var lost error
	for range writes {
		cur, err := b.read(ctx, name)
		if err != nil && (!repair || !errors.Is(err, errUndecodable)) {
			return nil, err
		}
		next, _ := decode(cur.obj.DeepCopy()) // the same error, if any
		if err := fn(next); err != nil {
			return nil, err
		}
		next.settle()
		next.compact()
		if reflect.DeepEqual(cur.st, next.st) && slices.Equal(cur.runs, next.runs) {
			return cur, nil
		}
		raw, err := json.Marshal(next.st)
		if err != nil {
			return nil, err
		}
		next.obj.Spec.Subject, next.obj.Spec.Runs = &runtime.RawExtension{Raw: raw}, next.runs
		if err = b.leading(); err != nil {
			return nil, err
		}
		if next.obj.ResourceVersion == "" {
			err = b.cfg.Client.Create(ctx, next.obj)
		} else {
			err = b.cfg.Client.Update(ctx, next.obj)
		}
		if err == nil {
			return next, nil
		}
		if !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		lost = err
	}
	return nil, errors.Join(errors.New("the record kept changing"), lost)
}

// has reports whether run is a holder that is neither released nor fenced, by the name id.
func (e *entry) has(id string, run recordv1alpha1.Run) bool {
	if e.st == nil || id != run.Attachment || run.Epoch <= e.st.FencedUpTo {
		return false
	}
	h, ok := e.st.Holders[id]
	return ok && h.Epoch == run.Epoch
}

// settle makes the runs what the epochs say: the active holder is placed. Whoever was placed
// and is it no more has to be closed, also the source of a move that was promoted: its place is
// not forgotten before its host closed the port. A target whose port was never open just goes.
func (e *entry) settle() {
	if e.st == nil {
		return
	}
	e.runs = slices.DeleteFunc(e.runs, func(r recordv1alpha1.Run) bool {
		return r.State == recordv1alpha1.RunTarget && !e.has(e.st.TargetID, r) && !e.has(e.st.ActiveID, r)
	})
	for i, r := range e.runs {
		switch active := e.has(e.st.ActiveID, r); {
		case r.State == recordv1alpha1.RunTarget && active:
			e.runs[i].State = recordv1alpha1.RunPlaced
		case r.State == recordv1alpha1.RunPlaced && !active:
			e.runs[i].State = recordv1alpha1.RunClosing
		}
	}
}

// cutOff says whether a run that has to be closed is over for good, so that its host is dropped if
// it does not close the port: it was fenced, or it is a target that was over after a restore,
// while the runs before it go on.
func (e *entry) cutOff(r recordv1alpha1.Run) bool {
	return e.st != nil && (r.Epoch <= e.st.FencedUpTo || slices.Contains(e.st.ReleasedTargets, r.Epoch))
}

// over reports whether the epochs alone refuse whoever comes with this one.
func over(st *subject.SubjectState, epoch int64) bool {
	return st != nil && (epoch <= st.FencedUpTo || epoch < st.Active)
}

// released reports whether an attachment that left the record was released.
func released(st *subject.SubjectState, id string, epoch int64) bool {
	return st != nil && (slices.Contains(st.ReleasedIDs, id) || slices.Contains(st.ReleasedTargets, epoch))
}

// compact drops the marks of releases that the epochs refuse by themselves, so a record stays
// short however often its VM moves.
func (e *entry) compact() {
	if e.st == nil {
		return
	}
	e.st.ReleasedTargets = slices.DeleteFunc(e.st.ReleasedTargets, func(epoch int64) bool { return over(e.st, epoch) })
	e.st.ReleasedIDs = slices.DeleteFunc(e.st.ReleasedIDs, func(id string) bool {
		d := e.st.Delegation
		if d == nil || d.BaseAttachmentID == "" {
			return false
		}
		suffix, ok := strings.CutPrefix(id, d.BaseAttachmentID+".")
		if !ok {
			return false
		}
		epoch, err := strconv.ParseInt(suffix, 10, 64)
		return err == nil && over(e.st, epoch)
	})
	if len(e.st.ReleasedTargets) == 0 {
		e.st.ReleasedTargets = nil
	}
	if len(e.st.ReleasedIDs) == 0 {
		e.st.ReleasedIDs = nil
	}
}

// run returns the run of an attachment.
func (e *entry) run(attachment string) (recordv1alpha1.Run, bool) {
	i := slices.IndexFunc(e.runs, func(r recordv1alpha1.Run) bool { return r.Attachment == attachment })
	if i < 0 {
		return recordv1alpha1.Run{}, false
	}
	return e.runs[i], true
}

// uses says whether a run other than those that are done has the network interface nic, and
// where it is placed.
func (e *entry) uses(nic types.UID, done ...string) (used bool, place *dataplanev1alpha1.Place) {
	for _, r := range e.runs {
		if r.NetworkInterface != nic || slices.Contains(done, r.Attachment) {
			continue
		}
		used = true
		if r.State == recordv1alpha1.RunPlaced {
			place = &dataplanev1alpha1.Place{Host: r.Host, Attachment: r.Attachment}
		}
	}
	return used, place
}

// holdsNothing reports whether the record of a gone Machine can go: no run may be on the
// network, and every delegation ended.
func (e *entry) holdsNothing() bool {
	return len(e.runs) == 0 && len(e.delegations()) == 0
}

// delegations are those that did not end.
func (e *entry) delegations() []subject.DelegationState {
	var ds []subject.DelegationState
	if e.st != nil {
		for _, d := range []*subject.DelegationState{e.st.Delegation, e.st.Prepared} {
			if d != nil && !d.Ended {
				ds = append(ds, *d)
			}
		}
	}
	return ds
}

// Collect deletes the records of Machines that are gone and hold nothing. A record that changed
// meanwhile stays, and so does one of which a call waits for central's word: that may be from
// before the Machine went.
func (b *Backend) Collect(ctx context.Context) error {
	if b.cfg.Machines == nil || b.leading() != nil {
		return nil
	}
	all := &recordv1alpha1.InterfaceRecordList{}
	if err := b.cfg.Client.List(ctx, all); err != nil {
		return err
	}
	var idle []*recordv1alpha1.InterfaceRecord
	for i := range all.Items {
		if e, err := decode(&all.Items[i]); err == nil && e.holdsNothing() {
			idle = append(idle, &all.Items[i])
		}
	}
	if len(idle) == 0 {
		return nil
	}
	machines, err := b.cfg.Machines(ctx)
	if err != nil {
		return fmt.Errorf("asking central which Machines there are: %w", err)
	}
	var errs []error
	for _, o := range idle {
		if machines[o.Spec.MachineID] || b.leading() != nil {
			continue
		}
		b.mu.Lock()
		if b.asking[o.Name] == 0 {
			errs = append(errs, b.remove(ctx, o))
		}
		b.mu.Unlock()
	}
	return errors.Join(errs...)
}

// remove deletes o as it was read. That it changed meanwhile, or is gone, is no error.
func (b *Backend) remove(ctx context.Context, o client.Object) error {
	uid, version := o.GetUID(), o.GetResourceVersion()
	err := b.cfg.Client.Delete(ctx, o, client.Preconditions{UID: &uid, ResourceVersion: &version})
	if apierrors.IsConflict(err) {
		return nil
	}
	return client.IgnoreNotFound(err)
}
