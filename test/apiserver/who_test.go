// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
)

func newHost(t *testing.T, name string, vpcs ...types.UID) *dataplanev1alpha1.HostState {
	t.Helper()
	h := &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.HostStateSpec{VPCs: vpcs}}
	if err := env.controller(t).Create(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if err := env.controller(t).Create(context.Background(), &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
	return h
}

func endpoint(name string, vpc types.UID, address, host string) *dataplanev1alpha1.Endpoint {
	return &dataplanev1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.EndpointSpec{VPC: vpc, Subnet: "s", Number: 2,
		Addresses: []string{address}, Holder: "m.eth0", Place: &dataplanev1alpha1.Place{Host: host, Attachment: "att"}}}
}

// Who gets in at the one port, and to what. The first table is that of the prototype.
func TestWhoGetsIn(t *testing.T) {
	newHost(t, "a.who", "who-1")
	newHost(t, "b.who", "who-2")
	pair := hostPair(t, env.a, "who")
	alsoB, controller, stranger := hostPair(t, env.b, "who"), env.controllerPair(t), hostPair(t, pkitest.New(t, "cell"), "who")
	proxy, host, hostB, ctl, foreign, nobody := env.http(t, &env.frontProxy), env.http(t, &pair), env.http(t, &alsoB), env.http(t, &controller), env.http(t, &stranger), env.http(t, nil)
	alice := map[string]string{"X-Remote-User": "alice"}
	u := env.server.url
	mine, other, all := u+plane+"/endpoints?fieldSelector=spec.vpc%3Dwho-1", u+plane+"/endpoints?fieldSelector=spec.vpc%3Dwho-2", u+plane+"/endpoints"
	const status = `{"apiVersion":"dataplane.ovn.ectobase.dev/v1alpha1","kind":"HostState","status":{"renewTime":"2026-12-28T12:00:00.000000Z","ready":true}}`
	merge := map[string]string{"Content-Type": "application/merge-patch+json"}
	for name, c := range map[string]struct {
		who         caller
		method, url string
		headers     map[string]string
		body        string
		want        int
	}{
		"central for a user":                      {proxy, "GET", u + users + "/vpcs", alice, "", 200},
		"a host, its VPC":                         {host, "GET", mine, nil, "", 200},
		"a host, another VPC":                     {host, "GET", other, nil, "", 403},
		"a host, everything":                      {host, "GET", all, nil, "", 403},
		"a host that says it is alice":            {host, "GET", all, alice, "", 403},
		"a user who says it is a host":            {proxy, "GET", mine, map[string]string{"X-Remote-User": "ovn.ectobase.dev:host:a.who", "X-Remote-Group": "ovn.ectobase.dev:hosts"}, "", 401},
		"no certificate, but a name":              {nobody, "GET", u + users + "/vpcs", alice, "", 401},
		"no certificate, health":                  {nobody, "GET", u + "/readyz", nil, "", 200},
		"a host of a cell that nobody knows":      {foreign, "GET", mine, nil, "", 401},
		"the host of the same name in b, its own": {hostB, "GET", other, nil, "", 200},
		"the host of the same name in b, that a":  {hostB, "GET", mine, nil, "", 403},
		"a host, its orders":                      {host, "GET", u + plane + "/hoststates/a.who", nil, "", 200},
		"a host, the orders of another":           {host, "GET", u + plane + "/hoststates/b.who", nil, "", 403},
		"a host says how it is":                   {host, "PATCH", u + plane + "/hoststates/a.who/status", merge, status, 200},
		"a host says how another is":              {host, "PATCH", u + plane + "/hoststates/b.who/status", merge, status, 403},
		"a host gives itself a VPC":               {host, "PATCH", u + plane + "/hoststates/a.who", merge, `{"spec":{"vpcs":["who-2"]}}`, 403},
		"a host, the users' API":                  {host, "GET", u + users + "/vpcs", nil, "", 403},
		"a host, the claims":                      {host, "GET", u + record + "/claims", nil, "", 403},
		"a host, the history":                     {host, "GET", u + record + "/histories/history", nil, "", 200},
		"a host, from a cache":                    {host, "GET", mine + "&resourceVersion=0", nil, "", 400},
		"a host, one object from a cache":         {host, "GET", u + plane + "/hoststates/a.who?resourceVersion=0", nil, "", 400},
		"a host watches from anywhere":            {host, "GET", mine + "&watch=1", nil, "", 400},
		"the controller, everything":              {ctl, "GET", all, nil, "", 200},
		"the controller, the metrics":             {ctl, "GET", u + "/metrics", nil, "", 200},
		"a host, the metrics":                     {host, "GET", u + "/metrics", nil, "", 403},
		"a host, the ports of all":                {host, "GET", u + plane + "/hostports", nil, "", 403},
		"a host, its ports":                       {host, "GET", u + plane + "/hostports?fieldSelector=metadata.name%3Da.who", nil, "", 200},
	} {
		t.Run(name, func(t *testing.T) {
			if code, body := c.who.do(c.method, c.url, c.body, c.headers); code != c.want {
				t.Errorf("%d, want %d: %.300s", code, c.want, body)
			}
		})
	}
	// A status that came with more than a status changed nothing else.
	if code, body := host.do("PATCH", u+plane+"/hoststates/a.who/status", `{"spec":{"vpcs":["who-2"]},"status":{"renewTime":"2026-12-28T12:00:01.000000Z"}}`, merge); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if code, _ := host.do("GET", other, "", nil); code != 403 {
		t.Errorf("a host gave itself a VPC with its status: %d", code)
	}
}

// What a host may read follows its HostState at once, and a new cell needs no restart.
func TestRightsChange(t *testing.T) {
	ctx := context.Background()
	c := env.controller(t)
	h := newHost(t, "new.h1")
	ca := pkitest.New(t, "cell")
	pair := hostPair(t, ca, "h1")
	host := env.http(t, &pair)
	url := env.server.url + plane + "/endpoints?fieldSelector=spec.vpc%3Drights"
	expect := func(want int) {
		t.Helper()
		if code, body := host.do("GET", url, "", nil); code != want {
			t.Errorf("%d, want %d: %.300s", code, want, body)
		}
	}
	expect(401)
	cell := cellCA("new", ca)
	if err := c.Create(ctx, cell); err != nil {
		t.Fatal(err)
	}
	until := func(want int) {
		t.Helper()
		poll(t, "the cell's CA counts", func() error {
			if code, body := host.do("GET", url, "", nil); code != want {
				return errors.New(http.StatusText(code) + body)
			}
			return nil
		})
	}
	until(403)
	h.Spec.VPCs = []types.UID{"rights"}
	if err := c.Update(ctx, h); err != nil {
		t.Fatal(err)
	}
	expect(200)
	h.Spec.VPCs = nil
	if err := c.Update(ctx, h); err != nil {
		t.Fatal(err)
	}
	expect(403)
	if err := c.Delete(ctx, cell); err != nil {
		t.Fatal(err)
	}
	until(401)
}

// While nothing is served, only the controller and administrators get anything. A host sees that in the
// History, and leaves all as it is.
func TestNotServed(t *testing.T) {
	ctx := context.Background()
	c := env.controller(t)
	newHost(t, "a.served", "served")
	history := &recordv1alpha1.History{}
	set := func(served bool) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKey{Name: "history"}, history); err != nil {
			t.Fatal(err)
		}
		history.Spec.Served = served
		if err := c.Update(ctx, history); err != nil {
			t.Fatal(err)
		}
	}
	defer set(true)
	pair := hostPair(t, env.a, "served")
	edgePair := env.edge.Issue(t, "forwarder:served")
	host, proxy, edge := env.http(t, &pair), env.http(t, &env.frontProxy), env.http(t, &edgePair)
	u := env.server.url
	alice, admin := map[string]string{"X-Remote-User": "alice"}, map[string]string{"X-Remote-User": "root", "X-Remote-Group": "system:masters"}
	merge := map[string]string{"Content-Type": "application/merge-patch+json"}
	for _, served := range []bool{false, true} {
		set(served)
		gated := 503
		if served {
			gated = 200
		}
		for name, c := range map[string]struct {
			who         caller
			method, url string
			headers     map[string]string
			body        string
			want        int
		}{
			"a user":                 {proxy, "GET", users + "/vpcs", alice, "", gated},
			"a host, its VPC":        {host, "GET", plane + "/endpoints?fieldSelector=spec.vpc%3Dserved", nil, "", gated},
			"a host, the hosts":      {host, "GET", plane + "/tunnelhosts", nil, "", gated},
			"a host, its orders":     {host, "GET", plane + "/hoststates?fieldSelector=metadata.name%3Da.served", nil, "", gated},
			"a host, the history":    {host, "GET", record + "/histories/history", nil, "", 200},
			"a host says it is done": {host, "PATCH", plane + "/hoststates/a.served/status", merge, `{"status":{"renewTime":"2026-12-28T12:00:00.000000Z","closed":["x"]}}`, gated},
			"a forwarder, all ports": {edge, "GET", plane + "/hostports", nil, "", gated},
			"a forwarder, history":   {edge, "GET", record + "/histories/history", nil, "", 200},
			"an administrator":       {proxy, "GET", users + "/vpcs", admin, "", 200},
			"central asks for kinds": {proxy, "GET", users, alice, "", 200},
		} {
			if code, body := c.who.do(c.method, u+c.url, c.body, c.headers); code != c.want {
				t.Errorf("served %v, %s: %d, want %d: %.300s", served, name, code, c.want, body)
			}
		}
	}
}
