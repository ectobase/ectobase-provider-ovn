// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	"context"
	"testing"
)

func piece(first, ports int32, giving int64) HostPiece {
	return HostPiece{Address: "198.51.100.7", First: first, Ports: ports, Giving: giving, Endpoint: "e", State: PieceOpen}
}

func hostPorts(pieces ...HostPiece) *HostPorts {
	h := &HostPorts{Spec: HostPortsSpec{Pieces: pieces}}
	h.Name = "c.h"
	return h
}

func TestHostPorts(t *testing.T) {
	ctx := context.Background()
	with := func(change func(*HostPiece)) *HostPorts {
		p := piece(1024, 64, 1)
		change(&p)
		return hostPorts(p)
	}
	for name, c := range map[string]struct {
		ports *HostPorts
		want  string
	}{
		"none":                       {hostPorts(), ""},
		"several":                    {hostPorts(piece(1024, 64, 1), piece(1088, 64, 2), piece(4096, 4096, 3)), ""},
		"the last ports":             {hostPorts(piece(32768, 32768, 1)), ""},
		"the same ports, IPv6":       {hostPorts(piece(1024, 64, 1), HostPiece{Address: "2001:db8::7", First: 1024, Ports: 64, Giving: 1, Endpoint: "e", State: PieceResting}), ""},
		"two overlap":                {hostPorts(piece(1024, 64, 1), piece(1024, 1024, 2)), "spec.pieces[1]: Invalid"},
		"two overlap, the other way": {hostPorts(piece(1024, 1024, 1), piece(1088, 64, 2)), "spec.pieces[1]: Invalid"},
		"no address":                 {with(func(p *HostPiece) { p.Address = "" }), "spec.pieces[0].address"},
		"below the grid":             {with(func(p *HostPiece) { p.Ports = 32 }), "spec.pieces[0].ports"},
		"no power of two":            {with(func(p *HostPiece) { p.Ports = 192 }), "spec.pieces[0].ports"},
		"a whole address":            {hostPorts(piece(0, AllPorts, 1)), ""},
		"two whole ones":             {hostPorts(piece(0, AllPorts, 1), HostPiece{Address: "2001:db8::7", Ports: AllPorts, Giving: 1, Endpoint: "e", State: PieceResting}), ""},
		"a whole one, twice":         {hostPorts(piece(0, AllPorts, 1), piece(0, AllPorts, 2)), "spec.pieces[1]: Invalid"},
		"a whole one and a piece":    {hostPorts(piece(0, AllPorts, 1), piece(32768, 64, 2)), "spec.pieces[1]: Invalid"},
		"a piece and a whole one":    {hostPorts(piece(1024, 64, 1), piece(0, AllPorts, 2)), "spec.pieces[1]: Invalid"},
		"a whole one, from 1024 on":  {hostPorts(piece(1024, AllPorts, 1)), "spec.pieces[0].ports"},
		"half of it":                 {hostPorts(piece(0, 32768, 1)), "spec.pieces[0].first"},
		"not on its grid":            {with(func(p *HostPiece) { p.First, p.Ports = 1088, 128 }), "spec.pieces[0].first"},
		"the ports of the system":    {with(func(p *HostPiece) { p.First = 960 }), "spec.pieces[0].first"},
		"behind the last port":       {with(func(p *HostPiece) { p.First = 65536 }), "spec.pieces[0].first"},
		"without a number":           {with(func(p *HostPiece) { p.Giving = 0 }), "spec.pieces[0].giving"},
		"of a load balancer":         {with(func(p *HostPiece) { p.First, p.Ports, p.Endpoint, p.Balancer = 0, AllPorts, "", "b" }), ""},
		"ports of a load balancer":   {with(func(p *HostPiece) { p.Endpoint, p.Balancer = "", "b" }), "spec.pieces[0].ports"},
		"of it and of an interface":  {with(func(p *HostPiece) { p.First, p.Ports, p.Balancer = 0, AllPorts, "b" }), "spec.pieces[0].balancer: Forbidden"},
		"nobody's":                   {with(func(p *HostPiece) { p.Endpoint = "" }), "spec.pieces[0].endpoint: Required"},
		"without a state":            {with(func(p *HostPiece) { p.State = "" }), "spec.pieces[0].state"},
		"of a forwarder": {func() *HostPorts {
			h := hostPorts()
			h.Name = "edge-1"
			return h
		}(), "metadata.name"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, c.ports.Validate(ctx), c.want) })
	}
}

// What a host was told of a giving stays so. It may have closed what it was told to close.
func TestHostPortsUpdate(t *testing.T) {
	ctx := context.Background()
	state := func(s PieceState) HostPiece { p := piece(1024, 64, 7); p.State = s; return p }
	other := state(PieceOpen)
	other.Endpoint = "f"
	for name, c := range map[string]struct {
		was, is []HostPiece
		want    string
	}{
		"one more":                       {[]HostPiece{state(PieceOpen)}, []HostPiece{state(PieceOpen), piece(1088, 64, 8)}, ""},
		"it rests":                       {[]HostPiece{state(PieceOpen)}, []HostPiece{state(PieceResting)}, ""},
		"its address is back":            {[]HostPiece{state(PieceResting)}, []HostPiece{state(PieceOpen)}, ""},
		"it has to close":                {[]HostPiece{state(PieceResting)}, []HostPiece{state(PieceClosing)}, ""},
		"it is closed":                   {[]HostPiece{state(PieceClosing)}, nil, ""},
		"and not any more":               {[]HostPiece{state(PieceClosing)}, []HostPiece{state(PieceOpen)}, "spec.pieces[0].state"},
		"the same giving, another one's": {[]HostPiece{state(PieceOpen)}, []HostPiece{other}, "spec.pieces[0]: Invalid"},
		"the same giving, of a balancer": {[]HostPiece{{Address: "198.51.100.7", Ports: AllPorts, Giving: 7, Endpoint: "b", State: PieceOpen}},
			[]HostPiece{{Address: "198.51.100.7", Ports: AllPorts, Giving: 7, Balancer: "b", State: PieceOpen}}, "spec.pieces[0]: Invalid"},
		"the same ports, another giving":   {[]HostPiece{state(PieceClosing)}, []HostPiece{piece(1024, 64, 9)}, ""},
		"the same giving, another address": {[]HostPiece{{Address: "198.51.100.8", First: 1024, Ports: 64, Giving: 7, Endpoint: "f", State: PieceClosing}}, []HostPiece{state(PieceOpen)}, ""},
	} {
		t.Run(name, func(t *testing.T) { wants(t, hostPorts(c.is...).ValidateUpdate(ctx, hostPorts(c.was...)), c.want) })
	}
}

func TestHostPortsStatus(t *testing.T) {
	ctx := context.Background()
	with := func(s HostPortsStatus) *HostPorts { h := hostPorts(); h.Status = s; return h }
	need, closed := PortsNeed{Endpoint: "e", Family: "IPv4", Has: 64}, ClosedPiece{Address: "198.51.100.7", First: 1024, Giving: 7}
	for name, c := range map[string]struct {
		status HostPortsStatus
		want   string
	}{
		"all of it":           {HostPortsStatus{Needs: []PortsNeed{need, {Endpoint: "e", Family: "IPv6", Has: 64}}, Closed: []ClosedPiece{closed}}, ""},
		"it has none":         {HostPortsStatus{Needs: []PortsNeed{{Endpoint: "e", Family: "IPv4"}}}, "status.needs[0].has"},
		"a whole one, closed": {HostPortsStatus{Closed: []ClosedPiece{{Address: "198.51.100.7", Giving: 7}}}, ""},
		"said twice":          {HostPortsStatus{Needs: []PortsNeed{need, {Endpoint: "e", Family: "IPv4", Has: 128}}}, "status.needs[1]: Duplicate"},
		"nobody needs it":     {HostPortsStatus{Needs: []PortsNeed{{Family: "IPv4", Has: 64}}}, "status.needs[0].endpoint: Required"},
		"no family":           {HostPortsStatus{Needs: []PortsNeed{{Endpoint: "e", Has: 64}}}, "status.needs[0].family"},
		"closed twice":        {HostPortsStatus{Closed: []ClosedPiece{closed, closed}}, "status.closed[1]: Duplicate"},
		"closed, which one":   {HostPortsStatus{Closed: []ClosedPiece{{Address: "198.51.100.7", First: 1024}}}, "status.closed[0].giving"},
		"closed, and nowhere": {HostPortsStatus{Closed: []ClosedPiece{{First: 1024, Giving: 7}}}, "status.closed[0].address"},
	} {
		t.Run(name, func(t *testing.T) { wants(t, with(c.status).Validate(ctx), c.want) })
	}
}

func TestForwardersTunnelHost(t *testing.T) {
	ctx := context.Background()
	host := func(name, forwarder string, number, edge int32) *TunnelHost {
		h := &TunnelHost{Spec: TunnelHostSpec{Address: "192.0.2.1", Number: number, Forwarder: forwarder, ForwarderNumber: edge}}
		if forwarder != "" {
			h.Spec.ForwarderMTU = 1422
		}
		h.Name = name
		return h
	}
	for _, c := range []struct {
		host *TunnelHost
		want string
	}{
		{host("c.h", "", 0, 0), ""}, // it gets its number soon
		{host("c.h", "", LastPort, 0), ""},
		{host("edge-1", "edge-1", 0, 2), ""},
		{host("c.h", "edge-1", 2, 3), ""},
		{host("c.h", "edge-1", 0, 3), ""},
		{host("edge-1", "", 2, 0), "metadata.name"},
		{host("edge-1", "edge-2", 0, 2), "metadata.name"},
		{host("c.h", "c.h", 2, 3), "spec.forwarder"},
		{host("c.h", "", 1, 0), "spec.number"},
		{host("c.h", "", LastPort+1, 0), "spec.number"},
		{host("edge-1", "edge-1", 2, 3), "spec.number: Forbidden"}, // nobody sends anything for a VM to it
		{host("c.h", "", 2, 3), "spec.forwarderNumber: Forbidden"},
		{host("c.h", "edge-1", 2, 0), "spec.forwarderNumber"},
		{host("c.h", "edge-1", 2, 1), "spec.forwarderNumber"},
		{host("c.h", "edge-1", 2, LastPort+1), "spec.forwarderNumber"},
		{host("c.h", "edge-1", 2, 2), "spec.forwarderNumber: Duplicate"},
	} {
		wants(t, c.host.Validate(ctx), c.want)
	}
	for mtu, want := range map[int32]string{0: "spec.forwarderMTU", 1279: "spec.forwarderMTU", 1280: "", 9000: "", 9001: "spec.forwarderMTU"} {
		h := host("edge-1", "edge-1", 0, 2)
		h.Spec.ForwarderMTU = mtu
		wants(t, h.Validate(ctx), want)
	}
	none := host("c.h", "", 2, 0)
	none.Spec.ForwarderMTU = 1422
	wants(t, none.Validate(ctx), "spec.forwarderMTU: Forbidden")
	// Everybody has its MACs from the numbers.
	for _, c := range []struct {
		was, now *TunnelHost
		want     string
	}{
		{host("c.h", "", 0, 0), host("c.h", "", 2, 0), ""},
		{host("c.h", "", 2, 0), host("c.h", "", 3, 0), "spec.number"},
		{host("c.h", "", 2, 0), host("c.h", "", 0, 0), "spec.number"},
		// A host becomes a forwarder, and stops to be one. It stays the host that it was.
		{host("c.h", "", 2, 0), host("c.h", "edge-1", 2, 3), ""},
		{host("c.h", "edge-1", 2, 3), host("c.h", "edge-1", 2, 4), "spec.forwarderNumber"},
		{host("c.h", "edge-1", 2, 3), host("c.h", "edge-2", 2, 4), "spec.forwarderNumber"},
		{host("c.h", "edge-1", 2, 3), host("c.h", "edge-2", 2, 3), ""},
		{host("c.h", "edge-1", 2, 3), host("c.h", "", 2, 0), ""},
		{host("c.h", "edge-1", 2, 3), host("c.h", "", 0, 0), "spec.number"},
	} {
		wants(t, c.now.ValidateUpdate(ctx, c.was), c.want)
	}
}

// No VPC gets the number of the switch public, so no VM has the MAC of a host there.
func TestPublicNumber(t *testing.T) {
	if errs := ValidateNumber(PublicNumber, specPath); len(errs) == 0 {
		t.Error("a VPC may have it")
	}
	if got := MAC(PublicNumber, FirstPort); got != "02:ff:00:00:00:02" {
		t.Error(got)
	}
}
