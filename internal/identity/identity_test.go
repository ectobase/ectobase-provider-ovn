// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"context"
	"errors"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/ectobase/ectobase/eri/conformance"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
)

// serve serves s, and returns a connection to it.
func serve(t *testing.T, s *Server) grpc.ClientConnInterface {
	t.Helper()
	listener, server := bufconn.Listen(1<<16), grpc.NewServer()
	identityv1alpha1.RegisterIdentityServer(server, s)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:identity",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestConformance(t *testing.T) {
	const service = "ectobase.eri.identity.v1alpha1.Identity"
	conn := serve(t, &Server{Services: []string{service}})
	conformance.Identity(t, conformance.IdentityFixture{
		Dial:     func(*testing.T) grpc.ClientConnInterface { return conn },
		Services: []string{service},
	})
}

// Core knows the provider by this name: it is that of its NetworkPlugin.
func TestGetInfo(t *testing.T) {
	client := identityv1alpha1.NewIdentityClient(serve(t, &Server{Capabilities: map[string]string{"example.com/key": "value"}}))
	info, err := client.GetInfo(t.Context(), &identityv1alpha1.GetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.GetProvider() != "ovn.ectobase.dev" || info.GetVersion() == "" || info.GetCapabilities()["example.com/key"] != "value" {
		t.Fatalf("GetInfo = %v", info)
	}
}

// An endpoint that is not ready answers so, and is still the same process.
func TestProbeNotReady(t *testing.T) {
	client := identityv1alpha1.NewIdentityClient(serve(t, &Server{Ready: func(context.Context) error { return errors.New("no contact") }}))
	probe, err := client.Probe(t.Context(), &identityv1alpha1.ProbeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if probe.GetReady() || probe.GetInstanceId() != instanceID {
		t.Fatalf("Probe = %v, want not ready, and the instance %s", probe, instanceID)
	}
}
