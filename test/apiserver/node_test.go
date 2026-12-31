// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package apiserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ectobase/ectobase/eri/conformance"
	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	identityv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/identity/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	dataplanev1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// fakeOVN is a host without a kernel: its OVN, and its taps. It outlives the agent.
type fakeOVN struct {
	mu      sync.Mutex
	last    *ovnlocal.State // that is in effect
	opened  map[string]bool // attachments whose port was open, ever
	closed  []string
	helps   map[string][]ovnlocal.Help // each once, one after the other
	over    map[string]bool            // attachments that no later state may name
	named   []string                   // those of them that one did
	taps    map[string]bool            // whether a VM has it open
	wrong   ovnlocal.Mistakes
	free    string // the limits that are missing
	table   error  // of connections
	checked []dataplanev1alpha1.Checked
	fails   error
	hangs   chan struct{} // Apply waits for it
}

func newFakeOVN() *fakeOVN {
	return &fakeOVN{opened: map[string]bool{}, over: map[string]bool{}, taps: map[string]bool{}, helps: map[string][]ovnlocal.Help{}}
}

func (f *fakeOVN) set(fails error, hangs chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails, f.hangs = fails, hangs
}

func (f *fakeOVN) Apply(ctx context.Context, want ovnlocal.State) (ovnlocal.Mistakes, error) {
	f.mu.Lock()
	fails, hangs := f.fails, f.hangs
	f.mu.Unlock()
	if hangs != nil {
		select {
		case <-hangs:
		case <-ctx.Done():
			return ovnlocal.Mistakes{}, ctx.Err()
		}
	}
	if fails != nil {
		return ovnlocal.Mistakes{}, fails
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = &want
	for id, h := range want.Moved {
		if hs := f.helps[id]; len(hs) == 0 || hs[len(hs)-1] != h {
			f.helps[id] = append(hs, h)
		}
	}
	for _, id := range want.Over {
		f.over[id] = true
	}
	for id := range want.Taps {
		if f.over[id] {
			f.named = append(f.named, id)
		}
	}
	for _, vpc := range want.VPCs {
		for _, e := range vpc.Endpoints {
			if e.Place != nil && want.Taps[e.Place.Attachment] != "" {
				f.opened[e.Place.Attachment] = true
			}
		}
	}
	return f.wrong, nil
}

func (f *fakeOVN) Filled(context.Context) error { return nil }

func (f *fakeOVN) Settled(context.Context) error { return nil }

func (f *fakeOVN) Unlimited(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.free, nil
}

func (f *fakeOVN) Close(_ context.Context, attachment, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, attachment)
	return nil
}

func (f *fakeOVN) Health(context.Context) ([]dataplanev1alpha1.Checked, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checked, f.fails
}

func (f *fakeOVN) Ensure(name string, _ int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, there := f.taps[name]; !there {
		f.taps[name] = false // nobody uses it yet
	}
	return nil
}

func (f *fakeOVN) Delete(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.taps, name)
	return nil
}

func (f *fakeOVN) List() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Keys(f.taps)), nil
}

func (f *fakeOVN) InUse(name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taps[name], nil
}

func (f *fakeOVN) state() ovnlocal.State {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil {
		return ovnlocal.State{}
	}
	return *f.last
}

func (f *fakeOVN) wasOpen(attachment string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened[attachment]
}

// agent is a host with its agent.
type agent struct {
	t    *testing.T
	name string
	ovn  *fakeOVN
	cfg  node.Config
	boot string
	node *node.Node
	stop func()
	sock string
	srv  *grpc.Server
	conn *grpc.ClientConn
}

func newAgent(t *testing.T, name string, vpcs ...types.UID) *agent {
	t.Helper()
	newHost(t, name, vpcs...)
	a := &agent{t: t, name: name, ovn: newFakeOVN(), boot: "one"}
	_, host, _ := strings.Cut(name, ".")
	api, err := client.NewWithWatch(env.server.config(hostPair(t, env.a, host)), client.Options{Scheme: env.scheme, Mapper: node.Mapper()})
	if err != nil {
		t.Fatal(err)
	}
	a.cfg = node.Config{
		Host: name, TunnelAddress: "192.0.2.7", StateDir: t.TempDir(), API: api, Taps: a.ovn,
		Table:   func() error { a.ovn.mu.Lock(); defer a.ovn.mu.Unlock(); return a.ovn.table },
		Connect: func(context.Context) (node.Local, error) { return a.ovn, nil },
		Renew:   300 * time.Millisecond, Repair: time.Second, Patience: 2 * time.Second,
		BootID: func() (string, error) { return a.boot, nil },
		Log:    testr.New(t),
	}
	dir, err := os.MkdirTemp("", "ovn-node") // short, for the socket
	if err != nil {
		t.Fatal(err)
	}
	a.sock = filepath.Join(dir, "s")
	t.Cleanup(func() {
		a.kill()
		_ = os.RemoveAll(dir)
		if len(a.ovn.named) > 0 {
			t.Errorf("the agent said that they are over, and named them again: %v", a.ovn.named)
		}
	})
	if a.conn, err = grpc.NewClient("unix://"+a.sock, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.WaitForReady(true))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.conn.Close() })
	a.start()
	return a
}

func (a *agent) start() {
	a.t.Helper()
	n, err := node.New(a.cfg)
	if err != nil {
		a.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); n.Run(ctx) }()
	_ = os.Remove(a.sock)
	l, err := net.Listen("unix", a.sock)
	if err != nil {
		a.t.Fatal(err)
	}
	a.srv = grpc.NewServer()
	n.Register(a.srv)
	go func() { _ = a.srv.Serve(l) }()
	a.node, a.stop = n, func() { a.srv.Stop(); cancel(); <-done }
}

func (a *agent) kill() {
	if a.stop != nil {
		a.stop()
		a.stop = nil
	}
}

// says waits until the HostState is as f wants it.
func (a *agent) says(what string, f func(dataplanev1alpha1.HostState) bool) dataplanev1alpha1.HostState {
	a.t.Helper()
	hs := dataplanev1alpha1.HostState{}
	poll(a.t, a.name+" says "+what, func() error {
		if err := env.controller(a.t).Get(a.t.Context(), client.ObjectKey{Name: a.name}, &hs); err != nil {
			return err
		}
		if !f(hs) {
			return fmt.Errorf("it says %+v", hs.Status)
		}
		return nil
	})
	return hs
}

// applies waits until a version is in effect. A watch on which nothing happens says only about once a
// minute how far it is.
func (a *agent) applies(version string) {
	a.t.Helper()
	for range 2 {
		hs := dataplanev1alpha1.HostState{}
		for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
			if err := env.controller(a.t).Get(a.t.Context(), client.ObjectKey{Name: a.name}, &hs); err != nil || hs.Status.Applied == nil {
				continue
			}
			if n, err := resourceversion.CompareResourceVersion(hs.Status.Applied.ResourceVersion, version); err == nil && n >= 0 {
				return
			}
		}
	}
	a.t.Fatalf("%s did not say that version %s is in effect", a.name, version)
}

func ready(hs dataplanev1alpha1.HostState) bool { return hs.Status.Ready }

func says(attachment string) func(dataplanev1alpha1.HostState) bool {
	return func(hs dataplanev1alpha1.HostState) bool { return slices.Contains(hs.Status.Closed, attachment) }
}

// tell changes the spec of the HostState, as the controller does.
func (a *agent) tell(f func(*dataplanev1alpha1.HostState)) {
	a.t.Helper()
	change(a.t, &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: a.name}}, f)
}

func (a *agent) order(attachments ...string) {
	a.t.Helper()
	a.tell(func(hs *dataplanev1alpha1.HostState) { hs.Spec.Close = attachments })
}

func change[T client.Object](t *testing.T, o T, f func(T)) {
	t.Helper()
	c := env.controller(t)
	poll(t, "a change of "+o.GetName(), func() error {
		ctx := context.Background() // also at the end of a test
		if err := c.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
			return err
		}
		f(o)
		return c.Update(ctx, o)
	})
}

func create(t *testing.T, all ...client.Object) {
	t.Helper()
	for _, o := range all {
		if err := env.controller(t).Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = env.controller(t).Delete(context.Background(), o) })
	}
}

func vpcState(uid types.UID, number int32) *dataplanev1alpha1.VPCState {
	return &dataplanev1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(uid)}, Spec: dataplanev1alpha1.VPCStateSpec{
		Number: number, MTU: 1400, Subnets: []dataplanev1alpha1.SubnetState{{UID: uid + "-s", Number: number + 1, IPv4: "10.0.1.0/24"}},
	}}
}

func placed(name string, vpc types.UID, address, host, attachment string) *dataplanev1alpha1.Endpoint {
	e := endpoint(name, vpc, address, host)
	e.Spec.Subnet = vpc + "-s"
	e.Spec.Place = &dataplanev1alpha1.Place{Host: host, Attachment: attachment}
	return e
}

func contextOf(t *testing.T, vpc types.UID, number, port int32) []byte {
	t.Helper()
	b, err := ovncontext.Context{
		Namespace: "n", VPC: ovncontext.Numbered{UID: vpc, Number: number, Name: "v"},
		Subnet:    ovncontext.Subnet{Numbered: ovncontext.Numbered{UID: vpc + "-s", Number: number + 1, Name: "s"}, IPv4: "10.0.1.0/24"},
		Interface: ovncontext.Numbered{UID: "i", Number: port, Name: "i"}, Addresses: []ovncontext.Address{{Name: "a", Address: "10.0.1.5"}},
	}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (a *agent) attach(id string, vpc types.UID, number int32) error {
	return a.attachAs(corev1alpha1.GrantMode_GRANT_MODE_ACTIVE, id, vpc, number)
}

func (a *agent) attachAs(mode corev1alpha1.GrantMode, id string, vpc types.UID, number int32) error {
	ctx, cancel := context.WithTimeout(a.t.Context(), 20*time.Second)
	defer cancel()
	_, err := networkpluginv1alpha1.NewNetworkPluginClient(a.conn).Attach(ctx, &networkpluginv1alpha1.AttachRequest{
		AttachmentId: id, Subject: &corev1alpha1.NetworkSubject{MachineId: "m-" + id, Interface: "eth0"}, Epoch: 1,
		Mode: mode, Context: contextOf(a.t, vpc, number, 5),
		AcceptedDeviceKinds: []corev1alpha1.DeviceKind{corev1alpha1.DeviceKind_DEVICE_KIND_TAP},
	})
	return err
}

// The whole way of an interface: attached and closed, open when it is placed, another one's place is
// seen, closed for an order, and never open again.
func TestNodeFollows(t *testing.T) {
	create(t, vpcState("nf", 1000100), placed("nf-other", "nf", "10.0.1.9", "a.elsewhere", "x"))
	a := newAgent(t, "a.nf")
	a.says("that it is ready", ready)
	if len(a.ovn.state().VPCs) != 0 {
		t.Fatal("it has a VPC that it was not told of")
	}
	// Attach waits for the VPC, which comes while it does.
	time.AfterFunc(500*time.Millisecond, func() {
		a.tell(func(hs *dataplanev1alpha1.HostState) { hs.Spec.VPCs = []types.UID{"nf"} })
	})
	if err := a.attach("nf-1", "nf", 1000100); err != nil {
		t.Fatal(err)
	}
	if got := a.ovn.state().VPCs["nf"].Endpoints["nf-other"].Place; got == nil || got.Host != "a.elsewhere" {
		t.Errorf("the other one is at %v", got)
	}
	time.Sleep(300 * time.Millisecond)
	if a.ovn.wasOpen("nf-1") {
		t.Error("it is open, and has no place")
	}
	e := placed("nf-one", "nf", "10.0.1.5", "a.nf", "nf-1")
	create(t, e)
	poll(t, "the port opens", func() error {
		if !a.ovn.wasOpen("nf-1") {
			return errors.New("it did not")
		}
		return nil
	})
	hs := a.says("something", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Applied != nil })
	if hs.Status.TunnelAddress != "192.0.2.7" {
		t.Errorf("its address is %q", hs.Status.TunnelAddress)
	}

	a.applies(e.ResourceVersion)

	a.order("nf-1", "never-heard-of")
	a.says("that it is closed", says("nf-1"))
	a.says("that the other one is closed", says("never-heard-of"))
	a.order()
	a.says("nothing more of them", func(hs dataplanev1alpha1.HostState) bool { return len(hs.Status.Closed) == 0 })
	poll(t, "both are over", func() error {
		a.ovn.mu.Lock()
		defer a.ovn.mu.Unlock()
		if !a.ovn.over["nf-1"] || !a.ovn.over["never-heard-of"] {
			return fmt.Errorf("over are %v", a.ovn.over)
		}
		return nil
	})
	// The Endpoint still names it, and the order is gone. A restart must not open it either.
	for range 2 {
		time.Sleep(1200 * time.Millisecond) // longer than Repair
		if tap := a.ovn.state().Taps["nf-1"]; tap != "" {
			t.Fatal("it is open again")
		}
		a.kill()
		a.ovn.mu.Lock()
		a.ovn.last = nil
		a.ovn.mu.Unlock()
		a.start()
		a.says("that it is ready", ready)
	}
	if err := a.attach("nf-1", "nf", 1000100); status.Code(err) != codes.FailedPrecondition && status.Code(err) != codes.Aborted && status.Code(err) != codes.AlreadyExists {
		t.Errorf("an Attach of a closed one: %v", err)
	}

	// The last VM of the VPC is gone, and with it the right to read it.
	a.tell(func(hs *dataplanev1alpha1.HostState) { hs.Spec.VPCs = nil })
	poll(t, "the VPC goes", func() error {
		if _, there := a.ovn.state().VPCs["nf"]; there {
			return errors.New("it is there")
		}
		return nil
	})
	a.says("that it is ready", ready)
}

// The host follows the groups of its VPCs, and says what of them it leaves out, and when that is over.
func TestNodeGroups(t *testing.T) {
	group := func(vpc types.UID, name string) *dataplanev1alpha1.GroupState {
		return &dataplanev1alpha1.GroupState{
			ObjectMeta: metav1.ObjectMeta{Name: dataplane.GroupStateName(vpc, name)},
			Spec:       dataplanev1alpha1.GroupStateSpec{VPC: vpc, Group: name, Ingress: []dataplanev1alpha1.GroupRule{{Group: "web"}}, LimitsEgress: true},
		}
	}
	db := group("nz", "db")
	create(t, vpcState("nz", 1000800), vpcState("ny", 1000810), db, group("ny", "other"))
	a := newAgent(t, "a.nz", "nz")
	has := func(what string, f func(map[string]dataplanev1alpha1.GroupStateSpec) bool) {
		t.Helper()
		poll(t, what, func() error {
			if g := a.ovn.state().VPCs["nz"].Groups; !f(g) {
				return fmt.Errorf("it has %v", g)
			}
			return nil
		})
	}
	has("the group is there, and not that of another VPC", func(g map[string]dataplanev1alpha1.GroupStateSpec) bool {
		return len(g) == 1 && len(g["db"].Ingress) == 1 && g["db"].LimitsEgress // and no rule: it may send nothing
	})
	change(t, db, func(g *dataplanev1alpha1.GroupState) { g.Spec.Ingress = nil })
	has("the rule is gone", func(g map[string]dataplanev1alpha1.GroupStateSpec) bool {
		return len(g) == 1 && len(g["db"].Ingress) == 0
	})
	a.applies(db.ResourceVersion) // so whoever took a right away can see that it is over

	leaves := func(left ...dataplanev1alpha1.LeftOut) {
		t.Helper()
		a.ovn.mu.Lock()
		a.ovn.wrong = ovnlocal.Mistakes{LeftOut: left}
		a.ovn.mu.Unlock()
		a.says("what it leaves out", func(hs dataplanev1alpha1.HostState) bool {
			return hs.Status.Ready && equality.Semantic.DeepEqual(hs.Status.LeftOut, left)
		})
	}
	leaves(dataplanev1alpha1.LeftOut{Group: db.Name, Peers: []string{"web"}})
	leaves()
	if err := env.controller(t).Delete(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	has("the group is gone", func(g map[string]dataplanev1alpha1.GroupStateSpec) bool { return len(g) == 0 })
}

// A host gets the load balancers of its VPCs, and says which targets are healthy, and which load balancers
// refuse its VMs.
func TestNodeBalancers(t *testing.T) {
	spec := dataplanev1alpha1.BalancerStateSpec{VPC: "nl", Subnet: "nl-s", Addresses: []string{"10.0.1.50"},
		Ports:   []dataplanev1alpha1.BalancerPort{{Protocol: "TCP", Port: 80, TargetPort: 8080}},
		Sources: []dataplanev1alpha1.CheckSource{{Subnet: "nl-s", Addresses: []string{"10.0.1.99"}}}}
	b := &dataplanev1alpha1.BalancerState{ObjectMeta: metav1.ObjectMeta{Name: "nl-lb"}, Spec: spec}
	other := &dataplanev1alpha1.BalancerState{ObjectMeta: metav1.ObjectMeta{Name: "nl-other"}, Spec: *spec.DeepCopy()}
	other.Spec.VPC = "nl-elsewhere"
	create(t, vpcState("nl", 1000120), placed("nl-one", "nl", "10.0.1.5", "a.nl", "nl-1"), b, other)
	a := newAgent(t, "a.nl", "nl")
	a.says("that it is ready", ready)
	if got := a.ovn.state().VPCs["nl"].Balancers; len(got) != 1 || !equality.Semantic.DeepEqual(got["nl-lb"], spec) {
		t.Fatalf("OVN has %+v", got)
	}
	change(t, b, func(b *dataplanev1alpha1.BalancerState) {
		b.Spec.Targets = []dataplanev1alpha1.BalancerTarget{{}, {Endpoint: "nl-one"}}
	})
	poll(t, "OVN has the target", func() error {
		if got := a.ovn.state().VPCs["nl"].Balancers["nl-lb"].Targets; len(got) != 2 || got[1].Endpoint != "nl-one" {
			return fmt.Errorf("it has %+v", got)
		}
		return nil
	})

	healthy := []dataplanev1alpha1.Checked{{Endpoint: "nl-one", Attachment: "nl-1", Healthy: []dataplanev1alpha1.Check{{Family: "IPv4", Protocol: "TCP", Port: 8080}}}}
	set := func(checked []dataplanev1alpha1.Checked, refused ...types.UID) {
		t.Helper()
		a.ovn.mu.Lock()
		a.ovn.checked, a.ovn.wrong = checked, ovnlocal.Mistakes{Refused: refused}
		a.ovn.mu.Unlock()
		a.says("that", func(hs dataplanev1alpha1.HostState) bool {
			return hs.Status.Ready && equality.Semantic.DeepEqual(hs.Status.Checked, checked) && equality.Semantic.DeepEqual(hs.Status.Refused, refused)
		})
	}
	set(healthy)
	set([]dataplanev1alpha1.Checked{{Endpoint: "nl-one", Attachment: "nl-1"}}, "nl-lb")
	set(healthy)
	// Without its OVN it says what it knew.
	a.ovn.set(errors.New("OVN is away"), nil)
	a.says("that it is not ready", func(hs dataplanev1alpha1.HostState) bool { return !hs.Status.Ready })
	time.Sleep(time.Second)
	a.says("the same of the target", func(hs dataplanev1alpha1.HostState) bool {
		return equality.Semantic.DeepEqual(hs.Status.Checked, healthy)
	})
	a.ovn.set(nil, nil)
	set(nil)

	if err := env.controller(t).Delete(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	poll(t, "OVN has no load balancer", func() error {
		if got := a.ovn.state().VPCs["nl"].Balancers; len(got) != 0 {
			return fmt.Errorf("it has %+v", got)
		}
		return nil
	})
}

// A VM that comes with a live move gets help for its open connections: from when its port opens, once, and for
// a while, whatever restarts. Any other VM gets none.
func TestNodeHelpsAfterMove(t *testing.T) {
	create(t, vpcState("nm", 1000900))
	a := newAgent(t, "a.nm", "nm")
	a.kill()
	a.cfg.Help = 4 * time.Second
	a.start()
	if err := a.attachAs(corev1alpha1.GrantMode_GRANT_MODE_MIGRATION_TARGET, "nm-2", "nm", 1000900); err != nil {
		t.Fatal(err)
	}
	helps := func() []ovnlocal.Help {
		a.ovn.mu.Lock()
		defer a.ovn.mu.Unlock()
		return slices.Clone(a.ovn.helps["nm-2"])
	}
	time.Sleep(1500 * time.Millisecond) // longer than Repair
	if got := helps(); len(got) > 0 {
		t.Fatalf("the help began before the port opened: %v", got)
	}
	e := placed("i", "nm", "10.0.1.5", "a.nm", "nm-2")
	create(t, e)
	is := func(want ...ovnlocal.Help) {
		t.Helper()
		poll(t, "the help is as it should be", func() error {
			if got := helps(); !slices.Equal(got, want) {
				return fmt.Errorf("it is %v, not %v", got, want)
			}
			return nil
		})
	}
	is(ovnlocal.HelpBegins, ovnlocal.HelpGoesOn)
	a.kill()
	a.start()
	is(ovnlocal.HelpBegins, ovnlocal.HelpGoesOn, ovnlocal.HelpOver)
	a.kill()
	a.start()
	a.says("that it is ready", ready)
	time.Sleep(1500 * time.Millisecond)
	is(ovnlocal.HelpBegins, ovnlocal.HelpGoesOn, ovnlocal.HelpOver)

	if err := a.attach("nm-3", "nm", 1000900); err != nil {
		t.Fatal(err)
	}
	change(t, e, func(e *dataplanev1alpha1.Endpoint) { e.Spec.Place.Attachment = "nm-3" })
	poll(t, "the port of a VM that starts here opens", func() error {
		if !a.ovn.wasOpen("nm-3") {
			return errors.New("it did not")
		}
		return nil
	})
	a.ovn.mu.Lock()
	defer a.ovn.mu.Unlock()
	if got := a.ovn.helps["nm-3"]; len(got) > 0 {
		t.Errorf("it gets help: %v", got)
	}
}

// An order to close is carried out while OVN hangs, and the host says that it is not ready, and why.
func TestNodeClosesWhileOVNHangs(t *testing.T) {
	create(t, vpcState("nh", 1000200), placed("nh-one", "nh", "10.0.1.5", "a.nh", "nh-1"))
	a := newAgent(t, "a.nh", "nh")
	if err := a.attach("nh-1", "nh", 1000200); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	a.ovn.set(nil, hold)
	create(t, placed("nh-two", "nh", "10.0.1.6", "a.else", "x"))
	time.Sleep(300 * time.Millisecond) // the Apply for it hangs now
	began := time.Now()
	a.order("nh-1")
	a.says("that it is closed", says("nh-1"))
	if d := time.Since(began); d > time.Second {
		t.Errorf("that took %v", d)
	}
	a.says("that it is not ready", func(hs dataplanev1alpha1.HostState) bool {
		return !hs.Status.Ready && strings.Contains(hs.Status.Message, "deadline")
	})
	a.ovn.set(errors.New("the database is gone"), nil)
	close(hold)
	a.says("what is wrong", func(hs dataplanev1alpha1.HostState) bool { return strings.Contains(hs.Status.Message, "is gone") })
	if err := a.attach("nh-3", "nh", 1000200); status.Code(err) != codes.Unavailable && status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("an Attach on a host that is not ready: %v", err)
	}
	a.ovn.set(nil, nil)
	a.says("that it is ready", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Ready && hs.Status.Message == "" })
}

// What is wrong with a VPC is that VPC's: the host stays ready and goes on, and says what it is.
func TestNodeBrokenVPC(t *testing.T) {
	create(t, vpcState("nw", 1000700), vpcState("ng", 1000710))
	a := newAgent(t, "a.nw", "nw", "ng")
	wrong := func(m ovnlocal.Mistakes) {
		a.ovn.mu.Lock()
		defer a.ovn.mu.Unlock()
		a.ovn.wrong = m
	}
	if err := a.attach("nw-1", "nw", 1000700); err != nil {
		t.Fatal(err)
	}
	wrong(ovnlocal.Mistakes{VPCs: map[types.UID]error{"nw": errors.New("no such range")}})
	named := func(hs dataplanev1alpha1.HostState) bool {
		return hs.Status.Ready && strings.Contains(hs.Status.Message, "VPC nw") && strings.Contains(hs.Status.Message, "no such range")
	}
	e := placed("ng-one", "ng", "10.0.1.6", "a.else", "x")
	create(t, e)
	a.applies(e.ResourceVersion)
	for i := range 2 {
		a.says("which VPC is broken, and that it is ready", named)
		if err := a.attach(fmt.Sprintf("ng-%d", i), "ng", 1000710); err != nil {
			t.Errorf("an Attach in the other VPC: %v", err)
		}
		began := time.Now()
		if err := a.attach("nw-2", "nw", 1000700); status.Code(err) != codes.Unavailable || !strings.Contains(err.Error(), "no such range") {
			t.Errorf("an Attach in the broken VPC: %v", err)
		} else if d := time.Since(began); d > time.Second {
			t.Errorf("that took %v", d)
		}
		a.kill()
		began = time.Now()
		a.start()
		a.says("something after the restart", func(hs dataplanev1alpha1.HostState) bool { return named(hs) && hs.Status.RenewTime.After(began) })
	}
	a.order("nw-1")
	a.says("that the one in the broken VPC is closed", says("nw-1"))
	wrong(ovnlocal.Mistakes{})
	a.says("nothing more of it", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Ready && hs.Status.Message == "" })

	a.ovn.mu.Lock()
	a.ovn.free, a.ovn.table = "a limit is missing", errors.New("no table")
	a.ovn.mu.Unlock()
	a.says("which limit is missing, and that it is ready", func(hs dataplanev1alpha1.HostState) bool {
		return hs.Status.Ready && hs.Status.Message == "a limit is missing; the table of connections is not as it should be: no table"
	})
	if err := a.attach("nw-2", "nw", 1000700); err != nil {
		t.Errorf("it is right again: %v", err)
	}
}

// The order came while the agent was down. The first thing that it applies has the port closed.
func TestNodeOrderedWhileDown(t *testing.T) {
	create(t, vpcState("nd", 1000300))
	a := newAgent(t, "a.nd", "nd")
	if err := a.attach("nd-1", "nd", 1000300); err != nil {
		t.Fatal(err)
	}
	a.kill()
	a.order("nd-1")
	create(t, placed("nd-one", "nd", "10.0.1.5", "a.nd", "nd-1"))
	a.start()
	a.says("that it is closed", says("nd-1"))
	a.says("that it is ready", ready)
	if a.ovn.wasOpen("nd-1") {
		t.Error("it was open")
	}
}

// A new host is dropped for the UID of its HostState. It says "closed" to that only once a state is in
// effect in which it is dropped.
func TestNodeBegins(t *testing.T) {
	a := newAgent(t, "a.nb")
	hs := a.says("that it is ready", ready)
	uid := string(hs.UID)
	a.order(uid)
	time.Sleep(1500 * time.Millisecond)
	if err := env.controller(t).Get(t.Context(), client.ObjectKey{Name: a.name}, &hs); err != nil || says(uid)(hs) {
		t.Fatalf("%v: it is not dropped yet, and says %+v", err, hs.Status)
	}
	create(t, &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: a.name}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: "192.0.2.7", DroppedFor: []string{uid}}})
	a.says("that it began", says(uid))
}

// The HostState goes, and comes back with another UID. What the host said to the old one does not count:
// it says "closed" again only once it let go of what the new one does not name.
func TestNodeBeginsAgain(t *testing.T) {
	create(t, vpcState("na", 1000600), placed("na-one", "na", "10.0.1.5", "a.na", "na-1"))
	a := newAgent(t, "a.na", "na")
	if err := a.attach("na-1", "na", 1000600); err != nil {
		t.Fatal(err)
	}
	old := string(a.says("that it is ready", ready).UID)
	th := &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: a.name}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: "192.0.2.7", DroppedFor: []string{old}}}
	create(t, th)
	a.order(old)
	a.says("that it began", says(old))

	c := env.controller(t)
	if err := c.Delete(t.Context(), &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: a.name}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if _, there := a.ovn.state().VPCs["na"]; !there {
		t.Error("without a HostState the agent took the VPC away")
	}
	hs := &dataplanev1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: a.name}}
	create(t, hs)
	again := string(hs.UID)
	a.order(again)
	a.says("that it is ready", ready)
	time.Sleep(time.Second)
	if now := a.says("something", func(dataplanev1alpha1.HostState) bool { return true }); len(now.Status.Closed) > 0 {
		t.Errorf("it is dropped for the old HostState only, and says %+v", now.Status)
	}
	if err := c.Delete(t.Context(), th); err != nil {
		t.Fatal(err)
	}
	th = &dataplanev1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: a.name}, Spec: dataplanev1alpha1.TunnelHostSpec{Address: "192.0.2.7", DroppedFor: []string{again}}}
	create(t, th)
	a.says("that it began again", says(again))
	if s := a.ovn.state(); len(s.VPCs) > 0 {
		t.Errorf("it says so, and has %+v", s.VPCs)
	}
	a.applies(th.ResourceVersion)
}

// While the store is not served, orders to close are carried out, and nothing else changes. After a
// restore everything is read again.
func TestNodeRestore(t *testing.T) {
	create(t, vpcState("nr", 1000400), placed("nr-one", "nr", "10.0.1.5", "a.nr", "nr-1"))
	a := newAgent(t, "a.nr", "nr")
	if err := a.attach("nr-1", "nr", 1000400); err != nil {
		t.Fatal(err)
	}
	a.says("that it is ready", ready)
	history := func(f func(*recordv1alpha1.History)) {
		change(t, &recordv1alpha1.History{ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}}, f)
	}
	t.Cleanup(func() {
		history(func(h *recordv1alpha1.History) { h.Spec.Served = true })
	})
	was := ""
	history(func(h *recordv1alpha1.History) { was, h.Spec.ID, h.Spec.Served = h.Spec.ID, "after "+h.Spec.ID, false })
	a.order("nr-1")
	a.says("that it is closed", says("nr-1"))
	hs := a.says("something", func(dataplanev1alpha1.HostState) bool { return true })
	if v := hs.Status.Applied; v == nil || v.History != was {
		t.Errorf("nothing of the new history was read, and it applied %+v", v)
	}
	if _, there := a.ovn.state().VPCs["nr"]; !there {
		t.Error("the VPC is gone")
	}
	history(func(h *recordv1alpha1.History) { h.Spec.Served = true })
	a.says("that the new history is in effect", func(hs dataplanev1alpha1.HostState) bool {
		return hs.Status.Ready && hs.Status.Applied.History == "after "+was
	})
}

// The same history, but older: somebody restored the store and did not say so.
func TestNodeRefusesOlder(t *testing.T) {
	a := newAgent(t, "a.no")
	hs := a.says("a version", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Applied != nil })
	a.kill()
	file := filepath.Join(a.cfg.StateDir, "node.json")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	rec["applied"] = dataplanev1alpha1.Version{History: hs.Status.Applied.History, ResourceVersion: hs.Status.Applied.ResourceVersion + "0"}
	if b, err = json.Marshal(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	a.ovn.last = nil
	a.start()
	a.says("why", func(hs dataplanev1alpha1.HostState) bool {
		return !hs.Status.Ready && strings.Contains(hs.Status.Message, "restored from a backup")
	})
	if a.ovn.state().Hosts != nil {
		t.Error("it applied it")
	}
}

// Core's own tests of a NetworkPlugin.
func TestNodeConformance(t *testing.T) {
	create(t, vpcState("nc", 1000500))
	a := newAgent(t, "a.nc", "nc")
	a.says("that it is ready", ready)
	port := int32(1)
	again := func(meanwhile func()) {
		a.kill()
		meanwhile()
		a.start()
		poll(t, "it is ready", func() error {
			hs := a.says("something", func(dataplanev1alpha1.HostState) bool { return true })
			if !hs.Status.Ready && !strings.Contains(hs.Status.Message, "is gone") {
				return errors.New(hs.Status.Message)
			}
			return nil
		})
		time.Sleep(500 * time.Millisecond) // the word may be of the agent before
	}
	conformance.NetworkPlugin(t, conformance.NetworkPluginFixture{
		Dial: func(*testing.T) grpc.ClientConnInterface { return a.conn },
		NewContext: func(t *testing.T, _ *corev1alpha1.NetworkSubject) []byte {
			port++
			return contextOf(t, "nc", 1000500, port)
		},
		AcceptedDeviceKinds:   []corev1alpha1.DeviceKind{corev1alpha1.DeviceKind_DEVICE_KIND_TAP},
		UnsupportedDeviceKind: corev1alpha1.DeviceKind_DEVICE_KIND_VHOST_USER,
		Restart:               func(*testing.T) { again(func() {}) },
		Reboot: func(*testing.T) {
			again(func() { a.boot += "+"; a.ovn.taps = map[string]bool{} })
		},
		LoseRecords: func(t *testing.T) func() {
			file := filepath.Join(a.cfg.StateDir, "node.json")
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			again(func() { _ = os.Remove(file) })
			return func() { again(func() { _ = os.WriteFile(file, b, 0o600) }) }
		},
		DeviceLeft: func(_ *testing.T, id string) bool {
			taps, _ := a.ovn.List()
			return slices.Contains(taps, node.TapName(id))
		},
		CallTimeout: 10 * time.Second,
	})
}

// A restart of the agent is no outage: nobody hears that the host is not ready, for that would send a VM that is about to start
// to another cell. Only if the agent does not get on in time it says why.
func TestNodeRestarts(t *testing.T) {
	a := newAgent(t, "a.restarts")
	a.says("that it is ready", ready)
	probe := func() (bool, error) {
		// Not a.conn: it may not know yet that the last agent is gone, and what is sent to that one gets no answer.
		conn, err := grpc.NewClient("unix://"+a.sock, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.WaitForReady(true)))
		if err != nil {
			return false, err
		}
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		p, err := identityv1alpha1.NewIdentityClient(conn).Probe(ctx, &identityv1alpha1.ProbeRequest{})
		return p.GetReady(), err
	}

	patience := a.cfg.Patience
	a.cfg.Patience = 30 * time.Second // as it is by default, so that a slow computer gets on in time too
	for range 3 {
		hangs := make(chan struct{})
		a.kill()
		a.ovn.set(nil, hangs)
		a.start()
		go func() {
			defer close(hangs)
			for range 50 {
				time.Sleep(20 * time.Millisecond)
				hs := dataplanev1alpha1.HostState{}
				if err := env.controller(t).Get(t.Context(), client.ObjectKey{Name: a.name}, &hs); err != nil || !hs.Status.Ready || hs.Status.Applied == nil {
					t.Errorf("%v: while it starts it says %+v", err, hs.Status)
					return
				}
			}
		}()
		if is, err := probe(); err != nil || !is {
			t.Errorf("the first probe after a restart: ready %v, %v", is, err)
		}
	}

	a.kill()
	a.cfg.Patience = patience
	a.ovn.set(errors.New("OVN is broken"), nil)
	a.start()
	hs := a.says("that it is not ready", func(hs dataplanev1alpha1.HostState) bool { return !hs.Status.Ready })
	if !strings.Contains(hs.Status.Message, "OVN is broken") {
		t.Errorf("it says %q", hs.Status.Message)
	}
	if is, err := probe(); err != nil || is {
		t.Errorf("a probe while OVN is broken: ready %v, %v", is, err)
	}
	a.ovn.set(nil, nil)
	a.says("that it is ready again", ready)
}

// reads counts how often an agent reads all of a kind, and holds up the answer.
type reads struct {
	client.WithWatch
	kind string
	mu   sync.Mutex
	n    int
	held chan struct{}
}

func (r *reads) answer(ctx context.Context, list client.ObjectList, watches bool, opts []client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	if fmt.Sprintf("%T", list) != r.kind || watches && (o.Raw == nil || o.Raw.SendInitialEvents == nil || !*o.Raw.SendInitialEvents) {
		return nil
	}
	r.mu.Lock()
	r.n++
	held := r.held
	r.mu.Unlock()
	if held != nil {
		select {
		case <-held:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (r *reads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := r.WithWatch.List(ctx, list, opts...); err != nil {
		return err
	}
	return r.answer(ctx, list, false, opts)
}

func (r *reads) Watch(ctx context.Context, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	w, err := r.WithWatch.Watch(ctx, list, opts...)
	if err != nil {
		return nil, err
	}
	if err := r.answer(ctx, list, true, opts); err != nil {
		w.Stop()
		return nil, err
	}
	return w, nil
}

func (r *reads) hold(held chan struct{}) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = held
	return r.n
}

// A host that was away has to catch up before it gets a VM. It does not wait until its watches say how far they are, which is once
// a minute. But it says so only once it has read all of it.
func TestNodeCatchesUp(t *testing.T) {
	create(t, vpcState("nu", 1000920), placed("nu-one", "nu", "10.0.1.5", "a.nu", "nu-1"))
	a := newAgent(t, "a.nu", "nu")
	a.kill()
	r := &reads{WithWatch: a.cfg.API, kind: fmt.Sprintf("%T", &dataplanev1alpha1.EndpointList{})}
	a.cfg.API = r
	a.start()
	if err := a.attach("nu-1", "nu", 1000920); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // a watch says once more how far it is just after it began

	held := make(chan struct{})
	before := r.hold(held)
	history := a.says("a version", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Applied != nil }).Status.Applied.History
	elsewhere := vpcState("nu-elsewhere", 1000921) // no watch of this host brings it
	create(t, elsewhere)
	reached := func(hs dataplanev1alpha1.HostState) bool {
		n, err := resourceversion.CompareResourceVersion(hs.Status.Applied.ResourceVersion, elsewhere.ResourceVersion)
		return err == nil && n >= 0
	}
	a.tell(func(hs *dataplanev1alpha1.HostState) {
		hs.Spec.CatchUp = &dataplanev1alpha1.Version{History: history, ResourceVersion: elsewhere.ResourceVersion}
	})
	for range 30 {
		time.Sleep(100 * time.Millisecond)
		hs := a.says("something", func(hs dataplanev1alpha1.HostState) bool { return hs.Status.Applied != nil })
		if reached(hs) || !hs.Status.Ready {
			t.Fatalf("it did not read the Endpoints yet, and says %+v", hs.Status)
		}
	}
	if _, there := a.ovn.state().VPCs["nu"].Endpoints["nu-one"]; !there {
		t.Error("it forgot what it had")
	}

	// More of it, as when many addresses are freed at once.
	for i := range 5 {
		elsewhere = vpcState(types.UID(fmt.Sprintf("nu-elsewhere-%d", i)), 1000923+2*int32(i))
		create(t, elsewhere)
		a.tell(func(hs *dataplanev1alpha1.HostState) { hs.Spec.CatchUp.ResourceVersion = elsewhere.ResourceVersion })
	}
	time.Sleep(time.Second)

	r.hold(nil)
	close(held)
	asked := time.Now()
	a.says("that it caught up", reached)
	if d := time.Since(asked); d > 10*time.Second {
		t.Errorf("it took %v", d)
	}
	create(t, placed("nu-two", "nu", "10.0.1.6", "b.nu", "nu-2"))
	poll(t, "the host has the new Endpoint", func() error {
		if _, there := a.ovn.state().VPCs["nu"].Endpoints["nu-two"]; !there {
			return errors.New("it does not")
		}
		return nil
	})
	time.Sleep(2 * time.Second)
	if n := r.hold(nil) - before; n != 2 {
		t.Errorf("it read all Endpoints of the VPC %d times: once for the first, and once for all that came meanwhile", n)
	}
}
