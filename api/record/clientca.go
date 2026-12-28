// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/util/cert"

	"go.opendefense.cloud/kit/apiserver/resource"
	"go.opendefense.cloud/kit/apiserver/rest"
)

// FrontProxy is the name of the ClientCA of central's API server.
const FrontProxy = "front-proxy"

// ClientCASpec says whose certificates the API server takes.
type ClientCASpec struct {
	// Cell is the cell whose hosts have certificates of these CAs. Empty: they are those of
	// central's API server, which may say who a user is.
	Cell string
	// Names are the common names that central's API server may have in its certificate. Not
	// for a cell.
	Names []string
	// CABundle are the CAs, in PEM. There are two while one is replaced.
	CABundle []byte
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ClientCA is the provider's own copy of a CA that central knows, so that the API server
// starts and serves the hosts also while central is away. The controller keeps it up to date.
// Its name is FrontProxy, or that of the cell (CellCA).
type ClientCA struct {
	metav1.TypeMeta
	metav1.ObjectMeta

	Spec ClientCASpec
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ClientCAList is a list of ClientCAs.
type ClientCAList struct {
	metav1.TypeMeta
	metav1.ListMeta

	Items []ClientCA
}

const cellCA = "cell."

// CellCA is the name of the ClientCA of a cell.
func CellCA(cell string) string { return cellCA + cell }

var (
	_ resource.Object      = &ClientCA{}
	_ rest.Validater       = &ClientCA{}
	_ rest.ValidateUpdater = &ClientCA{}
)

// GetObjectMeta returns the metadata.
func (o *ClientCA) GetObjectMeta() *metav1.ObjectMeta { return &o.ObjectMeta }

// NamespaceScoped says whether it is in a namespace.
func (o *ClientCA) NamespaceScoped() bool { return false }

// New returns an empty one.
func (o *ClientCA) New() runtime.Object { return &ClientCA{} }

// NewList returns an empty list.
func (o *ClientCA) NewList() runtime.Object { return &ClientCAList{} }

// GetSingularName is the name of one.
func (o *ClientCA) GetSingularName() string { return "clientca" }

// GetGroupResource is its resource.
func (o *ClientCA) GetGroupResource() schema.GroupResource { return groupResource("clientcas") }

// Validate checks a ClientCA. One that cannot be read would shut out a whole cell.
func (o *ClientCA) Validate(context.Context) field.ErrorList {
	var errs field.ErrorList
	want := FrontProxy
	if o.Spec.Cell != "" {
		want = CellCA(o.Spec.Cell)
		for _, msg := range validation.IsDNS1123Label(o.Spec.Cell) {
			errs = append(errs, field.Invalid(specPath.Child("cell"), o.Spec.Cell, msg))
		}
		if len(o.Spec.Names) > 0 {
			errs = append(errs, field.Forbidden(specPath.Child("names"), "the certificate of a host names the host"))
		}
	}
	if o.Name != want {
		errs = append(errs, field.Invalid(namePath, o.Name, "must be "+want))
	}
	if _, err := cert.ParseCertsPEM(o.Spec.CABundle); err != nil {
		errs = append(errs, field.Invalid(specPath.Child("caBundle"), "", err.Error()))
	}
	return errs
}

// ValidateUpdate checks the same.
func (o *ClientCA) ValidateUpdate(ctx context.Context, _ runtime.Object) field.ErrorList {
	return o.Validate(ctx)
}
