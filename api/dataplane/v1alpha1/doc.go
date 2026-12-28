// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// +k8s:openapi-gen=true
// +k8s:deepcopy-gen=package
// +k8s:conversion-gen=github.com/ectobase/ectobase-provider-ovn/api/dataplane
// +k8s:defaulter-gen=TypeMeta
// +k8s:openapi-model-package=dev.ectobase.ovn.dataplane.v1alpha1
// +groupName=dataplane.ovn.ectobase.dev

// Package v1alpha1 is the v1alpha1 version of the dataplane.ovn.ectobase.dev API:
// the state that the hosts follow, and what they say. Only the provider writes it, but for
// the status of a HostState, which is its host's.
package v1alpha1
