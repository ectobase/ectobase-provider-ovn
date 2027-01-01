// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// saysNo is whether err is a refusal that says why.
func saysNo(err error, why string) bool {
	return (apierrors.IsInvalid(err) || apierrors.IsForbidden(err)) && strings.Contains(err.Error(), why)
}

// The record alone says which VPC has an own address, or had it last. The server keeps it from every other owner for as long as a piece is
// there, whoever writes. Inside the VPC the next VM gets it beside what the one before had.
func TestOwnAddressThroughTheServer(t *testing.T) {
	ctx, c := t.Context(), env.controller(t)
	whole := func(giving int64, host string, endpoint types.UID) recordv1alpha1.AddressPiece {
		return recordv1alpha1.AddressPiece{Ports: dataplane.AllPorts, Giving: giving, Host: host, Endpoint: endpoint}
	}
	waits := func(p recordv1alpha1.AddressPiece) recordv1alpha1.AddressPiece { p.Waits = true; return p }
	const address, vpc, gateway = "198.51.100.30", "VPC/shop/main", "NATGateway/shop/internet"
	record := func(owner, object string) *recordv1alpha1.AddressPorts {
		return &recordv1alpha1.AddressPorts{ObjectMeta: metav1.ObjectMeta{Name: address}, Spec: recordv1alpha1.AddressPortsSpec{Address: address, Owner: owner, Object: object, Given: 9}}
	}
	now := record("vpc-1", vpc)
	create(t, now)
	write := func(change func(*recordv1alpha1.AddressPortsSpec)) error {
		next := now.DeepCopy()
		change(&next.Spec)
		err := c.Update(ctx, next)
		if err == nil {
			now = next
		}
		return err
	}
	pieces := func(all ...recordv1alpha1.AddressPiece) func(*recordv1alpha1.AddressPortsSpec) {
		return func(s *recordv1alpha1.AddressPortsSpec) { s.Given, s.Pieces = all[len(all)-1].Giving, all }
	}
	first, second := whole(11, "a.h1", "first"), whole(12, "a.h2", "second")
	if err := write(pieces(first)); err != nil {
		t.Fatal(err)
	}
	// A second user of the same address.
	if err := c.Create(ctx, record("vpc-2", vpc)); !apierrors.IsAlreadyExists(err) {
		t.Errorf("a second VPC has it too: %v", err)
	}
	for what, next := range map[string]*recordv1alpha1.AddressPorts{"another VPC of that name": record("vpc-2", vpc), "a NATGateway": record("vpc-1", gateway)} {
		if err := write(func(s *recordv1alpha1.AddressPortsSpec) { s.Owner, s.Object = next.Spec.Owner, next.Spec.Object }); !saysNo(err, "immutable") {
			t.Errorf("%s took it: %v", what, err)
		}
	}
	if err := write(pieces(second)); !saysNo(err, "does not wait") {
		t.Errorf("the piece of a host that may have it was forgotten: %v", err)
	}
	if err := write(pieces(first, whole(12, "a.h1", "second"))); !saysNo(err, "did not close it") {
		t.Errorf("two VMs of one host have it: %v", err)
	}
	if err := write(pieces(first, recordv1alpha1.AddressPiece{First: 1024, Ports: 64, Giving: 12, Host: "a.h2", Endpoint: "second"})); !saysNo(err, "spec.pieces[1].ports") {
		t.Errorf("somebody has some of its ports: %v", err)
	}
	// The next VM of the VPC: beside a host that is cut off, and at once after one that closed it. That is still on record.
	if err := write(pieces(first, second)); err != nil {
		t.Errorf("the next VM: %v", err)
	}
	if err := write(pieces(waits(first), waits(second), whole(13, "a.h1", "third"))); err != nil {
		t.Errorf("and the one after that: %v", err)
	}
	if err := write(func(s *recordv1alpha1.AddressPortsSpec) { s.Owner = "vpc-2" }); !saysNo(err, "immutable") {
		t.Errorf("another VPC, while it waits: %v", err)
	}

	// A whole piece and the ports of a NATGateway.
	shared := record("g", gateway)
	shared.Name, shared.Spec.Address = "198.51.100.31", "198.51.100.31"
	shared.Spec.Pieces = []recordv1alpha1.AddressPiece{{First: 1024, Ports: 64, Giving: 1, Host: "a.h1", Endpoint: "first"}}
	create(t, shared)
	shared.Spec.Pieces = append(shared.Spec.Pieces, whole(2, "a.h2", "second"))
	if err := c.Update(ctx, shared); !saysNo(err, "spec.pieces[1].ports") {
		t.Errorf("a whole piece over the ports of a NATGateway: %v", err)
	}
	onHost := func(all ...dataplanev1alpha1.HostPiece) *dataplanev1alpha1.HostPorts {
		for i := range all {
			all[i].Address, all[i].Giving, all[i].Endpoint, all[i].State = address, int64(i+1), "first", dataplanev1alpha1.PieceOpen
		}
		return &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: "a.own"}, Spec: dataplanev1alpha1.HostPortsSpec{Pieces: all}}
	}
	all, some := dataplanev1alpha1.HostPiece{Ports: dataplane.AllPorts}, dataplanev1alpha1.HostPiece{First: 1024, Ports: 64}
	if err := c.Create(ctx, onHost(all, some)); !saysNo(err, "another piece has some of these ports") {
		t.Errorf("a host has the whole address and some of its ports: %v", err)
	}
	create(t, onHost(all))
}
