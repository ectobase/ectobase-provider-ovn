// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package identity says what this provider is, over the ERI Identity service
// that each of its endpoints serves.
package identity

import (
	"context"
	"crypto/rand"
	"maps"
	"slices"

	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
)

const (
	// Provider is the name that every endpoint of this provider reports.
	Provider = "ovn.ectobase.dev"
	// ContractVersion is the version of ERI that the provider implements.
	ContractVersion = "v1alpha1"
)

// Version is the build's version, set at link time with
// -ldflags "-X github.com/ectobase/ectobase-provider-ovn/internal/identity.Version=<v>".
var Version = "dev"

// instanceID names this process: random at every start, and the same on every
// endpoint that it serves, so core tells a restart from a reconnect.
var instanceID = rand.Text()

// Server is an Identity server.
type Server struct {
	identityv1alpha1.UnimplementedIdentityServer

	// Services are the ERI services of the endpoint, by their full name.
	Services []string
	// Capabilities are reported by GetInfo.
	Capabilities map[string]string
	// Ready, when set, decides Probe: an error means not ready.
	Ready func(ctx context.Context) error
}

// GetInfo says what the endpoint is and what it supports.
func (s *Server) GetInfo(context.Context, *identityv1alpha1.GetInfoRequest) (*identityv1alpha1.GetInfoResponse, error) {
	return &identityv1alpha1.GetInfoResponse{
		Provider:        Provider,
		Version:         Version,
		Services:        slices.Clone(s.Services),
		Capabilities:    maps.Clone(s.Capabilities),
		ContractVersion: ContractVersion,
		InstanceId:      instanceID,
	}, nil
}

// Probe says whether the endpoint is ready now.
func (s *Server) Probe(ctx context.Context, _ *identityv1alpha1.ProbeRequest) (*identityv1alpha1.ProbeResponse, error) {
	return &identityv1alpha1.ProbeResponse{Ready: s.Ready == nil || s.Ready(ctx) == nil, InstanceId: instanceID}, nil
}
