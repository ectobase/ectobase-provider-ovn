// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group.
const GroupName = "dataplane.ovn.ectobase.dev"

// SchemeGroupVersion is the internal group version.
var SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: runtime.APIVersionInternal}

var (
	// SchemeBuilder registers the internal types.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme adds them to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion,
		&VPCState{}, &VPCStateList{},
		&Endpoint{}, &EndpointList{},
		&GroupState{}, &GroupStateList{},
		&BalancerState{}, &BalancerStateList{},
		&TunnelHost{}, &TunnelHostList{},
		&HostState{}, &HostStateList{},
		&HostPorts{}, &HostPortsList{},
	)
	return nil
}
