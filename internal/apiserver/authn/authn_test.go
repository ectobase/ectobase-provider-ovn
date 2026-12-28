// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package authn

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"k8s.io/apiserver/pkg/server/dynamiccertificates"

	"github.com/ectobase/ectobase-provider-ovn/api/record"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
)

func clientCA(cell string, ca *pkitest.CA, names ...string) record.ClientCA {
	return record.ClientCA{Spec: record.ClientCASpec{Cell: cell, CABundle: ca.PEM, Names: names}}
}

func TestWhoIsIt(t *testing.T) {
	front, own, a, b, shared, other := pkitest.New(t, "front"), pkitest.New(t, "own"), pkitest.New(t, "cell"), pkitest.New(t, "cell"), pkitest.New(t, "shared"), pkitest.New(t, "other")
	controllerCA, err := dynamiccertificates.NewStaticCAContent("controller", own.PEM)
	if err != nil {
		t.Fatal(err)
	}
	cas := &CAs{}
	if err := cas.Set([]record.ClientCA{clientCA("", front, "front-proxy-client"), clientCA("a", a), clientCA("b", b), clientCA("c", shared), clientCA("d", shared)}); err != nil {
		t.Fatal(err)
	}
	who := New(Options{Copies: cas, Controller: controllerCA, AdminGroups: []string{"ops"}, ParseHost: ParseHost})

	const host, hosts = "system:hypervisor:h1", "ectobase:hypervisors"
	proxy := front.Issue(t, "front-proxy-client")
	alice := http.Header{"X-Remote-User": {"alice"}, "X-Remote-Group": {"dev"}}
	named := func(name string, groups ...string) http.Header {
		return http.Header{"X-Remote-User": {name}, "X-Remote-Group": groups}
	}
	for name, c := range map[string]struct {
		cert    *x509.Certificate
		headers http.Header
		path    string
		want    string // the name and the groups, or "" for nobody
		host    string
	}{
		"a user":                          {proxy.Leaf, alice, "", "alice dev", ""},
		"an administrator":                {proxy.Leaf, named("root", "system:masters", "dev"), "", "root ovn.ectobase.dev:admins dev", ""},
		"an administrator by a flag":      {proxy.Leaf, named("eve", "ops"), "", "eve ops ovn.ectobase.dev:admins", ""},
		"central's API server itself":     {proxy.Leaf, named("system:apiserver", "system:masters"), "", "central:system:apiserver ovn.ectobase.dev:admins", ""},
		"a host":                          {a.Issue(t, host, hosts).Leaf, nil, "", "ovn.ectobase.dev:host:a.h1 ovn.ectobase.dev:hosts", "a.h1"},
		"the same name in another cell":   {b.Issue(t, host, hosts).Leaf, nil, "", "ovn.ectobase.dev:host:b.h1 ovn.ectobase.dev:hosts", "b.h1"},
		"a host that says it is alice":    {a.Issue(t, host, hosts).Leaf, alice, "", "ovn.ectobase.dev:host:a.h1 ovn.ectobase.dev:hosts", "a.h1"},
		"the controller":                  {own.Issue(t, ControllerName).Leaf, nil, "", "ectobase-ovn-controller ovn.ectobase.dev:controller", ""},
		"health, without a certificate":   {nil, nil, "/readyz", "system:anonymous system:unauthenticated", ""},
		"a user who says it is a host":    {proxy.Leaf, named("ovn.ectobase.dev:host:a.h1", GroupHosts), "", "", ""},
		"a user in the hosts' group":      {proxy.Leaf, named("alice", GroupHosts), "", "", ""},
		"a user in the admins' group":     {proxy.Leaf, named("alice", GroupAdmins), "", "", ""},
		"another name of the front proxy": {front.Issue(t, "other").Leaf, alice, "", "", ""},
		"the front proxy without a user":  {proxy.Leaf, nil, "", "", ""},
		"no certificate":                  {nil, alice, "", "", ""},
		"a CA that nobody knows":          {other.Issue(t, host, hosts).Leaf, alice, "", "", ""},
		"cells with the same CA":          {shared.Issue(t, host, hosts).Leaf, nil, "", "", ""},
		"a cell's controller":             {a.Issue(t, "ectobase:cell-agent", "ectobase:cell-agent").Leaf, nil, "", "", ""},
		"a host without the group":        {a.Issue(t, host).Leaf, nil, "", "", ""},
		"a host with two groups":          {a.Issue(t, host, hosts, "ectobase:cell-admins").Leaf, nil, "", "", ""},
		"a host without a name":           {a.Issue(t, "system:hypervisor:", hosts).Leaf, nil, "", "", ""},
		"a cell's controller of our name": {a.Issue(t, ControllerName).Leaf, nil, "", "", ""},
		"somebody else of our own CA":     {own.Issue(t, host, hosts).Leaf, nil, "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := c.path
			if path == "" {
				path = "/apis"
			}
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.TLS = &tls.ConnectionState{}
			if c.cert != nil {
				r.TLS.PeerCertificates = []*x509.Certificate{c.cert}
			}
			for k, v := range c.headers {
				r.Header[k] = slices.Clone(v)
			}
			resp, ok, err := who.AuthenticateRequest(r)
			if !ok {
				if c.want != "" {
					t.Fatalf("nobody: %v", err)
				}
				return
			}
			got := strings.Join(append([]string{resp.User.GetName()}, resp.User.GetGroups()...), " ")
			if got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
			if h, _ := HostName(resp.User); h != c.host {
				t.Errorf("host %q, want %q", h, c.host)
			}
		})
	}
}

type told int

func (l *told) Enqueue() { *l++ }

// A CA that is replaced counts at once, and one that is broken takes nothing from the others.
func TestCAsChange(t *testing.T) {
	first, second := pkitest.New(t, "cell"), pkitest.New(t, "cell")
	var l told
	cas := &CAs{}
	cas.AddListener(&l)
	who := New(Options{Copies: cas, Controller: cas, ParseHost: ParseHost})
	gets := func(ca *pkitest.CA) bool {
		r := httptest.NewRequest(http.MethodGet, "/apis", nil)
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{ca.Issue(t, "system:hypervisor:h1", "ectobase:hypervisors").Leaf}}
		_, ok, _ := who.AuthenticateRequest(r)
		return ok
	}
	if gets(first) {
		t.Error("in, without a CA")
	}
	for _, c := range []struct {
		all           []record.ClientCA
		broken        bool
		first, second bool
		told          told
	}{
		{[]record.ClientCA{clientCA("a", first)}, false, true, false, 1},
		{[]record.ClientCA{clientCA("a", first)}, false, true, false, 1},
		{[]record.ClientCA{clientCA("a", &pkitest.CA{PEM: append(slices.Clone(first.PEM), second.PEM...)})}, false, true, true, 2},
		{[]record.ClientCA{clientCA("b", &pkitest.CA{PEM: []byte("x")}), clientCA("a", second)}, true, false, true, 3},
	} {
		if err := cas.Set(c.all); (err != nil) != c.broken {
			t.Errorf("Set: %v", err)
		}
		if gets(first) != c.first || gets(second) != c.second || l != c.told {
			t.Errorf("first %v, second %v, told %d, want %+v", gets(first), gets(second), l, c)
		}
	}
}
