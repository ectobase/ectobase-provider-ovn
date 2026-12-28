// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"bytes"
	"crypto/x509"
	"fmt"
	"sync"

	x509request "k8s.io/apiserver/pkg/authentication/request/x509"
	"k8s.io/apiserver/pkg/server/dynamiccertificates"
	"k8s.io/client-go/util/cert"

	"github.com/ectobase/ectobase-provider-ovn/api/record"
)

// CAs are the CAs of the ClientCAs, for the authenticator and for the hint to clients in TLS
// which certificate to send. They change while the server runs.
type CAs struct {
	mu        sync.RWMutex
	bundle    []byte
	front     verifier
	cells     map[string]verifier
	listeners []dynamiccertificates.Listener
}

type verifier struct {
	options x509.VerifyOptions
	names   []string
}

var _ dynamiccertificates.CAContentProvider = &CAs{}

func newVerifier(ca record.ClientCASpec) (verifier, error) {
	certs, err := cert.ParseCertsPEM(ca.CABundle)
	if err != nil {
		return verifier{}, err
	}
	o := x509request.DefaultVerifyOptions() // for the certificates of clients
	o.Roots = x509.NewCertPool()
	for _, c := range certs {
		o.Roots.AddCert(c)
	}
	return verifier{options: o, names: ca.Names}, nil
}

// Set takes all that there are. One that cannot be read is left out, and is in the error.
func (c *CAs) Set(all []record.ClientCA) error {
	var bundle []byte
	var front verifier
	var broken error
	cells := map[string]verifier{}
	for _, ca := range all {
		v, err := newVerifier(ca.Spec)
		if err != nil {
			broken = fmt.Errorf("ClientCA %s: %w", ca.Name, err)
			continue
		}
		bundle = append(append(bundle, ca.Spec.CABundle...), '\n')
		if ca.Spec.Cell == "" {
			front = v
		} else {
			cells[ca.Spec.Cell] = v
		}
	}
	c.mu.Lock()
	changed := !bytes.Equal(bundle, c.bundle)
	c.bundle, c.front, c.cells = bundle, front, cells
	listeners := c.listeners
	c.mu.Unlock()
	if changed {
		for _, l := range listeners {
			l.Enqueue()
		}
	}
	return broken
}

// Name is for the log.
func (c *CAs) Name() string { return "ClientCAs" }

// CurrentCABundleContent is all of them, in PEM.
func (c *CAs) CurrentCABundleContent() []byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.bundle
}

// VerifyOptions is never enough: which CA a certificate is of says who it is.
func (c *CAs) VerifyOptions() (x509.VerifyOptions, bool) { return x509.VerifyOptions{}, false }

// AddListener has l told of each change.
func (c *CAs) AddListener(l dynamiccertificates.Listener) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listeners = append(c.listeners, l)
}

func (c *CAs) frontProxy() (x509.VerifyOptions, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.front.options, c.front.options.Roots != nil
}

func (c *CAs) frontProxyNames() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.front.names
}

func (c *CAs) ofCells() map[string]verifier {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cells // Set makes another one
}
