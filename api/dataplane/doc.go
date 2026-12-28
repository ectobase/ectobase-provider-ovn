// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// +k8s:deepcopy-gen=package
// +groupName=dataplane.ovn.ectobase.dev

// Package dataplane is the internal version of the dataplane.ovn.ectobase.dev group:
// the state that the hosts follow, and what they say. Only the provider writes it, but for
// the status of a HostState, which is its host's.
package dataplane
