// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package node

import (
	"context"
	"errors"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ectobase/ectobase/eri/capability"
	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/identity"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// Register adds the NetworkPlugin and its Identity to a server.
func (n *Node) Register(s *grpc.Server) {
	identityv1alpha1.RegisterIdentityServer(s, &identity.Server{
		Services: []string{networkpluginv1alpha1.NetworkPlugin_ServiceDesc.ServiceName},
		Capabilities: map[string]string{
			capability.DeviceKinds: corev1alpha1.DeviceKind_DEVICE_KIND_TAP.String(),
			capability.SafeRetry:   capability.SafeRetryAttach,
		},
		Ready: func(context.Context) error {
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.trouble != "" {
				return errors.New(n.trouble)
			}
			return nil
		},
	})
	networkpluginv1alpha1.RegisterNetworkPluginServer(s, n)
}

func subjectOf(s *corev1alpha1.NetworkSubject, epoch int64) (owner, error) {
	if s.GetMachineId() == "" || s.GetInterface() == "" {
		return owner{}, status.Error(codes.InvalidArgument, "the subject needs a machine_id and an interface")
	}
	return owner{s.GetMachineId(), s.GetInterface(), epoch}, nil
}

// change does fn on a copy of the record. If fn says OK, the copy is written down and counts.
func (n *Node) change(fn func(*record, *subject.Tracker) error) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.lost != nil {
		return status.Error(codes.FailedPrecondition, n.lost.Error())
	}
	next := n.rec.clone()
	t, err := next.tracker()
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if err := fn(next, t); err != nil {
		return err
	}
	next.Subjects = map[string]subject.SubjectState{}
	for _, k := range t.SubjectIDs() {
		if s, ok := t.Snapshot(k); ok {
			next.Subjects[k] = s
		}
	}
	if err := n.commitLocked(next); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	return nil
}

// Attach makes a tap, whose port is closed, once the VPC is in effect on this host.
func (n *Node) Attach(ctx context.Context, req *networkpluginv1alpha1.AttachRequest) (*networkpluginv1alpha1.AttachResponse, error) {
	id := req.GetAttachmentId()
	if id == "" {
		return nil, status.Error(codes.InvalidArgument, "Attach needs an attachment_id")
	}
	who, err := subjectOf(req.GetSubject(), req.GetEpoch())
	if err != nil {
		return nil, err
	}
	var mode subject.Mode
	switch req.GetMode() {
	case corev1alpha1.GrantMode_GRANT_MODE_ACTIVE:
		mode = subject.Active
	case corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET:
		mode = subject.MigrationTarget
	default:
		return nil, status.Errorf(codes.InvalidArgument, "the mode %v is not allowed", req.GetMode())
	}
	if !slices.Contains(req.GetAcceptedDeviceKinds(), corev1alpha1.DeviceKind_DEVICE_KIND_TAP) {
		return nil, eristatus.Unsupported("there are only taps here, and %v are accepted", req.GetAcceptedDeviceKinds())
	}
	c, err := ovncontext.Decode(req.GetContext())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	err = n.change(func(r *record, t *subject.Tracker) error {
		old, there := r.Attachments[id]
		if there && (old.owner != who || string(old.Bytes) != string(req.GetContext())) {
			return eristatus.Conflict("the attachment %s is there for another interface, epoch or context", id)
		}
		if err := t.Acquire(who.key(), id, who.Epoch, mode); err != nil {
			return err
		}
		if r.Closed[id] {
			return eristatus.Conflict("the provider had the port of attachment %s closed for good", id)
		}
		for other := range r.Attachments {
			if other != id && TapName(other) == TapName(id) {
				return eristatus.Conflict("the attachments %s and %s would have the same tap", id, other)
			}
		}
		if !there {
			old = attachment{owner: who, Context: c, Bytes: req.GetContext(), Moved: mode == subject.MigrationTarget}
		}
		// It says nothing about which attachment this is. The last one counts.
		if old.MilliCPU != req.GetCpuMillis() {
			old.MilliCPU = req.GetCpuMillis()
			n.taps++
		}
		r.Attachments[id] = old
		return nil
	})
	if err != nil {
		return nil, err
	}
	mtu, err := n.inEffect(ctx, c)
	if err != nil {
		return nil, err
	}
	if err := n.change(func(r *record, _ *subject.Tracker) error {
		a, there := r.Attachments[id]
		if !there {
			return status.Errorf(codes.Aborted, "the attachment %s was detached meanwhile", id)
		}
		if a.MTU == 0 {
			a.MTU = mtu
			n.taps++
		}
		mtu = a.MTU
		r.Attachments[id] = a
		if err := n.cfg.Taps.Ensure(TapName(id), mtu); err != nil {
			return status.Errorf(codes.Unavailable, "the tap: %v", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	n.work.ring()
	return &networkpluginv1alpha1.AttachResponse{
		Device: &corev1alpha1.NetworkDevice{Kind: &corev1alpha1.NetworkDevice_Tap{Tap: &corev1alpha1.TapDevice{Name: TapName(id), Queues: 1}}},
		Mac:    dataplane.MAC(c.Subnet.Number, c.Interface.Number),
		Mtu:    uint32(mtu),
	}, nil
}

// attachPatience is for a caller that gives no time.
const attachPatience = 20 * time.Second

// inEffect waits until the host goes by the state of a VPC, and returns its MTU.
func (n *Node) inEffect(ctx context.Context, c ovncontext.Context) (int32, error) {
	ctx, cancel := context.WithTimeout(ctx, attachPatience)
	defer cancel()
	for {
		n.mu.Lock()
		trouble, turned := n.trouble, n.turned
		var v ovnlocal.VPC
		var broken error
		if n.effect != nil {
			v, broken = n.effect.vpcs[c.VPC.UID], n.effect.broken[c.VPC.UID]
		}
		n.mu.Unlock()
		if broken != nil && trouble == "" {
			return 0, status.Errorf(codes.Unavailable, "VPC %s cannot be written on this host: %v", c.VPC.UID, broken)
		}
		has := slices.ContainsFunc(v.Subnets, func(s v1alpha1.SubnetState) bool { return s.UID == c.Subnet.UID })
		if has && trouble == "" {
			return v.MTU, nil
		}
		select {
		case <-turned:
		case <-ctx.Done():
			if trouble == "" {
				trouble = "the provider did not tell this host of them yet"
			}
			return 0, status.Errorf(codes.Unavailable, "VPC %s and subnet %s are not in effect on this host: %s", c.VPC.UID, c.Subnet.UID, trouble)
		}
	}
}

// Promote notes that the attachment is the active one. Where its packets go is the provider's word, which
// comes with the Endpoint.
func (n *Node) Promote(_ context.Context, req *networkpluginv1alpha1.PromoteRequest) (*networkpluginv1alpha1.PromoteResponse, error) {
	who, err := subjectOf(req.GetSubject(), req.GetEpoch())
	if err != nil {
		return nil, err
	}
	id := req.GetAttachmentId()
	if err := n.change(func(r *record, t *subject.Tracker) error {
		gone, there := r.Released[id]
		of, there := gone.owner, there && !gone.Never
		if a, attached := r.Attachments[id]; attached {
			of, there = a.owner, true
		}
		if !there && who.Epoch < r.Subjects[who.key()].Active {
			return t.Promote(who.key(), who.Epoch) // STALE_EPOCH, also if tidy took it away
		}
		if !there {
			return status.Errorf(codes.NotFound, "the attachment %s is unknown", id)
		}
		if of != who {
			return eristatus.Conflict("the attachment %s is that of %s with epoch %d", id, of.key(), of.Epoch)
		}
		return t.Promote(who.key(), who.Epoch)
	}); err != nil {
		return nil, err
	}
	return &networkpluginv1alpha1.PromoteResponse{}, nil
}

// Detach closes the port and deletes the tap, also of an attachment that the agent does not know. It is
// refused later, should its Attach still be on the way.
func (n *Node) Detach(ctx context.Context, req *networkpluginv1alpha1.DetachRequest) (*networkpluginv1alpha1.DetachResponse, error) {
	id := req.GetAttachmentId()
	if n.lost != nil {
		return nil, status.Error(codes.FailedPrecondition, n.lost.Error())
	}
	local, err := n.ovn()
	if err == nil {
		err = local.Close(ctx, id, TapName(id))
	}
	if err != nil {
		return nil, status.Errorf(codes.Unavailable, "closing the port of attachment %s: %v", id, err)
	}
	who, err := subjectOf(req.GetSubject(), req.GetEpoch())
	known := err == nil
	if err := n.change(func(r *record, t *subject.Tracker) error {
		if err := n.cfg.Taps.Delete(TapName(id)); err != nil {
			return status.Errorf(codes.Unavailable, "deleting the tap of attachment %s: %v", id, err)
		}
		if a, there := r.Attachments[id]; there {
			t.Release(a.key(), id)
			delete(r.Attachments, id)
			n.taps++
			r.Released[id] = released{owner: a.owner}
			known = true
		} else if _, there := r.Released[id]; !there && known {
			t.Tombstone(who.key(), id)
			r.Released[id] = released{owner: who, Never: true}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if known { // else nothing keeps a late Attach from it
		n.mu.Lock()
		n.over = append(n.over, id)
		n.mu.Unlock()
	}
	n.work.ring()
	return &networkpluginv1alpha1.DetachResponse{}, nil
}
