// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"net/http"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/rest"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// kinds are all that our own API server has. controller-runtime would ask that server for them, before it
// starts and answers /healthz. While the server is not there yet, the kubelet then restarts the controller, or it
// ends by itself.
func kinds(*rest.Config, *http.Client) (meta.RESTMapper, error) {
	m := meta.NewDefaultRESTMapper(nil)
	for _, kind := range []string{"VPC", "Subnet", "IPAddress", "NetworkInterface", "SecurityGroup", "LoadBalancer"} {
		m.Add(ovnv1alpha1.SchemeGroupVersion.WithKind(kind), meta.RESTScopeNamespace)
	}
	// The mapper would guess "natgatewaies".
	users := ovnv1alpha1.SchemeGroupVersion
	m.AddSpecific(users.WithKind("NATGateway"), users.WithResource("natgateways"), users.WithResource("natgateway"), meta.RESTScopeNamespace)
	for _, kind := range []string{"AddressPool", "Forwarder"} {
		m.Add(users.WithKind(kind), meta.RESTScopeRoot)
	}
	for _, kind := range []string{"VPCState", "Endpoint", "GroupState", "BalancerState", "TunnelHost", "HostState"} {
		m.Add(dataplanev1alpha1.SchemeGroupVersion.WithKind(kind), meta.RESTScopeRoot)
	}
	for _, kind := range []string{"InterfaceRecord", "Claim", "History", "ClientCA"} {
		m.Add(recordv1alpha1.SchemeGroupVersion.WithKind(kind), meta.RESTScopeRoot)
	}
	// These are plural already.
	ports, addresses := dataplanev1alpha1.SchemeGroupVersion, recordv1alpha1.SchemeGroupVersion
	m.AddSpecific(ports.WithKind("HostPorts"), ports.WithResource("hostports"), ports.WithResource("hostports"), meta.RESTScopeRoot)
	m.AddSpecific(addresses.WithKind("AddressPorts"), addresses.WithResource("addressports"), addresses.WithResource("addressports"), meta.RESTScopeRoot)
	m.Add(coordinationv1.SchemeGroupVersion.WithKind("Lease"), meta.RESTScopeNamespace)
	return m, nil
}
