// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package apiserver is ectobase-ovn-apiserver: the API of the provider, with an etcd of its
// own. Users come through central's API server, hosts and the controller directly, all to one
// port. It serves the hosts also while central is away, and starts without it.
package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/spf13/pflag"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	genericregistry "k8s.io/apiserver/pkg/registry/generic/registry"
	genericapiserver "k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/apiserver/pkg/server/healthz"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"go.opendefense.cloud/kit/apiserver"
	kitrest "go.opendefense.cloud/kit/apiserver/rest"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplaneinstall "github.com/ectobase/ectobase-provider-ovn/api/dataplane/install"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovninstall "github.com/ectobase/ectobase-provider-ovn/api/ovn/install"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordinstall "github.com/ectobase/ectobase-provider-ovn/api/record/install"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/authn"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/authz"
	"github.com/ectobase/ectobase-provider-ovn/internal/apiserver/registry"
	"github.com/ectobase/ectobase-provider-ovn/internal/identity"
	"github.com/ectobase/ectobase-provider-ovn/internal/openapi"
)

const (
	name = "ectobase-ovn"
	// readCAs is how often the ClientCAs are read: a new cell is let in after that at most.
	readCAs = 5 * time.Second
	// askCentral is how long a create waits for central's word on the namespace.
	askCentral = 10 * time.Second
)

// server is what the parts of the API server share.
type server struct {
	controllerCA, forwarderCA, centralKubeconfig string
	adminGroups                                  []string

	stores map[string]*genericregistry.Store // by resource
	cas    authn.CAs
	ready  atomic.Bool // the ClientCAs were read once
	filled atomic.Bool // the watch caches were filled once
}

// Main runs the API server with the arguments of the process, and returns its exit code.
func Main() int {
	scheme := runtime.NewScheme()
	for _, install := range []func(*runtime.Scheme){ovninstall.Install, dataplaneinstall.Install, recordinstall.Install} {
		install(scheme)
	}
	if err := registry.AddLeases(scheme); err != nil {
		klog.ErrorS(err, "The Leases cannot be registered")
		return 1
	}
	v1 := schema.GroupVersion{Version: "v1"}
	metav1.AddToGroupVersion(scheme, v1)
	scheme.AddUnversionedTypes(v1, &metav1.Status{}, &metav1.APIVersions{}, &metav1.APIGroupList{}, &metav1.APIGroup{}, &metav1.APIResourceList{})

	s := &server{stores: map[string]*genericregistry.Store{}}
	return apiserver.NewBuilder(scheme).
		WithComponentName(name).
		WithOpenAPIDefinitions(name, identity.Version, openapi.GetOpenAPIDefinitions).
		With(apiserver.Resource(&ovn.VPC{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.Subnet{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.IPAddress{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.NetworkInterface{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.SecurityGroup{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.LoadBalancer{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.NATGateway{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.AddressPool{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&ovn.Forwarder{}, ovnv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.VPCState{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.Endpoint{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.GroupState{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.BalancerState{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.TunnelHost{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.HostState{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&dataplane.HostPorts{}, dataplanev1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&record.InterfaceRecord{}, recordv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&record.Claim{}, recordv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&record.AddressPorts{}, recordv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&record.History{}, recordv1alpha1.SchemeGroupVersion)).
		With(apiserver.Resource(&record.ClientCA{}, recordv1alpha1.SchemeGroupVersion)).
		WithAPIGroupFn(registry.Leases).
		WithGroupVersions(coordinationv1.SchemeGroupVersion).
		WithStorageDecorator(s.keep).
		WithStandalone(apiserver.Standalone{Authentication: s.authentication, Authorization: s.authorization, Admission: s.admission}).
		WithFlags(s.addFlags).
		Execute()
}

func (s *server) addFlags(fs *pflag.FlagSet) {
	fs.StringVar(&s.controllerCA, "controller-ca-file", "", "The CA (PEM) of the controller's certificate, whose name is "+authn.ControllerName+". Required.")
	fs.StringVar(&s.forwarderCA, "forwarder-ca-file", "", "The CAs (PEM) of forwarders' certificates, whose name is forwarder:<name>. They may be from another PKI, and nothing else counts from them: so none of them may be that of the controller, of a cell or of central's front proxy. A changed file is read without a restart. Empty: there are no forwarders.")
	fs.StringVar(&s.centralKubeconfig, "central-kubeconfig", "", "How to reach central's API, to look whether a namespace is there. Empty: as a pod of central's cluster. The server starts without central.")
	fs.StringSliceVar(&s.adminGroups, "admin-groups", nil, "Groups of central's users who may do everything here, also while nothing is served after a restore. The group system:masters always may.")
}

// keep remembers the stores, for what looks at other objects.
func (s *server) keep(_, path string, store kitrest.Storage) (kitrest.Storage, error) {
	s.stores[path] = kitrest.Unwrap(store)
	return store, nil
}

func (s *server) authentication(c *genericapiserver.RecommendedConfig) (authenticator.Request, error) {
	if s.controllerCA == "" {
		return nil, errors.New("--controller-ca-file is required")
	}
	controller, err := dynamiccertificates.NewDynamicCAContentFromFile("controller-ca", s.controllerCA)
	if err != nil {
		return nil, fmt.Errorf("--controller-ca-file: %w", err)
	}
	cas := []dynamiccertificates.CAContentProvider{controller, &s.cas}
	var forwarders dynamiccertificates.CAContentProvider
	if s.forwarderCA != "" {
		f, err := dynamiccertificates.NewDynamicCAContentFromFile("forwarder-ca", s.forwarderCA)
		if err != nil {
			return nil, fmt.Errorf("--forwarder-ca-file: %w", err)
		}
		forwarders, cas = f, append(cas, f)
	}
	for _, ca := range cas {
		if err := c.Authentication.ApplyClientCert(ca, c.SecureServing); err != nil {
			return nil, err
		}
	}
	if err := c.AddPostStartHook("client-cas", func(hook genericapiserver.PostStartHookContext) error {
		go s.followCAs(hook)
		return nil
	}); err != nil {
		return nil, err
	}
	c.AddReadyzChecks(healthz.NamedCheck("client-cas", func(*http.Request) error {
		if !s.ready.Load() {
			return errors.New("the ClientCAs were not read yet")
		}
		return nil
	}), healthz.NamedCheck("watch-caches", s.cachesFilled))
	return authn.New(authn.Options{Copies: &s.cas, Controller: controller, Forwarders: forwarders, AdminGroups: s.adminGroups, ParseHost: authn.ParseHost}), nil
}

// cachesFilled keeps a server that just started from getting requests that it would have to turn
// away. Later it does not count: whoever is connected stays.
func (s *server) cachesFilled(*http.Request) error {
	if s.filled.Load() {
		return nil
	}
	for resource, store := range s.stores {
		if err := store.ReadinessCheck(); err != nil {
			return fmt.Errorf("%s: %w", resource, err)
		}
	}
	s.filled.Store(true)
	return nil
}

// followCAs reads the ClientCAs from the store, until ctx ends. While they cannot be read,
// those from before count.
func (s *server) followCAs(ctx context.Context) {
	list := registry.ListFrom(s.stores)
	said := ""
	for t := time.NewTicker(readCAs); ; {
		all, err := list(ctx, "clientcas", fields.Everything())
		if err == nil {
			err = s.cas.Set(all.(*record.ClientCAList).Items)
			s.ready.Store(true)
		}
		now := ""
		if err != nil {
			now = err.Error()
		}
		if now != said && err != nil {
			klog.ErrorS(err, "The ClientCAs cannot be read")
		}
		said = now
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (s *server) authorization(c *genericapiserver.RecommendedConfig) (authorizer.Authorizer, authorizer.RuleResolver, error) {
	chain := c.BuildHandlerChainFunc
	c.BuildHandlerChainFunc = func(h http.Handler, conf *genericapiserver.Config) http.Handler {
		return chain(gate(h, conf.Serializer, s.served), conf)
	}
	return authz.New(s.vpcs), nil, nil
}

// served reads the History from etcd, not from the watch cache, as vpcs does: a Get without a
// resourceVersion never comes from the cache.
func (s *server) served(ctx context.Context) (bool, error) {
	h, err := s.stores["histories"].Get(ctx, record.HistoryName, &metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return h.(*record.History).Spec.Served, nil
}

func (s *server) vpcs(ctx context.Context, host string) ([]types.UID, error) {
	h, err := s.stores["hoststates"].Get(ctx, host, &metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return h.(*dataplane.HostState).Spec.VPCs, nil
}

func (s *server) admission(*genericapiserver.RecommendedConfig) (admission.Interface, error) {
	cfg, err := rest.InClusterConfig()
	if s.centralKubeconfig != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", s.centralKubeconfig)
	}
	if err != nil {
		return nil, fmt.Errorf("central's API (--central-kubeconfig): %w", err)
	}
	cfg.QPS = -1 // it asks once for each object that is made, and central can defend itself. The default is 5 a second
	central, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return admission.NewChainHandler(&registry.Checks{
		List: registry.ListFrom(s.stores),
		NamespaceActive: func(ctx context.Context, name string) (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, askCentral)
			defer cancel()
			ns, err := central.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			} else if err != nil {
				return false, err
			}
			return ns.DeletionTimestamp.IsZero(), nil
		},
	}), nil
}
