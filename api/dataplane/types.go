// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package dataplane

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// VPCStateSpec is what a host needs to know of a VPC, beside its Endpoints.
type VPCStateSpec struct {
	// Number is that of the VPC's router in the tunnels.
	Number int32
	// MTU is that of the VMs' interfaces, the same in every VPC.
	MTU int32
	// Subnets are the subnets of the VPC.
	Subnets []SubnetState
}

// SubnetState is a subnet as a host needs it. The gateway's addresses and MAC follow from it
// (Gateway, MAC).
type SubnetState struct {
	// UID is that of the Subnet.
	UID types.UID
	// Number is that of the subnet's switch in the tunnels.
	Number int32
	// IPv4 is its range of IPv4 addresses, if it has one.
	IPv4 string
	// IPv6 is its range of IPv6 addresses, if it has one.
	IPv6 string
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// VPCState is a VPC for the hosts that have a VM in it. Its name is the UID of the VPC.
type VPCState struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec VPCStateSpec
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// VPCStateList is a list of VPCStates.
type VPCStateList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []VPCState
}

// EndpointSpec is a network interface, for every host that has a VM in the same VPC. Its MAC
// follows from the numbers of the subnet and the interface (MAC), so a VM that gets the
// interface of another one has the same number, MAC and addresses.
type EndpointSpec struct {
	// VPC is the UID of its VPC. A host lists and watches by it (the field selector
	// spec.vpc).
	VPC types.UID
	// Subnet is the UID of its Subnet.
	Subnet types.UID
	// Number is that of the interface in the tunnels. It is unique in the subnet, and stays
	// the same wherever the interface is, and whichever VM has it.
	Number int32
	// Addresses are its addresses, at most one of each family.
	Addresses []string
	// Holder is the interface of a Machine that has it (HolderName). It passes on only once
	// each run of the holder is closed or cut off. The hosts need not know it.
	Holder string
	// Place is where the interface is on the network. Without one it is nowhere: not yet, or
	// not any more.
	Place *Place
}

// Place is an attachment on a host. Only that host opens a port for it, and only for this
// attachment. All others send to that host.
type Place struct {
	// Host is the name of the TunnelHost.
	Host string
	// Attachment is the attachment_id.
	Attachment string
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Endpoint is a network interface that a VM uses. Its name is the UID of the NetworkInterface.
// There is one for each, with one place, so the interface is in one place at a time.
type Endpoint struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec EndpointSpec
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// EndpointList is a list of Endpoints.
type EndpointList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []Endpoint
}

// TunnelHostSpec is what the other hosts need to know of a host.
type TunnelHostSpec struct {
	// Address is the one that the host sends from, and gets tunnels at. It does not change
	// while the host is dropped.
	Address string
	// DroppedFor are the attachments that the host is dropped for: it did not say in time
	// that it closed them. While there is one, no other host sends to it or takes a packet
	// from it. They go all at once, when the host has closed them all and is up to date.
	// A new host begins with one entry, the UID of its HostState, and gets in the same way.
	DroppedFor []string
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// TunnelHost is a host, for all others. Every host has all of them. Its name is
// <cell>.<host> (HostName).
type TunnelHost struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec TunnelHostSpec
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// TunnelHostList is a list of TunnelHosts.
type TunnelHostList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []TunnelHost
}

// Version is a state of the provider's store. Versions of two histories say nothing about
// each other.
type Version struct {
	// History names one life of the store: it gets another name when it comes back from a
	// backup, as it then counts its versions again.
	History string
	// ResourceVersion is the store's.
	ResourceVersion string
}

// HostStateSpec is what the provider tells one host alone.
type HostStateSpec struct {
	// VPCs are the UIDs of those that the host may read: it has a VM in them, or gets one.
	VPCs []types.UID
	// Close are the attachments whose ports have to be closed for good. The host may read
	// them here also when it may no longer read their VPC.
	Close []string
	// CatchUp is the version that the host has to apply before it gets a VM: an address or a
	// number got another owner without its word, as it had no contact or was not ready.
	CatchUp *Version
}

// HostStateStatus is what the host says of itself. It writes it every few seconds as a sign
// of life, and at once when it closed a port.
type HostStateStatus struct {
	// RenewTime is when the host wrote it. The provider goes by when it sees another one, so
	// clocks need not agree.
	RenewTime metav1.MicroTime
	// TunnelAddress is the address that the host sends from.
	TunnelAddress string
	// Closed are the attachments of spec.close whose ports are closed.
	Closed []string
	// Applied is the version up to which everything that the host may read is in effect, in
	// the kernel too.
	Applied *Version
	// Ready: the host can take a VM.
	Ready bool
	// Message says why it is not ready, or what is wrong with single VPCs while it is.
	Message string
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// HostState is between the provider and one host. No other host reads it. Its name is that of
// the TunnelHost.
type HostState struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec   HostStateSpec
	Status HostStateStatus
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// HostStateList is a list of HostStates.
type HostStateList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []HostState
}
