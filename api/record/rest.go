// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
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
	_ resource.Object      = &InterfaceRecord{}
	_ rest.Validater       = &InterfaceRecord{}
	_ rest.ValidateUpdater = &InterfaceRecord{}
)

// GetObjectMeta returns the metadata.
func (o *InterfaceRecord) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *InterfaceRecord) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *InterfaceRecord) New() runtime.Object { return &InterfaceRecord{} }

// NewList returns an empty list.
func (o *InterfaceRecord) NewList() runtime.Object { return &InterfaceRecordList{} }

// GetSingularName is the name of one.
func (o *InterfaceRecord) GetSingularName() string { return "interfacerecord" }

// GetGroupResource is its resource.
func (o *InterfaceRecord) GetGroupResource() schema.GroupResource {
	return groupResource("interfacerecords")
}

var (
	_ resource.Object      = &Claim{}
	_ rest.Validater       = &Claim{}
	_ rest.ValidateUpdater = &Claim{}
)

// GetObjectMeta returns the metadata.
func (o *Claim) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *Claim) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *Claim) New() runtime.Object { return &Claim{} }

// NewList returns an empty list.
func (o *Claim) NewList() runtime.Object { return &ClaimList{} }

// GetSingularName is the name of one.
func (o *Claim) GetSingularName() string { return "claim" }

// GetGroupResource is its resource.
func (o *Claim) GetGroupResource() schema.GroupResource { return groupResource("claims") }

var (
	_ resource.Object      = &History{}
	_ rest.Validater       = &History{}
	_ rest.ValidateUpdater = &History{}
)

// GetObjectMeta returns the metadata.
func (o *History) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *History) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *History) New() runtime.Object { return &History{} }

// NewList returns an empty list.
func (o *History) NewList() runtime.Object { return &HistoryList{} }

// GetSingularName is the name of one.
func (o *History) GetSingularName() string { return "history" }

// GetGroupResource is its resource.
func (o *History) GetGroupResource() schema.GroupResource { return groupResource("histories") }

var (
	_ resource.Object      = &AddressPorts{}
	_ rest.Validater       = &AddressPorts{}
	_ rest.ValidateUpdater = &AddressPorts{}
)

// GetObjectMeta returns the metadata.
func (o *AddressPorts) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *AddressPorts) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *AddressPorts) New() runtime.Object { return &AddressPorts{} }

// NewList returns an empty list.
func (o *AddressPorts) NewList() runtime.Object { return &AddressPortsList{} }

// GetSingularName is the name of one.
func (o *AddressPorts) GetSingularName() string { return "addressports" }

// GetGroupResource is its resource.
func (o *AddressPorts) GetGroupResource() schema.GroupResource { return groupResource("addressports") }
