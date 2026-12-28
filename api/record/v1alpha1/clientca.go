// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FrontProxy is the name of the ClientCA of central's API server.
const FrontProxy = "front-proxy"

// ClientCASpec says whose certificates the API server takes.
type ClientCASpec struct {
	// Cell is the cell whose hosts have certificates of these CAs. Empty: they are those of
	// central's API server, which may say who a user is.
	// +optional
	Cell string `json:"cell,omitempty"`
	// Names are the common names that central's API server may have in its certificate. Not
	// for a cell.
	// +optional
	// +listType=set
	Names []string `json:"names,omitempty"`
	// CABundle are the CAs, in PEM. There are two while one is replaced.
	CABundle []byte `json:"caBundle"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ClientCA is the provider's own copy of a CA that central knows, so that the API server
// starts and serves the hosts also while central is away. The controller keeps it up to date.
// Its name is FrontProxy, or that of the cell (CellCA).
type ClientCA struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec ClientCASpec `json:"spec"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ClientCAList is a list of ClientCAs.
type ClientCAList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ClientCA `json:"items"`
}
