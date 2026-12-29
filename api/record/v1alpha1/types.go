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
	// Scope is where it is unique: ScopeNumbers for the numbers of routers and switches, or
	// one of a subnet (AddressScope, PortScope). The provider lists by it (the field selector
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
	// Served: the hosts get the state, and calls are answered. After a restore it is false
	// until the cells said which VMs run.
	// +optional
	Served bool `json:"served,omitempty"`
	// WaitsFor are the cells that did not yet say, after a restore, which VMs run there. Nothing
	// is served before each of them did, or is in GoneCells.
	// +optional
	// +listType=set
	WaitsFor []string `json:"waitsFor,omitempty"`
	// GoneCells are cells that an operator says are gone, so that nobody waits for them. A VM
	// there has no network until its cell is back and asks for it again.
	// +optional
	// +listType=set
	GoneCells []string `json:"goneCells,omitempty"`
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
