// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	computev1alpha1 "github.com/ectobase/ectobase/api/compute/v1alpha1"
	networkingv1alpha1 "github.com/ectobase/ectobase/api/networking/v1alpha1"
	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/api/record"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
	"github.com/ectobase/ectobase-provider-ovn/internal/porttest"
	"github.com/ectobase/ectobase-provider-ovn/internal/storetest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
)

// The tests run all of the controller, with core's networkprovider in it, against the provider's
// API (storetest) and three API servers that stand for central and two cells. Those take any
// object of core's kinds: the tests play core, step by step (vm), and the hosts (agent).

const plugin = ovn.GroupName

var servers = map[string]*envtest.Environment{"central": {}, "a": {}, "b": {}}

func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	ovn.OffersPublicBalancers = true
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		fmt.Fprintln(os.Stderr, "KUBEBUILDER_ASSETS is empty. make test sets it, or: export KUBEBUILDER_ASSETS=$(make -s envtest-assets)")
		return 1
	}
	dir, err := os.MkdirTemp("", "central")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	frontCA = pkitest.New(fatal{}, "front")
	var all sync.WaitGroup
	var failed atomic.Bool
	for name, e := range servers {
		all.Go(func() {
			kinds := []*apiextensionsv1.CustomResourceDefinition{anyOf(runtimev1alpha1.SchemeGroupVersion, "NetworkAttachment", "networkattachments", true),
				anyOf(runtimev1alpha1.SchemeGroupVersion, "Fence", "fences", true), anyOf(runtimev1alpha1.SchemeGroupVersion, "HostProviderStatus", "hostproviderstatuses", false)}
			if name == "central" {
				kinds = append(kinds, anyOf(computev1alpha1.SchemeGroupVersion, "Machine", "machines", true), anyOf(computev1alpha1.SchemeGroupVersion, "ComputeCell", "computecells", false),
					anyOf(networkingv1alpha1.SchemeGroupVersion, "NetworkPlugin", "networkplugins", false))
			} else {
				kinds = append(kinds, anyOf(runtimev1alpha1.SchemeGroupVersion, "CellIdentity", "cellidentities", false))
			}
			e.CRDs = kinds
			if name == "central" { // as of a central that has API servers behind it
				ca := filepath.Join(dir, "front-ca.pem")
				if err := os.WriteFile(ca, frontCA.PEM, 0o600); err != nil {
					panic(err)
				}
				e.ControlPlane.GetAPIServer().Configure().Set("requestheader-client-ca-file", ca).Set("requestheader-allowed-names", "front").
					Set("requestheader-username-headers", "X-Remote-User").Set("requestheader-group-headers", "X-Remote-Group").Set("requestheader-extra-headers-prefix", "X-Remote-Extra-")
			}
			if _, err := e.Start(); err != nil {
				fmt.Fprintln(os.Stderr, name, err)
				failed.Store(true)
				return
			}
			c := admin(name)
			for _, ns := range []string{runtimev1alpha1.DefaultElectionNamespace, runtimev1alpha1.DefaultProviderLeaseNamespace, runtimev1alpha1.ProviderNamespace, "tenant", "other", "third"} {
				if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); client.IgnoreAlreadyExists(err) != nil {
					fmt.Fprintln(os.Stderr, name, err)
					failed.Store(true)
				}
			}
		})
	}
	all.Wait()
	defer func() {
		for _, e := range servers {
			_ = e.Stop()
		}
	}()
	if failed.Load() {
		return 1
	}
	return storetest.Main(m)
}

// frontCA is that of central's front proxy.
var frontCA *pkitest.CA

// fatal is for what is made before the first test.
type fatal struct{ testing.TB }

func (fatal) Helper()                   {}
func (fatal) Fatal(args ...any)         { panic(fmt.Sprint(args...)) }
func (fatal) Fatalf(f string, a ...any) { panic(fmt.Sprintf(f, a...)) }

func anyOf(gv schema.GroupVersion, kind, plural string, namespaced bool) *apiextensionsv1.CustomResourceDefinition {
	scope := apiextensionsv1.ClusterScoped
	if namespaced {
		scope = apiextensionsv1.NamespaceScoped
	}
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + gv.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: gv.Group, Scope: scope,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: kind, ListKind: kind + "List", Plural: plural, Singular: strings.ToLower(kind)},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: gv.Version, Served: true, Storage: true,
				Subresources: &apiextensionsv1.CustomResourceSubresources{Status: &apiextensionsv1.CustomResourceSubresourceStatus{}},
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr.To(true)}}}}}}
}

func admin(name string) client.Client {
	c, err := client.New(servers[name].Config, client.Options{Scheme: Scheme()})
	if err != nil {
		panic(err)
	}
	return c
}

type world struct {
	*testing.T
	own     client.Client
	central client.Client
	cells   map[string]*cell
	plugin  *networkingv1alpha1.NetworkPlugin

	// write is asked before each write of the controller to the provider's API, with its number.
	write atomic.Pointer[func(n int64, r *http.Request) error]
	wrote atomic.Int64
	stop  func()
	elect bool

	// net is for tests of dedicated NAT, and nat how long the ports wait there.
	net *porttest.Net
	nat nat.Config
	// shared is the pool for shared NAT, and lines has what the controller logs, if it is set.
	shared string
	lines  *lines
	mtu    int32
	dns    []string // the default

	// down is held while the etcd is replaced: no API server runs then.
	down sync.RWMutex
}

type cell struct {
	client.Client
	w     *world
	cc    *computev1alpha1.ComputeCell
	away  atomic.Bool
	hosts map[string]*agent
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// newWorld has two cells with two hosts each: a/h1, a/h2, b/h1 and b/h2.
func newWorld(t *testing.T) *world { return newWorldWith(t, nil) }

func newWorldWith(t *testing.T, net *porttest.Net) *world {
	w := &world{T: t, net: net, own: storetest.Empty(t), central: admin("central"), cells: map[string]*cell{}, stop: func() {}}
	for name := range servers {
		empty(t, admin(name), name)
	}
	w.plugin = &networkingv1alpha1.NetworkPlugin{ObjectMeta: metav1.ObjectMeta{Name: plugin}}
	must(t, w.central.Create(t.Context(), w.plugin))
	must(t, w.central.Create(t.Context(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ectobase-system", Name: "known-cells"}}))
	for i, name := range []string{"a", "b"} {
		w.join(name, fmt.Sprintf("192.0.%d", i))
	}
	t.Cleanup(func() {
		w.stop()
		for _, c := range w.cells {
			for _, h := range c.hosts {
				h.stop()
			}
		}
	})
	return w
}

func empty(t testing.TB, c client.Client, name string) {
	lists := []client.ObjectList{&runtimev1alpha1.NetworkAttachmentList{}, &runtimev1alpha1.FenceList{}, &runtimev1alpha1.HostProviderStatusList{}, &corev1.ConfigMapList{}}
	if name == "central" {
		lists = append(lists, &computev1alpha1.MachineList{}, &computev1alpha1.ComputeCellList{}, &networkingv1alpha1.NetworkPluginList{})
	} else {
		lists = append(lists, &runtimev1alpha1.CellIdentityList{})
	}
	for _, l := range lists {
		must(t, c.List(t.Context(), l))
		must(t, meta.EachListItem(l, func(o runtime.Object) error {
			obj := o.(client.Object)
			if obj.GetNamespace() == metav1.NamespaceSystem || obj.GetName() == "kube-root-ca.crt" {
				return nil
			}
			wipe(t, c, obj)
			return nil
		}))
	}
}

// wipe deletes an object, whoever holds it.
func wipe(t testing.TB, c client.Client, o client.Object) {
	t.Helper()
	must(t, client.IgnoreNotFound(c.Delete(t.Context(), o)))
	must(t, client.IgnoreNotFound(c.Patch(t.Context(), o, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`)))))
}

func (w *world) join(name, network string) *cell {
	cc := &computev1alpha1.ComputeCell{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: computev1alpha1.ComputeCellSpec{HostRanges: []string{network + ".0/24"}}}
	must(w, w.central.Create(w.Context(), cc))
	c := &cell{Client: admin(name), w: w, cc: cc, hosts: map[string]*agent{}}
	w.cells[name] = c
	must(w, c.Create(w.Context(), &runtimev1alpha1.CellIdentity{ObjectMeta: metav1.ObjectMeta{Name: runtimev1alpha1.CellIdentityName},
		Spec: runtimev1alpha1.CellIdentitySpec{ComputeCellRef: runtimev1alpha1.CellObjectReference{Name: name, UID: cc.UID}}}))
	cfg := servers[name].Config
	server := cfg.Host
	if !strings.HasPrefix(server, "https://") {
		server = "https://" + server
	}
	cc.Status.Endpoint = &computev1alpha1.CellEndpoint{Server: strings.TrimSuffix(server, "/"), CABundle: cfg.CAData}
	must(w, w.central.Status().Update(w.Context(), cc))
	for i := range 2 {
		c.host(fmt.Sprintf("h%d", i+1), fmt.Sprintf("%s.%d", network, i+1))
	}
	return c
}

// host is a new one in a cell: central hears of it, and the cell asks whether it is ready.
func (c *cell) host(name, address string) *agent {
	w := c.w
	h := &agent{w: w, c: c, name: dataplane.HostName(c.cc.Name, name), address: address, open: map[string]bool{}, ill: map[types.UID][]dataplanev1alpha1.Check{}, done: make(chan struct{})}
	c.hosts[name] = h
	if w.net != nil {
		h.ports = w.net.Host(h.name, address)
	}
	c.cc.Status.Hosts = append(c.cc.Status.Hosts, computev1alpha1.CellHost{Name: name, UID: types.UID(name + "-uid")})
	must(w, w.central.Status().Update(w.Context(), c.cc))
	must(w, c.Create(w.Context(), &runtimev1alpha1.HostProviderStatus{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: runtimev1alpha1.HostProviderStatusSpec{HostRef: hostRef(name), ProviderRef: runtimev1alpha1.ProviderReference{Kind: runtimev1alpha1.ProviderNetworkPlugin, Name: plugin, UID: w.plugin.UID}, Addresses: []string{address}}}))
	ctx, cancel := context.WithCancel(context.Background())
	h.stop = func() { cancel(); <-h.done }
	go h.run(ctx)
	return h
}

func hostRef(name string) runtimev1alpha1.HostReference {
	return runtimev1alpha1.HostReference{Name: name, UID: types.UID(name + "-uid"), Generation: "1"}
}

// transport is asked before each request.
type transport struct {
	next http.RoundTripper
	ask  func(*http.Request) error
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := t.ask(r); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(r)
}

// lead starts the controller, or starts it again.
func (w *world) lead() {
	w.Helper()
	w.stop()
	ctx, cancel := context.WithCancel(context.Background())
	own := rest.CopyConfig(storetest.Config)
	own.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return transport{next, func(r *http.Request) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if f := w.write.Load(); f != nil && r.Method != http.MethodGet {
				return (*f)(w.wrote.Add(1), r)
			}
			return nil
		}}
	})
	level := slog.LevelError
	if testing.Verbose() {
		level = slog.LevelInfo
	}
	log := slog.Handler(slog.NewTextHandler(output{w.T}, &slog.HandlerOptions{Level: level}))
	if w.lines != nil {
		log = slog.NewTextHandler(w.lines, nil)
	}
	o := Options{Config: own, SharedPool: w.shared, Central: rest.CopyConfig(servers["central"].Config), DisableLeaderElection: !w.elect, ResyncInterval: time.Second, CloseTimeout: 2 * time.Second, ContactTimeout: 2 * time.Second, NAT: w.nat, MTU: w.mtu, DefaultDNSServers: w.dns,
		Log: slog.New(log),
	}
	o.Cells.BindFlags(flag.NewFlagSet("", flag.PanicOnError)) // its limits have no other name
	o.Cells.CertificateDir, o.Cells.KnownCells, o.Cells.ConfigMap = w.TempDir(), w.TempDir(), types.NamespacedName{Namespace: "ectobase-system", Name: "known-cells"}
	o.Cells.Wrap = func(name string, cfg *rest.Config) {
		cfg.TLSClientConfig = servers[name].Config.TLSClientConfig
		cfg.QPS = -1
		cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return transport{next, func(*http.Request) error {
				if w.cells[name].away.Load() {
					return errors.New("the cell does not answer")
				}
				return nil
			}}
		})
	}
	o.Central.QPS = -1
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		if err := Run(ctx, o); err != nil && ctx.Err() == nil {
			w.Error("the controller ended:", err)
		}
	}()
	w.stop = func() { cancel(); <-ended; w.stop = func() {} }
}

type output struct{ t *testing.T }

func (o output) Write(b []byte) (int, error) {
	o.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

func eventually(t testing.TB, what string, f func() error) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	if w, ok := t.(*world); ok && testing.Verbose() {
		w.dump()
	}
	t.Fatalf("%s: %v", what, err)
}

// agent is a host, as ectobase-ovn-node will be: open are the attachments that are on the network.
type agent struct {
	w             *world
	c             *cell
	name, address string
	silent        atomic.Bool
	leftOut       atomic.Pointer[[]dataplanev1alpha1.LeftOut]
	refused       atomic.Pointer[[]types.UID]
	wayOut        atomic.Pointer[dataplanev1alpha1.WayOutStatus]
	mute          atomic.Bool // it does not say what it found out about targets
	stop          func()
	done          chan struct{}

	ports *porttest.Host // set before it runs

	mu   sync.Mutex
	open map[string]bool
	ill  map[types.UID][]dataplanev1alpha1.Check // what the Endpoint of a target does not pass
}

// ail has a target fail these checks, wherever it is.
func (w *world) ail(i *ovnv1alpha1.NetworkInterface, checks ...dataplanev1alpha1.Check) {
	must(w, w.own.Get(w.Context(), client.ObjectKeyFromObject(i), i))
	for _, c := range w.cells {
		for _, h := range c.hosts {
			h.mu.Lock()
			h.ill[i.Status.ID] = checks
			h.mu.Unlock()
		}
	}
}

func (a *agent) run(ctx context.Context) {
	defer close(a.done)
	for ctx.Err() == nil {
		if !a.silent.Load() {
			if err := a.step(ctx); err != nil && ctx.Err() == nil && testing.Verbose() {
				a.w.Log("host", a.name, err)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// step is one look at the state: like the real one, a host reads only the VPCs that it may, and
// nothing at all before the state is served.
func (a *agent) step(ctx context.Context) error {
	a.w.down.RLock()
	defer a.w.down.RUnlock()
	c := a.w.own
	hs, h := &dataplanev1alpha1.HostState{}, &recordv1alpha1.History{}
	if err := c.Get(ctx, client.ObjectKey{Name: a.name}, hs); err != nil {
		return client.IgnoreNotFound(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: recordv1alpha1.HistoryName}, h); err != nil {
		return err
	}
	hs.Status = dataplanev1alpha1.HostStateStatus{RenewTime: metav1.NowMicro(), TunnelAddress: a.address, Closed: hs.Spec.Close, Applied: hs.Status.Applied, Ports: hs.Status.Ports, Ready: true, Checked: hs.Status.Checked}
	if l := a.leftOut.Load(); l != nil {
		hs.Status.LeftOut = *l
	}
	if l := a.refused.Load(); l != nil {
		hs.Status.Refused = *l
	}
	hs.Status.WayOut = a.wayOut.Load()
	a.mu.Lock()
	for _, id := range hs.Spec.Close {
		delete(a.open, id)
	}
	a.mu.Unlock()
	if h.Spec.Served {
		all, open, here := &dataplanev1alpha1.VPCStateList{}, map[string]bool{}, map[types.UID]bool{}
		var checked []dataplanev1alpha1.Checked
		if err := c.List(ctx, all); err != nil {
			return err
		}
		for _, id := range hs.Spec.VPCs {
			es := &dataplanev1alpha1.EndpointList{}
			if err := c.List(ctx, es, client.MatchingFields{"spec.vpc": string(id)}); err != nil {
				return err
			}
			for _, e := range es.Items {
				in := find(all.Items, func(v dataplanev1alpha1.VPCState) bool { return v.Name == string(e.Spec.VPC) })
				if p := e.Spec.Place; p != nil && p.Host == a.name && in != nil && find(in.Spec.Subnets, func(s dataplanev1alpha1.SubnetState) bool { return s.UID == e.Spec.Subnet }) != nil {
					open[p.Attachment], here[types.UID(e.Name)] = true, true
					c, err := a.check(ctx, &e)
					if err != nil {
						return err
					}
					checked = append(checked, c...)
				}
			}
		}
		a.mu.Lock()
		a.open = open
		if !a.mute.Load() {
			hs.Status.Checked = checked
		}
		a.mu.Unlock()
		if a.ports != nil {
			var err error
			if hs.Status.Ports, err = a.ports.Step(ctx, c, here); err != nil {
				return err
			}
		}
		hs.Status.Applied = &dataplanev1alpha1.Version{History: h.Spec.ID, ResourceVersion: all.ResourceVersion}
	}
	return client.IgnoreNotFound(c.Status().Update(ctx, hs))
}

// check is what the host finds out about an interface, if it is a target.
func (a *agent) check(ctx context.Context, e *dataplanev1alpha1.Endpoint) ([]dataplanev1alpha1.Checked, error) {
	l := &dataplanev1alpha1.BalancerStateList{}
	if err := a.w.own.List(ctx, l, client.MatchingFields{"spec.vpc": string(e.Spec.VPC)}); err != nil {
		return nil, err
	}
	target, passed := false, sets.New[dataplanev1alpha1.Check]()
	for _, b := range l.Items {
		if find(b.Spec.Targets, func(t dataplanev1alpha1.BalancerTarget) bool { return string(t.Endpoint) == e.Name }) != nil {
			target = true
			passed.Insert(b.Spec.ChecksOf(e.Spec.Addresses)...)
		}
	}
	if !target {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c := dataplanev1alpha1.Checked{Endpoint: types.UID(e.Name), Attachment: e.Spec.Place.Attachment, Healthy: passed.Delete(a.ill[types.UID(e.Name)]...).UnsortedList()}
	slices.SortFunc(c.Healthy, func(a, b dataplanev1alpha1.Check) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	return []dataplanev1alpha1.Checked{c}, nil
}

func (a *agent) has(attachment string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.open[attachment]
}

// vm is a Machine with the interface eth0, and what core makes for it.
type vm struct {
	w    *world
	m    *computev1alpha1.Machine
	cell *cell
	base *runtimev1alpha1.NetworkAttachment // central's grant
	runs map[int64]*runtimev1alpha1.NetworkAttachment
}

// machine is one that names a Subnet or a NetworkInterface.
func (w *world) machine(ns, name, kind, ref string) *vm {
	w.Helper()
	m := &computev1alpha1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}, Spec: computev1alpha1.MachineSpec{Interfaces: []computev1alpha1.MachineInterface{
		{Name: "eth0", Attachment: computev1alpha1.NetworkAttachmentSource{ClassName: "ovn", Ref: &computev1alpha1.TypedObjectReference{APIGroup: ovn.GroupName, Kind: kind, Name: ref}}}}}}
	must(w, w.central.Create(w.Context(), m))
	return &vm{w: w, m: m, runs: map[int64]*runtimev1alpha1.NetworkAttachment{}}
}

func (v *vm) labels(epoch int64) map[string]string {
	return map[string]string{runtimev1alpha1.LabelProvider: plugin, runtimev1alpha1.LabelMachine: v.m.Name, runtimev1alpha1.LabelMachineUID: string(v.m.UID), runtimev1alpha1.LabelEpoch: strconv.FormatInt(epoch, 10)}
}

// give has central give the VM to a cell, for the epochs after epoch. from is an assignment that
// it comes from by a live move.
func (v *vm) give(cell string, epoch int64, from *runtimev1alpha1.NetworkAttachment) {
	v.w.Helper()
	c := v.w.cells[cell]
	at := &runtimev1alpha1.CellObjectReference{Name: cell, UID: c.cc.UID}
	ref := v.m.Spec.Interfaces[0].Attachment.Ref
	name := fmt.Sprintf("%s.e%d", v.m.Name, epoch)
	g := &runtimev1alpha1.NetworkAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: v.m.Namespace, Name: name + ".eth0", Labels: v.labels(epoch)},
		Spec: runtimev1alpha1.NetworkAttachmentSpec{ClassName: "ovn", PluginRef: &runtimev1alpha1.NetworkPluginReference{Name: plugin, UID: v.w.plugin.UID}, InstanceName: name, InstanceUID: types.UID("asg-" + name + string(v.m.UID)),
			Interface: "eth0", CellRef: at, Epoch: epoch, Mode: runtimev1alpha1.GrantModeActive, Delegation: &runtimev1alpha1.EpochDelegation{UpToEpoch: epoch + 1000},
			BackendRef: &runtimev1alpha1.TypedObjectReference{APIGroup: ref.APIGroup, Kind: ref.Kind, Name: ref.Name}}}
	if from != nil {
		g.Spec.Delegation.From = &runtimev1alpha1.DelegationSource{AssignmentUID: from.Spec.InstanceUID, GrantUID: from.UID}
	}
	must(v.w, v.w.central.Create(v.w.Context(), g))
	v.base, v.cell = g, c
}

// delegated says whether the provider took it, and puts the copy in the cell.
func (v *vm) delegated() error {
	ctx := v.w.Context()
	if err := v.w.central.Get(ctx, client.ObjectKeyFromObject(v.base), v.base); err != nil {
		return err
	}
	if v.base.Status.Phase != runtimev1alpha1.GrantPhaseReady || !meta.IsStatusConditionTrue(v.base.Status.Conditions, runtimev1alpha1.ConditionDelegated) {
		return fmt.Errorf("the grant is %q: %v", v.base.Status.Phase, v.base.Status.Conditions)
	}
	c := &runtimev1alpha1.NetworkAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: v.base.Namespace, Name: v.base.Name, Labels: v.labels(v.base.Spec.Epoch)}, Spec: *v.base.Spec.DeepCopy()}
	c.Labels[runtimev1alpha1.LabelCentralUID] = string(v.base.UID)
	if err := v.cell.Create(ctx, c); err != nil {
		return client.IgnoreAlreadyExists(err)
	}
	c.Status.Phase, c.Status.Context = runtimev1alpha1.GrantPhaseReady, v.base.Status.Context
	return v.cell.Status().Update(ctx, c)
}

// start has the cell run it on a host.
func (v *vm) start(epoch int64, host string, mode runtimev1alpha1.GrantMode) {
	v.w.Helper()
	ctx := v.w.Context()
	name := fmt.Sprintf("%s.e%d", v.m.Name, epoch)
	na := &runtimev1alpha1.NetworkAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: v.m.Namespace, Name: name + ".eth0", Labels: v.labels(epoch), Finalizers: []string{runtimev1alpha1.FinalizerNetworkProvider}}, Spec: *v.base.Spec.DeepCopy()}
	na.Spec.InstanceName, na.Spec.InstanceUID, na.Spec.Epoch, na.Spec.Mode, na.Spec.Delegation = name, types.UID("i-"+name), epoch, mode, nil
	na.Spec.AssignmentRef = &runtimev1alpha1.GrantAssignmentReference{Name: v.base.Spec.InstanceName, UID: v.base.Spec.InstanceUID, GrantUID: v.base.UID}
	must(v.w, v.cell.Create(ctx, na))
	v.runs[epoch] = na
	must(v.w, v.cell.Status().Patch(ctx, na, client.RawPatch(types.MergePatchType, fmt.Appendf(nil,
		`{"status":{"binding":{"epoch":%d},"hostBinding":{"revision":1,"instanceUID":%q,"machineEpoch":%d,"hostRef":{"name":%q,"uid":%q,"generation":"1"}}}}`, epoch, na.Spec.InstanceUID, epoch, host, host+"-uid"))))
}

// on says whether the run is on the network at its host, as the host sees it, and that core knows.
func (v *vm) on(epoch int64) error {
	na := v.runs[epoch]
	if err := v.cell.Get(v.w.Context(), client.ObjectKeyFromObject(na), na); err != nil {
		return err
	}
	if na.Status.CommittedEpoch != epoch {
		return fmt.Errorf("the run at epoch %d is not committed: %v", epoch, na.Status.Conditions)
	}
	if h := v.cell.hosts[na.Status.HostBinding.HostRef.Name]; !h.has(na.BackendAttachmentID()) {
		return fmt.Errorf("the run at epoch %d is not on the network at %s", epoch, h.name)
	}
	return nil
}

// up is a VM that runs.
func (w *world) up(ns, name, kind, ref, cell, host string) *vm {
	w.Helper()
	v := w.machine(ns, name, kind, ref)
	v.give(cell, 1, nil)
	eventually(w, name+" is delegated", v.delegated)
	v.start(2, host, runtimev1alpha1.GrantModeActive)
	eventually(w, name+" is on the network", func() error { return v.on(2) })
	return v
}

func isGone(ctx context.Context, c client.Reader, o client.Object) error {
	o = o.DeepCopyObject().(client.Object)
	if err := c.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		return client.IgnoreNotFound(err)
	}
	return fmt.Errorf("%T %s is there", o, o.GetName())
}

// The objects of a user.

func at(ns, name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: name} }

func vpc(ns, name string) *ovnv1alpha1.VPC { return &ovnv1alpha1.VPC{ObjectMeta: at(ns, name)} }

func subnet(ns, name, vpc, v4, v6 string) *ovnv1alpha1.Subnet {
	return &ovnv1alpha1.Subnet{ObjectMeta: at(ns, name), Spec: ovnv1alpha1.SubnetSpec{VPCRef: ovnv1alpha1.LocalReference{Name: vpc}, IPv4: v4, IPv6: v6}}
}

func nic(ns, name, subnet string, addresses ...string) *ovnv1alpha1.NetworkInterface {
	return &ovnv1alpha1.NetworkInterface{ObjectMeta: at(ns, name), Spec: ovnv1alpha1.NetworkInterfaceSpec{SubnetRef: ovnv1alpha1.LocalReference{Name: subnet}, Addresses: addresses}}
}

func (w *world) create(os ...client.Object) {
	w.Helper()
	for _, o := range os {
		must(w, w.own.Create(w.Context(), o))
	}
}

// ready waits until each of them is Ready, or not for that reason.
func (w *world) ready(reason string, os ...client.Object) {
	w.Helper()
	for _, o := range os {
		eventually(w, fmt.Sprintf("%T %s has Ready for %s", o, o.GetName(), reason), func() error {
			if err := w.own.Get(w.Context(), client.ObjectKeyFromObject(o), o); err != nil {
				return err
			}
			if s := shown(o); s.reason != reason {
				return fmt.Errorf("it is %+v: %s", s, w.message(o))
			}
			if c := w.condition(o); o.GetGeneration() == 0 || c.ObservedGeneration != o.GetGeneration() {
				return fmt.Errorf("generation %d, and %+v", o.GetGeneration(), c)
			}
			return nil
		})
	}
}

func (w *world) message(o client.Object) string { return w.condition(o).Message }

func (w *world) condition(o client.Object) metav1.Condition {
	var all []metav1.Condition
	switch o := o.(type) {
	case *ovnv1alpha1.VPC:
		all = o.Status.Conditions
	case *ovnv1alpha1.Subnet:
		all = o.Status.Conditions
	case *ovnv1alpha1.IPAddress:
		all = o.Status.Conditions
	case *ovnv1alpha1.NetworkInterface:
		all = o.Status.Conditions
	case *ovnv1alpha1.SecurityGroup:
		all = o.Status.Conditions
	case *ovnv1alpha1.LoadBalancer:
		all = o.Status.Conditions
	case *ovnv1alpha1.NATGateway:
		all = o.Status.Conditions
	case *ovnv1alpha1.AddressPool:
		all = o.Status.Conditions
	}
	if c := meta.FindStatusCondition(all, ovnv1alpha1.ConditionReady); c != nil {
		return *c
	}
	return metav1.Condition{}
}

func (w *world) gone(os ...client.Object) {
	w.Helper()
	for _, o := range os {
		eventually(w, "it goes", func() error { return isGone(w.Context(), w.own, o) })
	}
}

// nothing waits until the provider has nothing of any user left.
func (w *world) nothing() {
	w.Helper()
	eventually(w, "nothing is left", func() error {
		var left []string
		for _, l := range []client.ObjectList{&ovnv1alpha1.VPCList{}, &ovnv1alpha1.SubnetList{}, &ovnv1alpha1.IPAddressList{}, &ovnv1alpha1.NetworkInterfaceList{}, &ovnv1alpha1.SecurityGroupList{}, &ovnv1alpha1.LoadBalancerList{}, &ovnv1alpha1.NATGatewayList{}, &ovnv1alpha1.AddressPoolList{},
			&dataplanev1alpha1.VPCStateList{}, &dataplanev1alpha1.GroupStateList{}, &dataplanev1alpha1.BalancerStateList{}, &dataplanev1alpha1.EndpointList{}, &recordv1alpha1.AddressPortsList{}, &ovnv1alpha1.ForwarderList{}, &recordv1alpha1.ClaimList{}} {
			if err := w.own.List(w.Context(), l); err != nil {
				return err
			}
			_ = meta.EachListItem(l, func(o runtime.Object) error {
				if c, ok := o.(*recordv1alpha1.Claim); ok && c.Spec.Scope == record.ScopePorts {
					return nil // the hosts are still there
				}
				left = append(left, fmt.Sprintf("%T %s", o, o.(client.Object).GetName()))
				return nil
			})
		}
		hosts := &dataplanev1alpha1.HostStateList{}
		if err := w.own.List(w.Context(), hosts); err != nil {
			return err
		}
		for _, h := range hosts.Items {
			if len(h.Spec.VPCs)+len(h.Spec.Close) > 0 {
				left = append(left, "at "+h.Name)
			}
		}
		if len(left) > 0 {
			return errors.New(strings.Join(left, ", "))
		}
		return nil
	})
}

func (v *vm) committed(epoch int64) error {
	na := v.runs[epoch]
	if err := v.cell.Get(v.w.Context(), client.ObjectKeyFromObject(na), na); err != nil {
		return err
	}
	if na.Status.CommittedEpoch != epoch {
		return fmt.Errorf("the run at epoch %d is not committed: %v", epoch, na.Status.Conditions)
	}
	return nil
}

// promote has the cell make the target the active one.
func (v *vm) promote(epoch int64) {
	v.w.Helper()
	must(v.w, v.cell.Patch(v.w.Context(), v.runs[epoch], client.RawPatch(types.MergePatchType, []byte(`{"spec":{"mode":"Active"}}`))))
}

// stop ends a run, and waits until the provider let go.
func (v *vm) stop(epoch int64) {
	v.w.Helper()
	must(v.w, client.IgnoreNotFound(v.cell.Delete(v.w.Context(), v.runs[epoch])))
	eventually(v.w, "the run of "+v.m.Name+" ends", func() error { return isGone(v.w.Context(), v.cell, v.runs[epoch]) })
	delete(v.runs, epoch)
}

// off ends all but the Machine.
func (v *vm) off() {
	v.w.Helper()
	ctx := v.w.Context()
	for epoch := range v.runs {
		v.stop(epoch)
	}
	if v.cell != nil {
		wipe(v.w, v.cell, &runtimev1alpha1.NetworkAttachment{ObjectMeta: metav1.ObjectMeta{Namespace: v.base.Namespace, Name: v.base.Name}})
		must(v.w, client.IgnoreNotFound(v.w.central.Delete(ctx, v.base)))
		eventually(v.w, "the grant of "+v.m.Name+" ends", func() error { return isGone(ctx, v.w.central, v.base) })
	}
}

// down ends all of it, as core does.
func (v *vm) down() {
	v.w.Helper()
	v.off()
	must(v.w, client.IgnoreNotFound(v.w.central.Delete(v.w.Context(), v.m)))
}

// fence is a Fence of the cell, for a run whose host was lost.
func (v *vm) fence(epoch int64) { v.fenceBy(v.cell, epoch, 0) }

// lost is what central does with a VM in a cell that is lost: a Fence ends all that the cell had.
func (v *vm) lost() {
	v.w.Helper()
	upTo := v.base.Spec.Delegation.UpToEpoch
	v.fenceBy(v.w.central, upTo, upTo)
	must(v.w, v.w.central.Delete(v.w.Context(), v.base))
	eventually(v.w, "the grant of "+v.m.Name+" ends", func() error { return isGone(v.w.Context(), v.w.central, v.base) })
	v.runs = map[int64]*runtimev1alpha1.NetworkAttachment{}
}

func (v *vm) fenceBy(c client.Client, epoch, delegated int64) {
	v.w.Helper()
	ref := runtimev1alpha1.MachineReference{Name: v.m.Name, UID: v.m.UID}
	f := &runtimev1alpha1.Fence{ObjectMeta: metav1.ObjectMeta{Namespace: v.m.Namespace, Name: runtimev1alpha1.FenceName(ref, epoch), Labels: v.labels(epoch)},
		Spec: runtimev1alpha1.FenceSpec{MachineRef: ref, Epoch: epoch, DelegatedUpToEpoch: delegated, Reason: runtimev1alpha1.FenceReasonHostLost, Enforcers: []string{plugin},
			AssignmentRef: &runtimev1alpha1.AssignmentReference{Name: v.base.Spec.InstanceName, UID: v.base.Spec.InstanceUID},
			Network: &runtimev1alpha1.FenceNetwork{MachineUID: v.m.UID, Plugins: []runtimev1alpha1.FenceNetworkPlugin{
				{Plugin: plugin, Interfaces: []runtimev1alpha1.FenceInterface{{Name: "eth0", UpToEpoch: epoch}}}}}}}
	must(v.w, c.Create(v.w.Context(), f))
	eventually(v.w, "the Fence is enforced", func() error {
		if err := c.Get(v.w.Context(), client.ObjectKeyFromObject(f), f); err != nil {
			return err
		}
		if !runtimev1alpha1.Enforced(f, plugin) {
			return fmt.Errorf("%+v", f.Status)
		}
		return nil
	})
}

// dump logs what the provider has of the users.
func (w *world) dump() {
	for _, l := range []client.ObjectList{&ovnv1alpha1.VPCList{}, &ovnv1alpha1.SubnetList{}, &ovnv1alpha1.IPAddressList{}, &ovnv1alpha1.NetworkInterfaceList{}, &recordv1alpha1.ClaimList{}} {
		_ = w.own.List(w.Context(), l)
		_ = meta.EachListItem(l, func(o runtime.Object) error {
			o.(client.Object).SetManagedFields(nil)
			b, _ := json.Marshal(o)
			w.Logf("%s", b)
			return nil
		})
	}
}

// life is one of the controller that ends after so many writes. It says whether there was more to write.
func (w *world) life(writes int64) (more bool) {
	w.wrote.Store(0)
	full := make(chan struct{})
	some := func(n int64, _ *http.Request) error {
		if n <= writes {
			return nil
		}
		if n == writes+1 {
			close(full)
		}
		return errors.New("the controller was killed")
	}
	w.write.Store(&some)
	w.lead()
	select {
	case <-full:
		more = true
	case <-time.After(8 * time.Second):
	}
	w.stop()
	w.write.Store(nil)
	return more
}
