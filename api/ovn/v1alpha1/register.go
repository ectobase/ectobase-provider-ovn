// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
)

// GroupName is the API group.
const GroupName = ovn.GroupName

// SchemeGroupVersion is the group and version of the types here.
var SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"}

var (
	// SchemeBuilder registers the types.
	SchemeBuilder      runtime.SchemeBuilder
	localSchemeBuilder = &SchemeBuilder
	// AddToScheme adds them to a scheme.
	AddToScheme = localSchemeBuilder.AddToScheme
)

func init() {
	localSchemeBuilder.Register(addKnownTypes)
}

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
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
	return nil
}
