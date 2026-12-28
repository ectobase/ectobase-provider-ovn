// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ConditionReady is the condition of every kind here that says whether it can be used.
const ConditionReady = "Ready"

// KindSubnet is the kind that an interface of a Machine names in attachment.ref.
const KindSubnet = "Subnet"

// VPCStatus is what the provider says of a VPC.
type VPCStatus struct {
	// Conditions has Ready: the VPC can have subnets with VMs.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// VPC is a network of its own. The VMs in its subnets reach each other, and nobody else.
// Another VPC may have the same addresses. It cannot be deleted while it has a Subnet.
type VPC struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Status VPCStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// VPCList is a list of VPCs.
type VPCList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []VPC `json:"items"`
}

// LocalReference names an object in the same namespace.
type LocalReference struct {
	Name string `json:"name"`
}

// SubnetSpec says what a Subnet is. None of it can be changed.
type SubnetSpec struct {
	// VPCRef names the VPC that the subnet belongs to.
	VPCRef LocalReference `json:"vpcRef"`
	// IPv4 is the range of IPv4 addresses, from /8 to /29, such as 10.0.1.0/24. The first
	// address is the gateway's. A subnet has IPv4, IPv6 or both.
	// +optional
	IPv4 string `json:"ipv4,omitempty"`
	// IPv6 is the range of IPv6 addresses: a /64 of fd00::/8, such as fd12:3456:789a:1::/64.
	// The first address is the gateway's.
	// +optional
	IPv6 string `json:"ipv6,omitempty"`
}

// SubnetStatus is what the provider says of a Subnet.
type SubnetStatus struct {
	// Conditions has Ready: interfaces can join the subnet. Its reason says why not, for
	// example that the range overlaps with that of another Subnet of the VPC.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Subnet is a range of addresses in a VPC. An interface of a Machine names it in
// attachment.ref, and gets an address of each family that the subnet has. The ranges of a
// VPC's subnets do not overlap. It cannot be deleted while an address of it is in use.
type Subnet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SubnetSpec `json:"spec"`
	// +optional
	Status SubnetStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// SubnetList is a list of Subnets.
type SubnetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Subnet `json:"items"`
}

// IPFamily is IPv4 or IPv6.
type IPFamily string

// The families.
const (
	IPv4 IPFamily = "IPv4"
	IPv6 IPFamily = "IPv6"
)

// IPAddressSpec says which address it is.
type IPAddressSpec struct {
	// SubnetRef names the Subnet that the address is from. It cannot be changed.
	SubnetRef LocalReference `json:"subnetRef"`
	// Family is IPv4 or IPv6. It can be left out if address is given. It cannot be changed.
	// +optional
	Family IPFamily `json:"family,omitempty"`
	// Address is the address that you want. Without it you get a free one, which
	// status.address says. It cannot be changed.
	// +optional
	Address string `json:"address,omitempty"`
	// Ephemeral: the address goes when nobody uses it any more. The provider sets it on
	// those that it makes for an interface without an address of its own. Set it to false to
	// keep such an address. It cannot be set to true later.
	// +optional
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// AddressUser is who has an address.
type AddressUser struct {
	// Kind is Machine, or Subnet for the gateway.
	Kind string `json:"kind"`
	// Name of the user, in the same namespace.
	Name string `json:"name"`
	// UID of the user.
	UID types.UID `json:"uid"`
	// Interface is the name of the interface of a Machine.
	// +optional
	Interface string `json:"interface,omitempty"`
}

// IPAddressStatus is what the provider says of an IPAddress.
type IPAddressStatus struct {
	// Address is the address. It never changes once it is there.
	// +optional
	Address string `json:"address,omitempty"`
	// UsedBy is who has the address now. Empty: nobody.
	// +optional
	UsedBy *AddressUser `json:"usedBy,omitempty"`
	// Conditions has Ready: the address is yours. Its reason says why not, for example that
	// somebody else has it, or that the subnet is full.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// IPAddress is one address of a Subnet that is in use or reserved. Everything that has an
// address has one. Make one yourself to choose an address, or to keep it when its user goes:
// an interface then names it in attachment.parameters (InterfaceParameters). It cannot be
// deleted while somebody uses it.
type IPAddress struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec IPAddressSpec `json:"spec"`
	// +optional
	Status IPAddressStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// IPAddressList is a list of IPAddresses.
type IPAddressList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []IPAddress `json:"items"`
}
