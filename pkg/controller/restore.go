// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	"github.com/ectobase/ectobase/eri/subject"
	"github.com/ectobase/ectobase/pkg/networkprovider"
	"github.com/ectobase/ectobase/pkg/providercell"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/claims"
	"github.com/ectobase/ectobase-provider-ovn/pkg/fabric"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
)

// askCell is how long a cell has for an answer.
const askCell = 10 * time.Second

// restore gets the state right before anything is served: after `ectobase-ovn-controller restored`,
// and at the very first start, when there is nothing. A backup is behind, so what counts is what
// central and the cells say. It asks all cells. Only an operator can say that one is gone, in the
// History, which names those that did not answer.
type restore struct {
	c       client.Client // of our own API
	live    client.Reader
	central client.Reader
	claims  *claims.Claims
	// cell connects to a cell.
	cell   func(context.Context, *computev1alpha1.ComputeCell) (client.Reader, error)
	reopen func(context.Context, []fabric.Found) ([]fabric.Held, error)
	plugin string
	mtu    int32
	log    *slog.Logger
}

// run returns once the state is served, or ctx is done.
func (r *restore) run(ctx context.Context) error {
	var found []fabric.Found
	for {
		served, err := r.step(ctx, &found)
		if served {
			return nil
		}
		r.log.Warn("nothing is served yet", "reason", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (r *restore) step(ctx context.Context, found *[]fabric.Found) (served bool, err error) {
	h, there, err := get(ctx, r.live, "", recordv1alpha1.HistoryName, &recordv1alpha1.History{})
	switch {
	case err != nil:
		return false, err
	case !there:
		h = &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: string(uuid.NewUUID())}}
		if err := r.c.Create(ctx, h); err != nil {
			return false, err
		}
	case h.Spec.Served:
		return true, nil
	}
	if *found == nil {
		s, silent, err := r.ask(ctx, h.Spec.GoneCells)
		if err != nil {
			return false, err
		}
		if !slices.Equal(h.Spec.WaitsFor, silent) {
			h.Spec.WaitsFor = silent
			if err := r.c.Update(ctx, h); err != nil {
				return false, err
			}
		}
		if len(silent) > 0 {
			return false, fmt.Errorf("these cells did not say which VMs run there: %v. If one is gone for good, add it to spec.goneCells of the History", silent)
		}
		if err := r.rebuild(ctx, s); err != nil {
			return false, err
		}
		*found = s.found(r.plugin, r.log)
	}
	// Held is in the log already. The user sees it at the NetworkInterface (OffNetwork).
	if _, err := r.reopen(ctx, *found); err != nil {
		return false, err
	}
	return true, nil
}

// said is what central and the cells say.
type said struct {
	bases  []runtimev1alpha1.NetworkAttachment // central's grants that have a context
	byUID  map[types.UID]*runtimev1alpha1.NetworkAttachment
	runs   []run
	fences []runtimev1alpha1.Fence
}

// run is a grant in a cell that is bound to a host.
type run struct {
	runtimev1alpha1.NetworkAttachment
	host string // the name of its TunnelHost
}

// ask reads all of it, and names the cells that did not answer.
func (r *restore) ask(ctx context.Context, goneCells []string) (*said, []string, error) {
	s := &said{}
	bases, fences, err := r.of(ctx, r.central)
	if err != nil {
		return nil, nil, fmt.Errorf("asking central: %w", err)
	}
	for _, g := range bases {
		if g.Spec.Delegation != nil && g.Spec.CellRef != nil && len(g.Status.Context) > 0 {
			s.bases = append(s.bases, g)
		}
	}
	s.fences = fences
	cells := &computev1alpha1.ComputeCellList{}
	if err := r.central.List(ctx, cells); err != nil {
		return nil, nil, fmt.Errorf("asking central for the cells: %w", err)
	}
	silent := []string(nil)
	var mu sync.Mutex
	var all sync.WaitGroup
	for i := range cells.Items {
		cell := &cells.Items[i]
		if computev1alpha1.RetiredAndEmpty(cell) || cell.Spec.Revoked || slices.Contains(goneCells, cell.Name) ||
			cell.Status.Endpoint == nil && len(cell.Status.Hosts) == 0 { // it never joined
			continue
		}
		all.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, askCell)
			defer cancel()
			c, err := r.cell(ctx, cell)
			var grants []runtimev1alpha1.NetworkAttachment
			var fences []runtimev1alpha1.Fence
			if err == nil {
				grants, fences, err = r.of(ctx, c)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				r.log.Error("a cell did not say which VMs run there", "cell", cell.Name, "error", err)
				silent = append(silent, cell.Name)
				return
			}
			s.fences = append(s.fences, fences...)
			for _, g := range grants {
				if g.Spec.AssignmentRef != nil && networkprovider.Bound(&g) {
					s.runs = append(s.runs, run{g, dataplane.HostName(cell.Name, g.Status.HostBinding.HostRef.Name)})
				}
			}
		})
	}
	all.Wait()
	slices.Sort(silent)
	slices.SortFunc(s.bases, func(a, b runtimev1alpha1.NetworkAttachment) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.UID, b.UID))
	})
	s.index()
	return s, silent, nil
}

func (s *said) index() {
	s.byUID = map[types.UID]*runtimev1alpha1.NetworkAttachment{}
	for i := range s.bases {
		s.byUID[s.bases[i].UID] = &s.bases[i]
	}
}

func (r *restore) of(ctx context.Context, c client.Reader) ([]runtimev1alpha1.NetworkAttachment, []runtimev1alpha1.Fence, error) {
	grants, fences := &runtimev1alpha1.NetworkAttachmentList{}, &runtimev1alpha1.FenceList{}
	err := c.List(ctx, grants, client.MatchingLabels{runtimev1alpha1.LabelProvider: r.plugin})
	if err == nil { // no label says whose they are, and there are few
		err = c.List(ctx, fences)
	}
	return grants.Items, fences.Items, err
}

// rebuild makes what the VMs need: each one that central gave to a cell, also to one that is
// called gone. It needs no object of a user. What is wrong with one VM holds only that.
func (r *restore) rebuild(ctx context.Context, s *said) error {
	states := &dataplanev1alpha1.VPCStateList{}
	if err := r.live.List(ctx, states); err != nil {
		return err
	}
	owners, vpcs := map[string]string{}, map[types.UID]*dataplanev1alpha1.VPCStateSpec{}
	put := func(scope string, owner, object, value string) (bool, error) {
		k := scope + "/" + value
		if has, taken := owners[k]; taken {
			return has == owner, nil
		}
		owners[k] = owner
		return true, r.claims.Put(ctx, scope, owner, object, value)
	}
	for _, g := range s.bases {
		c, err := ovncontext.Decode(g.Status.Context)
		if err != nil {
			r.log.Error("the context of a grant cannot be read, so nothing of it is claimed", "grant", client.ObjectKeyFromObject(&g), "error", err)
			continue
		}
		type claim struct{ scope, owner, object, value string }
		is := func(kind, name string) string {
			return objectKey(kind, types.NamespacedName{Namespace: c.Namespace, Name: name})
		}
		number := func(scope, kind string, n ovncontext.Numbered) claim {
			return claim{scope, string(n.UID), is(kind, n.Name), strconv.Itoa(int(n.Number))}
		}
		all := []claim{number(record.ScopeNumbers, kindVPC, c.VPC), number(record.ScopeNumbers, kindSubnet, c.Subnet.Numbered), number(record.PortScope(c.Subnet.UID), kindInterface, c.Interface)}
		for _, a := range c.Addresses {
			// The attachment does not have the UID of its IPAddress. One that has to be made again finds
			// its claim by the object.
			owner := is(kindAddress, a.Name)
			o, there, err := get(ctx, r.live, c.Namespace, a.Name, &ovnv1alpha1.IPAddress{})
			if err != nil {
				return err
			}
			if there && o.Status.Address == a.Address {
				owner = string(o.UID)
			}
			all = append(all, claim{record.AddressScope(c.Subnet.UID), owner, is(kindAddress, a.Name), a.Address})
		}
		for _, x := range all {
			mine, err := put(x.scope, x.owner, x.object, x.value)
			if err != nil {
				return err
			}
			if !mine {
				r.log.Error("two VMs have the same address or number; the first one keeps the claim", "grant", client.ObjectKeyFromObject(&g), "scope", x.scope, "value", x.value)
			}
		}
		v := vpcs[c.VPC.UID]
		if v == nil {
			v = &dataplanev1alpha1.VPCStateSpec{Number: c.VPC.Number}
			vpcs[c.VPC.UID] = v
		}
		if find(v.Subnets, func(s dataplanev1alpha1.SubnetState) bool { return s.UID == c.Subnet.UID }) == nil {
			v.Subnets = append(v.Subnets, dataplanev1alpha1.SubnetState{UID: c.Subnet.UID, Number: c.Subnet.Number, IPv4: c.Subnet.IPv4, IPv6: c.Subnet.IPv6})
		}
	}
	if err := r.vpcs(ctx, states.Items, vpcs, owners); err != nil {
		return err
	}
	if err := r.balancers(ctx, owners); err != nil {
		return err
	}
	return r.hosts(ctx, s)
}

// balancers takes back what load balancers of the backup have, where a VM has the address by now: else the
// hosts would send what is for the VM to the load balancer. A LoadBalancer whose own address it is says so in
// Ready (Taken). One that only checked its targets from there gets another address for that.
func (r *restore) balancers(ctx context.Context, owners map[string]string) error {
	owner := func(subnet types.UID, address string) string { return owners[record.AddressScope(subnet)+"/"+address] }
	taken := func(subnet types.UID, address string) bool { return owner(subnet, address) != "" }
	states := &dataplanev1alpha1.BalancerStateList{}
	if err := r.live.List(ctx, states); err != nil {
		return err
	}
	for i := range states.Items {
		s := &states.Items[i]
		if slices.ContainsFunc(append(slices.Clone(s.Spec.Sources), dataplanev1alpha1.CheckSource{Subnet: s.Spec.Subnet, Addresses: s.Spec.Addresses}), func(x dataplanev1alpha1.CheckSource) bool {
			return slices.ContainsFunc(x.Addresses, func(a string) bool { return taken(x.Subnet, a) })
		}) {
			if err := client.IgnoreNotFound(r.c.Delete(ctx, s)); err != nil {
				return err
			}
		}
	}
	subnets, addresses := &ovnv1alpha1.SubnetList{}, &ovnv1alpha1.IPAddressList{}
	if err := errors.Join(r.live.List(ctx, subnets), r.live.List(ctx, addresses)); err != nil {
		return err
	}
	ids := map[client.ObjectKey]types.UID{}
	for _, s := range subnets.Items {
		ids[client.ObjectKeyFromObject(&s)] = s.Status.ID
	}
	for i := range addresses.Items {
		a := &addresses.Items[i]
		vm := owner(ids[client.ObjectKey{Namespace: a.Namespace, Name: a.Spec.SubnetRef.Name}], a.Status.Address)
		if vm == "" {
			continue
		}
		if u := a.Status.UsedBy; u != nil && u.Kind == kindBalancer {
			// Not left to the controllers: until they come to it, the load balancer would take it once more.
			if vm == string(a.UID) {
				a.Status.UsedBy = nil // the VM has this very IPAddress
			} else if err := ready(&a.Status.Conditions, a.Generation, because(reasonTaken, "%s: a VM has it", a.Status.Address)); err != nil {
				return err
			}
			if err := r.c.Status().Update(ctx, a); err != nil {
				return err
			}
		}
		if !forChecks(a) {
			continue
		}
		a.Finalizers = nil // its Subnet is there, and would keep it
		if err := r.c.Update(ctx, a); err != nil {
			return err
		}
		if err := client.IgnoreNotFound(r.c.Delete(ctx, a)); err != nil {
			return err
		}
	}
	return nil
}

// vpcs makes the VPCStates of the VMs. One of the backup, or a subnet in it, whose number a VM has
// for another one by now is gone, or gets another number later: nobody uses it.
func (r *restore) vpcs(ctx context.Context, states []dataplanev1alpha1.VPCState, want map[types.UID]*dataplanev1alpha1.VPCStateSpec, owners map[string]string) error {
	others := func(id types.UID, number int32) bool {
		o, taken := owners[record.ScopeNumbers+"/"+strconv.Itoa(int(number))]
		return taken && o != string(id)
	}
	write := func(s *dataplanev1alpha1.VPCState, err error) error {
		if apierrors.IsInvalid(err) {
			r.log.Error("the VPC of VMs that run is refused; they lose their network", "vpc", s.Name, "error", err)
			return nil
		}
		return err
	}
	for i := range states {
		s := &states[i]
		id, before := types.UID(s.Name), s.DeepCopy()
		w := want[id]
		if w == nil {
			w = &dataplanev1alpha1.VPCStateSpec{Number: s.Spec.Number}
		}
		subnets, anew := slices.Clone(w.Subnets), s.Spec.Number != w.Number
		for _, e := range s.Spec.Subnets {
			if x := find(w.Subnets, func(x dataplanev1alpha1.SubnetState) bool { return x.UID == e.UID }); x != nil {
				anew = anew || *x != e
			} else if !others(e.UID, e.Number) && !slices.ContainsFunc(w.Subnets, func(x dataplanev1alpha1.SubnetState) bool { return overlap(x, e) }) {
				subnets = append(subnets, e)
			}
		}
		switch {
		case others(id, s.Spec.Number) && want[id] == nil:
			if err := r.c.Delete(ctx, s); err != nil {
				return err
			}
		case anew: // neither its number nor an entry changes
			w.NAT = s.Spec.NAT
			if err := r.c.Delete(ctx, s); err != nil {
				return err
			}
			continue
		default:
			if s.Spec.Subnets = subnets; !equality.Semantic.DeepEqual(before.Spec, s.Spec) {
				if err := write(s, r.c.Update(ctx, s)); err != nil {
					return err
				}
			}
		}
		delete(want, id)
	}
	for _, id := range slices.Sorted(maps.Keys(want)) {
		s := &dataplanev1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(id)}, Spec: *want[id]}
		s.Spec.MTU = r.mtu
		if err := write(s, r.c.Create(ctx, s)); err != nil {
			return err
		}
	}
	return nil
}

func overlap(a, b dataplanev1alpha1.SubnetState) bool {
	return ovn.Overlap(ovn.SubnetSpec{IPv4: a.IPv4, IPv6: a.IPv6}, ovn.SubnetSpec{IPv4: b.IPv4, IPv6: b.IPv6})
}

// hosts makes the HostState of each host that has a VM, and lets it read the VPCs of its VMs:
// without that it would take them off as soon as it is served.
func (r *restore) hosts(ctx context.Context, s *said) error {
	of := map[string]map[types.UID]bool{}
	for _, x := range s.runs {
		c, err := s.network(&x)
		if err != nil {
			continue
		}
		if of[x.host] == nil {
			of[x.host] = map[types.UID]bool{}
		}
		of[x.host][c.VPC.UID] = true
	}
	for _, name := range slices.Sorted(maps.Keys(of)) {
		h, there, err := get(ctx, r.live, "", name, &dataplanev1alpha1.HostState{})
		if err != nil {
			return err
		}
		before := h.DeepCopy()
		for _, id := range h.Spec.VPCs {
			of[name][id] = true
		}
		h.Name, h.Spec.VPCs = name, slices.Sorted(maps.Keys(of[name]))
		switch {
		case !there:
			err = r.c.Create(ctx, h)
		case !equality.Semantic.DeepEqual(before.Spec.VPCs, h.Spec.VPCs):
			err = r.c.Patch(ctx, h, client.MergeFrom(before))
		}
		if apierrors.IsInvalid(err) {
			r.log.Error("a host cannot be on record", "host", name, "error", err)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// base is central's grant that a run comes from.
func (s *said) base(x *run) *runtimev1alpha1.NetworkAttachment {
	return s.byUID[x.Spec.AssignmentRef.GrantUID]
}

// network is what a run has: by central's grant, which its cell only copies.
func (s *said) network(x *run) (ovncontext.Context, error) {
	from := x.Status.Context
	if g := s.base(x); g != nil {
		from = g.Status.Context
	}
	return ovncontext.Decode(from)
}

// found is all of it by interface, for the backend.
func (s *said) found(plugin string, log *slog.Logger) []fabric.Found {
	type key struct{ machine, iface string }
	type parts struct {
		bases []*runtimev1alpha1.NetworkAttachment
		runs  []*run
		ends  []end
		upTo  int64
	}
	all := map[key]*parts{}
	at := func(machine, iface string) *parts {
		k := key{machine, iface}
		if all[k] == nil {
			all[k] = &parts{}
		}
		return all[k]
	}
	of := func(g *runtimev1alpha1.NetworkAttachment) *parts {
		return at(g.Labels[runtimev1alpha1.LabelMachineUID], g.Spec.Interface)
	}
	for i := range s.bases {
		p := of(&s.bases[i])
		p.bases = append(p.bases, &s.bases[i])
	}
	for i := range s.runs {
		p := of(&s.runs[i].NetworkAttachment)
		p.runs = append(p.runs, &s.runs[i])
	}
	for i := range s.fences {
		for _, q := range networkprovider.FenceRequests(&s.fences[i], plugin) {
			p := at(q.GetSubject().GetMachineId(), q.GetSubject().GetInterface())
			if e := q.GetEndsDelegation(); e != nil {
				p.ends = append(p.ends, end{e.GetAssignmentUid(), e.GetUpToEpoch()})
			} else {
				p.upTo = max(p.upTo, q.GetUpToEpoch())
			}
		}
	}
	found := []fabric.Found{}
	for _, k := range slices.SortedFunc(maps.Keys(all), func(a, b key) int { return cmp.Or(cmp.Compare(a.machine, b.machine), cmp.Compare(a.iface, b.iface)) }) {
		p := all[k]
		f := fabric.Found{MachineID: k.machine, Interface: k.iface}
		active := map[string]bool{} // the assignments that have, or are to have, the active run
		for _, x := range p.runs {
			c, err := s.network(x)
			if err != nil {
				log.Error("the context of a run cannot be read", "grant", client.ObjectKeyFromObject(x), "error", err)
			}
			r := fabric.FoundRun{Attachment: x.BackendAttachmentID(), Epoch: x.Spec.Epoch, Host: x.host, Network: c, State: recordv1alpha1.RunTarget,
				Over: gone(x) || s.base(x) == nil}
			if x.Spec.Mode == runtimev1alpha1.GrantModeActive {
				r.State = recordv1alpha1.RunPlaced
				active[string(x.Spec.AssignmentRef.UID)] = true
			}
			f.Runs = append(f.Runs, r)
		}
		var ranges []given
		for _, g := range p.bases {
			q, err := networkprovider.DelegateRequest(g)
			if err != nil {
				log.Error("a grant of central delegates nothing", "grant", client.ObjectKeyFromObject(g), "error", err)
				continue
			}
			d, err := stateOf(q.GetDelegation())
			if err != nil {
				log.Error("what a grant of central delegates cannot be", "grant", client.ObjectKeyFromObject(g), "error", err)
				continue
			}
			ranges = append(ranges, given{DelegationState: *d, from: q.GetDelegation().GetHandoverFromAssignmentUid(), withdrawn: g.Spec.Delegation.Withdrawn})
		}
		f.Delegation, f.Prepared, f.FencedUpTo = delegations(ranges, active, p.ends)
		f.FencedUpTo = max(f.FencedUpTo, p.upTo)
		found = append(found, f)
	}
	return found
}

// given is a range of epochs that central gave to a cell, and end the end of one, by a Fence.
type given struct {
	subject.DelegationState
	from      string // the assignment beside which it was only prepared
	withdrawn bool
}

type end struct {
	assignment string
	upTo       int64
}

// stateOf is what is on record of a delegation.
func stateOf(d *corev1alpha1.Delegation) (*subject.DelegationState, error) {
	r, err := subject.LoadRecord("", nil)
	if err != nil {
		return nil, err
	}
	alone := proto.Clone(d).(*corev1alpha1.Delegation)
	alone.HandoverFromAssignmentUid = ""
	if err := r.Delegate(alone); err != nil {
		return nil, err
	}
	return r.State().Delegation, nil
}

// delegations says which of the ranges is valid, and which only prepared, and up to where all is
// cut off. A prepared one is the valid one once its cell has the active run.
func delegations(ranges []given, active map[string]bool, ends []end) (valid, prepared *subject.DelegationState, fencedUpTo int64) {
	slices.SortFunc(ranges, func(a, b given) int { return cmp.Compare(a.BaseEpoch, b.BaseEpoch) })
	for i := range ranges {
		d := &ranges[i]
		if d.from == "" || active[d.AssignmentUID] {
			valid, prepared = &d.DelegationState, nil
			continue
		}
		if valid == nil || valid.AssignmentUID != d.from {
			// The one that it was to take over from has ended.
			valid = &subject.DelegationState{AssignmentUID: d.from, UpToEpoch: d.BaseEpoch - 1, Ended: true}
		}
		prepared = &d.DelegationState
		prepared.Ended = d.withdrawn
	}
	for _, e := range ends {
		switch {
		case prepared != nil && e.assignment == prepared.AssignmentUID:
			prepared.Ended = true
		case valid != nil && e.assignment != valid.AssignmentUID && e.upTo > valid.UpToEpoch:
			// A later one that was only prepared: it ended alone, and who is below it stays.
			if prepared == nil {
				prepared = &subject.DelegationState{AssignmentUID: e.assignment, UpToEpoch: e.upTo, Ended: true}
			}
		default:
			fencedUpTo = max(fencedUpTo, e.upTo)
			if valid != nil && e.assignment == valid.AssignmentUID {
				valid.Ended = true
			}
		}
	}
	return valid, prepared, fencedUpTo
}

// connectCell connects to a cell of central, for the restore.
func connectCell(cells *providercell.Cells, scheme *runtime.Scheme) func(context.Context, *computev1alpha1.ComputeCell) (client.Reader, error) {
	return func(ctx context.Context, cell *computev1alpha1.ComputeCell) (client.Reader, error) {
		if cell.Status.Endpoint == nil {
			return nil, errors.New("central does not know where its API is")
		}
		cfg, err := cellConfig(cells, scheme, providercell.Cell{Name: cell.Name, UID: cell.UID, Server: cell.Status.Endpoint.Server, CABundle: cell.Status.Endpoint.CABundle})(ctx)
		if err != nil {
			return nil, err
		}
		return client.New(cfg, client.Options{Scheme: scheme})
	}
}
