// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// RunState is how far a run is on or off the network.
type RunState string

const (
	// RunTarget is the target of a live move. Its port is closed.
	RunTarget RunState = "Target"
	// RunPlaced is where the interface is: the Endpoint's place.
	RunPlaced RunState = "Placed"
	// RunClosing has to go, and its host has not yet said that its port is closed.
	RunClosing RunState = "Closing"
)

// Run is an attachment that was committed. It goes from the record once its host said that
// its port is closed.
type Run struct {
	// Attachment is the attachment_id.
	Attachment string `json:"attachment"`
	// Epoch is that of the interface. It is above the Machine's if the interface was added later.
	Epoch int64 `json:"epoch"`
	// Host is the name of its TunnelHost.
	Host string `json:"host"`
	// NetworkInterface is the UID of the one that it has: the name of its Endpoint.
	NetworkInterface types.UID `json:"networkInterface"`
	// State is Target, Placed or Closing.
	State RunState `json:"state"`
}

// InterfaceRecordSpec is all that the provider has to remember of an interface.
type InterfaceRecordSpec struct {
	// MachineID and Interface are the subject in ERI.
	MachineID string `json:"machineID"`
	Interface string `json:"interface"`
	// Subject is the state of eri/subject, as JSON: epochs, holders, delegations, and up to
	// which epoch it is fenced.
	// +optional
	Subject *runtime.RawExtension `json:"subject,omitempty"`
	// Runs are the attachments that may be on the network.
	// +optional
	// +listType=map
	// +listMapKey=attachment
	Runs []Run `json:"runs,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// InterfaceRecord is the provider's own record of an interface. Its name is that of the
// interface (dataplane.HolderName).
type InterfaceRecord struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec InterfaceRecordSpec `json:"spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// InterfaceRecordList is a list of InterfaceRecords.
type InterfaceRecordList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []InterfaceRecord `json:"items"`
}

// ClaimSpec is one address or number, and who has it.
type ClaimSpec struct {
	// Scope is where it is unique: ScopeNumbers for the numbers of routers and switches, ScopePorts
	// for those of the ports in the switch public, ScopePublic for public addresses, or one of a subnet (AddressScope, PortScope). The provider lists by it (the field selector
	// spec.scope).
	Scope string `json:"scope"`
	// Value is the address or the number.
	Value string `json:"value"`
	// Owner is who has it: the UID of a VPC, Subnet, NetworkInterface or IPAddress.
	Owner string `json:"owner"`
	// Object is where the owner is: <kind>/<namespace>/<name> (ClaimObject). If there is none
	// there with that UID or status.id, it is gone for good.
	Object string `json:"object"`
	// FreedAt is the version from which on the owner has it no more. The claim goes once
	// every host with contact applied that version. Until then nobody else gets the value.
	// +optional
	FreedAt *dataplanev1alpha1.Version `json:"freedAt,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// Claim is an address or a number that somebody has. Its name is that of the scope and the
// value (ClaimName), so nobody else can have the same.
type Claim struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ClaimSpec `json:"spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ClaimList is a list of Claims.
type ClaimList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Claim `json:"items"`
}

// HistoryName is the name of the one History.
const HistoryName = "history"

// HistorySpec is about the store itself.
type HistorySpec struct {
	// ID names this life of the store (Version.history). A restore gives it another one.
	ID string `json:"id"`
	// Served: the hosts get the state. After a restore it is false until what central says is on
	// record, and the VMs that run had a moment to get their places again.
	// +optional
	Served bool `json:"served,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// History is one object, named HistoryName.
type History struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec HistorySpec `json:"spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// HistoryList is a list of Histories.
type HistoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []History `json:"items"`
}

// AddressPiece is a piece of a public address, for as long as nobody else may have its ports.
type AddressPiece struct {
	// First is the first port, and Ports how many there are (dataplane.HostPiece). An own address of a VM is a whole piece.
	First int32 `json:"first"`
	Ports int32 `json:"ports"`
	// Giving is the number of this giving.
	Giving int64 `json:"giving"`
	// Host is the name of the TunnelHost that has it, or had it last.
	Host string `json:"host"`
	// Endpoint is the UID of the NetworkInterface that has it, or had it last. If the address is of a LoadBalancer, it is the UID of that.
	Endpoint types.UID `json:"endpoint"`
	// Waits: the host said that it is closed, or was deleted. Outside, somebody may still answer to it, so it goes only some time
	// later. There is no time here, as clocks need not agree: a controller that starts anew waits the whole time again.
	// Until then only the same interface gets it on the same host, by another giving. A whole piece goes to any interface of the VPC.
	// +optional
	Waits bool `json:"waits,omitempty"`
}

// AddressPortsSpec is who has which ports of a public address.
type AddressPortsSpec struct {
	// Address is the public address.
	Address string `json:"address"`
	// Owner is the UID of whom the address serves, and Object where that is: <kind>/<namespace>/<name> (ClaimObject), of a
	// NATGateway or a LoadBalancer, or of the VPC (status.id) if it is an own address of VMs. They cannot be changed: for somebody else the last piece
	// has to be gone, and this object with it. So as long as an own address waits, this says which VPC had it last.
	Owner  string `json:"owner"`
	Object string `json:"object"`
	// Given is the number of the last giving. It begins anywhere, so that one that somebody still has from an earlier
	// object of this name does not come again.
	// +optional
	Given int64 `json:"given,omitempty"`
	// Pieces are those that somebody has, and those that wait. All other ports from 1024 on are free. Those of a VPC are all
	// whole, and of several that do not wait, each is on another host. The one with the highest giving is of the VM that has the address now.
	// A live move needs two for the same interface. For another interface of the VPC there is a new one once each host of the
	// others closed it, is deleted or is cut off. The controller sees to that: this record does not say who is cut off.
	// Those of a LoadBalancer are whole too, one for each host with a target.
	// +optional
	// +listType=atomic
	Pieces []AddressPiece `json:"pieces,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// AddressPorts is the provider's own record of a public address that several interfaces share by its ports, or that one has alone. It
// decides, and the HostPorts follow from it. It is one object for each address, as pieces have different sizes: so two that overlap are one
// write that fails, also if two controllers believe that they lead. Its name is that of the address (AddressPortsName).
type AddressPorts struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec AddressPortsSpec `json:"spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// AddressPortsList is a list of AddressPorts.
type AddressPortsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []AddressPorts `json:"items"`
}
