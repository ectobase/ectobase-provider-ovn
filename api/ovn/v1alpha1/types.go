// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// ConditionReady is the condition of every kind here that says whether it can be used.
const ConditionReady = "Ready"

// ConditionOffNetwork is on a NetworkInterface while its VM runs without it: after a restore,
// another VM may have it by now, or it is not the one that the VM was started with. A move of the VM helps.
const ConditionOffNetwork = "OffNetwork"

// ConditionNoWayOut is on a NetworkInterface while its VPC has a NATGateway, and its VM has no way out all the same, or not
// to everywhere. Its reason says why: NotOffered (its host has no way out for VMs), NoBlock (its host has no ports left for
// it; it gets some without a restart), NoPort (nearly all of its own are in use for one destination) or HostAddress (its
// host has the same address). With an IPv4 and an IPv6 address, only one of them may be meant: the message says so.
const ConditionNoWayOut = "NoWayOut"

// ConditionPublicAddresses is on a NetworkInterface that names publicAddresses. True: the host of its VM has opened them all. Else the message says it
// of each that is not, and the reason is that of the first: NotFound, NotReady or NotPublic (there is no such IPAddress, it has no address
// yet, or it is one of a Subnet), SameFamily (one of the same family comes first), InUse (somebody else has it), Waiting (its last host has
// not closed it, or it is kept for some minutes after that), NoForwarder (that is up to the operator) or NotOpen (the host has not taken it
// yet, or no VM is on the network with the interface). The VM runs all the same.
const ConditionPublicAddresses = "PublicAddresses"

// ConditionNoRange is on an IPAddress while its AddressPool has no range with it any more, or is gone. It
// still belongs to its owner alone.
const ConditionNoRange = "NoRange"

// ConditionOverlaps is on an AddressPool while an older one has some of the same addresses. No address is
// given out twice all the same.
const ConditionOverlaps = "Overlaps"

// Finalizer is on each VPC, Subnet, NetworkInterface, IPAddress and AddressPool from the start. One that is
// deleted stays until nobody uses it, and its condition Ready says who does. So none is ever
// missing below a running VM, but after a restore from a backup that does not have it.
const Finalizer = "ovn.ectobase.dev/in-use"

// What an interface of a Machine names in attachment.ref: a NetworkInterface, or a Subnet as
// the short form. For a Subnet the provider makes an ephemeral NetworkInterface.
const (
	KindNetworkInterface = "NetworkInterface"
	KindSubnet           = "Subnet"
)

// KindMachine is the kind of the user of a NetworkInterface.
const KindMachine = "Machine"

// VPCSpec says what all subnets of a VPC have in common.
type VPCSpec struct {
	// DNSServers are the addresses of the DNS servers that the VMs learn, the preferred one first: at most 8, IPv4 and IPv6 together.
	// Each subnet hands out those of the families that it has, by DHCP and by DHCPv6. They can be changed. A VM that runs hears of it when it
	// renews its lease, and over DHCPv6 only when its client asks for a new one, as leases there never end. Without any, those count that the operator
	// has set for all VPCs, if there are any (status.dnsServers).
	// +optional
	// +listType=atomic
	DNSServers []string `json:"dnsServers,omitempty"`
}

// VPCStatus is what the provider says of a VPC.
type VPCStatus struct {
	// ID is what the hosts know the VPC by. It is the UID, and never changes.
	// +optional
	ID types.UID `json:"id,omitempty"`
	// DNSServers are those that the VMs learn: the ones of the spec, or else the operator's. The hosts were told of them.
	// +optional
	// +listType=atomic
	DNSServers []string `json:"dnsServers,omitempty"`
	// Conditions has Ready: the VPC can have subnets with VMs.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// VPC is a network of its own. The VMs in its subnets reach each other, and nobody else, but for what a NATGateway opens.
// Another VPC may have the same addresses. One that is deleted
// goes once it has no Subnet.
type VPC struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +optional
	Spec VPCSpec `json:"spec,omitempty"`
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
	// ID is what the hosts know the subnet by. It is the UID, and never changes.
	// +optional
	ID types.UID `json:"id,omitempty"`
	// Conditions has Ready: interfaces can join the subnet. Its reason says why not, for
	// example that the range overlaps with that of another Subnet of the VPC.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Subnet is a range of addresses in a VPC. A NetworkInterface in it gets an address of each
// family that the subnet has. The ranges of a VPC's subnets do not overlap. One that is
// deleted goes once it has no NetworkInterface, and no IPAddress but the gateway's.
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

// IPAddressSpec says which address it is. It has a subnetRef or a poolRef.
type IPAddressSpec struct {
	// SubnetRef names the Subnet that the address is from. It cannot be changed.
	// +optional
	SubnetRef LocalReference `json:"subnetRef,omitzero"`
	// PoolRef names the AddressPool that the address is from: a public address, for the
	// publicAddresses of a NetworkInterface or for a NATGateway. It cannot be changed.
	// +optional
	PoolRef LocalReference `json:"poolRef,omitzero"`
	// Family is IPv4 or IPv6. It can be left out if address is given. It cannot be changed.
	// +optional
	Family IPFamily `json:"family,omitempty"`
	// Address is the address that you want. Without it you get a free one, which
	// status.address says. It cannot be changed.
	// +optional
	Address string `json:"address,omitempty"`
	// Ephemeral: the address goes with its user. The provider sets it on those that it makes
	// for a NetworkInterface or a LoadBalancer that names none. Set it to false to keep such an address. It
	// cannot be set to true later.
	// +optional
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// AddressUser is who has an address.
type AddressUser struct {
	// Kind is NetworkInterface, LoadBalancer or NATGateway, or Subnet for its gateway and its health checks.
	Kind string `json:"kind"`
	// Name of the user, in the same namespace.
	Name string `json:"name"`
	// UID of the user.
	UID types.UID `json:"uid"`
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
	// somebody else has it, or that the subnet or the pool is full. NoRange is there while the pool
	// has no range with it any more.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// IPAddress is one address of a Subnet or an AddressPool that is in use or reserved. Everything that
// has an address has one. Make one yourself to choose an address, or to keep it when its user goes:
// a NetworkInterface or a LoadBalancer then names it, if it is of a Subnet. One that is deleted goes
// once nobody uses it.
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

// NetworkInterfaceSpec says where an interface is, and with which addresses.
type NetworkInterfaceSpec struct {
	// SubnetRef names the Subnet that the interface is in. It cannot be changed.
	SubnetRef LocalReference `json:"subnetRef"`
	// Addresses are the names of IPAddresses of the subnet, at most one of each family. For a
	// family of the subnet without one, the interface gets a free address, which stays the
	// same as long as the interface is there. They cannot be changed.
	// +optional
	// +listType=set
	Addresses []string `json:"addresses,omitempty"`
	// SecurityGroups are the names of SecurityGroups of the VPC. What any of them allows is
	// allowed. Without one, everything from the VPC comes in, and nothing from outside. They can
	// be changed while a VM runs.
	// +optional
	// +listType=set
	SecurityGroups []string `json:"securityGroups,omitempty"`
	// PublicAddresses, which cannot be used yet, are the names of IPAddresses of an AddressPool, at most one of each family, that only this
	// interface has. Its VM gets out by them, also without a NATGateway, and is reached at them from outside, as far as its
	// SecurityGroups allow. They can be changed while a VM runs: the connections of one that is taken away end at once.
	// +optional
	// +listType=set
	PublicAddresses []string `json:"publicAddresses,omitempty"`
	// Ephemeral: the interface goes with the VM that uses it. The provider sets it on those
	// that it makes for a Machine that names a Subnet. Set it to false to keep such an
	// interface, with its addresses. It cannot be set to true later.
	// +optional
	Ephemeral bool `json:"ephemeral,omitempty"`
}

// InterfaceUser is who uses a NetworkInterface.
type InterfaceUser struct {
	// Kind is Machine.
	Kind string `json:"kind"`
	// Name of the user, in the same namespace.
	Name string `json:"name"`
	// UID of the user.
	UID types.UID `json:"uid"`
	// Interface is its name in spec.interfaces of the Machine.
	Interface string `json:"interface"`
}

// NetworkInterfaceStatus is what the provider says of a NetworkInterface.
type NetworkInterfaceStatus struct {
	// ID is what the hosts know the interface by. It is the UID, and never changes.
	// +optional
	ID types.UID `json:"id,omitempty"`
	// Addresses are its addresses, at most one of each family. One that is there never changes.
	// +optional
	// +listType=set
	Addresses []string `json:"addresses,omitempty"`
	// UsedBy is who uses the interface. Another VM that names it waits until this one is off
	// the network. A Machine that moves stays the user. Empty: nobody.
	// +optional
	UsedBy *InterfaceUser `json:"usedBy,omitempty"`
	// Conditions has Ready: the interface has its addresses, and a VM can use it. Its reason
	// says why not, for example that somebody else has an address, or that the subnet is full.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// NetworkInterface is an interface in a Subnet, for one VM at a time. A Machine names it in
// attachment.ref. It keeps its addresses and its MAC when the VM goes, for the next one. One
// that is deleted goes once no VM uses it.
type NetworkInterface struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NetworkInterfaceSpec `json:"spec"`
	// +optional
	Status NetworkInterfaceStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// NetworkInterfaceList is a list of NetworkInterfaces.
type NetworkInterfaceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NetworkInterface `json:"items"`
}

// Protocol is TCP, UDP or ICMP.
type Protocol string

// The protocols. ICMP is that of both families.
const (
	ProtocolTCP  Protocol = "TCP"
	ProtocolUDP  Protocol = "UDP"
	ProtocolICMP Protocol = "ICMP"
)

// Peer is the other side of a rule: a group or a prefix, and not both.
type Peer struct {
	// Group names a SecurityGroup of the same VPC. It stands for all addresses of the
	// interfaces that name it.
	// +optional
	Group *LocalReference `json:"group,omitempty"`
	// Prefix is a range of IPv4 or IPv6 addresses, such as 10.0.0.0/8, or 192.0.2.7/32 for one.
	// For a whole subnet it costs the hosts much less than a group.
	// +optional
	Prefix string `json:"prefix,omitempty"`
}

// PortRange is a protocol, and one or more of its ports.
type PortRange struct {
	// Protocol is TCP, UDP or ICMP.
	Protocol Protocol `json:"protocol"`
	// Port is the port at the side that is connected to, or the first of several. Without it
	// every port is meant. ICMP has none.
	// +optional
	Port int32 `json:"port,omitempty"`
	// EndPort is the last port. Without it only port is meant.
	// +optional
	EndPort int32 `json:"endPort,omitempty"`
}

// IngressRule says what may come in.
type IngressRule struct {
	// From is who may send.
	From Peer `json:"from"`
	// Ports are the protocols and ports. Without any, all of them are meant.
	// +optional
	// +listType=atomic
	Ports []PortRange `json:"ports,omitempty"`
}

// EgressRule says what may go out.
type EgressRule struct {
	// To is who may be sent to.
	To Peer `json:"to"`
	// Ports are the protocols and ports. Without any, all of them are meant.
	// +optional
	// +listType=atomic
	Ports []PortRange `json:"ports,omitempty"`
}

// SecurityGroupSpec says what the interfaces of a group may get and send. Rules only allow. The
// answers to what is allowed need no rule.
type SecurityGroupSpec struct {
	// VPCRef names the VPC that the group belongs to. It cannot be changed.
	VPCRef LocalReference `json:"vpcRef"`
	// Ingress says what may come in. Without rules nothing may.
	// +optional
	// +listType=atomic
	Ingress []IngressRule `json:"ingress,omitempty"`
	// Egress says what may go out. Leave it out, and the group says nothing about it: an interface
	// sends what it wants until one of its groups has egress. An empty list allows nothing. DHCP
	// always works.
	// +optional
	// +listType=atomic
	Egress *[]EgressRule `json:"egress,omitempty"`
}

// SecurityGroupStatus is what the provider says of a SecurityGroup.
type SecurityGroupStatus struct {
	// Conditions has Ready: every rule can be put into effect. Its reason says which cannot, for
	// example as it names a group that is not there, or one that is too large. What such a rule
	// allows stays closed, and the others are in effect.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// SecurityGroup says what the interfaces that name it may get and send. An interface with several
// groups may do what any of them allows. One that names no group gets everything from its VPC and
// nothing from outside, and sends what it wants. One that names a group that is not there gets
// nothing by it.
type SecurityGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SecurityGroupSpec `json:"spec"`
	// +optional
	Status SecurityGroupStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// SecurityGroupList is a list of SecurityGroups.
type SecurityGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []SecurityGroup `json:"items"`
}

// SessionAffinity says how long a client stays with a target.
type SessionAffinity string

// SessionAffinityClientIP sends all connections of one address to the same target, as long as the healthy
// targets stay the same.
const SessionAffinityClientIP SessionAffinity = "ClientIP"

// LoadBalancerPort is a port of a load balancer.
type LoadBalancerPort struct {
	// Protocol is TCP or UDP.
	Protocol Protocol `json:"protocol"`
	// Port is the one that clients connect to.
	Port int32 `json:"port"`
	// TargetPort is the port of the targets. Without it, it is the same as port.
	// +optional
	TargetPort int32 `json:"targetPort,omitempty"`
}

// HealthCheck says how a target is checked.
type HealthCheck struct {
	// Port is the TCP port that has to accept a connection.
	Port int32 `json:"port"`
}

// LoadBalancerSpec says what is spread over whom.
type LoadBalancerSpec struct {
	// VPCRef names the VPC whose VMs can use it. It cannot be changed.
	VPCRef LocalReference `json:"vpcRef"`
	// SubnetRef names the Subnet of the VPC that its addresses are from. It cannot be changed.
	// +optional
	SubnetRef LocalReference `json:"subnetRef,omitzero"`
	// PoolRef, which cannot be used yet, names the AddressPool that its addresses are from, in place of subnetRef. Then they are public, and
	// everybody outside reaches it, as far as the SecurityGroups of the targets allow. It cannot be changed.
	// +optional
	PoolRef LocalReference `json:"poolRef,omitzero"`
	// Addresses are the names of IPAddresses of the subnet or the pool, at most one of each family, and the load
	// balancer has only these. Without any it gets a free one of each family of the subnet or the pool, which goes
	// with it. They cannot be changed.
	// +optional
	// +listType=atomic
	Addresses []string `json:"addresses,omitempty"`
	// Ports are the ports that it takes connections at.
	// +listType=atomic
	Ports []LoadBalancerPort `json:"ports"`
	// Targets selects NetworkInterfaces of the VPC by their labels.
	Targets metav1.LabelSelector `json:"targets"`
	// HealthCheck says how a target is checked. Without it, the port itself is checked.
	// +optional
	HealthCheck *HealthCheck `json:"healthCheck,omitempty"`
	// SessionAffinity is ClientIP, or empty: then each connection may get another target.
	// +optional
	SessionAffinity SessionAffinity `json:"sessionAffinity,omitempty"`
	// DrainSeconds is only for one with a poolRef: how long the open connections of a target go on after it was taken from the targets. It gets
	// no new ones from then on. Default 300. 0: they end at once. At most 86400.
	// +optional
	DrainSeconds *int32 `json:"drainSeconds,omitempty"`
}

// LoadBalancerStatus is what the provider says of a LoadBalancer.
type LoadBalancerStatus struct {
	// Addresses are its addresses, at most one of each family. One that is there never changes.
	// +optional
	// +listType=atomic
	Addresses []string `json:"addresses,omitempty"`
	// Targets is how many NetworkInterfaces it has as targets.
	// +optional
	Targets int32 `json:"targets,omitempty"`
	// Unhealthy are the names of the targets of which a check failed, or that no VM uses. They get no new
	// connection at that port.
	// +optional
	// +listType=atomic
	Unhealthy []string `json:"unhealthy,omitempty"`
	// Conditions has Ready: at each port and address a target takes connections. Its reason says why not,
	// for example that none is healthy. New connections there are refused then.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// LoadBalancer has an address in a VPC, and spreads the connections to it over its targets. Only the
// VMs of the VPC reach it, or everybody if it has a poolRef. A target sees the address of the client, and its
// SecurityGroups have to let that in.
type LoadBalancer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec LoadBalancerSpec `json:"spec"`
	// +optional
	Status LoadBalancerStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// LoadBalancerList is a list of LoadBalancers.
type LoadBalancerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []LoadBalancer `json:"items"`
}

// NATGatewayType says by which address VMs get out of their VPC.
type NATGatewayType string

const (
	// NATGatewayShared is by an address that VMs of other VPCs have too: that of their host, or one of a pool. Which, is up to the operator.
	NATGatewayShared NATGatewayType = "Shared"
	// NATGatewayDedicated is by public addresses that no other VPC has, through forwarders.
	NATGatewayDedicated NATGatewayType = "Dedicated"
)

// NATGatewaySpec says which VPC gets a way out, and how.
type NATGatewaySpec struct {
	// VPCRef names the VPC. It cannot be changed.
	VPCRef LocalReference `json:"vpcRef"`
	// Type is Shared or Dedicated. It cannot be changed.
	Type NATGatewayType `json:"type"`
	// Addresses are for the type Dedicated: the names of IPAddresses of an AddressPool. They can be changed. A VM may get
	// ports of any of them. When they are full, nothing is added by itself.
	// +optional
	// +listType=atomic
	Addresses []string `json:"addresses,omitempty"`
	// DrainSeconds is for the type Dedicated: how long the connections of an address go on after it was taken from addresses. New ones do
	// not use it from then on. Default 300. 0: they end at once. At most 86400.
	// +optional
	DrainSeconds *int32 `json:"drainSeconds,omitempty"`
}

// NATGatewayAddress is a public address of a NATGateway, with how many of its ports are where. Together they are 64512.
type NATGatewayAddress struct {
	// Name is that of the IPAddress.
	Name string `json:"name"`
	// Address is the address. Empty: the IPAddress is not there, or not Ready.
	// +optional
	Address string `json:"address,omitempty"`
	// InUse is how many ports VMs have.
	// +optional
	InUse int32 `json:"inUse,omitempty"`
	// Silent is how many of these are on hosts without contact. They come back once the host does, or is deleted.
	// +optional
	Silent int32 `json:"silent,omitempty"`
	// Waiting is how many are not in use any more, and that no other VM gets yet, as late answers may come.
	// +optional
	Waiting int32 `json:"waiting,omitempty"`
	// Free is how many a VM can get.
	// +optional
	Free int32 `json:"free,omitempty"`
	// Draining: it is not in spec.addresses any more, and stays until its last port has waited.
	// +optional
	Draining bool `json:"draining,omitempty"`
}

// NATGatewayStatus is what the provider says of a NATGateway.
type NATGatewayStatus struct {
	// Addresses are those of the type Dedicated: of spec, and those that are not out of use yet.
	// +optional
	// +listType=map
	// +listMapKey=name
	Addresses []NATGatewayAddress `json:"addresses,omitempty"`
	// Conditions has Ready: the hosts are told that the VPC has a way out. Whether a VM has none all the same, and why, is in
	// NoWayOut of its NetworkInterface.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// NATGateway lets the VMs of a VPC open connections to the outside. Nobody outside can open one to them. A VPC without
// it is isolated. It has one at most: of several the oldest counts, and Ready of the others says so. When it is deleted,
// the open connections to the outside end.
type NATGateway struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec NATGatewaySpec `json:"spec"`
	// +optional
	Status NATGatewayStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// NATGatewayList is a list of NATGateways.
type NATGatewayList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NATGateway `json:"items"`
}

// AddressPoolSpec says which addresses there are, and who may take them. All of it can be changed.
// What was given out stays with its owner.
type AddressPoolSpec struct {
	// Ranges are ranges of IPv4 and IPv6 addresses, such as 198.51.100.0/24. They do not overlap.
	// Every address in them is given out, also the first and the last: to leave some out, name smaller
	// ranges.
	// +listType=atomic
	Ranges []string `json:"ranges"`
	// Namespaces selects those that may take addresses, by the labels that they have in central.
	// Without it none may, and with an empty selector all.
	// +optional
	Namespaces *metav1.LabelSelector `json:"namespaces,omitempty"`
}

// AddressPoolUsage says how full a pool is in one family.
type AddressPoolUsage struct {
	// InUse is how many addresses of its ranges nobody can get now: they were given out, also by
	// another pool with the same range, or given back a moment ago.
	InUse int64 `json:"inUse"`
	// Total is how many addresses its ranges have. It is a string, as a /64 has more than a number
	// in JSON holds.
	Total string `json:"total"`
}

// AddressPoolStatus is what the provider says of an AddressPool.
type AddressPoolStatus struct {
	// IPv4 says how full it is, if it has a range of IPv4.
	// +optional
	IPv4 *AddressPoolUsage `json:"ipv4,omitempty"`
	// IPv6 says the same of IPv6.
	// +optional
	IPv6 *AddressPoolUsage `json:"ipv6,omitempty"`
	// Conditions has Ready: addresses are given out. It also has Overlaps while an older pool has some
	// of the same addresses.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// AddressPool has public addresses, of which users take single ones as an IPAddress. It belongs to
// the operator, and is in no namespace. One that is deleted gives out nothing more, and goes once every
// address was given back.
type AddressPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec AddressPoolSpec `json:"spec"`
	// +optional
	Status AddressPoolStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// AddressPoolList is a list of AddressPools.
type AddressPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []AddressPool `json:"items"`
}

// ForwarderSpec says where a forwarder is. It has an address or a host, and cannot be changed.
type ForwarderSpec struct {
	// Address is the one that it gets the tunnels at, for a machine that is no host of ectobase. All hosts have to reach it.
	// +optional
	Address string `json:"address,omitempty"`
	// Host is the name of a host of ectobase that is a forwarder too: <cell>.<host>.
	// +optional
	Host string `json:"host,omitempty"`
}

// ForwarderTable is a state of the provider's store, as a forwarder goes by it.
type ForwarderTable struct {
	// History names the life of the store (spec.id of the one History). A restore gives it another one.
	History string `json:"history"`
	// ResourceVersion is the store's, and says something only within that life.
	ResourceVersion string `json:"resourceVersion"`
}

// ForwarderStatus is what a forwarder says of itself.
type ForwarderStatus struct {
	// Applied is the table that the forwarder goes by: up to this version, all that it reads is in effect, and nothing from before. It
	// says so once that is true, also in the kernel. After a restore it reads everything anew, and goes by its old table until it
	// has all of the new one: then it changes to that as a whole, and names the new life here. While one names another life, the
	// controller gives no ports out, for 30 s at most. One that names none has no table yet, and nobody waits for it.
	// +optional
	Applied *ForwarderTable `json:"applied,omitempty"`
	// Conditions has Ready: it passes packets on. Its reason and message say what is missing. If the machine is off, it still says
	// what was so before.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Forwarder is a machine between the hosts and the outside, for public addresses. It is the operator's, and in no namespace. All of them do
// the same work at the same time, and none has an address of its own to pass on: so one more or one less needs no change elsewhere.
//
// Its name is a DNS label, and has to be in its certificate as forwarder:<name>, from the CA for forwarders. It reads its own Forwarder, every
// TunnelHost, HostPorts and AddressPool, the BalancerStates of public load balancers, and the History, and writes only the status of its own Forwarder.
//
// The hosts know it by a TunnelHost of the same name, or by that of its host. It stops when this object is deleted: it takes its routes back at
// once, passes packets on for 10 more seconds, and its TunnelHost goes after that.
// If there is none for it after a restore, its table is an old one that nobody waits for: it passes nothing on from the moment it sees that.
type Forwarder struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ForwarderSpec `json:"spec"`
	// +optional
	Status ForwarderStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ForwarderList is a list of Forwarders.
type ForwarderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Forwarder `json:"items"`
}
