// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"fmt"

	coordinationv1 "k8s.io/api/coordination/v1"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apiserver/pkg/registry/generic"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/names"

	kitrest "go.opendefense.cloud/kit/apiserver/rest"
)

// The controller elects its leader with a Lease in the provider's own API, so that it needs
// no central for it. The type is that of Kubernetes, which has no storage for it in a library.

var leases = schema.GroupResource{Group: coordinationv1.GroupName, Resource: "leases"}

// AddLeases registers Leases: the same Go type is the internal version.
func AddLeases(s *runtime.Scheme) error {
	if err := coordinationv1.AddToScheme(s); err != nil {
		return err
	}
	s.AddKnownTypes(schema.GroupVersion{Group: leases.Group, Version: runtime.APIVersionInternal}, &coordinationv1.Lease{}, &coordinationv1.LeaseList{})
	if err := s.AddConversionFunc((*coordinationv1.Lease)(nil), (*coordinationv1.Lease)(nil), func(a, b any, _ conversion.Scope) error {
		a.(*coordinationv1.Lease).DeepCopyInto(b.(*coordinationv1.Lease))
		return nil
	}); err != nil {
		return err
	}
	return s.AddConversionFunc((*coordinationv1.LeaseList)(nil), (*coordinationv1.LeaseList)(nil), func(a, b any, _ conversion.Scope) error {
		a.(*coordinationv1.LeaseList).DeepCopyInto(b.(*coordinationv1.LeaseList))
		return nil
	})
}

// Leases is the API group of the Leases.
func Leases(scheme *runtime.Scheme, codecs serializer.CodecFactory, c *genericapiserver.CompletedConfig) genericapiserver.APIGroupInfo {
	s := leaseStrategy{scheme, names.SimpleNameGenerator}
	store := &genericregistry.Store{
		NewFunc:                   func() runtime.Object { return &coordinationv1.Lease{} },
		NewListFunc:               func() runtime.Object { return &coordinationv1.LeaseList{} },
		DefaultQualifiedResource:  leases,
		SingularQualifiedResource: schema.GroupResource{Group: leases.Group, Resource: "lease"},
		PredicateFunc: func(l labels.Selector, f fields.Selector) storage.SelectionPredicate {
			return storage.SelectionPredicate{Label: l, Field: f, GetAttrs: leaseAttrs}
		},
		CreateStrategy: s, UpdateStrategy: s, DeleteStrategy: s,
		TableConvertor: rest.NewDefaultTableConvertor(leases),
	}
	if err := store.CompleteWithOptions(&generic.StoreOptions{RESTOptions: prefixed{c.RESTOptionsGetter}, AttrFunc: leaseAttrs}); err != nil {
		panic(fmt.Errorf("the store of the Leases: %w", err)) // as the library does
	}
	info := genericapiserver.NewDefaultAPIGroupInfo(leases.Group, scheme, metav1.ParameterCodec, codecs)
	info.VersionedResourcesStorageMap["v1"] = map[string]rest.Storage{leases.Resource: store}
	return info
}

// prefixed puts them below the name of the group in etcd, as the library does with the rest.
type prefixed struct{ generic.RESTOptionsGetter }

func (p prefixed) GetRESTOptions(gr schema.GroupResource, example runtime.Object) (generic.RESTOptions, error) {
	o, err := p.RESTOptionsGetter.GetRESTOptions(gr, example)
	o.ResourcePrefix = kitrest.GroupScopedResourcePrefix(gr)
	return o, err
}

func leaseAttrs(obj runtime.Object) (labels.Set, fields.Set, error) {
	m := &obj.(*coordinationv1.Lease).ObjectMeta
	return m.Labels, generic.ObjectMetaFieldsSet(m, true), nil
}

type leaseStrategy struct {
	runtime.ObjectTyper
	names.NameGenerator
}

func (leaseStrategy) NamespaceScoped() bool                                            { return true }
func (leaseStrategy) PrepareForCreate(context.Context, runtime.Object)                 {}
func (leaseStrategy) PrepareForUpdate(context.Context, runtime.Object, runtime.Object) {}
func (leaseStrategy) Canonicalize(runtime.Object)                                      {}
func (leaseStrategy) AllowCreateOnUpdate(context.Context) bool                         { return false }
func (leaseStrategy) AllowUnconditionalUpdate(context.Context) bool                    { return false }
func (leaseStrategy) WarningsOnCreate(context.Context, runtime.Object) []string        { return nil }
func (leaseStrategy) WarningsOnUpdate(context.Context, runtime.Object, runtime.Object) []string {
	return nil
}

func (leaseStrategy) Validate(_ context.Context, obj runtime.Object) field.ErrorList {
	l := obj.(*coordinationv1.Lease)
	errs := apivalidation.ValidateObjectMeta(&l.ObjectMeta, true, apivalidation.NameIsDNSSubdomain, field.NewPath("metadata"))
	if d := l.Spec.LeaseDurationSeconds; d != nil && *d <= 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "leaseDurationSeconds"), *d, "must be greater than 0"))
	}
	return errs
}

func (s leaseStrategy) ValidateUpdate(ctx context.Context, obj, old runtime.Object) field.ErrorList {
	errs := apivalidation.ValidateObjectMetaUpdate(&obj.(*coordinationv1.Lease).ObjectMeta, &old.(*coordinationv1.Lease).ObjectMeta, field.NewPath("metadata"))
	return append(errs, s.Validate(ctx, obj)...)
}
