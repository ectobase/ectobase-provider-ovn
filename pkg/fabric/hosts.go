// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkruntime/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// The reasons of a host that is not ready (HostReadiness.ready_reason).
const (
	// ReasonUnknownHost: the provider's agent does not run there, or not yet.
	ReasonUnknownHost = "UnknownHost"
	// ReasonNoContact: the agent gave no sign of life for ContactTimeout.
	ReasonNoContact = "NoContact"
	// ReasonDropped: no other host talks to it. It is new, or did not close a port in time,
	// and is not yet back.
	ReasonDropped = "Dropped"
	// ReasonBehind: it has not yet applied what changed while it was away.
	ReasonBehind = "Behind"
	// ReasonNotReady: the agent says so itself.
	ReasonNotReady = "NotReady"
)

// scopeProvider is the scope of an incident that is about the provider as a whole.
const scopeProvider = "Provider"

// sign is the last sign of life of a host.
type sign struct {
	// renewed is what the host wrote, and at when this process saw another one for the last
	// time, by its own clock. So no two clocks have to agree.
	renewed time.Time
	at      time.Time
}

// hear notes the host's sign of life, and says until when it has contact.
func (b *Backend) hear(hs *dataplanev1alpha1.HostState) (until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, known := b.signs[hs.Name]
	if renewed := hs.Status.RenewTime.Time; !known || !renewed.Equal(s.renewed) {
		s = sign{renewed: renewed, at: b.cfg.Clock.Now()}
		b.signs[hs.Name] = s
	}
	return s.at.Add(b.cfg.ContactTimeout)
}

// Contact says whether the host gave a sign of life within ContactTimeout.
func (b *Backend) Contact(hs *dataplanev1alpha1.HostState) bool { return b.contact(hs) }

// contact says whether the host gave a sign of life within ContactTimeout.
func (b *Backend) contact(hs *dataplanev1alpha1.HostState) bool {
	return b.cfg.Clock.Now().Before(b.hear(hs)) && !hs.Status.RenewTime.IsZero()
}

// away says whether a run that has to be closed is out of the way: its host closed the port,
// or is dropped for it, or has no TunnelHost, so that nobody talks to it. The first two stay
// true, so an old copy of them will do. The last does not, so it is read from the store.
func (b *Backend) away(ctx context.Context, r recordv1alpha1.Run) (bool, error) {
	key := client.ObjectKey{Name: r.Host}
	hs := &dataplanev1alpha1.HostState{}
	if err := b.cfg.Client.Get(ctx, key, hs); client.IgnoreNotFound(err) != nil {
		return false, err
	}
	if slices.Contains(hs.Status.Closed, r.Attachment) {
		return true, nil
	}
	th := &dataplanev1alpha1.TunnelHost{}
	err := b.cfg.Client.Get(ctx, key, th)
	if apierrors.IsNotFound(err) {
		if err = b.cfg.Live.Get(ctx, key, th); apierrors.IsNotFound(err) {
			return true, nil
		}
	}
	return slices.Contains(th.Spec.DroppedFor, r.Attachment), err
}

// closing is one run that a host has to close.
type closing struct {
	run    recordv1alpha1.Run
	record string
	fenced bool
}

// closingAt are the runs that have to be closed on a host.
func (b *Backend) closingAt(ctx context.Context, host string) ([]closing, error) {
	records := &recordv1alpha1.InterfaceRecordList{}
	if err := b.cfg.Client.List(ctx, records, client.MatchingFields{byHost: host}); err != nil {
		return nil, err
	}
	var all []closing
	for i := range records.Items {
		o := &records.Items[i]
		if !slices.ContainsFunc(o.Spec.Runs, func(r recordv1alpha1.Run) bool {
			return r.Host == host && r.State == recordv1alpha1.RunClosing
		}) {
			continue
		}
		e, err := decode(o)
		if err != nil {
			// The order goes out all the same. Only what is fenced is unknown.
			b.cfg.Log.Error("reading a record", "error", err)
		}
		for _, r := range e.runs {
			if r.Host == host && r.State == recordv1alpha1.RunClosing {
				all = append(all, closing{run: r, record: o.Name, fenced: e.cutOff(r)})
			}
		}
	}
	return all, nil
}

// since says since when each of runs has to be closed, as far as this process knows, and
// forgets the others of the host.
func (b *Backend) since(host string, runs []closing) map[string]time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	was, now := b.closing[host], map[string]time.Time{}
	for _, c := range runs {
		at, known := was[c.run.Attachment]
		if !known {
			at = b.cfg.Clock.Now()
		}
		now[c.run.Attachment] = at
	}
	if b.closing[host] = now; len(now) == 0 {
		delete(b.closing, host)
	}
	return maps.Clone(now)
}

// ReconcileHost sees to one host: it gives the orders to close, drops the host for what was
// fenced and is not closed in time, and takes it back in. It returns after when to come again,
// if nothing happens before; 0: not needed.
func (b *Backend) ReconcileHost(ctx context.Context, name string) (time.Duration, error) {
	if err := b.leading(); err != nil {
		return 0, err
	}
	if _, _, host := dataplane.SplitHostName(name); !host {
		return 0, nil // a forwarder (SetForwarder)
	}
	key := client.ObjectKey{Name: name}
	hs := &dataplanev1alpha1.HostState{}
	if err := b.cfg.Client.Get(ctx, key, hs); apierrors.IsNotFound(err) {
		return 0, b.left(ctx, name)
	} else if err != nil {
		return 0, err
	}
	b.hear(hs)
	all, err := b.closingAt(ctx, name)
	if err != nil {
		return 0, err
	}
	var open []closing
	for _, c := range all {
		if !slices.Contains(hs.Status.Closed, c.run.Attachment) {
			open = append(open, c)
			continue
		}
		if err := b.forget(ctx, c.record, c.run); err != nil {
			return 0, err
		}
	}
	th := &dataplanev1alpha1.TunnelHost{}
	switch err := b.cfg.Client.Get(ctx, key, th); {
	case apierrors.IsNotFound(err):
		th, err = b.newHost(ctx, hs)
		if err != nil {
			return 0, err
		}
	case err != nil:
		return 0, err
	}
	if th.Name != "" && th.Spec.Number == 0 { // from before there were numbers
		if th.Spec.Number, err = b.number(ctx, hs); err != nil {
			return 0, err
		}
		if th.Spec.Number != 0 {
			return 0, b.cfg.Client.Update(ctx, th) // and that comes as an event
		}
	}
	if err := b.order(ctx, hs, th, open); err != nil {
		return 0, err
	}
	after, err := b.drop(ctx, hs, th, open)
	if err != nil {
		return 0, err
	}
	if len(th.Spec.DroppedFor) > 0 {
		return after, b.takeBack(ctx, hs, th)
	}
	if a := hs.Status.TunnelAddress; th.Name != "" && a != "" && a != th.Spec.Address && b.contact(hs) {
		b.addresses.Lock()
		defer b.addresses.Unlock()
		if err := b.addressFree(ctx, name, a); err != nil {
			return after, err
		}
		th.Spec.Address = a
		return after, b.cfg.Client.Update(ctx, th)
	}
	return after, nil
}

// left cleans up after a host without a HostState: its TunnelHost goes, and then the runs that
// have to be closed there, as nobody talks to it any more. ForgetHost may have stopped half way,
// or newHost may have made the TunnelHost while the HostState went. The deletion of the one and
// the creation of the other each bring ReconcileHost here, whichever is last.
func (b *Backend) left(ctx context.Context, name string) error {
	key := client.ObjectKey{Name: name}
	if err := b.cfg.Live.Get(ctx, key, &dataplanev1alpha1.HostState{}); !apierrors.IsNotFound(err) {
		return err // it is new, and that comes as an event
	}
	th := &dataplanev1alpha1.TunnelHost{}
	switch err := b.cfg.Live.Get(ctx, key, th); {
	case err == nil:
		return b.remove(ctx, th) // that comes as an event too
	case !apierrors.IsNotFound(err):
		return err
	}
	all, err := b.closingAt(ctx, name)
	if err != nil {
		return err
	}
	for _, c := range all {
		if err := b.forget(ctx, c.record, c.run); err != nil {
			return err
		}
	}
	return nil
}

// forget takes a run whose port is closed from its record. Its Endpoint goes first, or gets
// another place.
func (b *Backend) forget(ctx context.Context, record string, r recordv1alpha1.Run) error {
	if err := b.tend(ctx, record, r.NetworkInterface, nil, r.Attachment); err != nil && !errors.Is(err, errInUse) {
		return err
	}
	_, err := b.change(ctx, record, func(e *entry) error {
		e.runs = slices.DeleteFunc(e.runs, func(o recordv1alpha1.Run) bool {
			return o.Attachment == r.Attachment && o.State == recordv1alpha1.RunClosing
		})
		return nil
	})
	return err
}

// newHost makes the TunnelHost of a host (Join in the model). It begins as dropped, for the
// UID of its HostState, which the host gets as an order to close: so it gets in like one that
// is back, and an old port that nobody remembers is closed by then.
func (b *Backend) newHost(ctx context.Context, hs *dataplanev1alpha1.HostState) (*dataplanev1alpha1.TunnelHost, error) {
	a := hs.Status.TunnelAddress
	if a == "" {
		return &dataplanev1alpha1.TunnelHost{}, nil // it did not say yet
	}
	number, err := b.number(ctx, hs)
	if err != nil {
		return nil, err
	}
	b.addresses.Lock()
	defer b.addresses.Unlock()
	if err := b.addressFree(ctx, hs.Name, a); err != nil {
		return nil, err
	}
	th := &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: hs.Name}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: a, Number: number, DroppedFor: []string{string(hs.UID)}}}
	return th, b.cfg.Client.Create(ctx, th)
}

func (b *Backend) number(ctx context.Context, hs *dataplanev1alpha1.HostState) (int32, error) {
	if b.cfg.Number == nil {
		return 0, nil
	}
	return b.cfg.Number(ctx, hs)
}

// addressFree refuses an address that another host has: who drops one would drop both.
func (b *Backend) addressFree(ctx context.Context, name, address string) error {
	all := &dataplanev1alpha1.TunnelHostList{}
	if err := b.cfg.Live.List(ctx, all); err != nil {
		return err
	}
	want, err := netip.ParseAddr(address)
	if err != nil {
		return err
	}
	for _, th := range all.Items {
		if a, err := netip.ParseAddr(th.Spec.Address); err == nil && a == want && th.Name != name {
			return fmt.Errorf("%s says that it has the tunnel address %s, which is that of %s", name, address, th.Name)
		}
	}
	return nil
}

// order tells the host what to close: the runs that are over, and whatever it is dropped for.
// It stays until the host closed it, and is back.
func (b *Backend) order(ctx context.Context, hs *dataplanev1alpha1.HostState, th *dataplanev1alpha1.TunnelHost, open []closing) error {
	want := slices.Clone(th.Spec.DroppedFor)
	for _, c := range open {
		want = append(want, c.run.Attachment)
	}
	slices.Sort(want)
	if want = slices.Compact(want); slices.Equal(want, hs.Spec.Close) {
		return nil
	}
	// Only this field: the others have other writers.
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"close": want}})
	if err != nil {
		return err
	}
	return b.cfg.Client.Patch(ctx, hs.DeepCopy(), client.RawPatch(types.MergePatchType, patch))
}

// drop has all other hosts drop this one for each run that was fenced, and that it did not
// close within CloseTimeout, or that it cannot close as it has no contact (Drop in the model).
// Also if it is dropped for another one already: each Fence has to be on record by itself, or
// the host would be taken back in with this port open. Nobody is dropped for a Withdraw.
func (b *Backend) drop(ctx context.Context, hs *dataplanev1alpha1.HostState, th *dataplanev1alpha1.TunnelHost, open []closing) (after time.Duration, err error) {
	since := b.since(hs.Name, open)
	due := func() (late []string) {
		now, lost := b.cfg.Clock.Now(), b.hear(hs)
		after = 0
		for _, c := range open {
			a := c.run.Attachment
			if !c.fenced || slices.Contains(th.Spec.DroppedFor, a) || slices.Contains(hs.Status.Closed, a) {
				continue
			}
			end := since[a].Add(b.cfg.CloseTimeout)
			if lost.Before(end) {
				end = lost
			}
			if !now.Before(end) {
				late = append(late, a)
			} else if left := end.Sub(now); after == 0 || left < after {
				after = left
			}
		}
		return late
	}
	if len(due()) == 0 || th.Name == "" {
		return after, nil
	}
	// It is worth to look again, as the watch may be behind and not the host.
	if err := b.cfg.Live.Get(ctx, client.ObjectKeyFromObject(hs), hs); err != nil {
		return 0, err
	}
	late := due()
	if len(late) == 0 {
		return after, nil
	}
	th.Spec.DroppedFor = append(slices.Clone(th.Spec.DroppedFor), late...)
	if err := b.cfg.Client.Update(ctx, th); err != nil {
		return 0, err
	}
	b.cfg.Log.Warn("a host did not close ports in time: all others drop it", "host", hs.Name, "attachments", late)
	return after, nil
}

// takeBack takes a dropped host back in, for all that it was dropped for at once (Decide and
// Land in the model). It has to have closed all of it, and to have applied a version that has
// each present drop, its own too: with that it also closed each port that the state does not
// name. It is one write on the version that was read, so a new drop that comes between wins.
func (b *Backend) takeBack(ctx context.Context, hs *dataplanev1alpha1.HostState, th *dataplanev1alpha1.TunnelHost) error {
	for _, a := range th.Spec.DroppedFor {
		if !slices.Contains(hs.Status.Closed, a) {
			return nil
		}
	}
	if !b.contact(hs) || hs.Status.Applied == nil {
		return nil
	}
	history, err := b.history(ctx)
	if err != nil || history == nil {
		return err
	}
	all := &dataplanev1alpha1.TunnelHostList{}
	if err := b.cfg.Live.List(ctx, all); err != nil {
		return err
	}
	for _, o := range all.Items {
		if o.Name == th.Name && o.ResourceVersion != th.ResourceVersion {
			return nil // it changed, and that comes as an event
		}
		if len(o.Spec.DroppedFor) > 0 && !reached(history.Spec.ID, o.ResourceVersion, hs.Status.Applied) {
			return nil
		}
	}
	th = th.DeepCopy()
	th.Spec.DroppedFor = nil
	if a := hs.Status.TunnelAddress; a != "" && a != th.Spec.Address {
		b.addresses.Lock()
		defer b.addresses.Unlock()
		if err := b.addressFree(ctx, th.Name, a); err != nil {
			return err
		}
		th.Spec.Address = a
	}
	if err := b.cfg.Client.Update(ctx, th); err != nil {
		return err
	}
	b.cfg.Log.Info("a host takes part", "host", th.Name)
	return nil
}

// reached says whether a host that applied has is up to version.
func reached(history, version string, has *dataplanev1alpha1.Version) bool {
	if has == nil {
		return false
	}
	return dataplane.Version{History: history, ResourceVersion: version}.ReachedBy(&dataplane.Version{History: has.History, ResourceVersion: has.ResourceVersion})
}

// behind says whether the host still has to catch up before it gets a VM.
func behind(hs *dataplanev1alpha1.HostState) bool {
	up := hs.Spec.CatchUp
	return up != nil && !reached(up.History, up.ResourceVersion, hs.Status.Applied)
}

// history is the History; nil if there is none.
func (b *Backend) history(ctx context.Context) (*recordv1alpha1.History, error) {
	h := &recordv1alpha1.History{}
	err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return h, err
}

// Applied is the newest version up to v that all hosts have applied that have contact and are ready, or nil if one of them
// applied none of this history. An address or a number that was given back at that one or before gets a new owner then. The
// hosts that are not asked get v as HostState.spec.catchUp before, if they did not apply it (AddressReuse in the models).
func (b *Backend) Applied(ctx context.Context, v dataplanev1alpha1.Version) (all *dataplanev1alpha1.Version, notAsked []string, err error) {
	hosts := &dataplanev1alpha1.HostStateList{}
	if err := b.cfg.Client.List(ctx, hosts); err != nil {
		return nil, nil, err
	}
	all = &v
	for i := range hosts.Items {
		switch hs := &hosts.Items[i]; {
		case reached(v.History, v.ResourceVersion, hs.Status.Applied):
		case !b.contact(hs) || !hs.Status.Ready:
			notAsked = append(notAsked, hs.Name)
		case hs.Status.Applied == nil || hs.Status.Applied.History != v.History:
			all = nil
		case all != nil && !reached(all.History, all.ResourceVersion, hs.Status.Applied):
			all = hs.Status.Applied.DeepCopy()
		}
	}
	return all, notAsked, nil
}

// ForgetHost deletes what the provider has of a host whose Host is gone (Leave in the model):
// its TunnelHost and its HostState. It refuses while a run may be on the network there. That
// ends by itself, as each run ends, and is closed or cut off then. What was only cut off goes
// from the records first: the host stays dropped until its TunnelHost is gone, and nobody talks
// to it after that.
func (b *Backend) ForgetHost(ctx context.Context, name string) error {
	if _, err := b.ReconcileHost(ctx, name); err != nil {
		return err
	}
	records := &recordv1alpha1.InterfaceRecordList{}
	if err := b.cfg.Client.List(ctx, records, client.MatchingFields{byHost: name}); err != nil {
		return err
	}
	for _, o := range records.Items {
		for _, r := range o.Spec.Runs {
			if r.Host != name {
				continue
			}
			away := false
			if r.State == recordv1alpha1.RunClosing {
				var err error
				if away, err = b.away(ctx, r); err != nil {
					return err
				}
			}
			if !away {
				return fmt.Errorf("host %s: run %s is not over yet, or its port not closed", name, r.Attachment)
			}
			if err := b.forget(ctx, o.Name, r); err != nil {
				return err
			}
		}
	}
	// The HostState first: as long as it is there, ReconcileHost makes a TunnelHost. If only that
	// is left, ReconcileHost deletes it.
	for _, o := range []client.Object{&dataplanev1alpha1.HostState{}, &dataplanev1alpha1.TunnelHost{}} {
		if err := b.cfg.Live.Get(ctx, client.ObjectKey{Name: name}, o); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if err := b.remove(ctx, o); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.signs, name)
	delete(b.closing, name)
	return nil
}

// AssessHosts says which hosts can take a VM, and notes them for the Commits of that cell.
func (b *Backend) AssessHosts(ctx context.Context, req *networkruntimev1alpha1.AssessHostsRequest) (*networkruntimev1alpha1.AssessHostsResponse, error) {
	if err := b.serves(ctx); err != nil {
		return nil, err
	}
	cell, table := req.GetCellUid(), map[string]string{}
	b.mu.Lock()
	broken := len(b.unreadable)
	b.mu.Unlock()
	resp := &networkruntimev1alpha1.AssessHostsResponse{}
	for _, h := range req.GetHosts() {
		table[h.GetHost().GetName()] = h.GetHost().GetUid()
		r := &corev1alpha1.HostReadiness{Host: h.GetHost(), ExclusionGuarantee: true, FenceIntegrityHealthy: broken == 0}
		var err error
		if r.ReadyReason, r.Message, err = b.readiness(ctx, cell, h.GetHost().GetName()); err != nil {
			return nil, b.unavailable(caller{cell: cell}, "reading the state of the hosts", err)
		}
		r.Ready = r.ReadyReason == ""
		if broken > 0 {
			r.Incidents = []*corev1alpha1.ProviderIncident{{Id: "undecodable-InterfaceRecord", Scope: scopeProvider}}
			r.Message = fmt.Sprintf("%d stored records cannot be decoded, so what they fence is unknown: the provider's log has their names. %s", broken, r.Message)
		}
		resp.Hosts = append(resp.Hosts, r)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.assessed[cell] = table
	return resp, nil
}

// readiness says why a host cannot take a VM; no reason: it can.
func (b *Backend) readiness(ctx context.Context, cell, host string) (reason, message string, err error) {
	name, known := b.hostName(cell, host)
	if !known {
		return ReasonUnknownHost, "the provider does not know this cell", nil
	}
	key := client.ObjectKey{Name: name}
	hs, th := &dataplanev1alpha1.HostState{}, &dataplanev1alpha1.TunnelHost{}
	if err := b.cfg.Client.Get(ctx, key, hs); err != nil {
		return ReasonUnknownHost, "the provider has nothing of this host yet", client.IgnoreNotFound(err)
	}
	if !b.contact(hs) {
		return ReasonNoContact, "the agent on the host gives no sign of life: does ectobase-ovn-node run there?", nil
	}
	if err := b.cfg.Client.Get(ctx, key, th); client.IgnoreNotFound(err) != nil {
		return "", "", err
	}
	switch {
	case th.Name == "":
		return ReasonNotReady, "the host has no tunnel address that is its own: " + hs.Status.Message, nil
	case len(th.Spec.DroppedFor) > 0:
		return ReasonDropped, "the other hosts do not talk to it until it has closed its old ports and is up to date", nil
	case !hs.Status.Ready:
		return ReasonNotReady, hs.Status.Message, nil
	case behind(hs):
		return ReasonBehind, "the host has not yet applied what changed while it was away", nil
	}
	return "", "", nil
}

// hostName is the name of a cell's host here.
func (b *Backend) hostName(cell, host string) (string, bool) {
	if cell == "" {
		return "", false
	}
	name, known := b.cfg.CellName(cell)
	return dataplane.HostName(name, host), known
}

// serves refuses calls while this process does not lead, or the hosts do not get anything yet
// (History), as after a restore.
func (b *Backend) serves(ctx context.Context) error {
	if err := b.leading(); err != nil {
		return status.Error(codes.Unavailable, err.Error())
	}
	if served, err := b.served(ctx); err != nil {
		return err
	} else if !served {
		return status.Error(codes.Unavailable, "the provider does not serve yet: it was restored just now")
	}
	return nil
}

func (b *Backend) served(ctx context.Context) (bool, error) {
	h, err := b.history(ctx)
	if err != nil {
		return false, status.Error(codes.Unavailable, "the provider cannot read its state")
	}
	return h != nil && h.Spec.Served, nil
}
