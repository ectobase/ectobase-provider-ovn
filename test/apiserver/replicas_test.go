// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
)

// slowLine is a line to etcd that can be held: nothing comes through, and nobody is told.
type slowLine struct {
	net.Listener
	mu sync.RWMutex
}

func newSlowLine(t *testing.T, to string) *slowLine {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &slowLine{Listener: l}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				_ = in.Close()
				continue
			}
			go s.copy(in, out)
			go s.copy(out, in)
		}
	}()
	return s
}

func (s *slowLine) copy(to io.WriteCloser, from io.ReadCloser) {
	defer func() { _, _ = to.Close(), from.Close() }()
	b := make([]byte, 32<<10)
	for {
		n, err := from.Read(b)
		s.mu.RLock()
		_, werr := to.Write(b[:n])
		s.mu.RUnlock()
		if err != nil || werr != nil {
			return
		}
	}
}

// A replica that is behind gives a host no old state: a host that starts anew would take a
// dropped host in again (rule 8).
func TestReplicaBehind(t *testing.T) {
	ctx := context.Background()
	line := newSlowLine(t, env.etcd.URL.Host)
	second := env.serve(t, "http://"+line.Addr().String(), "central.kubeconfig")
	t.Cleanup(second.stop)
	newHost(t, "a.behind", "behind")
	c := env.controller(t)
	e := endpoint("behind", "behind", "10.0.1.5", "a.old")
	if err := c.Create(ctx, e); err != nil {
		t.Fatal(err)
	}
	pair, ctl := hostPair(t, env.a, "behind"), env.controllerPair(t)
	host, controller := env.http(t, &pair), env.http(t, &ctl)
	const path = plane + "/endpoints?fieldSelector=spec.vpc%3Dbehind"
	poll(t, "the replica has it", func() error {
		if code, body := controller.do("GET", second.url+path+"&resourceVersion=0", "", nil); code != 200 || !strings.Contains(body, "a.old") {
			return io.ErrNoProgress
		}
		return nil
	})

	line.mu.Lock()
	e.Spec.Place.Host = "a.new"
	err := c.Update(ctx, e)
	_, trap := controller.do("GET", second.url+path+"&resourceVersion=0", "", nil)
	code, answer := host.do("GET", second.url+path+"&timeout=3s", "", nil)
	otherCode, other := host.do("GET", env.server.url+path, "", nil)
	line.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(trap, "a.old") {
		t.Errorf("the replica is not behind, so this shows nothing: %s", trap)
	}
	if code == 200 || strings.Contains(answer, "a.old") {
		t.Errorf("the replica that is behind answered a host: %d %s", code, answer)
	}
	if otherCode != 200 || !strings.Contains(other, "a.new") {
		t.Errorf("the other replica: %d %s", otherCode, other)
	}
	poll(t, "the replica is up to date again", func() error {
		code, body := host.do("GET", second.url+path+"&timeout=3s", "", nil)
		if strings.Contains(body, "a.old") {
			t.Fatalf("an old state: %s", body)
		}
		if code != http.StatusOK {
			return io.ErrNoProgress
		}
		return nil
	})
}

// A server that starts while central is away serves the hosts and the controller, and knows
// central's certificate from its copy.
func TestStartWithoutCentral(t *testing.T) {
	ctx := context.Background()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close() // nobody is there
	b, err := clientcmd.Write(clientcmdapi.Config{CurrentContext: "c", Contexts: map[string]*clientcmdapi.Context{"c": {Cluster: "c"}},
		Clusters: map[string]*clientcmdapi.Cluster{"c": {Server: "https://" + l.Addr().String()}}})
	if err != nil {
		t.Fatal(err)
	}
	env.write("away.kubeconfig", b)
	alone := env.serve(t, env.etcd.URL.String(), "away.kubeconfig")
	t.Cleanup(alone.stop)
	newHost(t, "a.alone", "alone")
	pair := hostPair(t, env.a, "alone")
	host, proxy := env.http(t, &pair), env.http(t, &env.frontProxy)
	if code, body := host.do("GET", alone.url+plane+"/endpoints?fieldSelector=spec.vpc%3Dalone", "", nil); code != 200 {
		t.Errorf("a host: %d %s", code, body)
	}
	alice := map[string]string{"X-Remote-User": "alice"}
	if code, body := proxy.do("GET", alone.url+users+"/vpcs", "", alice); code != 200 {
		t.Errorf("central is back, and is not known: %d %s", code, body)
	}
	c, err := client.New(alone.config(env.controllerPair(t)), client.Options{Scheme: env.scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, endpoint("alone", "alone", "10.0.1.5", "a.alone")); err != nil {
		t.Errorf("a VM starts: %v", err)
	}
	if err := c.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "ectobase-system", Name: "alone"}}); err != nil {
		t.Errorf("the election: %v", err)
	}
	// Whether the namespace is there only central knows.
	err = c.Create(ctx, &v1alpha1.VPC{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "alone"}})
	if !apierrors.IsServiceUnavailable(err) {
		t.Errorf("a new VPC: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "alone"}, &v1alpha1.VPC{}); !apierrors.IsNotFound(err) {
		t.Errorf("it was made all the same: %v", err)
	}
}

// A replica lives on while etcd does not answer: the kubelet asks what the chart says. A restart would not bring etcd
// back, and without etcd the server does not even start.
func TestAliveWithoutEtcd(t *testing.T) {
	chart, err := os.ReadFile("../../deploy/helm/ectobase-provider-ovn/templates/apiserver.yaml")
	if err != nil {
		t.Fatal(err)
	}
	probes := map[string]string{}
	for _, p := range regexp.MustCompile(`(\w+)Probe:\s+httpGet: \{path: "?([^ "]+)"?,`).FindAllStringSubmatch(string(chart), -1) {
		probes[p[1]] = p[2]
	}
	line := newSlowLine(t, env.etcd.URL.Host)
	r := env.serve(t, "http://"+line.Addr().String(), "central.kubeconfig")
	t.Cleanup(r.stop)
	nobody := env.http(t, nil)
	ask := func(probe string) (int, string) { return nobody.do("GET", r.url+probes[probe], "", nil) }

	line.mu.Lock()
	defer line.mu.Unlock()
	poll(t, "it is not ready", func() error {
		if code, _ := ask("readiness"); code != http.StatusInternalServerError {
			return fmt.Errorf("%d", code)
		}
		return nil
	})
	if code, body := ask("liveness"); code != http.StatusOK {
		t.Errorf("the kubelet restarts it: %d %s", code, body)
	}
}
