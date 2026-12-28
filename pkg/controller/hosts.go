// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	"github.com/ectobase/ectobase/pkg/providercell"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// byCell finds the HostStates of a cell by its name.
const byCell = "cell"

func cellOf(o client.Object) []string {
	cell, _, ok := dataplane.SplitHostName(o.GetName())
	if !ok {
		return nil
	}
	return []string{cell}
}

// hosts makes and ends what the provider has of each host, and of each cell.
type hosts struct {
	c       client.Client // of our own API
	central client.Reader
	grants  *grants
	cells   *providercell.Cells
	// forget is fabric.Backend.ForgetHost.
	forget func(ctx context.Context, name string) error
	log    *slog.Logger
}

// reconcileCell makes a HostState for each host that central has of a cell, and forgets the others.
// Central has that list from the cell, and keeps it while the cell does not answer: so no host is
// forgotten for that. It has no other word on a host, and the cell does not show us its Hosts.
func (h *hosts) reconcileCell(ctx context.Context, name string) (time.Duration, error) {
	cell, there, err := get(ctx, h.central, "", name, &computev1alpha1.ComputeCell{})
	if err != nil {
		return 0, err
	}
	var errs []error
	names := sets.New[string]()
	if there {
		for _, host := range cell.Status.Hosts {
			names.Insert(dataplane.HostName(name, host.Name))
		}
		errs = append(errs, h.cellCA(ctx, cell))
	} else {
		errs = append(errs, client.IgnoreNotFound(h.c.Delete(ctx, &recordv1alpha1.ClientCA{ObjectMeta: metav1.ObjectMeta{Name: record.CellCA(name)}})))
	}
	l := &dataplanev1alpha1.HostStateList{}
	if err := h.c.List(ctx, l, client.MatchingFields{byCell: name}); err != nil {
		return 0, errors.Join(append(errs, err)...)
	}
	after := time.Duration(0)
	for _, s := range l.Items {
		if names.Has(s.Name) {
			names.Delete(s.Name)
			continue
		}
		if err := h.forget(ctx, s.Name); err != nil {
			h.log.Info("a host is gone, and what the provider has of it stays for now", "host", s.Name, "reason", err)
			after = again
		}
	}
	for _, name := range sets.List(names) {
		if err := h.c.Create(ctx, &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: name}}); client.IgnoreAlreadyExists(err) != nil {
			errs = append(errs, fmt.Errorf("host %s: %w", name, err))
		}
	}
	if there && after == 0 && len(errs) > 0 && errors.Is(errs[0], errNotYet) {
		errs, after = errs[1:], again
	}
	return after, errors.Join(errs...)
}

// cellCA lets in the hosts of a cell. The library says which CAs are the cell's own: one that has
// the CA of another cell is not served.
func (h *hosts) cellCA(ctx context.Context, cell *computev1alpha1.ComputeCell) error {
	if cell.Status.Endpoint == nil {
		return nil
	}
	known, _ := h.cells.Known()
	k := find(known, func(k providercell.Cell) bool { return k.UID == cell.UID })
	if k == nil || !slices.Equal(k.CABundle, cell.Status.Endpoint.CABundle) {
		return errNotYet
	}
	return h.putCA(ctx, record.CellCA(cell.Name), recordv1alpha1.ClientCASpec{Cell: cell.Name, CABundle: k.CABundle})
}

func (h *hosts) putCA(ctx context.Context, name string, want recordv1alpha1.ClientCASpec) error {
	ca, there, err := get(ctx, h.c, "", name, &recordv1alpha1.ClientCA{})
	switch {
	case err != nil:
		return err
	case !there:
		return h.c.Create(ctx, &recordv1alpha1.ClientCA{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: want})
	case equality.Semantic.DeepEqual(ca.Spec, want):
		return nil
	}
	ca.Spec = want
	return h.c.Update(ctx, ca)
}

// frontProxy lets in central's API server, by what every API server behind it reads.
func (h *hosts) frontProxy(ctx context.Context) error {
	cm := &corev1.ConfigMap{}
	if err := h.central.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: "extension-apiserver-authentication"}, cm); err != nil {
		return err
	}
	spec := recordv1alpha1.ClientCASpec{CABundle: []byte(cm.Data["requestheader-client-ca-file"])}
	if len(spec.CABundle) == 0 {
		return errors.New("central's API server has no CA for its front proxy (--requestheader-client-ca-file)")
	}
	if s := cm.Data["requestheader-allowed-names"]; s != "" {
		if err := json.Unmarshal([]byte(s), &spec.Names); err != nil {
			return fmt.Errorf("requestheader-allowed-names: %w", err)
		}
	}
	return h.putCA(ctx, record.FrontProxy, spec)
}

// reconcileVPCs lets a host read the VPCs in which it has a VM or gets one: those of the grants that
// are bound to it. While its cell did not say which there are, none is taken away.
func (h *hosts) reconcileVPCs(ctx context.Context, host string) error {
	s := &dataplanev1alpha1.HostState{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: host}, s); err != nil {
		return client.IgnoreNotFound(err) // its first event brings it here again
	}
	want := sets.New[types.UID]()
	for _, g := range h.grants.using(hostKey(host)) {
		if g.network != nil {
			want.Insert(g.network.VPC.UID)
		}
	}
	name, _, _ := strings.Cut(host, ".")
	known, _ := h.cells.Known()
	if k := find(known, func(k providercell.Cell) bool { return k.Name == name }); k == nil || !h.grants.known(string(k.UID)) {
		want.Insert(s.Spec.VPCs...)
	}
	if want.Equal(sets.New(s.Spec.VPCs...)) {
		return nil
	}
	return h.setVPCs(ctx, s, sets.List(want))
}

// cellName is the name of a cell that the provider knows, "" if it does not.
func (h *hosts) cellName(uid types.UID) string {
	known, _ := h.cells.Known()
	if k := find(known, func(k providercell.Cell) bool { return k.UID == uid }); k != nil {
		return k.Name
	}
	return ""
}

// setVPCs writes only that field: the order to close ports is of the backend (fabric).
func (h *hosts) setVPCs(ctx context.Context, s *dataplanev1alpha1.HostState, vpcs []types.UID) error {
	before := s.DeepCopy()
	s.Spec.VPCs = vpcs
	return h.c.Patch(ctx, s, client.MergeFrom(before))
}

// catchUp tells a host that it gets a VM only once it applied v (claims.Config.CatchUp).
func (h *hosts) catchUp(ctx context.Context, host string, v dataplanev1alpha1.Version) error {
	s := &dataplanev1alpha1.HostState{}
	if err := h.c.Get(ctx, client.ObjectKey{Name: host}, s); err != nil {
		return client.IgnoreNotFound(err)
	}
	if has := s.Spec.CatchUp; has != nil && has.History == v.History {
		if n, err := resourceversion.CompareResourceVersion(has.ResourceVersion, v.ResourceVersion); err == nil && n >= 0 {
			return nil
		}
	}
	before := s.DeepCopy()
	s.Spec.CatchUp = &v
	err := h.c.Patch(ctx, s, client.MergeFrom(before))
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
