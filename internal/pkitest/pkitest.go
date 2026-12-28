// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package pkitest makes CAs and certificates for tests.
package pkitest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"testing"
	"time"
)

// CA issues certificates.
type CA struct {
	// PEM is its certificate.
	PEM  []byte
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// Pair is a certificate with its key, both in PEM.
type Pair struct {
	Cert, Key []byte
	Leaf      *x509.Certificate
}

// New makes a CA.
func New(t testing.TB, name string) *CA {
	key := newKey(t)
	c := &x509.Certificate{SerialNumber: serial(t), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	pemBytes, cert := sign(t, c, c, key, key)
	return &CA{PEM: pemBytes, cert: cert, key: key}
}

// Issue makes a certificate for a client, which also serves at 127.0.0.1, localhost, and 10.9.0.254, where
// our programs are in the lab.
func (ca *CA) Issue(t testing.TB, name string, groups ...string) Pair {
	key := newKey(t)
	c := &x509.Certificate{SerialNumber: serial(t), Subject: pkix.Name{CommonName: name, Organization: groups}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv4(10, 9, 0, 254)},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, leaf := sign(t, c, ca.cert, key, ca.key)
	return Pair{Cert: certPEM, Key: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), Leaf: leaf}
}

func newKey(t testing.TB) *ecdsa.PrivateKey {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func serial(t testing.TB) *big.Int {
	n, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func sign(t testing.TB, c, parent *x509.Certificate, key, parentKey *ecdsa.PrivateKey) ([]byte, *x509.Certificate) {
	der, err := x509.CreateCertificate(rand.Reader, c, parent, key.Public(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), cert
}

// Kept is a CA for another process.
type Kept struct{ Cert, Key []byte }

// Keep gives the CA to another process.
func (ca *CA) Keep() Kept {
	key, err := x509.MarshalECPrivateKey(ca.key)
	if err != nil {
		panic(err)
	}
	return Kept{Cert: ca.cert.Raw, Key: key}
}

// Restore takes a CA from another process.
func Restore(t testing.TB, k Kept) *CA {
	cert, err := x509.ParseCertificate(k.Cert)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.ParseECPrivateKey(k.Key)
	if err != nil {
		t.Fatal(err)
	}
	return &CA{PEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.Cert}), cert: cert, key: key}
}
