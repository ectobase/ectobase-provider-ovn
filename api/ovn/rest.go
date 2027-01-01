// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"go.opendefense.cloud/kit/apiserver/resource"
	"go.opendefense.cloud/kit/apiserver/rest"
)

func groupResource(resource string) schema.GroupResource {
	return SchemeGroupVersion.WithResource(resource).GroupResource()
}

var (
	_ resource.Object      = &VPC{}
	_ rest.Validater       = &VPC{}
	_ rest.ValidateUpdater = &VPC{}
)

// GetObjectMeta returns the metadata.
func (o *VPC) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *VPC) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *VPC) New() runtime.Object { return &VPC{} }

// NewList returns an empty list.
func (o *VPC) NewList() runtime.Object { return &VPCList{} }

// GetSingularName is the name of one.
func (o *VPC) GetSingularName() string { return "vpc" }

// GetGroupResource is its resource.
func (o *VPC) GetGroupResource() schema.GroupResource { return groupResource("vpcs") }

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *VPC) CopyStatusTo(obj runtime.Object) { obj.(*VPC).Status = o.Status }

var (
	_ resource.Object      = &Subnet{}
	_ rest.Validater       = &Subnet{}
	_ rest.ValidateUpdater = &Subnet{}
)

// GetObjectMeta returns the metadata.
func (o *Subnet) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *Subnet) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *Subnet) New() runtime.Object { return &Subnet{} }

// NewList returns an empty list.
func (o *Subnet) NewList() runtime.Object { return &SubnetList{} }

// GetSingularName is the name of one.
func (o *Subnet) GetSingularName() string { return "subnet" }

// GetGroupResource is its resource.
func (o *Subnet) GetGroupResource() schema.GroupResource { return groupResource("subnets") }

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *Subnet) CopyStatusTo(obj runtime.Object) { obj.(*Subnet).Status = o.Status }

var (
	_ resource.Object      = &IPAddress{}
	_ rest.Validater       = &IPAddress{}
	_ rest.ValidateUpdater = &IPAddress{}
)

// GetObjectMeta returns the metadata.
func (o *IPAddress) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *IPAddress) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *IPAddress) New() runtime.Object { return &IPAddress{} }

// NewList returns an empty list.
func (o *IPAddress) NewList() runtime.Object { return &IPAddressList{} }

// GetSingularName is the name of one.
func (o *IPAddress) GetSingularName() string { return "ipaddress" }

// GetGroupResource is its resource.
func (o *IPAddress) GetGroupResource() schema.GroupResource { return groupResource("ipaddresses") }

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *IPAddress) CopyStatusTo(obj runtime.Object) { obj.(*IPAddress).Status = o.Status }

var (
	_ resource.Object      = &NetworkInterface{}
	_ rest.Validater       = &NetworkInterface{}
	_ rest.ValidateUpdater = &NetworkInterface{}
)

// GetObjectMeta returns the metadata.
func (o *NetworkInterface) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *NetworkInterface) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *NetworkInterface) New() runtime.Object { return &NetworkInterface{} }

// NewList returns an empty list.
func (o *NetworkInterface) NewList() runtime.Object { return &NetworkInterfaceList{} }

// GetSingularName is the name of one.
func (o *NetworkInterface) GetSingularName() string { return "networkinterface" }

// GetGroupResource is its resource.
func (o *NetworkInterface) GetGroupResource() schema.GroupResource {
	return groupResource("networkinterfaces")
}

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *NetworkInterface) CopyStatusTo(obj runtime.Object) {
	obj.(*NetworkInterface).Status = o.Status
}

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *VPC) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*VPC)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *Subnet) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*Subnet)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *IPAddress) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*IPAddress)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *NetworkInterface) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*NetworkInterface)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

var (
	_ resource.Object      = &SecurityGroup{}
	_ rest.Validater       = &SecurityGroup{}
	_ rest.ValidateUpdater = &SecurityGroup{}
)

// GetObjectMeta returns the metadata.
func (o *SecurityGroup) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *SecurityGroup) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *SecurityGroup) New() runtime.Object { return &SecurityGroup{} }

// NewList returns an empty list.
func (o *SecurityGroup) NewList() runtime.Object { return &SecurityGroupList{} }

// GetSingularName is the name of one.
func (o *SecurityGroup) GetSingularName() string { return "securitygroup" }

// GetGroupResource is its resource.
func (o *SecurityGroup) GetGroupResource() schema.GroupResource {
	return groupResource("securitygroups")
}

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *SecurityGroup) CopyStatusTo(obj runtime.Object) { obj.(*SecurityGroup).Status = o.Status }

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *SecurityGroup) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*SecurityGroup)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

var (
	_ resource.Object      = &LoadBalancer{}
	_ rest.Validater       = &LoadBalancer{}
	_ rest.ValidateUpdater = &LoadBalancer{}
)

// GetObjectMeta returns the metadata.
func (o *LoadBalancer) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *LoadBalancer) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *LoadBalancer) New() runtime.Object { return &LoadBalancer{} }

// NewList returns an empty list.
func (o *LoadBalancer) NewList() runtime.Object { return &LoadBalancerList{} }

// GetSingularName is the name of one.
func (o *LoadBalancer) GetSingularName() string { return "loadbalancer" }

// GetGroupResource is its resource.
func (o *LoadBalancer) GetGroupResource() schema.GroupResource {
	return groupResource("loadbalancers")
}

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *LoadBalancer) CopyStatusTo(obj runtime.Object) { obj.(*LoadBalancer).Status = o.Status }

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *LoadBalancer) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*LoadBalancer)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

var (
	_ resource.Object      = &NATGateway{}
	_ rest.Validater       = &NATGateway{}
	_ rest.ValidateUpdater = &NATGateway{}
)

// GetObjectMeta returns the metadata.
func (o *NATGateway) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *NATGateway) NamespaceScoped() bool { return true }

// New returns an empty one.
func (o *NATGateway) New() runtime.Object { return &NATGateway{} }

// NewList returns an empty list.
func (o *NATGateway) NewList() runtime.Object { return &NATGatewayList{} }

// GetSingularName is the name of one.
func (o *NATGateway) GetSingularName() string { return "natgateway" }

// GetGroupResource is its resource.
func (o *NATGateway) GetGroupResource() schema.GroupResource {
	return groupResource("natgateways")
}

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *NATGateway) CopyStatusTo(obj runtime.Object) { obj.(*NATGateway).Status = o.Status }

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *NATGateway) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*NATGateway)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

var (
	_ resource.Object      = &AddressPool{}
	_ rest.Validater       = &AddressPool{}
	_ rest.ValidateUpdater = &AddressPool{}
)

// GetObjectMeta returns the metadata.
func (o *AddressPool) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *AddressPool) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *AddressPool) New() runtime.Object { return &AddressPool{} }

// NewList returns an empty list.
func (o *AddressPool) NewList() runtime.Object { return &AddressPoolList{} }

// GetSingularName is the name of one.
func (o *AddressPool) GetSingularName() string { return "addresspool" }

// GetGroupResource is its resource.
func (o *AddressPool) GetGroupResource() schema.GroupResource {
	return groupResource("addresspools")
}

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *AddressPool) CopyStatusTo(obj runtime.Object) { obj.(*AddressPool).Status = o.Status }

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *AddressPool) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*AddressPool)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

var (
	_ resource.Object      = &Forwarder{}
	_ rest.Validater       = &Forwarder{}
	_ rest.ValidateUpdater = &Forwarder{}
)

// GetObjectMeta returns the metadata.
func (o *Forwarder) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *Forwarder) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *Forwarder) New() runtime.Object { return &Forwarder{} }

// NewList returns an empty list.
func (o *Forwarder) NewList() runtime.Object { return &ForwarderList{} }

// GetSingularName is the name of one.
func (o *Forwarder) GetSingularName() string { return "forwarder" }

// GetGroupResource is its resource.
func (o *Forwarder) GetGroupResource() schema.GroupResource { return groupResource("forwarders") }

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *Forwarder) CopyStatusTo(obj runtime.Object) { obj.(*Forwarder).Status = o.Status }

// SpecChanged counts metadata.generation, which a condition says it is about.
func (o *Forwarder) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*Forwarder)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}
