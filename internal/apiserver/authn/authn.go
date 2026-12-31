// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package authn says who a request is from. There is one port for all, and the CA of the
// certificate decides:
//
//   - central's API server says in headers who the user is, and has asked before it forwards
//     whether they may;
//   - a host is what its certificate says, of the cell whose CA it is of;
//   - the controller has a certificate of the provider's own CA;
//   - a forwarder has one of the CA for forwarders, which may be somebody else's. Without that CA there are none.
//
// None of them passes for another. Without a certificate only the health of the server can be
// read.
package authn

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	apiserverapis "k8s.io/apiserver/pkg/apis/apiserver"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/request/anonymous"
	"k8s.io/apiserver/pkg/authentication/request/headerrequest"
	x509request "k8s.io/apiserver/pkg/authentication/request/x509"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
)

// The groups that only this package gives. Central cannot say that a user is in one.
const (
	reserved = "ovn.ectobase.dev:"
	// GroupHosts has the hosts, and nobody else.
	GroupHosts = reserved + "hosts"
	// GroupForwarders has the forwarders, and nobody else.
	GroupForwarders = reserved + "forwarders"
	// GroupController has the controller.
	GroupController = reserved + "controller"
	// GroupAdmins has the users who may do everything, also while nothing is served yet.
	GroupAdmins = reserved + "admins"
)

// ControllerName is the common name of the controller's certificate.
const ControllerName = "ectobase-ovn-controller"

const (
	hostPrefix      = reserved + "host:"
	forwarderPrefix = reserved + "forwarder:"
	// certForwarder is before the name of a Forwarder in its certificate.
	certForwarder = "forwarder:"
)

// HostName is the name of the TunnelHost and the HostState of u, if it is a host.
func HostName(u user.Info) (string, bool) {
	if u == nil || !slices.Contains(u.GetGroups(), GroupHosts) {
		return "", false
	}
	return strings.CutPrefix(u.GetName(), hostPrefix)
}

// ForwarderName is the name of the Forwarder of u, if it is one.
func ForwarderName(u user.Info) (string, bool) {
	if u == nil || !slices.Contains(u.GetGroups(), GroupForwarders) {
		return "", false
	}
	return strings.CutPrefix(u.GetName(), forwarderPrefix)
}

// HealthPaths may be read by anybody.
var HealthPaths = []string{"/livez", "/readyz", "/healthz"}

// Options are what the authenticator goes by.
type Options struct {
	// Copies are central's CAs.
	Copies *CAs
	// Controller is the CA of the controller.
	Controller dynamiccertificates.CAContentProvider
	// Forwarders has the CAs of forwarders. Nil: there are no forwarders.
	Forwarders dynamiccertificates.CAContentProvider
	// AdminGroups are the groups of central's users who are GroupAdmins here.
	AdminGroups []string
	// ParseHost says which host of its cell a certificate is of, by its name and its groups.
	ParseHost func(name string, groups []string) (host string, err error)
}

// New returns the authenticator.
func New(o Options) authenticator.Request {
	health := make([]apiserverapis.AnonymousAuthCondition, 0, len(HealthPaths))
	for _, p := range HealthPaths {
		health = append(health, apiserverapis.AnonymousAuthCondition{Path: p})
	}
	nobody := anonymous.NewAuthenticator(health)
	front := headerrequest.NewDynamicVerifyOptionsSecure(o.Copies.frontProxy, headerrequest.StringSliceProviderFunc(o.Copies.frontProxyNames),
		headerrequest.StaticStringSlice{"X-Remote-User"}, headerrequest.StaticStringSlice{"X-Remote-Uid"},
		headerrequest.StaticStringSlice{"X-Remote-Group"}, headerrequest.StaticStringSlice{"X-Remote-Extra-"})
	controller := x509request.NewDynamic(o.Controller.VerifyOptions, x509request.CommonNameUserConversion)
	return authenticator.RequestFunc(func(r *http.Request) (*authenticator.Response, bool, error) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			return nobody.AuthenticateRequest(r)
		}
		// First, so that nothing else ever counts from a CA for forwarders.
		if o.Forwarders != nil {
			if resp, ok, _ := of(o.Forwarders.VerifyOptions, r); ok {
				return o.forwarder(resp, r)
			}
		}
		if resp, ok, _ := front.AuthenticateRequest(r); ok {
			return o.user(resp)
		}
		if resp, ok, _ := controller.AuthenticateRequest(r); ok {
			if resp.User.GetName() != ControllerName {
				return nil, false, fmt.Errorf("%s has a certificate of the controller's CA, and is not the controller", resp.User.GetName())
			}
			return as(ControllerName, GroupController), true, nil
		}
		return o.host(r)
	})
}

// of says who r is from by its certificate, if that is of one of the CAs.
func of(cas x509request.VerifyOptionFunc, r *http.Request) (*authenticator.Response, bool, error) {
	return x509request.NewDynamic(cas, x509request.CommonNameUserConversion).AuthenticateRequest(r)
}

// forwarder takes only the name from the certificate. A CA that is also one for something else counts for nothing: who runs it could
// make both.
func (o Options) forwarder(resp *authenticator.Response, r *http.Request) (*authenticator.Response, bool, error) {
	others := map[string]x509request.VerifyOptionFunc{"the controller": o.Controller.VerifyOptions, "central's front proxy": o.Copies.frontProxy}
	for cell, ca := range o.Copies.ofCells() {
		others["the cell "+cell] = func() (x509.VerifyOptions, bool) { return ca.options, true }
	}
	for whose, cas := range others {
		if _, too, _ := of(cas, r); too {
			return nil, false, fmt.Errorf("the forwarders have the same CA as %s", whose)
		}
	}
	name, ok := strings.CutPrefix(resp.User.GetName(), certForwarder)
	if !ok || len(validation.IsDNS1123Label(name)) > 0 {
		return nil, false, fmt.Errorf("a certificate of the CA for forwarders has the name %s<name>, and not %q", certForwarder, resp.User.GetName())
	}
	return as(forwarderPrefix+name, GroupForwarders), true, nil
}

func as(name string, groups ...string) *authenticator.Response {
	return &authenticator.Response{User: &user.DefaultInfo{Name: name, Groups: groups}}
}

// user is one of central's. The group that may do everything there may here, under another
// name: the server keeps system:masters and system:apiserver for itself.
func (o Options) user(resp *authenticator.Response) (*authenticator.Response, bool, error) {
	u := user.DefaultInfo{Name: resp.User.GetName(), UID: resp.User.GetUID(), Extra: resp.User.GetExtra()}
	if strings.HasPrefix(u.Name, reserved) {
		return nil, false, fmt.Errorf("central names a user %s", u.Name)
	}
	if u.Name == user.APIServerUser {
		u.Name = "central:" + u.Name
	}
	for _, g := range resp.User.GetGroups() {
		if strings.HasPrefix(g, reserved) {
			return nil, false, fmt.Errorf("central names a user in %s", g)
		}
		if g != user.SystemPrivilegedGroup {
			u.Groups = append(u.Groups, g)
		}
		if g == user.SystemPrivilegedGroup || slices.Contains(o.AdminGroups, g) {
			u.Groups = append(u.Groups, GroupAdmins)
		}
	}
	return &authenticator.Response{User: &u}, true, nil
}

func (o Options) host(r *http.Request) (*authenticator.Response, bool, error) {
	var found *authenticator.Response
	var cell string
	for name, ca := range o.Copies.ofCells() {
		resp, ok, _ := x509request.New(ca.options, x509request.CommonNameUserConversion).AuthenticateRequest(r)
		if !ok {
			continue
		}
		if found != nil {
			return nil, false, fmt.Errorf("the cells %s and %s have the same CA", cell, name)
		}
		found, cell = resp, name
	}
	if found == nil {
		return nil, false, errors.New("the certificate is of no CA that is known here")
	}
	host, err := o.ParseHost(found.User.GetName(), found.User.GetGroups())
	if err != nil {
		return nil, false, err
	}
	return as(hostPrefix+dataplane.HostName(cell, host), GroupHosts), true, nil
}
