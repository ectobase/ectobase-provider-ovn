// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
)

func made[T any, P interface {
	*T
	client.Object
}](t *testing.T, o P) P {
	t.Helper()
	if err := env.controller(t).Create(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	return o
}

// What a forwarder gets with its certificate, and what nobody gets with that of another CA.
func TestForwarderGetsIn(t *testing.T) {
	f := made(t, &v1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge-1"}, Spec: v1alpha1.ForwarderSpec{Address: "192.0.2.1"}})
	made(t, &v1alpha1.Forwarder{ObjectMeta: metav1.ObjectMeta{Name: "edge-2"}, Spec: v1alpha1.ForwarderSpec{Host: "a.edge"}})
	made(t, &dataplanev1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: "a.edge"}, Spec: dataplanev1alpha1.HostPortsSpec{Pieces: []dataplanev1alpha1.HostPiece{
		{Address: "198.51.100.7", First: 1024, Ports: 64, Giving: 1, Endpoint: "e", State: dataplanev1alpha1.PieceOpen}}}})
	as := func(ca *pkitest.CA, name string, groups ...string) caller {
		p := ca.Issue(t, name, groups...)
		return env.http(t, &p)
	}
	edge := as(env.edge, "forwarder:edge-1")
	balancer := func(name string, change func(*dataplanev1alpha1.BalancerStateSpec)) {
		b := &dataplanev1alpha1.BalancerState{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: dataplanev1alpha1.BalancerStateSpec{VPC: "v", Addresses: []string{"198.51.100.9"},
			Ports: []dataplanev1alpha1.BalancerPort{{Protocol: "TCP", Port: 443, TargetPort: 8443}}}}
		change(&b.Spec)
		create(t, b)
	}
	balancer("public-web", func(s *dataplanev1alpha1.BalancerStateSpec) { s.Public = true })
	balancer("inside-web", func(s *dataplanev1alpha1.BalancerStateSpec) { s.Subnet = "s" })
	if _, body := edge.do("GET", env.server.url+plane+"/balancerstates?fieldSelector=spec.public%3Dtrue", "", nil); !strings.Contains(string(body), `"public-web"`) || strings.Contains(string(body), `"inside-web"`) {
		t.Errorf("the public ones: %s", body)
	}
	const status = `{"apiVersion":"ovn.ectobase.dev/v1alpha1","kind":"Forwarder","spec":{"address":"192.0.2.9"},"status":{"applied":{"history":"life","resourceVersion":"7"},"conditions":[{"type":"Ready","status":"True","reason":"Ready","message":"","lastTransitionTime":"2026-12-31T12:00:00Z"}]}}`
	merge := map[string]string{"Content-Type": "application/merge-patch+json"}
	u := env.server.url
	for name, c := range map[string]struct {
		who         caller
		method, url string
		headers     map[string]string
		body        string
		want        int
	}{
		"all ports":                             {edge, "GET", plane + "/hostports", nil, "", 200},
		"all hosts":                             {edge, "GET", plane + "/tunnelhosts", nil, "", 200},
		"the pools":                             {edge, "GET", users + "/addresspools", nil, "", 200},
		"the history":                           {edge, "GET", record + "/histories/history", nil, "", 200},
		"itself":                                {edge, "GET", users + "/forwarders/edge-1", nil, "", 200},
		"another one":                           {edge, "GET", users + "/forwarders/edge-2", nil, "", 403},
		"all of them":                           {edge, "GET", users + "/forwarders", nil, "", 403},
		"how it is":                             {edge, "PATCH", users + "/forwarders/edge-1/status", merge, status, 200},
		"how another one is":                    {edge, "PATCH", users + "/forwarders/edge-2/status", merge, status, 403},
		"somewhere else":                        {edge, "PATCH", users + "/forwarders/edge-1", merge, `{"spec":{"address":"192.0.2.9"}}`, 403},
		"from a cache":                          {edge, "GET", plane + "/hostports?resourceVersion=0", nil, "", 400},
		"watched from anywhere":                 {edge, "GET", plane + "/hostports?watch=1", nil, "", 400},
		"what a host closed":                    {edge, "PATCH", plane + "/hostports/a.edge/status", merge, `{"status":{"closed":[{"address":"198.51.100.7","first":1024,"giving":1}]}}`, 403},
		"the public balancers":                  {edge, "GET", plane + "/balancerstates?fieldSelector=spec.public%3Dtrue", nil, "", 200},
		"all balancers":                         {edge, "GET", plane + "/balancerstates", nil, "", 403},
		"a public balancer, by its name":        {edge, "GET", plane + "/balancerstates/public-web", nil, "", 403},
		"the VMs":                               {edge, "GET", plane + "/endpoints", nil, "", 403},
		"the record":                            {edge, "GET", record + "/addressports", nil, "", 403},
		"a cell's CA":                           {as(env.a, "forwarder:edge-1"), "GET", plane + "/hostports", nil, "", 401},
		"our own CA":                            {as(env.own, "forwarder:edge-1"), "GET", plane + "/hostports", nil, "", 401},
		"the front proxy's CA":                  {as(env.front, "forwarder:edge-1"), "GET", plane + "/hostports", nil, "", 401},
		"a CA that nobody knows":                {as(pkitest.New(t, "edge"), "forwarder:edge-1"), "GET", plane + "/hostports", nil, "", 401},
		"the controller, of the forwarders' CA": {as(env.edge, "ectobase-ovn-controller"), "GET", plane + "/hostports", nil, "", 401},
		"a host, of the forwarders' CA":         {as(env.edge, "system:hypervisor:edge", "ectobase:hypervisors"), "GET", plane + "/hostports/a.edge", nil, "", 401},
		"a user who says it is a forwarder": {env.http(t, &env.frontProxy), "GET", plane + "/hostports", map[string]string{"X-Remote-User": "ovn.ectobase.dev:forwarder:edge-1",
			"X-Remote-Group": "ovn.ectobase.dev:forwarders"}, "", 401},
	} {
		t.Run(name, func(t *testing.T) {
			if code, body := c.who.do(c.method, u+c.url, c.body, c.headers); code != c.want {
				t.Errorf("%d, want %d: %.300s", code, c.want, body)
			}
		})
	}
	// Its status came with more than a status, and changed nothing else.
	if err := env.controller(t).Get(context.Background(), client.ObjectKeyFromObject(f), f); err != nil || f.Spec.Address != "192.0.2.1" || len(f.Status.Conditions) != 1 || f.Status.Applied == nil || f.Status.Applied.History != "life" {
		t.Errorf("%v %+v", err, f)
	}
}

// The bundle for forwarders is a file that somebody else may write. It counts without a restart, and one that is broken takes nothing away.
func TestForwarderCAsChange(t *testing.T) {
	next := pkitest.New(t, "edge")
	defer env.write("forwarder-ca.pem", env.edge.PEM)
	first, second := env.edge.Issue(t, "forwarder:changes"), next.Issue(t, "forwarder:changes")
	old, other := env.http(t, &first), env.http(t, &second)
	expect := func(what string, wantOld, wantOther int) {
		t.Helper()
		poll(t, what, func() error {
			a, _ := old.do("GET", env.server.url+plane+"/hostports", "", nil)
			b, _ := other.do("GET", env.server.url+plane+"/hostports", "", nil)
			if a != wantOld || b != wantOther {
				return fmt.Errorf("the first %d, the second %d, want %d and %d", a, b, wantOld, wantOther)
			}
			return nil
		})
	}
	expect("the first alone", 200, 401)
	env.write("forwarder-ca.pem", slices.Concat(env.edge.PEM, next.PEM))
	expect("both", 200, 200)
	env.write("forwarder-ca.pem", next.PEM)
	expect("the second alone", 401, 200)
	env.write("forwarder-ca.pem", []byte("x"))
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) { // it is read within some ms
		expect("a broken file", 401, 200)
	}
	env.write("forwarder-ca.pem", env.edge.PEM)
	expect("the first again", 200, 401)
}

// A CA that is also a cell's shuts out all hosts of that cell. Whoever does that by mistake finds it in the log of the server, with the name of the cell.
func TestForwarderCAOfACell(t *testing.T) {
	newHost(t, "a.shut", "shut")
	pair := hostPair(t, env.a, "shut")
	host := env.http(t, &pair)
	expect := func(what string, want int) {
		t.Helper()
		poll(t, what, func() error {
			if code, body := host.do("GET", env.server.url+plane+"/hoststates/a.shut", "", nil); code != want {
				return fmt.Errorf("%d, want %d: %.300s", code, want, body)
			}
			return nil
		})
	}
	expect("the host gets in", 200)
	env.write("forwarder-ca.pem", slices.Concat(env.edge.PEM, env.a.PEM))
	defer env.write("forwarder-ca.pem", env.edge.PEM)
	expect("the host is shut out", 401)
	poll(t, "the log says why", func() error {
		b, err := os.ReadFile(env.server.log.Name())
		if !strings.Contains(string(b), "the forwarders have the same CA as the cell a") {
			return fmt.Errorf("%w: %s", err, tail(b))
		}
		return nil
	})
	env.write("forwarder-ca.pem", env.edge.PEM)
	expect("the host gets in again", 200)
}

// The server itself keeps the ports of a piece from others until it has waited, whoever writes the record.
func TestAddressPortsThroughTheServer(t *testing.T) {
	ctx, c := context.Background(), env.controller(t)
	piece := recordv1alpha1.AddressPiece{First: 1024, Ports: 64, Giving: 1, Host: "a.h1", Endpoint: "e"}
	a := made(t, &recordv1alpha1.AddressPorts{ObjectMeta: metav1.ObjectMeta{Name: "198.51.100.9"}, Spec: recordv1alpha1.AddressPortsSpec{Address: "198.51.100.9", Owner: "g",
		Object: "NATGateway/shop/internet", Given: 1, Pieces: []recordv1alpha1.AddressPiece{piece}}})
	second := a.DeepCopy()
	other := piece
	other.Giving, other.Endpoint = 2, "f"
	second.Spec.Given, second.Spec.Pieces = 2, []recordv1alpha1.AddressPiece{other}
	if err := c.Update(ctx, second.DeepCopy()); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "does not wait") {
		t.Errorf("a piece that is open went to somebody else: %v", err)
	}
	a.Spec.Pieces[0].Waits = true
	if err := c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	// A leader that did not see the last write.
	if err := c.Update(ctx, second.DeepCopy()); !apierrors.IsConflict(err) {
		t.Errorf("a write on an old version: %v", err)
	}
	second.ResourceVersion = a.ResourceVersion
	if err := c.Update(ctx, second.DeepCopy()); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "not free yet") {
		t.Errorf("a piece that waits went to somebody else: %v", err)
	}
	a.Spec.Pieces = nil
	if err := c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	second.ResourceVersion = a.ResourceVersion
	if err := c.Update(ctx, second); err != nil {
		t.Errorf("a piece that has waited: %v", err)
	}
	// This version offers the dedicated NAT.
	g := &v1alpha1.NATGateway{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dedicated"}, Spec: v1alpha1.NATGatewaySpec{VPCRef: v1alpha1.LocalReference{Name: "x"},
		Type: v1alpha1.NATGatewayDedicated, Addresses: []string{"out-1"}}}
	if err := c.Create(ctx, g); err != nil {
		t.Errorf("a NATGateway of the type Dedicated: %v", err)
	}
}
