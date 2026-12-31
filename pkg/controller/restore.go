// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	"github.com/ectobase/ectobase/pkg/networkprovider"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// placesWait is how long the hosts wait after a restore for the VMs to have their places again.
const placesWait = 10 * time.Second

// restore gets the state right before the hosts get any of it: after `ectobase-ovn-controller
// restored`, and at the very first start, when there is nothing. The backup says which networks
// there are, and central which VM has which interface, in which cell. Neither is changed to fit the
// other: a VM whose network is not in the backup has none.
//
// Where the VMs run is in no backup. Their cells say it with the Commits that core repeats.
type restore struct {
	network *network
	c       client.Client // of our own API
	live    client.Reader
	// central is written to only here: see lose.
	central client.Client
	// backend is fabric.Backend.Restore.
	backend func(ctx context.Context, machine, iface string, valid []*corev1alpha1.Delegation) error
	plugin  string
	log     *slog.Logger
}

// run puts on record what central says. It returns once that is done, or ctx, and names the
// interfaces that a VM may have. done: the state was served before.
func (r *restore) run(ctx context.Context) (names []string, done bool, err error) {
	for {
		names, done, err = r.step(ctx)
		if err == nil {
			return names, done, nil
		}
		r.log.Warn("nothing is served yet", "reason", err)
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (r *restore) step(ctx context.Context) (names []string, done bool, err error) {
	h, there, err := get(ctx, r.live, "", recordv1alpha1.HistoryName, &recordv1alpha1.History{})
	switch {
	case err != nil:
		return nil, false, err
	case !there:
		h = &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: string(uuid.NewUUID())}}
		if err := r.c.Create(ctx, h); err != nil {
			return nil, false, err
		}
	case h.Spec.Served:
		return nil, true, nil
	}
	grants, fences := &runtimev1alpha1.NetworkAttachmentList{}, &runtimev1alpha1.FenceList{}
	if err := errors.Join(r.central.List(ctx, grants, client.MatchingLabels{runtimev1alpha1.LabelProvider: r.plugin}),
		r.central.List(ctx, fences)); err != nil { // no label says whose the Fences are, and there are few
		return nil, false, err
	}
	slices.SortFunc(grants.Items, func(a, b runtimev1alpha1.NetworkAttachment) int { return cmp.Compare(a.Spec.Epoch, b.Spec.Epoch) })
	type subject struct{ machine, iface string }
	rights := map[subject][]*corev1alpha1.Delegation{}
	for i := range grants.Items {
		g := &grants.Items[i]
		s := subject{g.Labels[runtimev1alpha1.LabelMachineUID], g.Spec.Interface}
		valid := rights[s]
		rights[s] = valid // also if it is none
		if gone(g) || g.Spec.Delegation == nil || g.Spec.Delegation.Withdrawn || g.Spec.CellRef == nil || len(g.Status.Context) == 0 {
			continue
		}
		if slices.ContainsFunc(fences.Items, func(f runtimev1alpha1.Fence) bool {
			return runtimev1alpha1.Enforced(&f, r.plugin) && f.Spec.Network != nil && string(f.Spec.Network.MachineUID) == s.machine && f.Spec.Network.CutsOff(r.plugin, s.iface, g.Spec.Epoch)
		}) {
			continue
		}
		lost, err := r.network.lost(ctx, g)
		if err != nil {
			return nil, false, err
		}
		if lost != nil {
			r.log.Warn("the backup does not have the network of a VM", "namespace", g.Namespace, "machine", g.Labels[runtimev1alpha1.LabelMachine], "interface", s.iface, "reason", lost)
			if err := r.lose(ctx, g, lost); err != nil {
				return nil, false, err
			}
			continue
		}
		q, err := networkprovider.DelegateRequest(g)
		if err != nil {
			r.log.Error("a grant of central delegates nothing", "grant", client.ObjectKeyFromObject(g), "error", err)
			continue
		}
		d := q.GetDelegation()
		if n := len(valid); n == 0 || valid[n-1].GetAssignmentUid() != d.GetHandoverFromAssignmentUid() {
			valid, d.HandoverFromAssignmentUid = nil, "" // the one that it was to take over from is over
		}
		rights[s] = append(valid, d)
	}
	for s, valid := range rights {
		if err := r.backend(ctx, s.machine, s.iface, valid); err != nil {
			return nil, false, err
		}
		if len(valid) > 0 {
			names = append(names, dataplane.HolderName(s.machine, s.iface))
		}
	}
	return names, false, nil
}

// lost says why the network in the context of a grant is not what the store has, or nil.
func (n *network) lost(ctx context.Context, g *runtimev1alpha1.NetworkAttachment) (lost, err error) {
	had, err := ovncontext.Decode(g.Status.Context)
	if err != nil {
		return err, nil
	}
	i, there, err := get(ctx, n.live, had.Namespace, had.Interface.Name, &ovnv1alpha1.NetworkInterface{})
	if err != nil {
		return nil, err
	}
	if !there {
		return because(reasonMissing, "there is no NetworkInterface %s", had.Interface.Name), nil
	}
	another := because(reasonMissing, "the VM was started with something else than what NetworkInterface %s is now", i.Name)
	if i.Status.ID != had.Interface.UID {
		return another, nil
	}
	has, err := n.contextOf(ctx, i, true)
	switch {
	case errors.As(err, new(why)) || errors.Is(err, errNotYet):
		return err, nil
	case err != nil:
		return nil, err
	}
	if !reflect.DeepEqual(had, has) {
		return another, nil
	}
	return nil, nil
}

// lose makes core prepare a grant once more, as that of a new VM: so the user sees in NetworkReady
// of the Machine what is missing, and the next run of the VM gets the network once it is there.
func (r *restore) lose(ctx context.Context, g *runtimev1alpha1.NetworkAttachment, lost error) error {
	before := g.DeepCopy()
	g.Status.Phase, g.Status.Context = runtimev1alpha1.GrantPhaseConstrained, nil
	meta.RemoveStatusCondition(&g.Status.Conditions, runtimev1alpha1.ConditionDelegated)
	meta.SetStatusCondition(&g.Status.Conditions, metav1.Condition{Type: runtimev1alpha1.ConditionReady, Status: metav1.ConditionFalse,
		Reason: runtimev1alpha1.ReasonAttachmentNotPrepared, Message: lost.Error(), ObservedGeneration: g.Generation})
	return client.IgnoreNotFound(r.central.Status().Patch(ctx, g, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}

// open lets the hosts have the state once these interfaces have their places again, or placesWait
// is over. A VM that comes later loses its network until then, and so does each that is not placed
// although it runs: its host closes what the state does not name.
func (r *restore) open(ctx context.Context, names []string) {
	for end := time.Now().Add(placesWait); time.Now().Before(end); {
		placed, err := r.placed(ctx)
		if err == nil && placed.HasAll(names...) {
			break
		}
		if !pause(ctx, 200*time.Millisecond) {
			return
		}
	}
	for {
		h, _, err := get(ctx, r.live, "", recordv1alpha1.HistoryName, &recordv1alpha1.History{})
		if h.Spec.Served = true; err == nil {
			err = r.c.Update(ctx, h)
		}
		if err == nil {
			r.log.Info("the state is served")
			return
		}
		if !apierrors.IsConflict(err) {
			r.log.Warn("the state cannot be served yet", "reason", err)
		}
		if !pause(ctx, time.Second) {
			return
		}
	}
}

// placed are the interfaces whose host would open their port at once: it may also read their VPC.
func (r *restore) placed(ctx context.Context) (sets.Set[string], error) {
	hosts, endpoints := &dataplanev1alpha1.HostStateList{}, &dataplanev1alpha1.EndpointList{}
	if err := errors.Join(r.c.List(ctx, hosts), r.c.List(ctx, endpoints)); err != nil {
		return nil, err
	}
	reads, placed := map[string][]types.UID{}, sets.New[string]()
	for _, h := range hosts.Items {
		reads[h.Name] = h.Spec.VPCs
	}
	for _, e := range endpoints.Items {
		if p := e.Spec.Place; p != nil && slices.Contains(reads[p.Host], e.Spec.VPC) {
			placed.Insert(e.Spec.Holder)
		}
	}
	return placed, nil
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
