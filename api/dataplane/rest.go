// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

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
	_ resource.Object      = &VPCState{}
	_ rest.Validater       = &VPCState{}
	_ rest.ValidateUpdater = &VPCState{}
)

// GetObjectMeta returns the metadata.
func (o *VPCState) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *VPCState) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *VPCState) New() runtime.Object { return &VPCState{} }

// NewList returns an empty list.
func (o *VPCState) NewList() runtime.Object { return &VPCStateList{} }

// GetSingularName is the name of one.
func (o *VPCState) GetSingularName() string { return "vpcstate" }

// GetGroupResource is its resource.
func (o *VPCState) GetGroupResource() schema.GroupResource { return groupResource("vpcstates") }

var (
	_ resource.Object      = &Endpoint{}
	_ rest.Validater       = &Endpoint{}
	_ rest.ValidateUpdater = &Endpoint{}
)

// GetObjectMeta returns the metadata.
func (o *Endpoint) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *Endpoint) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *Endpoint) New() runtime.Object { return &Endpoint{} }

// NewList returns an empty list.
func (o *Endpoint) NewList() runtime.Object { return &EndpointList{} }

// GetSingularName is the name of one.
func (o *Endpoint) GetSingularName() string { return "endpoint" }

// GetGroupResource is its resource.
func (o *Endpoint) GetGroupResource() schema.GroupResource { return groupResource("endpoints") }

var (
	_ resource.Object      = &TunnelHost{}
	_ rest.Validater       = &TunnelHost{}
	_ rest.ValidateUpdater = &TunnelHost{}
)

// GetObjectMeta returns the metadata.
func (o *TunnelHost) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *TunnelHost) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *TunnelHost) New() runtime.Object { return &TunnelHost{} }

// NewList returns an empty list.
func (o *TunnelHost) NewList() runtime.Object { return &TunnelHostList{} }

// GetSingularName is the name of one.
func (o *TunnelHost) GetSingularName() string { return "tunnelhost" }

// GetGroupResource is its resource.
func (o *TunnelHost) GetGroupResource() schema.GroupResource { return groupResource("tunnelhosts") }

var (
	_ resource.Object      = &HostState{}
	_ rest.Validater       = &HostState{}
	_ rest.ValidateUpdater = &HostState{}
)

// GetObjectMeta returns the metadata.
func (o *HostState) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *HostState) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *HostState) New() runtime.Object { return &HostState{} }

// NewList returns an empty list.
func (o *HostState) NewList() runtime.Object { return &HostStateList{} }

// GetSingularName is the name of one.
func (o *HostState) GetSingularName() string { return "hoststate" }

// GetGroupResource is its resource.
func (o *HostState) GetGroupResource() schema.GroupResource { return groupResource("hoststates") }

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *HostState) CopyStatusTo(obj runtime.Object) { obj.(*HostState).Status = o.Status }

// SpecChanged counts metadata.generation: the status changes with each version that a host applied,
// and who looks only at the spec can leave those out.
func (o *HostState) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*HostState)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}

var (
	_ resource.Object      = &GroupState{}
	_ rest.Validater       = &GroupState{}
	_ rest.ValidateUpdater = &GroupState{}
)

// GetObjectMeta returns the metadata.
func (o *GroupState) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *GroupState) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *GroupState) New() runtime.Object { return &GroupState{} }

// NewList returns an empty list.
func (o *GroupState) NewList() runtime.Object { return &GroupStateList{} }

// GetSingularName is the name of one.
func (o *GroupState) GetSingularName() string { return "groupstate" }

// GetGroupResource is its resource.
func (o *GroupState) GetGroupResource() schema.GroupResource { return groupResource("groupstates") }

var (
	_ resource.Object      = &BalancerState{}
	_ rest.Validater       = &BalancerState{}
	_ rest.ValidateUpdater = &BalancerState{}
)

// GetObjectMeta returns the metadata.
func (o *BalancerState) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *BalancerState) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *BalancerState) New() runtime.Object { return &BalancerState{} }

// NewList returns an empty list.
func (o *BalancerState) NewList() runtime.Object { return &BalancerStateList{} }

// GetSingularName is the name of one.
func (o *BalancerState) GetSingularName() string { return "balancerstate" }

// GetGroupResource is its resource.
func (o *BalancerState) GetGroupResource() schema.GroupResource {
	return groupResource("balancerstates")
}

var (
	_ resource.Object      = &HostPorts{}
	_ rest.Validater       = &HostPorts{}
	_ rest.ValidateUpdater = &HostPorts{}
)

// GetObjectMeta returns the metadata.
func (o *HostPorts) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *HostPorts) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *HostPorts) New() runtime.Object { return &HostPorts{} }

// NewList returns an empty list.
func (o *HostPorts) NewList() runtime.Object { return &HostPortsList{} }

// GetSingularName is the name of one.
func (o *HostPorts) GetSingularName() string { return "hostports" }

// GetGroupResource is its resource.
func (o *HostPorts) GetGroupResource() schema.GroupResource { return groupResource("hostports") }

// CopyStatusTo keeps the status when the spec is written, and the other way round.
func (o *HostPorts) CopyStatusTo(obj runtime.Object) { obj.(*HostPorts).Status = o.Status }

// SpecChanged counts metadata.generation: who looks only at the pieces can leave out what a host says of them.
func (o *HostPorts) SpecChanged(old runtime.Object) bool {
	was, ok := old.(*HostPorts)
	return !ok || !equality.Semantic.DeepEqual(o.Spec, was.Spec)
}
