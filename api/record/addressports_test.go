// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"
	"testing"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

func piece(first, ports int32, giving int64) AddressPiece {
	return AddressPiece{First: first, Ports: ports, Giving: giving, Host: "c.h", Endpoint: "e"}
}

func waits(p AddressPiece) AddressPiece { p.Waits = true; return p }

func addressPorts(given int64, pieces ...AddressPiece) *AddressPorts {
	a := &AddressPorts{Spec: AddressPortsSpec{Address: "198.51.100.7", Owner: "g", Object: ClaimObject("NATGateway", "shop", "internet"), Given: given, Pieces: pieces}}
	a.Name = AddressPortsName(a.Spec.Address)
	return a
}

func TestAddressPorts(t *testing.T) {
	ctx := context.Background()
	with := func(change func(*AddressPorts)) *AddressPorts {
		a := addressPorts(9, piece(1024, 64, 1))
		change(a)
		return a
	}
	if got := AddressPortsName("2001:db8::7"); got != "2001-0db8-0000-0000-0000-0000-0000-0007" {
		t.Error(got)
	}
	for name, c := range map[string]struct {
		ports *AddressPorts
		want  string
	}{
		"none":                  {addressPorts(0), ""},
		"several":               {addressPorts(3, piece(1024, 64, 1), waits(piece(1088, 64, 3)), piece(2048, 2048, 2)), ""},
		"two overlap":           {addressPorts(9, piece(1024, 1024, 1), piece(1088, 64, 2)), "spec.pieces[1]: Invalid"},
		"one of them waits":     {addressPorts(9, waits(piece(1024, 64, 1)), piece(1024, 1024, 2)), "spec.pieces[1]: Invalid"},
		"not on its grid":       {addressPorts(9, piece(1088, 128, 1)), "spec.pieces[0].first"},
		"one giving, twice":     {addressPorts(9, piece(1024, 64, 1), piece(1088, 64, 1)), "spec.pieces[1].giving: Duplicate"},
		"not counted":           {addressPorts(1, piece(1024, 64, 2)), "spec.pieces[0].giving"},
		"on no host":            {with(func(a *AddressPorts) { a.Spec.Pieces[0].Host = "h" }), "spec.pieces[0].host"},
		"nobody's":              {with(func(a *AddressPorts) { a.Spec.Pieces[0].Endpoint = "" }), "spec.pieces[0].endpoint: Required"},
		"another name":          {with(func(a *AddressPorts) { a.Name = "x" }), "metadata.name"},
		"an address, badly":     {with(func(a *AddressPorts) { a.Spec.Address = "x"; a.Name = "x" }), "spec.address"},
		"of nobody":             {with(func(a *AddressPorts) { a.Spec.Owner = "" }), "spec.owner: Required"},
		"of somebody somewhere": {with(func(a *AddressPorts) { a.Spec.Object = "internet" }), "spec.object"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.ports.Validate(ctx), c.want) })
	}
}

// The record is what keeps two interfaces from the same ports, so the server refuses what would skip a
// step, whoever writes it.
func TestAddressPortsUpdate(t *testing.T) {
	ctx := context.Background()
	other := func(p AddressPiece) AddressPiece { p.Endpoint = "f"; return p }
	elsewhere := func(p AddressPiece) AddressPiece { p.Host = "c.i"; return p }
	for name, c := range map[string]struct {
		was, is *AddressPorts
		want    string
	}{
		"given":                              {addressPorts(4), addressPorts(5, piece(1024, 64, 5)), ""},
		"closed":                             {addressPorts(5, piece(1024, 64, 5)), addressPorts(5, waits(piece(1024, 64, 5))), ""},
		"it has waited":                      {addressPorts(5, waits(piece(1024, 64, 5))), addressPorts(5), ""},
		"gone without a wait":                {addressPorts(5, piece(1024, 64, 5)), addressPorts(5), "spec.pieces: Forbidden"},
		"the wait taken back":                {addressPorts(5, waits(piece(1024, 64, 5))), addressPorts(5, piece(1024, 64, 5)), "spec.pieces[0].waits"},
		"back early, the same host":          {addressPorts(5, waits(piece(1024, 64, 5))), addressPorts(6, piece(1024, 64, 6)), ""},
		"back early, in a larger one":        {addressPorts(6, waits(piece(1024, 64, 5)), waits(piece(1088, 64, 6))), addressPorts(7, piece(1024, 128, 7)), ""},
		"back early, another host":           {addressPorts(5, waits(piece(1024, 64, 5))), addressPorts(6, elsewhere(piece(1024, 64, 6))), "spec.pieces[0]: Forbidden"},
		"somebody else's, without a wait":    {addressPorts(5, waits(piece(1024, 64, 5))), addressPorts(6, other(piece(1024, 64, 6))), "spec.pieces[0]: Forbidden"},
		"half of it, somebody else's":        {addressPorts(5, waits(piece(1024, 128, 5))), addressPorts(6, other(piece(1088, 64, 6))), "spec.pieces[0]: Forbidden"},
		"the same giving, another interface": {addressPorts(5, piece(1024, 64, 5)), addressPorts(5, other(piece(1024, 64, 5))), "spec.pieces[0]: Invalid"},
		"an old number again":                {addressPorts(5), addressPorts(5, piece(1024, 64, 4)), "spec.pieces[0].giving"},
		"counted back":                       {addressPorts(5), addressPorts(4), "spec.given"},
		"another owner": {addressPorts(5), func() *AddressPorts { a := addressPorts(5); a.Spec.Owner = "h"; return a }(),
			"spec.owner"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.is.ValidateUpdate(ctx, c.was), c.want) })
	}
}

func ownAddress(given int64, pieces ...AddressPiece) *AddressPorts {
	a := addressPorts(given, pieces...)
	a.Spec.Owner, a.Spec.Object = "v", ClaimObject("VPC", "shop", "main")
	return a
}

// An own address is a whole piece, and the VPC owns it. So who had it last is on record as long as a piece is there, and
// another VPC gets it only with a new object.
func TestOwnAddress(t *testing.T) {
	ctx := context.Background()
	whole := func(giving int64) AddressPiece { return piece(0, dataplane.AllPorts, giving) }
	other := func(p AddressPiece) AddressPiece { p.Endpoint = "f"; return p }
	elsewhere := func(p AddressPiece) AddressPiece { p.Host = "c.i"; return p }
	for name, c := range map[string]struct {
		ports *AddressPorts
		want  string
	}{
		"nobody has it":                        {ownAddress(0), ""},
		"one has it":                           {ownAddress(1, whole(1)), ""},
		"a live move":                          {ownAddress(2, whole(1), elsewhere(whole(2))), ""},
		"the next VM, the old host is cut off": {ownAddress(2, whole(1), other(elsewhere(whole(2)))), ""},
		"the next VM on the same host":         {ownAddress(2, waits(whole(1)), other(whole(2))), ""},
		"two at once on one host":              {ownAddress(2, whole(1), other(whole(2))), "spec.pieces[1]: Invalid"},
		"twice on one host":                    {ownAddress(2, whole(1), whole(2)), "spec.pieces[1]: Invalid"},
		"one giving, twice":                    {ownAddress(2, whole(1), elsewhere(whole(1))), "spec.pieces[1].giving: Duplicate"},
		"some ports of it":                     {ownAddress(1, piece(1024, 64, 1)), "spec.pieces[0].ports"},
		"some ports beside it":                 {ownAddress(2, whole(1), elsewhere(piece(1024, 64, 2))), "spec.pieces[1].ports"},
		"a whole one of a NATGateway":          {addressPorts(1, whole(1)), "spec.pieces[0].ports"},
		"a whole one beside its pieces":        {addressPorts(2, piece(1024, 64, 1), elsewhere(whole(2))), "spec.pieces[1].ports"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.ports.Validate(ctx), c.want) })
	}
	of := func(owner, object string) *AddressPorts {
		a := ownAddress(1, waits(whole(1)))
		a.Spec.Owner, a.Spec.Object = owner, object
		return a
	}
	for name, c := range map[string]struct {
		was, is *AddressPorts
		want    string
	}{
		"the next VM, without a wait":      {ownAddress(1, waits(whole(1))), ownAddress(2, waits(whole(1)), other(elsewhere(whole(2)))), ""},
		"the same, and the old one goes":   {ownAddress(1, waits(whole(1))), ownAddress(2, other(elsewhere(whole(2)))), ""},
		"while the old host may have it":   {ownAddress(1, whole(1)), ownAddress(2, whole(1), other(elsewhere(whole(2)))), ""},
		"and that one is forgotten":        {ownAddress(1, whole(1)), ownAddress(2, other(elsewhere(whole(2)))), "spec.pieces: Forbidden"},
		"the same giving, the next VM":     {ownAddress(1, whole(1)), ownAddress(1, other(whole(1))), "spec.pieces[0]: Invalid"},
		"another VPC":                      {ownAddress(1, waits(whole(1))), of("w", "VPC/shop/other"), "spec.owner"},
		"a VPC of the same name":           {ownAddress(1, waits(whole(1))), of("w", "VPC/shop/main"), "spec.owner"},
		"a NATGateway, also of that VPC":   {ownAddress(0), addressPorts(0), "spec.owner"},
		"an address of a NATGateway, back": {addressPorts(0), ownAddress(0), "spec.owner"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.is.ValidateUpdate(ctx, c.was), c.want) })
	}
}

// An address of a load balancer is a whole piece on each host with a target.
func TestBalancersAddress(t *testing.T) {
	ctx := context.Background()
	of := func(given int64, pieces ...AddressPiece) *AddressPorts {
		a := addressPorts(given, pieces...)
		a.Spec.Owner, a.Spec.Object = "b", ClaimObject("LoadBalancer", "shop", "web")
		return a
	}
	on := func(host string, giving int64) AddressPiece {
		return AddressPiece{Ports: dataplane.AllPorts, Giving: giving, Host: host, Endpoint: "b"}
	}
	target := on("c.h", 1)
	target.Endpoint = "e"
	for name, c := range map[string]struct {
		ports *AddressPorts
		want  string
	}{
		"no target yet":          {of(0), ""},
		"two hosts":              {of(2, on("c.h", 1), on("c.i", 2)), ""},
		"a target is back there": {of(3, waits(on("c.h", 1)), on("c.i", 2), on("c.h", 3)), ""},
		"twice on one host":      {of(2, on("c.h", 1), on("c.h", 2)), "spec.pieces[1]: Invalid"},
		"some ports of it":       {of(1, AddressPiece{First: 1024, Ports: 64, Giving: 1, Host: "c.h", Endpoint: "b"}), "spec.pieces[0].ports"},
		"a target's":             {of(1, target), "spec.pieces[0].endpoint"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.ports.Validate(ctx), c.want) })
	}
	wants(t, of(2, waits(on("c.h", 1)), on("c.i", 2)).ValidateUpdate(ctx, of(1, waits(on("c.h", 1)))), "")
	wants(t, of(2, on("c.i", 2)).ValidateUpdate(ctx, of(1, on("c.h", 1))), "spec.pieces: Forbidden")
	wants(t, of(0).ValidateUpdate(ctx, ownAddress(0)), "spec.owner")
	wants(t, addressPorts(0).ValidateUpdate(ctx, of(0)), "spec.owner")
}
