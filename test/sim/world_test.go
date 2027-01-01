// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// Package sim_test runs the provider in core's simulator: central, cells and hosts are core's own code,
// and the API server and the controller are our programs. So is the agent of each host, but for its OVN
// and its taps, which are fakes. No root, no VM.
package sim_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	networkingv1alpha1 "github.com/ectobase/ectobase/api/networking/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"
	storagev1alpha1 "github.com/ectobase/ectobase/api/storage/v1alpha1"
	"github.com/ectobase/ectobase/pkg/sim"
	"github.com/ectobase/ectobase/pkg/simtest"

	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

const (
	plugin  = "ovn.ectobase.dev"
	account = "ectobase-ovn-controller"
	class   = "ovn"
)

// world is the simulator with the provider in it.
type world struct {
	t       *testing.T
	env     *sim.Env
	dir     string // of the programs, their certificates and their logs
	own     *pkitest.CA
	edge    *pkitest.CA      // of the forwarders
	central client.WithWatch // as central's administrator
	ours    client.WithWatch // the provider's own API, as the controller

	etcd, api   *program
	controllers []*program
	wire        *wire
	dropped     *dropped
	networks    atomic.Int32
	public      *edge // if it is set, the networks of core's scenarios have dedicated NAT, and no shared one
}

// start starts the simulator and the provider, with this many replicas of the controller, and flags for each.
func start(t *testing.T, o sim.Options, replicas int, flags ...string) *world {
	t.Helper()
	return startWith(t, "../../cmd/ectobase-ovn-apiserver", o, replicas, flags...)
}

// startWith takes another API server than the real one.
func startWith(t *testing.T, apiserver string, o sim.Options, replicas int, flags ...string) *world {
	t.Helper()
	bin := os.Getenv("ECTOBASE_SIM_KUBERNETES_BINARIES")
	if bin == "" {
		t.Skip("without core's simulator: make test-sim")
	}
	t.Parallel() // it mostly waits
	w := &world{t: t, dir: t.TempDir(), own: pkitest.New(t, "own"), edge: pkitest.New(t, "edge")}
	t.Cleanup(w.keepLogs) // the last one: everything has ended by then
	for name, from := range map[string]string{"ectobase-ovn-apiserver": apiserver, "ectobase-ovn-controller": "../../cmd/ectobase-ovn-controller"} {
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(w.dir, name), from).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	o.Networks = []sim.Network{{Plugin: plugin, ServiceAccount: account}}
	w.env = simtest.Start(t, o)
	var err error
	scheme := controller.Scheme()
	w.ok(storagev1alpha1.AddToScheme(scheme))
	w.central, err = client.NewWithWatch(w.env.Central().Config(), client.Options{Scheme: scheme})
	w.ok(err)

	w.startEtcd(bin, filepath.Join(w.dir, "etcd"))
	w.startAPI()
	w.rights()
	w.register()
	for i := range replicas {
		w.controllers = append(w.controllers, w.controller(i, flags...))
	}
	w.until("central forwards the users' API", func(ctx context.Context) error {
		// A client of its own each time: one remembers which kinds central said there are.
		c, err := client.New(w.env.Central().Config(), client.Options{Scheme: controller.Scheme()})
		if err != nil {
			return err
		}
		return c.List(ctx, &ovnv1alpha1.VPCList{})
	})
	w.dropped = follow(w)
	w.wire = newWire(w)
	for _, c := range w.env.Cells() {
		for _, h := range c.Hosts() {
			w.wire.add(w, c, h)
		}
	}
	w.until("each host may get a VM", w.wire.ready)
	return w
}

func (w *world) ok(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) until(what string, f func(context.Context) error) {
	w.t.Helper()
	w.ok(within(w.t.Context(), 2*time.Minute, what, f))
}

func within(ctx context.Context, patience time.Duration, what string, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	for {
		err := f(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w: %w", what, context.Cause(ctx), err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// program is one that may be killed and started again. Its log goes on.
type program struct {
	name string
	path string
	args []string
	dir  string

	mu    sync.Mutex
	cmd   *exec.Cmd
	ended chan struct{}
}

func (w *world) program(name, path string, args ...string) *program {
	p := &program{name: name, path: path, args: args, dir: w.dir}
	w.t.Cleanup(p.kill)
	w.ok(p.start())
	return p
}

func (p *program) start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	log, err := os.OpenFile(filepath.Join(p.dir, p.name+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = log.Close() }()
	cmd := exec.Command(p.path, p.args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = p.dir, log, log
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	p.cmd, p.ended = cmd, ended
	return nil
}

func (p *program) signal(s os.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd.Process.Signal(s)
}

// over says whether it ended by itself.
func (p *program) over() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.ended:
		return nil
	default:
		return errors.New("it runs")
	}
}

func (p *program) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil {
		_ = p.cmd.Process.Kill()
		<-p.ended
		p.cmd = nil
	}
}

// keepLogs keeps the logs of a test that failed, or each with KEEP=1, where those of the simulator are kept too.
func (w *world) keepLogs() {
	if !w.t.Failed() && os.Getenv("KEEP") == "" {
		return
	}
	parent := os.Getenv("ECTOBASE_SIM_LOGS")
	if parent != "" {
		_ = os.MkdirAll(parent, 0o755)
	}
	to, err := os.MkdirTemp(parent, "ovn-logs-")
	if err != nil {
		w.t.Logf("the provider's logs are lost: %v", err)
		return
	}
	logs, _ := filepath.Glob(filepath.Join(w.dir, "*.log"))
	for _, l := range logs {
		if b, err := os.ReadFile(l); err == nil {
			_ = os.WriteFile(filepath.Join(to, filepath.Base(l)), b, 0o600)
		}
	}
	w.t.Logf("the provider's logs are kept in %s", to)
}

func (w *world) file(name string, b []byte) string {
	path := filepath.Join(w.dir, name)
	w.ok(os.MkdirAll(filepath.Dir(path), 0o700))
	w.ok(os.WriteFile(path, b, 0o600))
	return path
}

func (w *world) port() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	w.ok(err)
	defer func() { _ = l.Close() }()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func (w *world) startEtcd(bin, data string) {
	client, peer := "http://127.0.0.1:"+w.port(), "http://127.0.0.1:"+w.port()
	w.etcd = w.program("etcd", filepath.Join(bin, "etcd"), "--data-dir="+data, "--listen-client-urls="+client, "--advertise-client-urls="+client,
		"--listen-peer-urls="+peer, "--initial-advertise-peer-urls="+peer, "--initial-cluster=default="+peer, "--unsafe-no-fsync", "--log-level=warn",
		// As in production: only from this a watch on which nothing happens learns how far it is.
		"--watch-progress-notify-interval=5s")
}

// etcdURL is where the API server and `restored` find the etcd.
func (w *world) etcdURL() string { return w.etcd.args[1][len("--listen-client-urls="):] }

func (w *world) startAPI() {
	serving := w.own.Issue(w.t, "ectobase-ovn-apiserver")
	p := w.own.Issue(w.t, "ectobase-ovn-controller")
	port := w.port()
	w.api = w.program("apiserver", filepath.Join(w.dir, "ectobase-ovn-apiserver"), "--etcd-servers="+w.etcdURL(), "--bind-address=127.0.0.1", "--secure-port="+port,
		"--cert-dir="+w.dir, "--tls-cert-file="+w.file("serving.pem", serving.Cert), "--tls-private-key-file="+w.file("serving.key", serving.Key),
		"--controller-ca-file="+w.file("own-ca.pem", w.own.PEM), "--forwarder-ca-file="+w.file("edge-ca.pem", w.edge.PEM), "--central-kubeconfig="+filepath.Join(w.env.Dir(), "central.kubeconfig"))

	k := clientcmdapi.NewConfig()
	k.Clusters["own"] = &clientcmdapi.Cluster{Server: "https://127.0.0.1:" + port, CertificateAuthorityData: w.own.PEM}
	k.AuthInfos["own"] = &clientcmdapi.AuthInfo{ClientCertificateData: p.Cert, ClientKeyData: p.Key}
	k.Contexts["own"] = &clientcmdapi.Context{Cluster: "own", AuthInfo: "own"}
	k.CurrentContext = "own"
	b, err := clientcmd.Write(*k)
	w.ok(err)
	w.file("own.kubeconfig", b)
	w.apiReady()
	w.ours, err = client.NewWithWatch(&rest.Config{Host: k.Clusters["own"].Server, QPS: -1, TLSClientConfig: rest.TLSClientConfig{CAData: w.own.PEM, CertData: p.Cert, KeyData: p.Key}},
		client.Options{Scheme: controller.Scheme()})
	w.ok(err)
}

func (w *world) apiURL() string { return "https://127.0.0.1:" + w.api.args[2][len("--secure-port="):] }

func (w *world) apiReady() {
	c, err := rest.HTTPClientFor(&rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: w.own.PEM}})
	w.ok(err)
	w.until("our API server is ready", func(ctx context.Context) error {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, w.apiURL()+"/readyz", nil)
		if err != nil {
			return err
		}
		answer, err := c.Do(r)
		if err != nil {
			return err
		}
		defer func() { _ = answer.Body.Close() }()
		if b, _ := io.ReadAll(answer.Body); answer.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %s", answer.Status, b)
		}
		return nil
	})
}

// rights are those of the controller in central, as its chart will give them.
func (w *world) rights() {
	system, providers := runtimev1alpha1.DefaultProviderLeaseNamespace, runtimev1alpha1.ProviderNamespace
	subject := []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: providers, Name: account}}
	lease := runtimev1alpha1.ProviderLeaseName(plugin)
	cluster := func(name string) rbacv1.RoleRef {
		return rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}
	}
	named := metav1.ObjectMeta{Name: account}
	inSystem := metav1.ObjectMeta{Namespace: system, Name: account}
	for _, o := range []client.Object{
		// what core's part of it needs
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: account + "-core"}, RoleRef: cluster("ectobase-network-provider"), Subjects: subject},
		&rbacv1.Role{ObjectMeta: inSystem, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, ResourceNames: []string{lease}, Verbs: []string{"get", "update", "patch"}},
			{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create"}},
		}},
		&rbacv1.RoleBinding{ObjectMeta: inSystem, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: account}, Subjects: subject},
		// what ours needs beside it
		&rbacv1.ClusterRole{ObjectMeta: named, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{computev1alpha1.GroupName}, Resources: []string{"machines"}, Verbs: []string{"get", "list", "watch"}},
			{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"list", "watch"}},
		}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: named, RoleRef: cluster(account), Subjects: subject},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: account},
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "extension-apiserver-authentication-reader"}, Subjects: subject},

		&networkingv1alpha1.NetworkAttachmentClass{ObjectMeta: metav1.ObjectMeta{Name: class}, Spec: networkingv1alpha1.NetworkAttachmentClassSpec{Plugin: plugin, LiveMigration: true}},
	} {
		w.ok(w.central.Create(w.t.Context(), o))
	}
}

// register has central forward the users' API.
func (w *world) register() {
	port, err := strconv.Atoi(w.api.args[2][len("--secure-port="):])
	w.ok(err)
	system := runtimev1alpha1.DefaultProviderLeaseNamespace
	// central finds it by a name, as there is no network of pods here
	w.ok(w.central.Create(w.t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: system, Name: "ectobase-ovn-apiserver"},
		Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "localhost", Ports: []corev1.ServicePort{{Port: int32(port)}}}}))
	w.ok(w.central.Create(w.t.Context(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiregistration.k8s.io/v1", "kind": "APIService", "metadata": map[string]any{"name": "v1alpha1." + ovnv1alpha1.GroupName},
		"spec": map[string]any{"group": ovnv1alpha1.GroupName, "version": "v1alpha1", "groupPriorityMinimum": int64(1000), "versionPriority": int64(10),
			"insecureSkipTLSVerify": true, "service": map[string]any{"namespace": system, "name": "ectobase-ovn-apiserver", "port": int64(port)}},
	}}))
}

// controller starts a replica of the controller.
func (w *world) controller(i int, flags ...string) *program {
	of := func(name string) string { return filepath.Join(w.env.Dir(), name) }
	return w.program("controller-"+strconv.Itoa(i), filepath.Join(w.dir, "ectobase-ovn-controller"), append([]string{
		"--kubeconfig=" + of("provider-"+plugin+".kubeconfig"), "--api-kubeconfig=" + filepath.Join(w.dir, "own.kubeconfig"),
		"--cell-certificate-dir=" + of("provider-"+plugin+"-cells/certificate"), "--known-cells=" + of("provider-"+plugin+"-cells/known"),
		"--known-cells-configmap=" + runtimev1alpha1.ProviderNamespace + "/" + plugin + "-known-cells", "--health-probe-bind-address=0",
		// The simulator loses a silent host after seconds, and we are as fast.
		"--close-timeout=10s", "--contact-timeout=5s", "--resync-interval=2s"}, flags...)...)
}

// notATarget is the label of an interface that the load balancer of its network leaves out.
const notATarget = "not-a-target"

// network is that of a namespace of core's scenarios. Every second one is isolated.
func (w *world) network(ctx context.Context, _ *sim.Env, namespace string) (computev1alpha1.NetworkAttachmentSource, error) {
	if w.networks.Add(1)%2 == 1 {
		open := w.open
		if w.public != nil {
			open = func(ctx context.Context, namespace string) error {
				_, err := w.public.open(ctx, namespace, 1)
				return err
			}
		}
		if err := open(ctx, namespace); err != nil {
			return computev1alpha1.NetworkAttachmentSource{}, err
		}
	}
	return w.networkIn(ctx, namespace)
}

func gateway(namespace string) *ovnv1alpha1.NATGateway {
	return &ovnv1alpha1.NATGateway{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "internet"},
		Spec: ovnv1alpha1.NATGatewaySpec{VPCRef: ovnv1alpha1.LocalReference{Name: "vpc"}, Type: ovnv1alpha1.NATGatewayShared}}
}

// open gives the VPC of a namespace its way out.
func (w *world) open(ctx context.Context, namespace string) error {
	return within(ctx, time.Minute, "making the NATGateway", func(ctx context.Context) error {
		return client.IgnoreAlreadyExists(w.central.Create(ctx, gateway(namespace)))
	})
}

// networkIn makes a VPC with a subnet and a load balancer for all its VMs, and says how an interface attaches to it.
func (w *world) networkIn(ctx context.Context, namespace string) (computev1alpha1.NetworkAttachmentSource, error) {
	source := computev1alpha1.NetworkAttachmentSource{ClassName: class, Ref: &computev1alpha1.TypedObjectReference{APIGroup: ovnv1alpha1.GroupName, Kind: ovnv1alpha1.KindSubnet, Name: "subnet"}}
	n := &ovnv1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "subnet"},
		Spec: ovnv1alpha1.SubnetSpec{VPCRef: ovnv1alpha1.LocalReference{Name: "vpc"}, IPv4: "10.0.0.0/20", IPv6: "fd00:0:0:1::/64"}}
	balancer := &ovnv1alpha1.LoadBalancer{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "balancer"}, Spec: ovnv1alpha1.LoadBalancerSpec{
		VPCRef: ovnv1alpha1.LocalReference{Name: "vpc"}, SubnetRef: ovnv1alpha1.LocalReference{Name: "subnet"}, Ports: []ovnv1alpha1.LoadBalancerPort{{Protocol: "TCP", Port: 80}},
		Targets: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: notATarget, Operator: metav1.LabelSelectorOpDoesNotExist}}}}}
	for _, o := range []client.Object{&ovnv1alpha1.VPC{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "vpc"}}, n, balancer} {
		if err := within(ctx, time.Minute, "making the network", func(ctx context.Context) error { return client.IgnoreAlreadyExists(w.central.Create(ctx, o)) }); err != nil {
			return source, err
		}
	}
	return source, within(ctx, 2*time.Minute, "the subnet is ready", func(ctx context.Context) error {
		if err := w.central.Get(ctx, client.ObjectKeyFromObject(n), n); err != nil {
			return err
		}
		if !meta.IsStatusConditionTrue(n.Status.Conditions, ovnv1alpha1.ConditionReady) {
			return fmt.Errorf("it says %+v", n.Status)
		}
		return nil
	})
}
