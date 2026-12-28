// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package install registers both versions of the record.ovn.ectobase.dev group.
package install

import (
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	"github.com/ectobase/ectobase-provider-ovn/api/record"
	"github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
)

// Install registers the group in a scheme.
func Install(scheme *runtime.Scheme) {
	utilruntime.Must(record.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(scheme.SetVersionPriority(v1alpha1.SchemeGroupVersion))
}
