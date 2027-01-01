// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group.
const GroupName = "record.ovn.ectobase.dev"

// SchemeGroupVersion is the internal group version.
var SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: runtime.APIVersionInternal}

var (
	// SchemeBuilder registers the internal types.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme adds them to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion,
		&InterfaceRecord{}, &InterfaceRecordList{},
		&Claim{}, &ClaimList{},
		&History{}, &HistoryList{},
		&ClientCA{}, &ClientCAList{},
		&AddressPorts{}, &AddressPortsList{},
	)
	return nil
}
