// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package install registers both versions of the dataplane.ovn.ectobase.dev group.
package install

import (
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
)

// Install registers the group in a scheme.
func Install(scheme *runtime.Scheme) {
	utilruntime.Must(dataplane.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(scheme.SetVersionPriority(v1alpha1.SchemeGroupVersion))
}
