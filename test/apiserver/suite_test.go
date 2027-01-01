// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package apiserver_test runs ectobase-ovn-apiserver as it will run: with an etcd of its own,
// behind the kube-apiserver of a central, and with hosts that come directly.
package apiserver_test

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
)

const (
	users  = "/apis/ovn.ectobase.dev/v1alpha1"
	plane  = "/apis/dataplane.ovn.ectobase.dev/v1alpha1"
	record = "/apis/record.ovn.ectobase.dev/v1alpha1"
)

// site is a central and the provider, shared by the tests. Each test has objects of its own.
type site struct {
	// controllerPID is that of the last one that leader started.
	controllerPID int
	dir, binary   string
	program       string // the API server, if it is not the real one
	scheme        *runtime.Scheme
	// CAs of central's front proxy, of the provider, of the hosts of the cells a and b, and of the forwarders.
	front, own, a, b, edge *pkitest.CA
	frontProxy             pkitest.Pair
	central                *envtest.Environment
	admin                  *rest.Config // central's administrator
	etcd                   *envtest.Etcd
	server                 *server
}

var env *site

func TestMain(m *testing.M) {
	if os.Getenv("HOSTS_URL") != "" { // the hosts of TestManyHosts, in a process of their own
		os.Exit(m.Run())
	}
	os.Exit(run(m))
}

func run(m *testing.M) (code int) {
	logf.SetLogger(logr.Discard())
	s := &site{scheme: runtime.NewScheme()}
	env = s
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintln(os.Stderr, r)
			code = 1
		}
		s.stop()
	}()
	s.start()
	s.asController()
	s.register(context.Background())
	return m.Run()
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func (s *site) start() {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		panic("KUBEBUILDER_ASSETS is empty. make test sets it, or: export KUBEBUILDER_ASSETS=$(make -s envtest-assets)")
	}
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, ovnv1alpha1.AddToScheme, dataplanev1alpha1.AddToScheme, recordv1alpha1.AddToScheme} {
		check(add(s.scheme))
	}
	var err error
	s.dir, err = os.MkdirTemp("", "ovn-apiserver")
	check(err)
	s.binary = filepath.Join(s.dir, "ectobase-ovn-apiserver")
	out, err := exec.Command("go", "build", "-o", s.binary, cmp.Or(s.program, "../../cmd/ectobase-ovn-apiserver")).CombinedOutput()
	if err != nil {
		panic(string(out))
	}

	t := &panics{}
	s.front, s.own, s.a, s.b = pkitest.New(t, "front"), pkitest.New(t, "own"), pkitest.New(t, "cell"), pkitest.New(t, "cell")
	s.frontProxy = s.front.Issue(t, "front-proxy-client")
	s.edge = pkitest.New(t, "edge")
	s.write("controller-ca.pem", s.own.PEM)
	s.write("forwarder-ca.pem", s.edge.PEM)
	serving := s.own.Issue(t, "ectobase-ovn-apiserver")
	s.write("serving.pem", serving.Cert)
	s.write("serving.key", serving.Key)

	s.central = &envtest.Environment{}
	api := s.central.ControlPlane.GetAPIServer().Configure()
	api.Set("requestheader-client-ca-file", s.write("front-ca.pem", s.front.PEM)).
		Set("requestheader-allowed-names", "front-proxy-client").
		Set("requestheader-username-headers", "X-Remote-User").
		Set("requestheader-uid-headers", "X-Remote-Uid").
		Set("requestheader-group-headers", "X-Remote-Group").
		Set("requestheader-extra-headers-prefix", "X-Remote-Extra-").
		Set("proxy-client-cert-file", s.write("front.pem", s.frontProxy.Cert)).
		Set("proxy-client-key-file", s.write("front.key", s.frontProxy.Key))
	s.admin, err = s.central.Start()
	check(err)
	s.admin.Host = strings.TrimSuffix(s.admin.Host, "/")
	s.write("central.kubeconfig", s.central.KubeConfig)

	s.etcd = &envtest.Etcd{Path: filepath.Join(assets, "etcd")}
	// A watch on which nothing happens learns how far it is only from this. Its default is ten minutes, and
	// so long a host could not say that it applied what changed elsewhere.
	s.etcd.Configure().Set("experimental-watch-progress-notify-interval", "5s")
	check(s.etcd.Start())
	s.server = s.serve(t, s.etcd.URL.String(), "central.kubeconfig")
}

// asController does what the controller does, but in TestController.
func (s *site) asController() {
	c := s.controller(&panics{})
	ctx := context.Background()
	for _, o := range []client.Object{
		&recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: "history"}, Spec: recordv1alpha1.HistorySpec{ID: "one", Served: true}},
		&recordv1alpha1.ClientCA{ObjectMeta: metav1.ObjectMeta{Name: "front-proxy"}, Spec: recordv1alpha1.ClientCASpec{CABundle: s.front.PEM, Names: []string{"front-proxy-client"}}},
		cellCA("a", s.a), cellCA("b", s.b),
	} {
		check(c.Create(ctx, o))
	}
}

func cellCA(cell string, ca *pkitest.CA) *recordv1alpha1.ClientCA {
	return &recordv1alpha1.ClientCA{ObjectMeta: metav1.ObjectMeta{Name: "cell." + cell}, Spec: recordv1alpha1.ClientCASpec{Cell: cell, CABundle: ca.PEM}}
}

// register has central forward the users' API, and gives the group dev the rights to it.
func (s *site) register(ctx context.Context) {
	c, err := client.New(s.admin, client.Options{Scheme: s.scheme})
	check(err)
	service := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService", "metadata": map[string]any{"name": "v1alpha1.ovn.ectobase.dev"},
		"spec": map[string]any{"group": "ovn.ectobase.dev", "version": "v1alpha1", "groupPriorityMinimum": int64(1000), "versionPriority": int64(10),
			"insecureSkipTLSVerify": true, "service": map[string]any{"namespace": "default", "name": "ovn", "port": int64(s.server.port)}},
	}}
	for _, o := range []client.Object{
		// central finds it by a name, as there is no network of pods here
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ovn"}, Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeExternalName, ExternalName: "localhost", Ports: []corev1.ServicePort{{Port: int32(s.server.port)}}}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "dev"}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{"ovn.ectobase.dev"}, Resources: []string{"*"}, Verbs: []string{"*"}}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "dev"}, RoleRef: rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "dev"},
			Subjects: []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "Group", Name: "dev"}}},
		service,
	} {
		check(c.Create(ctx, o))
	}
	// A client of its own each time: one remembers which kinds central said there are.
	poll(&panics{}, "central forwards", func() error {
		c, err := client.New(s.admin, client.Options{Scheme: s.scheme})
		if err != nil {
			return err
		}
		return c.List(ctx, &ovnv1alpha1.VPCList{})
	})
}

func (s *site) stop() {
	if s.server != nil {
		s.server.stop()
	}
	if s.etcd != nil {
		_ = s.etcd.Stop()
	}
	if s.central != nil {
		_ = s.central.Stop()
	}
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

func (s *site) write(name string, b []byte) string {
	f := filepath.Join(s.dir, name)
	check(os.WriteFile(f, b, 0o600))
	return f
}

// server is one replica.
type server struct {
	cmd  *exec.Cmd
	log  *os.File
	port int
	url  string
}

func (s *site) serve(t testing.TB, etcd, kubeconfig string) *server {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return s.serveAt(t, port, etcd, kubeconfig)
}

func (s *site) serveAt(t testing.TB, port int, etcd, kubeconfig string) *server {
	r := &server{port: port}
	var err error
	r.url = "https://127.0.0.1:" + strconv.Itoa(r.port)
	if r.log, err = os.Create(filepath.Join(s.dir, fmt.Sprintf("server-%d.log", r.port))); err != nil {
		t.Fatal(err)
	}
	r.cmd = exec.Command(s.binary, "--etcd-servers="+etcd, "--bind-address=127.0.0.1", "--secure-port="+strconv.Itoa(r.port), "--cert-dir="+s.dir,
		"--tls-cert-file="+filepath.Join(s.dir, "serving.pem"), "--tls-private-key-file="+filepath.Join(s.dir, "serving.key"),
		"--controller-ca-file="+filepath.Join(s.dir, "controller-ca.pem"), "--forwarder-ca-file="+filepath.Join(s.dir, "forwarder-ca.pem"), "--central-kubeconfig="+filepath.Join(s.dir, kubeconfig))
	r.cmd.Dir = s.dir // it writes a certificate there before it reads its flags
	r.cmd.Stdout, r.cmd.Stderr = r.log, r.log
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	nobody := s.http(t, nil)
	defer func() {
		if t.Failed() {
			r.dump()
		}
	}()
	poll(t, "the server is ready", func() error {
		if code, body := nobody.do("GET", r.url+"/readyz?verbose", "", nil); code != http.StatusOK {
			b, _ := os.ReadFile(r.log.Name())
			return fmt.Errorf("%d %s\n%s", code, body, tail(b))
		}
		return nil
	})
	return r
}

func tail(b []byte) string { return string(b[max(0, len(b)-3000):]) }

func (r *server) dump() {
	b, _ := os.ReadFile(r.log.Name())
	fmt.Fprintln(os.Stderr, tail(b))
}

func (r *server) stop() {
	_ = r.cmd.Process.Kill()
	_ = r.cmd.Wait()
	_ = r.log.Close()
}

// config reaches a replica directly, with a certificate.
func (r *server) config(p pkitest.Pair) *rest.Config {
	return &rest.Config{Host: r.url, QPS: -1, TLSClientConfig: rest.TLSClientConfig{Insecure: true, CertData: p.Cert, KeyData: p.Key}}
}

func (s *site) controllerPair(t testing.TB) pkitest.Pair {
	return s.own.Issue(t, "ectobase-ovn-controller")
}

func (s *site) controller(t testing.TB) client.Client {
	c, err := client.New(s.server.config(s.controllerPair(t)), client.Options{Scheme: s.scheme})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func hostPair(t testing.TB, cell *pkitest.CA, name string) pkitest.Pair {
	return cell.Issue(t, "system:hypervisor:"+name, "ectobase:hypervisors")
}

// user is a user of central, in groups.
func (s *site) user(t testing.TB, name string, groups ...string) *rest.Config {
	u, err := s.central.AddUser(envtest.User{Name: name, Groups: groups}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := u.Config()
	cfg.Host = s.admin.Host
	return cfg
}

// caller sends plain requests.
type caller struct{ http *http.Client }

func (s *site) http(t testing.TB, p *pkitest.Pair) caller {
	cfg := &rest.Config{TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	if p != nil {
		cfg.CertData, cfg.KeyData = p.Cert, p.Key
	}
	c, err := rest.HTTPClientFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return caller{c}
}

func (c caller) do(method, url, body string, headers map[string]string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	resp, err := c.http.Do(r)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// poll waits until f has no error.
func poll(t testing.TB, what string, f func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}

// panics is a testing.TB for the start, before there is a test.
type panics struct{ testing.TB }

func (*panics) Helper()                   {}
func (*panics) Failed() bool              { return false }
func (*panics) Fatal(args ...any)         { panic(fmt.Sprint(args...)) }
func (*panics) Fatalf(f string, a ...any) { panic(fmt.Sprintf(f, a...)) }
