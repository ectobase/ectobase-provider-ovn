// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package fabric

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/eristatus"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkruntimev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkruntime/v1alpha1"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

const (
	active = corev1alpha1.GrantMode_GRANT_MODE_ACTIVE
	target = corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET
)

// world is a store with a backend, and hosts whose agents do what they are told, one step at a
// time. The cell "c" has the UID "cell".
type world struct {
	t     testing.TB
	c     client.Client
	clock *clocktesting.FakeClock
	b     *Backend
	hosts map[string]*agent
	// machines are those that central has.
	machines map[string]bool
}

func newWorld(t testing.TB, hosts ...string) *world {
	w := &world{t: t, c: store(t), clock: clocktesting.NewFakeClock(time.Unix(1e9, 0)), hosts: map[string]*agent{}, machines: map[string]bool{"v": true, "x": true}}
	must(t, w.c.Create(t.Context(), &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: "first", Served: true}}))
	w.lead()
	for i, h := range hosts {
		w.join(h, fmt.Sprintf("192.0.2.%d", i+1))
	}
	w.settle()
	for _, h := range hosts {
		if d := w.tunnel(h).Spec.DroppedFor; len(d) > 0 {
			t.Fatalf("host %s does not take part: %v", h, d)
		}
	}
	w.assess()
	return w
}

// lead starts another leader, which knows only what is in the store.
func (w *world) lead() {
	b, err := New(Config{Client: direct{w.c}, Live: w.c, Clock: w.clock, CellName: func(uid string) (string, bool) { return "c", uid == "cell" },
		Machines: func(context.Context) (map[string]bool, error) { return w.machines, nil }})
	must(w.t, err)
	w.b = b
	if len(w.hosts) > 0 {
		w.assess()
	}
}

func (w *world) assess() map[string]*corev1alpha1.HostReadiness {
	req := &networkruntimev1alpha1.AssessHostsRequest{CellUid: "cell"}
	for h := range w.hosts {
		req.Hosts = append(req.Hosts, &corev1alpha1.HostTarget{Host: &corev1alpha1.HostIncarnation{Name: h, Uid: h}})
	}
	resp, err := w.b.AssessHosts(w.t.Context(), req)
	if status.Code(err) == codes.Unavailable {
		return nil
	}
	must(w.t, err)
	out := map[string]*corev1alpha1.HostReadiness{}
	for _, r := range resp.GetHosts() {
		out[r.GetHost().GetName()] = r
	}
	return out
}

// join is a host that is in its cell: piece 8 makes the HostState.
func (w *world) join(name, address string) {
	w.hosts[name] = &agent{w: w, name: "c." + name, address: address, port: map[string]string{}, in: map[string]bool{}}
	must(w.t, w.c.Create(w.t.Context(), &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: "c." + name}}))
}

func (w *world) tunnel(h string) *dataplanev1alpha1.TunnelHost {
	th := &dataplanev1alpha1.TunnelHost{}
	must(w.t, w.c.Get(w.t.Context(), client.ObjectKey{Name: "c." + h}, th))
	return th
}

func (w *world) reconcile(h string) time.Duration {
	w.t.Helper()
	after, err := w.b.ReconcileHost(w.t.Context(), "c."+h)
	must(w.t, err)
	return after
}

// settle lets all hosts that can do all that there is to do.
func (w *world) settle() {
	w.t.Helper()
	for range 4 {
		for h := range w.hosts {
			w.reconcile(h)
		}
		for _, a := range w.hosts {
			a.close()
			a.apply()
			a.say()
		}
	}
	for h := range w.hosts {
		w.reconcile(h)
	}
}

// record is what the store has of a Machine's interface eth0.
func (w *world) record(machine string) *entry {
	e, err := w.b.read(w.t.Context(), machine+".eth0")
	must(w.t, err)
	return e
}

// place is where the network interface is: the attachment, or "".
func (w *world) place(nic string) string {
	ep, err := w.b.endpoint(w.t.Context(), types.UID(nic))
	must(w.t, err)
	if ep == nil || ep.Spec.Place == nil {
		return ""
	}
	return ep.Spec.Place.Attachment
}

// agent is a host, as piece 7 will be. port has each attachment that it knows: "tap", "open"
// or "closed", which is for good.
type agent struct {
	w             *world
	name, address string
	port          map[string]string
	// silent: nobody hears of it, and it hears of nothing. Its ports stay as they are.
	// stuck: OVN does not work, but a tap can still be closed.
	silent, stuck bool
	// in are the hosts that it takes packets from, and applied is the version of that.
	in      map[string]bool
	applied *dataplanev1alpha1.Version
	closed  []string
}

func (a *agent) state() *dataplanev1alpha1.HostState {
	hs := &dataplanev1alpha1.HostState{}
	if err := a.w.c.Get(a.w.t.Context(), client.ObjectKey{Name: a.name}, hs); client.IgnoreNotFound(err) != nil {
		must(a.w.t, err)
	}
	return hs
}

// close follows the orders. What it has no port for is closed too.
func (a *agent) close() {
	if a.silent {
		return
	}
	a.closed = nil
	for _, id := range a.state().Spec.Close {
		a.port[id] = "closed"
		a.closed = append(a.closed, id)
	}
}

// apply puts the state into effect, as it is now.
func (a *agent) apply() {
	if a.silent || a.stuck {
		return
	}
	ctx, t := a.w.t.Context(), a.w.t
	h := &recordv1alpha1.History{}
	must(t, a.w.c.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h))
	if !h.Spec.Served {
		return
	}
	hosts, eps := &dataplanev1alpha1.TunnelHostList{}, &dataplanev1alpha1.EndpointList{}
	must(t, a.w.c.List(ctx, hosts))
	must(t, a.w.c.List(ctx, eps))
	a.in = map[string]bool{}
	isNew := false
	for _, th := range hosts.Items {
		a.in[th.Name] = len(th.Spec.DroppedFor) == 0
		isNew = isNew || th.Name == a.name && slices.Contains(th.Spec.DroppedFor, string(a.state().UID))
	}
	named := map[string]bool{}
	for _, ep := range eps.Items {
		if p := ep.Spec.Place; p != nil && p.Host == a.name {
			if named[p.Attachment] = true; a.port[p.Attachment] == "tap" {
				a.port[p.Attachment] = "open"
			}
		}
	}
	// A state in which it is new: it closes what that does not name. It must not go by its orders
	// for that, as they are another object, and may come later. The real one does so whenever it is
	// dropped. Here it does only what the backend relies on, or that would hide a mistake there.
	if isNew {
		for id, p := range a.port {
			if p == "open" && !named[id] {
				a.port[id] = "tap" // not for good: that is only for an order
			}
		}
	}
	// The older of the two lists.
	a.applied = &dataplanev1alpha1.Version{History: h.Spec.ID, ResourceVersion: hosts.ResourceVersion}
}

// say writes the status: a sign of life, with all that the host has to say.
func (a *agent) say() {
	if a.silent {
		return
	}
	hs := a.state()
	if hs.Name == "" {
		return
	}
	hs.Status = dataplanev1alpha1.HostStateStatus{RenewTime: metav1.NewMicroTime(a.w.clock.Now()), TunnelAddress: a.address, Applied: a.applied, Ready: !a.stuck}
	for _, id := range a.closed {
		if slices.Contains(hs.Spec.Close, id) {
			hs.Status.Closed = append(hs.Status.Closed, id)
		}
	}
	must(a.w.t, a.w.c.Status().Update(a.w.t.Context(), hs))
}

// vm is a Machine with one interface, that has a network interface, delegated to the cell.
type vm struct {
	w         *world
	name, nic string
}

func (w *world) vm(name, nic string) vm {
	w.t.Helper()
	v := vm{w, name, nic}
	must(w.t, v.delegate(v.delegation()))
	return v
}

func (v vm) delegation() *corev1alpha1.Delegation {
	return &corev1alpha1.Delegation{AssignmentUid: v.name, CellUid: "cell", BaseAttachmentId: v.name, BaseEpoch: 1, UpToEpoch: 1000, Context: v.context()}
}

func (v vm) delegate(d *corev1alpha1.Delegation) error {
	_, err := v.w.b.Delegate(v.w.t.Context(), &networkruntimev1alpha1.DelegateRequest{Subject: v.subject(), Delegation: d})
	return err
}

func (v vm) subject() *corev1alpha1.NetworkSubject {
	return &corev1alpha1.NetworkSubject{MachineId: v.name, Interface: "eth0"}
}

func (v vm) network() ovncontext.Context {
	return ovncontext.Context{
		Namespace: "default",
		VPC:       ovncontext.Numbered{UID: "vpc", Number: 1000000, Name: "main"},
		Subnet:    ovncontext.Subnet{Numbered: ovncontext.Numbered{UID: "subnet", Number: 1000001, Name: "web"}, IPv4: "10.0.0.0/16"},
		Interface: ovncontext.Numbered{UID: types.UID(v.nic), Number: 2, Name: v.nic},
		Addresses: []ovncontext.Address{{Name: v.nic, Address: "10.0.1.5"}},
	}
}

func (v vm) context() []byte {
	b, err := v.network().Encode()
	must(v.w.t, err)
	return b
}

func (v vm) ref() *corev1alpha1.DelegationRef {
	return &corev1alpha1.DelegationRef{AssignmentUid: v.name, CellUid: "cell"}
}

func (v vm) id(epoch int64) string { return fmt.Sprintf("%s.%d", v.name, epoch) }

// attach is what the host does first: a port that is closed.
func (v vm) attach(epoch int64, host string) {
	if a := v.w.hosts[host]; a.port[v.id(epoch)] == "" {
		a.port[v.id(epoch)] = "tap"
	}
}

func (v vm) commit(epoch int64, host string, mode corev1alpha1.GrantMode) error {
	v.attach(epoch, host)
	_, err := v.w.b.Commit(v.w.t.Context(), &networkruntimev1alpha1.CommitRequest{AttachmentId: v.id(epoch), Subject: v.subject(), Epoch: epoch, Mode: mode,
		Context: v.context(), Host: &corev1alpha1.HostIncarnation{Name: host, Uid: host}, Delegation: v.ref()})
	return err
}

func (v vm) promote(epoch int64) error {
	_, err := v.w.b.Promote(v.w.t.Context(), &networkruntimev1alpha1.PromoteRequest{AttachmentId: v.id(epoch), Subject: v.subject(), Epoch: epoch, Delegation: v.ref()})
	return err
}

func (v vm) withdraw(epoch int64) error {
	_, err := v.w.b.Withdraw(v.w.t.Context(), &networkruntimev1alpha1.WithdrawRequest{AttachmentId: v.id(epoch), Subject: v.subject(), Epoch: epoch, Delegation: v.ref()})
	return err
}

func (v vm) fence(upTo int64) error {
	_, err := v.w.b.Fence(v.w.t.Context(), &networkruntimev1alpha1.FenceRequest{Subject: v.subject(), UpToEpoch: upTo, Delegation: v.ref()})
	return err
}

// later is the answer to a call that has to be made again.
func later(t testing.TB, err error, what string) {
	t.Helper()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("%s: %v, want Unavailable", what, err)
	}
}

func refused(t testing.TB, err error, reason, what string) {
	t.Helper()
	if eristatus.Reason(err) != reason {
		t.Fatalf("%s: %v, want %s", what, err, reason)
	}
}

// endOf is central's release of all that the cell had of v.
func endOf(v vm) *networkruntimev1alpha1.WithdrawRequest {
	return &networkruntimev1alpha1.WithdrawRequest{AttachmentId: v.name, Subject: v.subject(), Epoch: 1, EndsDelegation: &corev1alpha1.EndedDelegation{AssignmentUid: v.name, UpToEpoch: 1000}}
}
