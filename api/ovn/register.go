// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group.
const GroupName = "ovn.ectobase.dev"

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
		&VPC{}, &VPCList{},
		&Subnet{}, &SubnetList{},
		&IPAddress{}, &IPAddressList{},
		&NetworkInterface{}, &NetworkInterfaceList{},
		&SecurityGroup{}, &SecurityGroupList{},
		&LoadBalancer{}, &LoadBalancerList{},
		&NATGateway{}, &NATGatewayList{},
		&AddressPool{}, &AddressPoolList{},
		&Forwarder{}, &ForwarderList{},
	)
	return nil
}
