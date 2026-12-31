// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkruntime/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// recordName is the name of a subject's InterfaceRecord.
func recordName(s *corev1alpha1.NetworkSubject) (string, error) {
	if s.GetMachineId() == "" || s.GetInterface() == "" {
		return "", status.Error(codes.InvalidArgument, "the subject needs a machine_id and an interface")
	}
	return dataplane.HolderName(s.GetMachineId(), s.GetInterface()), nil
}

// caller is whose call it is: a cell's, by its UID, or central's ("").
type caller struct{ cell string }

func callerOf(ref *corev1alpha1.DelegationRef) caller { return caller{cell: ref.GetCellUid()} }

// unavailable is the answer to a call that has to be made again. Why may name what is another
// cell's, so a cell gets what alone, and the log the rest.
func (b *Backend) unavailable(c caller, what string, err error) error {
	if c.cell == "" {
		return status.Errorf(codes.Unavailable, "%s: %v", what, err)
	}
	b.cfg.Log.Info("a cell's call is to be made again", "cell", c.cell, "what", what, "why", err)
	return status.Error(codes.Unavailable, what)
}

// answer makes err an answer: it stays if it is one.
func (b *Backend) answer(c caller, what string, err error) error {
	if _, ok := status.FromError(err); ok {
		return err
	}
	if errors.Is(err, errInUse) {
		what = errInUse.Error()
	}
	return b.unavailable(c, what, err)
}

// errAskCentral is judge's answer where central has to be asked first.
var errAskCentral = errors.New("central was not asked whether the Machine exists")

// judge changes a record by the rules of eri/subject: fn puts the request to it first.
//
// The record of a Machine that is gone is deleted (Collect), and a late call would find one
// that nobody ever held. So where the record alone would let a new delegation in, or tell a
// cell NOT_DELEGATED, central is asked first whether the Machine exists. Then the call is
// judged again, as the record may have changed. If the Machine is gone, those two answers are
// DELEGATION_ENDED, and nothing is stored.
func (b *Backend) judge(ctx context.Context, c caller, name string, fn func(*subject.Record, *entry) error) (*entry, error) {
	if err := b.leading(); err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	asked, exists := b.cfg.Machines == nil, true
	once := func() (*entry, error) {
		return b.change(ctx, name, func(e *entry) error {
			had := e.delegations()
			rec, err := subject.LoadRecord(name, e.st)
			if err != nil {
				return err
			}
			if err = fn(rec, e); err == nil {
				e.st = rec.State()
			}
			gives := err == nil && slices.ContainsFunc(e.delegations(), func(d subject.DelegationState) bool {
				return !slices.ContainsFunc(had, func(h subject.DelegationState) bool {
					return h.AssignmentUID == d.AssignmentUID && h.BaseEpoch == d.BaseEpoch
				})
			})
			if gives || c.cell != "" && eristatus.Reason(err) == eristatus.ReasonNotDelegated {
				if !asked {
					return errAskCentral
				}
				if !exists {
					return eristatus.DelegationEnded("the Machine of interface %s is gone, and every delegation of it ended", name)
				}
			}
			return err
		})
	}
	e, err := once()
	if errors.Is(err, errAskCentral) {
		b.mu.Lock()
		b.asking[name]++
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.asking[name]--; b.asking[name] == 0 {
				delete(b.asking, name)
			}
		}()
		machines, err := b.cfg.Machines(ctx)
		if err != nil {
			return nil, b.unavailable(c, "asking central whether the Machine exists", err)
		}
		id, _, _ := strings.Cut(name, ".")
		asked, exists = true, machines[id]
		e, err = once()
		return e, b.wrap(c, name, err)
	}
	return e, b.wrap(c, name, err)
}

func (b *Backend) wrap(c caller, name string, err error) error {
	if err == nil {
		return nil
	}
	return b.answer(c, "storing interface "+name, err)
}

// Delegate gives a cell a range of the interface's epochs.
func (b *Backend) Delegate(ctx context.Context, req *networkruntimev1alpha1.DelegateRequest) (*networkruntimev1alpha1.DelegateResponse, error) {
	name, err := recordName(req.GetSubject())
	if err != nil {
		return nil, err
	}
	if err := subject.ValidateDelegation(req.GetDelegation(), math.MaxInt64); err != nil {
		return nil, err
	}
	if _, err := b.judge(ctx, caller{}, name, func(rec *subject.Record, _ *entry) error { return rec.Delegate(req.GetDelegation()) }); err != nil {
		return nil, err
	}
	return &networkruntimev1alpha1.DelegateResponse{}, nil
}

// runOf is what req commits. Its binding is empty: the call itself says which host it is.
func (b *Backend) runOf(req *networkruntimev1alpha1.CommitRequest) (recordv1alpha1.Run, ovncontext.Context, error) {
	network, err := ovncontext.Decode(req.GetContext())
	if err != nil {
		return recordv1alpha1.Run{}, network, status.Error(codes.InvalidArgument, err.Error())
	}
	h := req.GetHost()
	if h.GetName() == "" || h.GetUid() == "" {
		return recordv1alpha1.Run{}, network, status.Error(codes.InvalidArgument, "Commit names its host: a name and a UID")
	}
	if len(req.GetBinding()) > 0 {
		return recordv1alpha1.Run{}, network, status.Error(codes.InvalidArgument, "the binding of this provider is empty")
	}
	run := recordv1alpha1.Run{Attachment: req.GetAttachmentId(), Epoch: req.GetEpoch(), NetworkInterface: network.Interface.UID, State: recordv1alpha1.RunPlaced}
	if req.GetMode() == corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET {
		run.State = recordv1alpha1.RunTarget
	}
	var known bool
	if run.Host, known = b.hostName(req.GetDelegation().GetCellUid(), h.GetName()); !known {
		return recordv1alpha1.Run{}, network, status.Error(codes.Unavailable, "the provider does not know this cell yet")
	}
	return run, network, nil
}

// Commit puts a run on the network (Place in the model), or notes the target of a move
// (Target), whose port stays closed until its Promote.
//
// After a restore the Commits that core repeats bring the runs back, before the hosts get anything:
// so a port that is open and stays so is in the first state that its host gets. There is nothing to
// check of that host: it takes part once it applied that state.
func (b *Backend) Commit(ctx context.Context, req *networkruntimev1alpha1.CommitRequest) (*networkruntimev1alpha1.CommitResponse, error) {
	name, err := recordName(req.GetSubject())
	if err != nil {
		return nil, err
	}
	if req.GetAttachmentId() == "" {
		return nil, status.Error(codes.InvalidArgument, "Commit needs an attachment_id")
	}
	served, err := b.served(ctx)
	if err != nil {
		return nil, err
	}
	want, network, invalid := b.runOf(req)
	c := callerOf(req.GetDelegation())
	_, err = b.judge(ctx, c, name, func(rec *subject.Record, e *entry) error {
		// Whose call it is goes before what is wrong with it.
		if err := rec.CheckDelegation(req); err != nil {
			return err
		}
		if invalid != nil {
			return invalid
		}
		if err := rec.Acquire(req); err != nil {
			return err
		}
		if r, known := e.run(want.Attachment); known {
			if r.Host != want.Host || r.Epoch != want.Epoch || r.NetworkInterface != want.NetworkInterface {
				return eristatus.Conflict("attachment %s is already committed at another epoch or host, or with another network interface", want.Attachment)
			}
			return nil
		}
		if served {
			if err := b.checkHost(ctx, req, want.Host); err != nil {
				return err
			}
		}
		if want.State == recordv1alpha1.RunPlaced {
			if err := b.alone(ctx, e, want.Epoch); err != nil {
				return err
			}
		}
		// The interface first, so that nothing is on record for a VM that does not get it.
		if err := b.take(ctx, name, want.NetworkInterface, &network); err != nil {
			return err
		}
		e.runs = append(e.runs, want)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := b.tend(ctx, name, want.NetworkInterface, &network); err != nil {
		return nil, b.answer(c, "putting the interface in its place", err)
	}
	return &networkruntimev1alpha1.CommitResponse{}, nil
}

// checkHost checks that the host of a new run was assessed for that cell, takes part, and is not
// behind. The host sees the Endpoint of the run only after all that changed in that VPC before.
// But the number of a VPC that is gone may be that of another one by now, and a host that has
// both would mix them.
func (b *Backend) checkHost(ctx context.Context, req *networkruntimev1alpha1.CommitRequest, name string) error {
	h := req.GetHost()
	b.mu.Lock()
	uid, ok := b.assessed[req.GetDelegation().GetCellUid()][h.GetName()]
	b.mu.Unlock()
	if !ok {
		return status.Errorf(codes.Unavailable, "host %s was not assessed yet", h.GetName())
	}
	if uid != h.GetUid() {
		return eristatus.New(codes.FailedPrecondition, eristatus.ReasonStaleHostIncarnation, "host %s is incarnation %s now, not %s", h.GetName(), uid, h.GetUid())
	}
	th := &dataplanev1alpha1.TunnelHost{}
	if err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, th); client.IgnoreNotFound(err) != nil {
		return err
	} else if apierrors.IsNotFound(err) || len(th.Spec.DroppedFor) > 0 {
		return status.Errorf(codes.Unavailable, "host %s does not take part in the network, or not yet again", h.GetName())
	}
	hs := &dataplanev1alpha1.HostState{}
	if err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, hs); client.IgnoreNotFound(err) != nil {
		return err
	} else if apierrors.IsNotFound(err) || behind(hs) {
		return status.Errorf(codes.Unavailable, "host %s has not yet applied what changed while it was away", h.GetName())
	}
	return nil
}

// alone refuses to open a port while one of an earlier run may be open: a Withdraw that was not
// answered yet.
func (b *Backend) alone(ctx context.Context, e *entry, epoch int64) error {
	for _, r := range e.runs {
		if r.Epoch >= epoch || r.State != recordv1alpha1.RunClosing {
			continue
		}
		away, err := b.away(ctx, r)
		if err != nil {
			return err
		}
		if !away {
			return status.Errorf(codes.Unavailable, "the host of the run at epoch %d has not yet closed its port", r.Epoch)
		}
	}
	return nil
}

// Promote moves the interface to the target of a live move. The source has to be closed from
// then on, and stays on record until it is.
func (b *Backend) Promote(ctx context.Context, req *networkruntimev1alpha1.PromoteRequest) (*networkruntimev1alpha1.PromoteResponse, error) {
	name, err := recordName(req.GetSubject())
	if err != nil {
		return nil, err
	}
	id, c := req.GetAttachmentId(), callerOf(req.GetDelegation())
	e, err := b.judge(ctx, c, name, func(rec *subject.Record, e *entry) error {
		if err := rec.CheckDelegation(req); err != nil {
			return err
		}
		r, known := e.run(id)
		switch {
		case !known && (over(e.st, req.GetEpoch()) || released(e.st, id, req.GetEpoch())):
			// It left the record, and what it was is still known: FENCED, STALE_EPOCH, a target that
			// was released (MODE_CONFLICT), or one that was promoted before, which is OK.
			return rec.Promote(req)
		case !known:
			return status.Errorf(codes.NotFound, "attachment %s of interface %s is unknown", id, name)
		case r.Epoch != req.GetEpoch():
			return eristatus.Conflict("attachment %s is committed at epoch %d, not %d", id, r.Epoch, req.GetEpoch())
		case r.State == recordv1alpha1.RunTarget:
			if err := b.alone(ctx, e, r.Epoch); err != nil {
				return err
			}
		}
		return rec.Promote(req)
	})
	if err != nil {
		return nil, err
	}
	if r, known := e.run(id); known {
		if err := b.tend(ctx, name, r.NetworkInterface, nil); err != nil {
			return nil, b.answer(c, "putting the interface in its place", err)
		}
	}
	return &networkruntimev1alpha1.PromoteResponse{}, nil
}

// Withdraw takes a run off the network. It is OK once the run is away, and drops nobody for
// that: core withdraws after the host let go, and fences if it did not.
//
// With ends_delegation it is central's release of all that a cell had. That fences its epochs
// too, so a host that does not answer is dropped, as for a Fence.
func (b *Backend) Withdraw(ctx context.Context, req *networkruntimev1alpha1.WithdrawRequest) (*networkruntimev1alpha1.WithdrawResponse, error) {
	name, err := recordName(req.GetSubject())
	if err != nil {
		if req.GetDelegation() != nil || req.GetEndsDelegation() != nil {
			return nil, err // an OK would say that nothing holds the subject
		}
		return &networkruntimev1alpha1.WithdrawResponse{}, nil
	}
	c := callerOf(req.GetDelegation())
	e, err := b.judge(ctx, c, name, func(rec *subject.Record, e *entry) error {
		_, err := rec.Release(req)
		return e.nobodys(err)
	})
	if err == nil {
		err = b.wait(ctx, c, e, func(r recordv1alpha1.Run) bool {
			return r.Attachment == req.GetAttachmentId() || req.GetEndsDelegation() != nil && r.Epoch <= req.GetEndsDelegation().GetUpToEpoch()
		})
	}
	if err != nil {
		return nil, err
	}
	return &networkruntimev1alpha1.WithdrawResponse{}, nil
}

// Fence takes every run up to an epoch off the network, for good. It is OK once each is away:
// its host closed the port, or is dropped for it by what is on record. It does not wait until
// the others applied that: core has to stop the VM or the host by other means too, and a host
// that fails just then would hold up every Fence.
func (b *Backend) Fence(ctx context.Context, req *networkruntimev1alpha1.FenceRequest) (*networkruntimev1alpha1.FenceResponse, error) {
	name, err := recordName(req.GetSubject())
	if err != nil {
		return nil, err
	}
	c, fenced := callerOf(req.GetDelegation()), false
	e, err := b.judge(ctx, c, name, func(rec *subject.Record, e *entry) error {
		var err error
		fenced, err = rec.Fence(req)
		return e.nobodys(err)
	})
	if err == nil && fenced {
		err = b.wait(ctx, c, e, func(r recordv1alpha1.Run) bool { return r.Epoch <= req.GetUpToEpoch() })
	}
	if err != nil {
		return nil, err
	}
	return &networkruntimev1alpha1.FenceResponse{}, nil
}

// wait takes the place from the runs of e that are over, and waits until each of those that
// ask is about is away. ReconcileHost gives the orders, and drops the host in time.
func (b *Backend) wait(ctx context.Context, c caller, e *entry, about func(recordv1alpha1.Run) bool) error {
	for _, r := range e.runs {
		if r.State == recordv1alpha1.RunClosing && about(r) {
			if err := b.tend(ctx, e.name(), r.NetworkInterface, nil); err != nil && !errors.Is(err, errInUse) {
				return b.answer(c, "taking the interface off the network", err)
			}
		}
	}
	for end := b.cfg.Clock.Now().Add(b.cfg.Wait); ; {
		left := 0
		for _, r := range e.runs {
			if r.State != recordv1alpha1.RunClosing || !about(r) {
				continue
			}
			away, err := b.away(ctx, r)
			if err != nil {
				return b.answer(c, "reading what the host said", err)
			}
			if !away {
				left++
			}
		}
		if left == 0 {
			return nil
		}
		if !b.cfg.Clock.Now().Before(end) {
			return status.Errorf(codes.Unavailable, "it is on record, but the host has not yet closed %d of its ports", left)
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-b.cfg.Clock.After(50 * time.Millisecond):
		}
		// A run that is closed goes from the record, and what its host said goes with it.
		var err error
		if e, err = b.read(ctx, e.name()); err != nil {
			return b.answer(c, "reading the record", err)
		}
	}
}
