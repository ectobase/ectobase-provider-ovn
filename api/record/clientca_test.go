// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package record

import (
	"context"
	"testing"

	"k8s.io/client-go/util/cert"
)

func TestClientCA(t *testing.T) {
	pem, _, err := cert.GenerateSelfSignedCertKey("ca", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		object string
		spec   ClientCASpec
		want   string
	}{
		"central":            {FrontProxy, ClientCASpec{Names: []string{"front-proxy-client"}, CABundle: pem}, ""},
		"a cell":             {CellCA("a"), ClientCASpec{Cell: "a", CABundle: pem}, ""},
		"another cell":       {CellCA("b"), ClientCASpec{Cell: "a", CABundle: pem}, "must be cell.a"},
		"central for a cell": {CellCA("a"), ClientCASpec{CABundle: pem}, "must be front-proxy"},
		"a cell for central": {FrontProxy, ClientCASpec{Cell: "a", CABundle: pem}, "must be cell.a"},
		"two labels":         {CellCA("a.b"), ClientCASpec{Cell: "a.b", CABundle: pem}, "spec.cell"},
		"names for a cell":   {CellCA("a"), ClientCASpec{Cell: "a", Names: []string{"x"}, CABundle: pem}, "spec.names"},
		"no CA":              {CellCA("a"), ClientCASpec{Cell: "a"}, "spec.caBundle"},
		"no certificate":     {CellCA("a"), ClientCASpec{Cell: "a", CABundle: []byte("x")}, "spec.caBundle"},
	} {
		t.Run(name, func(t *testing.T) {
			o := &ClientCA{Spec: c.spec}
			o.Name = c.object
			wants(t, o.Validate(context.Background()), c.want)
			wants(t, o.ValidateUpdate(context.Background(), o), c.want)
		})
	}
}
