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
	// DNSServers are those that the VMs learn by DHCP and DHCPv6, in this order.
	DNSServers []string
}

// NATType is how VMs get out of their VPC. For one that a host does not know, nobody gets out there.
type NATType string

const (
	// NATShared is by an address of the host.
	NATShared NATType = "Shared"
	// NATDedicated is by the pieces of public addresses that the interface has in the HostPorts of its host, through any forwarder. Without a piece
	// or a forwarder an interface does not get out, and never by another address.
	NATDedicated NATType = "Dedicated"
)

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

// BalancerTarget is a place in the list of targets. What follows after healthy is only in a public one.
type BalancerTarget struct {
	// Endpoint is the name of the Endpoint that has the place. Empty: nobody has it, and others fill it.
	Endpoint types.UID
	// Attachment is the one that healthy is about. The hosts need not know it.
	Attachment string
	// Healthy are the checks that it passed. Without the one of a port, others fill its place there.
	Healthy []Check
	// Host is the name of the TunnelHost where it is on the network, and changes at the switch of a live move. Empty: it is nowhere, and gets
	// nothing. Whether that host is dropped, its TunnelHost says.
	Host string
	// MAC is that of the interface, and there if host is. Forwarders send from it, to the MAC of the host: so the host knows which target was
	// chosen. It never changes.
	MAC string
	// Leaving: it is no target any more, and gets no new connection, so healthy is empty. Its open ones go on until it is not in the list any
	// more. Then the host ends what is left of them, and a forwarder forgets them.
	Leaving bool
}

// BalancerStateSpec is what a host needs to know of a LoadBalancer, and a forwarder of a public one.
type BalancerStateSpec struct {
	// VPC is the UID of its VPC. A host lists and watches by it (the field selector
	// spec.vpc).
	VPC types.UID
	// Subnet is the UID of the Subnet that its addresses are from. Empty: they are public.
	Subnet types.UID
	// Public: its addresses are of an AddressPool, and clients reach it from outside, through the forwarders. They list and watch by it (the
	// field selector spec.public=true).
	Public bool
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
	// choose the same. A target keeps its place, also while it is not healthy. In a public one the forwarders choose: no place is empty there, and
	// the order says nothing.
	Targets []BalancerTarget
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// BalancerState is a LoadBalancer for the hosts that have a VM in its VPC. Its name is the UID of the
// LoadBalancer.
//
// Of a public one, a forwarder sends a new connection to a target that passed the check of that port and family, and what belongs to one that it
// remembers to that target for as long as the list has it. That says who gets connections, and not who may use the address. That is up to
// the HostPorts: a host takes a connection only for a target that runs there, and only while it has the address for this load balancer.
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

// TunnelHostSpec is what the others need to know of a host or a forwarder.
type TunnelHostSpec struct {
	// Address is the one that the host sends from, and gets tunnels at. It does not change
	// while the host is dropped.
	Address string
	// DroppedFor are the attachments that the host is dropped for: it did not say in time
	// that it closed them. While there is one, no other host and no forwarder sends to it or takes a packet
	// from it. They go all at once, when the host has closed them all and is up to date.
	// A new host begins with one entry, the UID of its HostState, and gets in the same way.
	DroppedFor []string
	// Number is that of the host's port in the switch public (PublicNumber), pub0, from FirstPort to LastPort. Its MAC there is
	// PublicMAC(number), and its link-local address follows from that. Forwarders send there what is for a VM of the host. 0: it has none
	// yet, or is a forwarder alone, and gets nothing from them. Once it is there it stays.
	//
	// No two ports of the switch have the same one, whether it is here or in forwarderNumber. It goes to another machine once this one is
	// deleted and every host with contact knows. A forwarder that does not know then sends to the new one what is for the old one,
	// and the new one drops it: a host takes from a forwarder only what belongs to a connection that it knows.
	Number int32
	// Forwarder is the name of the Forwarder that this is. Empty: it is none. Hosts send what goes to the outside by a public address to all that
	// are, and take what comes from there only from them.
	Forwarder string
	// ForwarderNumber is as Number that of the forwarder's port there, edge0, and it is there if forwarder is. Hosts send there, and take
	// what comes from outside only from there. A machine that is both has two ports, as OVN never sends a packet out of the port that it
	// came from: with one, the host would not reach its own forwarder. If the host is no forwarder any more, only this number goes back.
	ForwarderNumber int32
	// ForwarderMTU is that of edge0, and is there if forwarder is: the largest packet that fits into the tunnels to the hosts, as VPCState.spec.mtu. A
	// forwarder reads no VPC, so it learns it here. It can change.
	ForwarderMTU int32
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// TunnelHost is a host or a forwarder, for all others. Every host and forwarder has all of them. Its name is
// <cell>.<host> (HostName), or that of the Forwarder, which has no dot. A host that is a forwarder too has one, by the
// name of the host.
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
	// WayOutNoForwarder: its VPC has dedicated NAT, and there is no TunnelHost that is a forwarder.
	WayOutNoForwarder WayOutReason = "NoForwarder"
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
	// the kernel too. Its HostPorts count: what they do not name is closed by then.
	Applied *Version
	// Ports is the generation of its HostPorts that is in effect. Applied comes to that up to a minute later: it waits until the host has heard
	// how far all else is that it reads.
	Ports int64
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

// PieceState says what a host does with a piece.
type PieceState string

const (
	// PieceOpen: the interface opens connections by it.
	PieceOpen PieceState = "Open"
	// PieceResting: no new connection uses it, and the open ones go on. Its address was taken from the NATGateway. Or it is a whole
	// one, and its VM is about to come to this host by a live move.
	PieceResting PieceState = "Resting"
	// PieceClosing: the host closes it now, with every connection that uses it, and says so in status.closed. That is
	// never taken back.
	PieceClosing PieceState = "Closing"
)

// HostPiece is a range of ports of a public address that one interface has on one host. Nobody else has any of these
// ports until the host said that it closed them, and some time after that. Or it is a whole address, which is an interface's own: then
// another host may have it too, for the same interface or for another one of the VPC (AddressPorts). Or it is that of a public load balancer, which
// several hosts have.
type HostPiece struct {
	// Address is the public address.
	Address string
	// First is the first port, a multiple of ports. For ping it is the ID.
	First int32
	// Ports is how many there are: a power of two, from 64 to 32768. So a forwarder finds a piece by a port without its last
	// 6 bits: it has one entry for each 64 ports, whatever the sizes are. Or 65536, with 0 as first: the whole address. That is one
	// entry, without ports.
	Ports int32
	// Giving is the number of this giving. The same ports may come again with another one: that is another piece, and what
	// was said of the one before does not count for it. The numbers of two addresses say nothing about each other.
	Giving int64
	// Endpoint is the name of the Endpoint of the interface. A forwarder does not need it.
	Endpoint types.UID
	// Balancer is the name of the BalancerState whose address it is, in place of endpoint. Such a piece is a whole one, each host with a target
	// has one, and it is Open or Closing. A forwarder lets that host send as the address, and sends nothing there for this piece: what comes
	// from outside goes by the BalancerState.
	Balancer types.UID
	// State is Open, Resting or Closing. A forwarder does not look at it: it passes on what belongs to a piece as long as
	// the piece is here. But what comes from outside for a whole one of an interface it sends only to a host where that is Open, and of several to
	// the one with the highest giving.
	State PieceState
}

// HostPortsSpec has the pieces of a host. Two of them never overlap.
type HostPortsSpec struct {
	// Restored: the pieces are those of a backup, and a forwarder may still have the table from before the restore. The host goes on with
	// each piece that it has already, also for new connections, and opens none of the others until this is false. It closes what is not
	// here as always. A forwarder does not look at it.
	Restored bool
	Pieces   []HostPiece
}

// PortsNeed is an interface that needs more ports of a family.
type PortsNeed struct {
	// Endpoint is the name of its Endpoint.
	Endpoint types.UID
	// Family is IPv4 or IPv6.
	Family string
	// Has is how many ports of that family the host has open for it. If the provider has given more since, it waits until the host
	// says something else. So it can be said again and again, and counts once.
	Has int32
}

// ClosedPiece is a piece that the host closed.
type ClosedPiece struct {
	// Address, First and Giving are those of the piece in spec.
	Address string
	First   int32
	Giving  int64
}

// HostPortsStatus is what the host says of its pieces.
type HostPortsStatus struct {
	// Needs are the interfaces that need more: half of what they have is in use for one destination.
	Needs []PortsNeed
	// Closed are the pieces of spec that are closed, in the kernel too: those that had to be, those that the host closed as they were
	// empty for some time, those of an interface that does not run there any more, and all of them after the machine was started again.
	// The host never opens one of them again, whatever spec still says. It takes one out of this list once it is not in spec
	// any more.
	Closed []ClosedPiece
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// HostPorts has the pieces of public addresses that the VMs of a host get out by: ports of a NATGateway (NATDedicated), or a whole address
// of their own or of a load balancer, which VMs are also reached at from outside, if their groups let that in. There is one for each host, also
// for one without a piece, and its name is that of the HostState. It is an object of its own as all forwarders follow it, and a
// HostState is written every few seconds.
//
// The host goes by its own one alone:
//   - It opens a piece that is new here for that interface, and for no other.
//   - It closes at once what it has and this does not name with the same address, ports, giving and endpoint. That comes before
//     it says in HostState.status.applied that it is up to the version of this: so whoever reads there that a host has
//     applied something of this life of the store knows that it has nothing left from another life.
//   - Without contact it keeps what it has, and says later what it closed.
//   - While there is no HostPorts for it, it leaves everything as it is, and is up to no version.
//
// A forwarder follows all of them, and goes by nothing else to find a host:
//   - From outside, it sends what comes for a port of a piece to the TunnelHost with the name of this, at its number. All else is dropped.
//   - From a host, it lets out only what has an address and a port of a piece of that host as its source.
//   - It has no entry for a host whose TunnelHost has something in droppedFor, or is not there: after a restore that is each host that
//     has not yet closed what it had before.
//   - It looks for a whole address of an interface first, then for a public BalancerState, and then for ports.
//   - What it has may be old: then a host drops what is neither for a connection that it knows nor for a whole address that it has. So
//     nobody waits for a forwarder, but for one time: after a restore nothing is given out until each has the new table, or 30 s are over (Forwarder.status.applied).
//   - An address with a piece here that is in no range of an AddressPool gets a route of its own: it stays with its owner
//     when its range is taken from the pool.
type HostPorts struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec   HostPortsSpec
	Status HostPortsStatus
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// HostPortsList is a list of HostPorts.
type HostPortsList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []HostPorts
}
