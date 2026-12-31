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
	// NAT is how the VMs get out of the VPC. Empty: not at all.
	NAT NATType
}

// NATType is how VMs get out of their VPC. For one that a host does not know, nobody gets out there.
type NATType string

// NATShared is by an address of the host.
const NATShared NATType = "Shared"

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
	// Groups are the names of its SecurityGroups. One that has no GroupState allows nothing.
	// Without any name, everything from the VPC may come in.
	Groups []string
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

// PortRange is a protocol, and one or more of its ports.
type PortRange struct {
	// Protocol is TCP, UDP or ICMP.
	Protocol string
	// Port is the port, or the first of several. 0: every port.
	Port int32
	// EndPort is the last port. 0: only Port.
	EndPort int32
}

// GroupRule allows something from or to a group or a prefix.
type GroupRule struct {
	// Group is the name of a group of the VPC. Its members are the Endpoints that name it.
	Group string
	// Prefix is a range of addresses.
	Prefix string
	// Ports are the protocols and ports. Without any, all of them are meant.
	Ports []PortRange
}

// GroupStateSpec is what a host needs to know of a SecurityGroup.
type GroupStateSpec struct {
	// VPC is the UID of its VPC. A host lists and watches by it (the field selector
	// spec.vpc).
	VPC types.UID
	// Group is the name of the SecurityGroup, which Endpoints and rules name it by.
	Group string
	// Ingress says what may come in to its members.
	Ingress []GroupRule
	// LimitsEgress: its members may only send what egress says. Without it the group says nothing
	// about it.
	LimitsEgress bool
	// Egress says what they may send. Without rules nothing.
	Egress []GroupRule
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// GroupState is a SecurityGroup for the hosts that have a VM in its VPC. Its name is
// <UID of the VPC>.<name of the group> (GroupStateName), so there is one for each. Rules that
// cannot be in effect are not in it.
type GroupState struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec GroupStateSpec
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// GroupStateList is a list of GroupStates.
type GroupStateList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []GroupState
}

// Check is what is checked of a target: whether it takes connections at a port.
type Check struct {
	// Family is IPv4 or IPv6.
	Family string
	// Protocol is TCP or UDP.
	Protocol string
	// Port is the port of the target that is checked.
	Port int32
}

// BalancerPort is a port of a load balancer.
type BalancerPort struct {
	// Protocol is TCP or UDP.
	Protocol string
	// Port is the one that clients connect to.
	Port int32
	// TargetPort is the port of the targets.
	TargetPort int32
}

// CheckSource is where the health checks in a subnet come from.
type CheckSource struct {
	// Subnet is the UID of the Subnet.
	Subnet types.UID
	// Addresses are reserved for it, at most one of each family.
	Addresses []string
}

// BalancerTarget is a place in the list of targets.
type BalancerTarget struct {
	// Endpoint is the name of the Endpoint that has the place. Empty: nobody has it, and others fill it.
	Endpoint types.UID
	// Attachment is the one that healthy is about. The hosts need not know it.
	Attachment string
	// Healthy are the checks that it passed. Without the one of a port, others fill its place there.
	Healthy []Check
}

// BalancerStateSpec is what a host needs to know of a LoadBalancer.
type BalancerStateSpec struct {
	// VPC is the UID of its VPC. A host lists and watches by it (the field selector
	// spec.vpc).
	VPC types.UID
	// Subnet is the UID of the Subnet that its addresses are from.
	Subnet types.UID
	// Addresses are its addresses, at most one of each family.
	Addresses []string
	// Ports are the ports that it takes connections at.
	Ports []BalancerPort
	// CheckPort is the TCP port that is checked for all of them. 0: each targetPort.
	CheckPort int32
	// ClientIP: all connections of one address get the same target.
	ClientIP bool
	// Sources are where the health checks come from, for each subnet with a target.
	Sources []CheckSource
	// Targets are the places. Each host chooses one by the addresses and ports of a connection, so all
	// choose the same. A target keeps its place, also while it is not healthy.
	Targets []BalancerTarget
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// BalancerState is a LoadBalancer for the hosts that have a VM in its VPC. Its name is the UID of the
// LoadBalancer.
type BalancerState struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec BalancerStateSpec
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// BalancerStateList is a list of BalancerStates.
type BalancerStateList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []BalancerState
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

// LeftOut is what of a group is not in effect on a host, as it needs more flows than there may
// be. It stays closed.
type LeftOut struct {
	// Group is the name of the GroupState.
	Group string
	// Peers are the groups and prefixes that its rules name, and that stay out.
	Peers []string
}

// Checked is what a host found out about a target of load balancers that runs on it.
type Checked struct {
	// Endpoint is the name of the Endpoint.
	Endpoint types.UID
	// Attachment is the one that was checked. What is said of another one counts for nothing.
	Attachment string
	// Healthy are the checks that it passed. The others failed.
	Healthy []Check
}

// WayOutBlocks are the blocks of ports that a host has for its VMs, of one family.
type WayOutBlocks struct {
	// Family is IPv4 or IPv6.
	Family string
	// Total is how many there are, and Free how many every VM may have. The others are in use, or wait after that.
	Total int32
	Free  int32
}

// WayOutReason says why an interface has no way out.
type WayOutReason string

const (
	// WayOutNoBlock: the host has no block of ports left for it. It gets one as soon as one is free.
	WayOutNoBlock WayOutReason = "NoBlock"
	// WayOutNoPort: it has a block, and nearly all ports of that are in use for one destination. New connections to that may get no
	// answer.
	WayOutNoPort WayOutReason = "NoPort"
	// WayOutHostAddress: the address of the interface is also one of the host.
	WayOutHostAddress WayOutReason = "HostAddress"
	// WayOutNotOffered: the host has no way out for that family. It is switched off there, or it lacks an address or does not forward.
	WayOutNotOffered WayOutReason = "NotOffered"
)

// WithoutWayOut is an interface on the host whose VPC has a way out, and that has none itself, or not everywhere.
type WithoutWayOut struct {
	// Endpoint is the name of the Endpoint.
	Endpoint types.UID
	// Family is IPv4 or IPv6.
	Family string
	// Attachment is the one that it is said of. What is said of another one counts for nothing.
	Attachment string
	Reason     WayOutReason
}

// WayOutStatus is how VMs of a host get out of their VPCs.
type WayOutStatus struct {
	// Blocks are those of each family that the host has addresses for.
	Blocks []WayOutBlocks
	// Message says what is missing for it on the host.
	Message string
	// Without are the interfaces that have none.
	Without []WithoutWayOut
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
	// LeftOut are the groups that are not all in effect on the host.
	LeftOut []LeftOut
	// Refused are the names of the BalancerStates whose connections the host refuses, as they need more
	// flows than there may be.
	Refused []types.UID
	// Checked are the targets of load balancers on the host whose checks are done. It changes only when
	// one of them does.
	Checked []Checked
	// WayOut is how VMs get out of their VPCs here. Nil: it is switched off, and no VM wants it.
	WayOut *WayOutStatus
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
