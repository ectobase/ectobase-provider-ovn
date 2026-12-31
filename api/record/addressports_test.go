// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"
	"testing"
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
