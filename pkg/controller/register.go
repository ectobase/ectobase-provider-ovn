// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	networkingv1alpha1 "github.com/ectobase/ectobase/api/networking/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
)

// Register registers a ServiceAccount of central's namespace for providers as the identity of the
// NetworkPlugin. Central lets no provider do that itself, so the installer does. The NetworkPlugin
// is never deleted: every grant names its UID.
func Register(ctx context.Context, c client.Client, plugin, serviceAccount string) error {
	sa := &corev1.ServiceAccount{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: runtimev1alpha1.ProviderNamespace, Name: serviceAccount}, sa); err != nil {
		return fmt.Errorf("the ServiceAccount of the provider: %w", err)
	}
	ref := networkingv1alpha1.ProviderIdentityReference{Name: sa.Name, UID: sa.UID}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p, there, err := get(ctx, c, "", plugin, &networkingv1alpha1.NetworkPlugin{})
		switch {
		case err != nil:
			return err
		case !there:
			return c.Create(ctx, &networkingv1alpha1.NetworkPlugin{ObjectMeta: metav1.ObjectMeta{Name: plugin}, Spec: networkingv1alpha1.NetworkPluginSpec{IdentityRef: ref}})
		case p.Spec.IdentityRef == ref:
			return nil
		}
		p.Spec.IdentityRef = ref
		return c.Update(ctx, p)
	})
}
