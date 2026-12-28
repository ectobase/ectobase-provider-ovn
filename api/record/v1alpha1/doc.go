// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// +k8s:openapi-gen=true
// +k8s:deepcopy-gen=package
// +k8s:conversion-gen=github.com/ectobase/ectobase-provider-ovn/api/record
// +k8s:defaulter-gen=TypeMeta
// +k8s:openapi-model-package=dev.ectobase.ovn.record.v1alpha1
// +groupName=record.ovn.ectobase.dev

// Package v1alpha1 is the v1alpha1 version of the record.ovn.ectobase.dev API: what
// the provider's controller remembers. Nobody else reads or writes it.
package v1alpha1
