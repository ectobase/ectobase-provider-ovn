// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package ovn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/core/v1alpha1"
	networkpluginv1alpha1 "github.com/ectobase/ectobase/eri/gen/ectobase/eri/networkplugin/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/internal/pkitest"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovncontext"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

// central is where the API server runs in the lab.
const central = "10.9.0.254"

const theVPC, vpcNumber = types.UID("v"), int32(1_000_100)

// provider is the API server with its etcd, and with the test as its controller.
type provider struct {
	t      *testing.T
	dir    string
	client client.Client
	agents map[string]*agent  // of each host of the lab
	of     map[string]network // by attachment
	// programs are etcd and the API server, with their flags: restart begins both again.
	programs [2]*exec.Cmd
	flags    [2][]string
	edges    *pkitest.CA // of the certificates of forwarders
	server   []string    // the flags for every client of the API server
}

// daemon starts a program that ends with the test.
func daemon(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	log := &bytes.Buffer{}
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr = log, log
	c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	started := make(chan error)
	go func() { // the thread that starts it has to live as long as it does
		runtime.LockOSThread()
		started <- c.Start()
		select {}
	}()
	must(t, <-started)
	t.Cleanup(func() {
		_ = c.Process.Kill()
		_ = c.Wait()
		if t.Failed() {
			t.Logf("%s:\n%s", name, log.Bytes()[max(0, log.Len()-4000):])
		}
	})
	return c
}

func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	within(t, time.Minute, what, f)
}

func within(t *testing.T, limit time.Duration, what string, f func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}

// network is the VPC of an attachment, with its subnet.
type network struct {
	vpc, subnet types.UID
	number      int32
	four        string // what its IPv4 addresses begin with
}

// theNetwork is that of all attachments that provider.of does not name.
var theNetwork, otherNetwork = network{theVPC, "s", vpcNumber, "10.0.1."}, network{"w", "s-w", vpcNumber + 10, "10.0.1."}

func newProvider(t *testing.T, flags ...string) *provider {
	names := hosts(t)
	if len(names) < 2 {
		t.Skip("needs two hosts")
	}
	p := &provider{t: t, dir: t.TempDir(), agents: map[string]*agent{}, of: map[string]network{}}
	write := p.write
	p.edges = pkitest.New(t, "edges")
	own, cell := pkitest.New(t, "own"), pkitest.New(t, "cell")
	serving := own.Issue(t, "ectobase-ovn-apiserver")
	const etcd = "http://127.0.0.1:2379"
	p.flags[0] = []string{"--data-dir=" + filepath.Join(p.dir, "etcd"), "--log-level=error", "--watch-progress-notify-interval=5s", "--listen-client-urls=" + etcd, "--advertise-client-urls=" + etcd}
	p.flags[1] = []string{"--etcd-servers=" + etcd, "--bind-address=" + central, "--secure-port=6443", "--cert-dir=" + p.dir,
		"--tls-cert-file=" + write("serving.pem", serving.Cert), "--tls-private-key-file=" + write("serving.key", serving.Key),
		"--controller-ca-file=" + write("own.pem", own.PEM), "--forwarder-ca-file=" + write("edges.pem", p.edges.PEM),
		"--central-kubeconfig=" + write("central", []byte(`{apiVersion: v1, kind: Config, clusters: [{name: c, cluster: {server: "https://127.0.0.1:1"}}], contexts: [{name: c, context: {cluster: c}}], current-context: c}`))}
	p.start()

	p.server = []string{"--server=https://" + central + ":6443", "--server-ca-file=" + filepath.Join(p.dir, "own.pem")}

	scheme := kruntime.NewScheme()
	must(t, errors.Join(v1alpha1.AddToScheme(scheme), ovnv1alpha1.AddToScheme(scheme), recordv1alpha1.AddToScheme(scheme)))
	me := own.Issue(t, "ectobase-ovn-controller")
	eventually(t, "the API server", func() (err error) {
		// A new client each time: one remembers which kinds there are.
		p.client, err = client.New(&rest.Config{Host: "https://" + central + ":6443", QPS: -1,
			TLSClientConfig: rest.TLSClientConfig{CAData: own.PEM, CertData: me.Cert, KeyData: me.Key}}, client.Options{Scheme: scheme})
		if err != nil {
			return err
		}
		return client.IgnoreAlreadyExists(p.client.Create(t.Context(), &recordv1alpha1.History{
			ObjectMeta: metav1.ObjectMeta{Name: recordv1alpha1.HistoryName}, Spec: recordv1alpha1.HistorySpec{ID: "one", Served: true}}))
	})
	p.create(&recordv1alpha1.ClientCA{ObjectMeta: metav1.ObjectMeta{Name: "cell.a"}, Spec: recordv1alpha1.ClientCASpec{Cell: "a", CABundle: cell.PEM}},
		theNetwork.state(), otherNetwork.state())
	for _, h := range names {
		pair := cell.Issue(t, "system:hypervisor:"+h, "ectobase:hypervisors")
		at := strings.Trim(strings.TrimSpace(on(t, h, "ovs-vsctl", "get", "open_vswitch", ".", "external_ids:ovn-encap-ip")), `"`)
		name := "a." + h
		p.create(&v1alpha1.TunnelHost{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.TunnelHostSpec{Address: at}},
			&v1alpha1.HostPorts{ObjectMeta: metav1.ObjectMeta{Name: name}},
			&v1alpha1.HostState{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.HostStateSpec{VPCs: []types.UID{theVPC, otherNetwork.vpc}}})
		p.rename(h, name)
		t.Cleanup(func() {
			p.rename(h, h)
			if left := left(h); left != "" { // said here, and not by the next test that looks
				t.Errorf("left on %s:\n%s", h, left)
			}
		})
		run, state := "/run/lab/hosts/"+h, filepath.Join(p.dir, h)
		a := &agent{p: p, host: h, name: name, sock: filepath.Join(state, "s"), flags: []string{
			"--host=" + name, "--tunnel-address=" + at, p.server[0], p.server[1],
			"--cert-file=" + write(h+".pem", pair.Cert), "--key-file=" + write(h+".key", pair.Key),
			"--northbound=unix:" + run + "/nb.sock", "--southbound=unix:" + run + "/sb.sock", "--openvswitch=unix:" + run + "/db.sock", "--openvswitch-run-dir=" + run,
			"--endpoint=unix://" + filepath.Join(state, "s"), "--state-dir=" + state, "--renew-interval=500ms", "--ovn-timeout=3s", "--filled-file=" + filepath.Join(state, "filled"),
		}}
		a.flags = append(a.flags, flags...)
		p.agents[h] = a
		conn, err := grpc.NewClient("unix://"+a.sock, grpc.WithTransportCredentials(insecure.NewCredentials()),
			// An agent that is killed again and again is not there for long.
			grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.Config{BaseDelay: 50 * time.Millisecond, Multiplier: 1, MaxDelay: 100 * time.Millisecond}, MinConnectTimeout: time.Second}))
		must(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		a.plugin = networkpluginv1alpha1.NewNetworkPluginClient(conn)
		t.Cleanup(a.clean)
		a.start()
	}
	for _, a := range p.agents {
		a.says("that it is ready", ready)
	}
	return p
}

// v4 is an address of it.
func (n network) v4(number int32) string { return n.four + fmt.Sprint(number) }

func (n network) state() *v1alpha1.VPCState {
	return &v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: string(n.vpc)}, Spec: v1alpha1.VPCStateSpec{Number: n.number, MTU: 1400, NAT: v1alpha1.NATShared,
		Subnets: []v1alpha1.SubnetState{{UID: n.subnet, Number: n.number + 1, IPv4: n.v4(0) + "/24", IPv6: "fd00:0:0:1::/64"}}}}
}

func (p *provider) write(name string, b []byte) string {
	f := filepath.Join(p.dir, name)
	must(p.t, os.WriteFile(f, b, 0o600))
	return f
}

// start starts etcd and the API server.
func (p *provider) start() {
	p.t.Helper()
	for i, name := range []string{"etcd", "ectobase-ovn-apiserver"} {
		p.programs[i] = daemon(p.t, name, p.flags[i]...)
	}
}

// stop kills both.
func (p *provider) stop() {
	for _, c := range p.programs {
		_ = c.Process.Kill()
		_ = c.Wait()
	}
}

func (p *provider) networkOf(attachment string) network {
	if n, there := p.of[attachment]; there {
		return n
	}
	return theNetwork
}

// rename gives the OVN of a host of the lab another name.
func (p *provider) rename(host, name string) {
	run(p.t, "lab", "stop", host, "ovn-controller")
	on(p.t, host, "ovs-vsctl", "set", "open_vswitch", ".", "external_ids:system-id="+name)
	// OVN waits for whoever is in here, also for one of the old name.
	on(p.t, host, "ovn-sbctl", "--all", "destroy", "Chassis_Private", "--", "--all", "destroy", "Chassis")
	run(p.t, "lab", "start", host, "ovn-controller")
}

func (p *provider) create(all ...client.Object) {
	p.t.Helper()
	for _, o := range all {
		must(p.t, p.client.Create(p.t.Context(), o))
	}
}

// agent is an ectobase-ovn-node on a host.
type agent struct {
	p                *provider
	host, name, sock string
	flags            []string
	cmd              *exec.Cmd
	plugin           networkpluginv1alpha1.NetworkPluginClient
}

func (a *agent) start() {
	a.p.t.Helper()
	program, err := exec.LookPath("ectobase-ovn-node")
	must(a.p.t, err)
	a.cmd = daemon(a.p.t, "ip", slices.Concat([]string{"netns", "exec", a.host, program}, a.flags)...)
}

// kill ends it at once, wherever it is.
func (a *agent) kill() {
	if a.cmd == nil {
		return // it did not start yet
	}
	_ = a.cmd.Process.Kill()
	_ = a.cmd.Wait()
}

// clean takes away what the agent leaves on the host, as it is meant to.
func (a *agent) clean() {
	a.kill()
	for _, tap := range a.taps() {
		output("lab", "on", a.host, "ovs-vsctl", "--if-exists", "del-port", "br-int", tap)
		output("ip", "-n", a.host, "link", "del", tap)
	}
	output("ip", "netns", "exec", a.host, "nft", "delete", "table", "inet", "ectobase-nat")
	output("ip", "netns", "exec", a.host, "nft", "delete", "table", "netdev", "ectobase-nat")
	output("ip", "netns", "exec", a.host, "nft", "delete", "table", "inet", "ectobase-tunnels")
	output("ip", "netns", "exec", a.host, "nft", "delete", "table", "inet", "ectobase-forwarder")
	output("lab", "on", a.host, "ovs-vsctl", "--if-exists", "del-br", ovnlocal.NATBridge, "--", "--if-exists", "del-br", ovnlocal.ForwarderBridge)
	for _, port := range a.ports() {
		if strings.HasPrefix(port, nat.PortPrefix) || port == "public-to-nat" || port == "ovn-to-edge" {
			output("lab", "on", a.host, "ovs-vsctl", "--if-exists", "del-port", "br-int", port)
		}
	}
	for _, family := range []string{"-4", "-6"} {
		for _, pref := range []string{"94"} {
			for exec.Command("ip", "-n", a.host, family, "rule", "del", "pref", pref).Run() == nil {
			}
		}
	}
	for _, table := range []string{"Logical_Switch", "Logical_Router", "DHCP_Options", "Port_Group"} {
		output("lab", "on", a.host, "ovn-nbctl", "--all", "destroy", table)
	}
}

func (a *agent) taps() []string {
	var taps []string
	for word := range strings.FieldsSeq(output("ip", "-n", a.host, "-brief", "link", "show")) {
		if strings.HasPrefix(word, node.TapPrefix) {
			taps = append(taps, word)
		}
	}
	return taps
}

func (a *agent) ports() []string {
	return strings.Fields(on(a.p.t, a.host, "ovs-vsctl", "list-ports", "br-int"))
}

func (a *agent) state() (v1alpha1.HostState, error) {
	hs := v1alpha1.HostState{}
	err := a.p.client.Get(context.Background(), client.ObjectKey{Name: a.name}, &hs)
	return hs, err
}

func ready(hs v1alpha1.HostState) bool { return hs.Status.Ready }

func closed(id string) func(v1alpha1.HostState) bool {
	return func(hs v1alpha1.HostState) bool { return slices.Contains(hs.Status.Closed, id) }
}

// says waits until the host says something in its HostState.
func (a *agent) says(what string, f func(v1alpha1.HostState) bool) {
	a.p.t.Helper()
	eventually(a.p.t, a.name+" says "+what, func() error {
		hs, err := a.state()
		if err == nil && !f(hs) {
			b, _ := json.Marshal(hs.Status)
			err = fmt.Errorf("it says %s", b)
		}
		return err
	})
}

func (a *agent) order(ids ...string) {
	a.p.t.Helper()
	eventually(a.p.t, "an order to close", func() error {
		hs, err := a.state()
		if err != nil {
			return err
		}
		hs.Spec.Close = ids
		return a.p.client.Update(context.Background(), &hs)
	})
}

// attach is what core does, again and again until it is there.
func (a *agent) attach(id string, number int32) (got *networkpluginv1alpha1.AttachResponse) {
	a.p.t.Helper()
	eventually(a.p.t, "attach "+id, func() (err error) {
		got, err = a.tryAttach(id, number)
		return err
	})
	return got
}

func (a *agent) tryAttach(id string, number int32) (*networkpluginv1alpha1.AttachResponse, error) {
	a.p.t.Helper()
	return a.tryAttachAs(id, id, number, corev1alpha1.GrantMode_GRANT_MODE_ACTIVE)
}

// tryAttachAs attaches an interface, for a live move or not.
func (a *agent) tryAttachAs(id, of string, number int32, mode corev1alpha1.GrantMode) (*networkpluginv1alpha1.AttachResponse, error) {
	a.p.t.Helper()
	n := a.p.networkOf(id)
	b, err := ovncontext.Context{
		Namespace: "n", VPC: ovncontext.Numbered{UID: n.vpc, Number: n.number, Name: "v"},
		Subnet:    ovncontext.Subnet{Numbered: ovncontext.Numbered{UID: n.subnet, Number: n.number + 1, Name: "s"}, IPv4: n.v4(0) + "/24", IPv6: "fd00:0:0:1::/64"},
		Interface: ovncontext.Numbered{UID: types.UID(of), Number: number, Name: of},
		Addresses: []ovncontext.Address{{Name: "v4", Address: n.v4(number)}, {Name: "v6", Address: fmt.Sprintf("fd00:0:0:1::%x", number)}},
	}.Encode()
	must(a.p.t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return a.plugin.Attach(ctx, &networkpluginv1alpha1.AttachRequest{AttachmentId: id, Subject: subjectOf(id), Epoch: 1,
		Mode: mode, Context: b, AcceptedDeviceKinds: []corev1alpha1.DeviceKind{corev1alpha1.DeviceKind_DEVICE_KIND_TAP}})
}

func subjectOf(id string) *corev1alpha1.NetworkSubject {
	return &corev1alpha1.NetworkSubject{MachineId: "m-" + id, Interface: "eth0"}
}

func (a *agent) detach(id string) {
	a.p.t.Helper()
	eventually(a.p.t, "detach "+id, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := a.plugin.Detach(ctx, &networkpluginv1alpha1.DetachRequest{AttachmentId: id, Subject: subjectOf(id), Epoch: 1})
		return err
	})
}

func (p *provider) endpoint(name string, number int32, a *agent, id string) *v1alpha1.Endpoint {
	return &v1alpha1.Endpoint{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.EndpointSpec{VPC: p.networkOf(id).vpc, Subnet: p.networkOf(id).subnet, Number: number, Holder: "m-" + id + ".eth0",
		Addresses: []string{p.networkOf(id).v4(number), fmt.Sprintf("fd00:0:0:1::%x", number)}, Place: &v1alpha1.Place{Host: a.name, Attachment: id}}}
}

// openTap opens a tap in a network namespace as Cloud Hypervisor does, and sets it up. It makes one that
// is not there.
func openTap(t *testing.T, ns, name string) *os.File {
	t.Helper()
	var f *os.File
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // and never unlocked
		done <- func() error {
			h, err := netns.GetFromName(ns)
			if err != nil {
				return err
			}
			defer func() { _ = h.Close() }()
			if err := netns.Set(h); err != nil {
				return err
			}
			fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
			if err != nil {
				return err
			}
			r, err := unix.NewIfreq(name)
			if err == nil {
				r.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
				err = unix.IoctlIfreq(fd, unix.TUNSETIFF, r)
			}
			if err != nil {
				_ = unix.Close(fd)
				return err
			}
			// Not before: a file without a tap never wakes who waits for it.
			f = os.NewFile(uintptr(fd), name)
			return nil
		}()
	}()
	must(t, <-done)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// run starts a guest on the tap of an attachment.
func (a *agent) run(name string, number int32, dev *networkpluginv1alpha1.AttachResponse) *vm {
	t := a.p.t
	t.Helper()
	tap := dev.GetDevice().GetTap().GetName()
	g := &vm{w: &world{t: t}, name: name, ns: "vm-" + name, host: a.host, tap: tap,
		v4: netip.MustParseAddr(a.p.networkOf(name).v4(number)), v6: netip.MustParseAddr(fmt.Sprintf("fd00:0:0:1::%x", number))}
	output("ip", "netns", "del", g.ns)
	run(t, "ip", "netns", "add", g.ns)
	t.Cleanup(func() { output("ip", "netns", "del", g.ns) })
	// Go looks once whether there is IPv6, at the address of lo.
	run(t, "ip", "-n", g.ns, "link", "set", "lo", "up")
	outside, inside := openTap(t, a.host, tap), openTap(t, g.ns, "eth0")
	run(t, "ip", "-n", a.host, "link", "set", tap, "up")
	run(t, "ip", "netns", "exec", g.ns, "sysctl", "-qw", "net.ipv6.conf.eth0.accept_dad=0", "net.ipv6.conf.eth0.accept_ra=0")
	run(t, "ip", "-n", g.ns, "link", "set", "eth0", "address", dev.GetMac(), "mtu", fmt.Sprint(dev.GetMtu()), "up")
	run(t, "ip", "-n", g.ns, "addr", "add", g.v4.String()+"/24", "dev", "eth0")
	run(t, "ip", "-n", g.ns, "addr", "add", g.v6.String()+"/64", "dev", "eth0")
	run(t, "ip", "-n", g.ns, "route", "add", "default", "via", a.p.networkOf(name).v4(1))
	run(t, "ip", "-n", g.ns, "route", "add", "default", "via", "fd00:0:0:1::1")
	g.inner = inside
	g.outer.Store(outside)
	go pass(inside, g.outer.Load)
	go pass(outside, func() *os.File { return inside })
	g.answer()
	return g
}

// pass hands on all packets of a tap.
func pass(from *os.File, to func() *os.File) {
	b := make([]byte, 70000)
	for {
		n, err := from.Read(b)
		if errors.Is(err, os.ErrClosed) || errors.Is(err, unix.EBADFD) {
			return
		}
		if err != nil { // it is down
			time.Sleep(5 * time.Millisecond)
			continue
		}
		_, _ = to().Write(b[:n])
	}
}

// The agent as it will be: real taps, a real OVN, and the real API server.
func TestNode(t *testing.T) {
	p := newProvider(t)
	one, two := p.agents["h1"], p.agents["h2"]
	x, y := one.run("x", 5, one.attach("x-1", 5)), two.run("y", 6, two.attach("y-1", 6))
	x.reaches(y, "nobody")
	if slices.Contains(one.ports(), x.tap) {
		t.Error("the port of x is open, and nobody placed it")
	}
	place := time.Now()
	p.create(p.endpoint("x", 5, one, "x-1"), p.endpoint("y", 6, two, "y-1"))
	from, to := x.sendTo(y), y.sendTo(x)
	from.starts(t)
	to.starts(t)
	t.Logf("they reach each other %v after they were placed", from.first().Sub(place))
	x.reaches(y, y.ns)
	y.reaches(x, x.ns)

	// The agent sees to the table of connections, now and if somebody changes it.
	const seconds = "net.netfilter.nf_conntrack_tcp_timeout_time_wait"
	for range 2 {
		eventually(t, "closed connections go after 30 seconds", func() error {
			if got := strings.TrimSpace(on(t, "h1", "sysctl", "-n", seconds)); got != "30" {
				return errors.New(got)
			}
			return nil
		})
		one.says("that nothing is wrong", func(hs v1alpha1.HostState) bool { return ready(hs) && hs.Status.Message == "" })
		on(t, "h1", "sysctl", "-qw", seconds+"=120")
	}

	began := time.Now()
	one.kill()
	time.Sleep(time.Second)
	one.start()
	one.says("that it is ready", func(hs v1alpha1.HostState) bool {
		return ready(hs) && hs.Status.RenewTime.After(began.Add(time.Second))
	})
	time.Sleep(time.Second)
	if a, b := from.gap(began), to.gap(began); max(a, b) > 200*time.Millisecond {
		t.Errorf("without the agent, and when it came back: silent for %v and %v", a, b)
	}

	// OVN hangs, and with it the Apply for another interface.
	for _, program := range []string{"ovn-controller", "ovn-northd", "ovsdb-nb", "ovsdb-sb"} {
		freeze(t, "h1", program)
	}
	p.create(p.endpoint("z", 7, two, "z-1"))
	time.Sleep(500 * time.Millisecond)
	ordered := time.Now()
	one.order("x-1")
	one.says("that x is closed", closed("x-1"))
	said := time.Now()
	t.Logf("OVN hangs: x is closed %v after the order", said.Sub(ordered))
	if said.Sub(ordered) > time.Second {
		t.Error("that is too long")
	}
	time.Sleep(500 * time.Millisecond)
	if a, b := from.after(said), to.after(said); a+b > 0 {
		t.Errorf("after it said so, %d packets came from x, and %d came to it", a, b)
	}
	one.says("that it is not ready", func(hs v1alpha1.HostState) bool { return !hs.Status.Ready && hs.Status.Message != "" })
	for _, program := range []string{"ovsdb-nb", "ovsdb-sb", "ovn-northd", "ovn-controller"} {
		thaw("h1", program)
	}
	one.says("that it is ready", ready)

	// The order is gone, the Endpoint still names it, the guest sets its tap up again, and the agent starts anew.
	one.order()
	run(t, "ip", "-n", "h1", "link", "set", x.tap, "up")
	one.kill()
	again := time.Now()
	one.start()
	one.says("that it is ready", func(hs v1alpha1.HostState) bool { return ready(hs) && hs.Status.RenewTime.After(again) })
	time.Sleep(time.Second)
	if n := from.after(said) + to.after(said); n > 0 || slices.Contains(one.ports(), x.tap) {
		t.Errorf("x is open again: %d packets", n)
	}

	// Open vSwitch hangs: y is silent, and the host does not say that it is closed.
	freeze(t, "h2", "ovs-vswitchd")
	two.order("y-1")
	time.Sleep(2 * time.Second)
	if hs, err := two.state(); err != nil || closed("y-1")(hs) {
		t.Errorf("%v: Open vSwitch has the port, and the host says %+v", err, hs.Status)
	}
	if up := output("ip", "-n", "h2", "-brief", "link", "show", y.tap); !strings.Contains(up, "DOWN") {
		t.Errorf("the tap of y: %s", up)
	}
	thaw("h2", "ovs-vswitchd")
	two.says("that y is closed", closed("y-1"))

	one.detach("x-1")
	two.detach("y-1")
	if left := slices.Concat(one.taps(), two.taps()); len(left) > 0 {
		t.Errorf("taps are left: %v", left)
	}
}

// The provider gave two VPCs the same subnet. The host says so, and goes on with all else, also when it
// starts like that. Only the VPC that came second has the damage.
func TestNodeBrokenVPC(t *testing.T) {
	p := newProvider(t)
	one, two := p.agents["h1"], p.agents["h2"]
	x := one.run("x", 5, one.attach("x-1", 5))
	p.create(p.endpoint("x", 5, one, "x-1"))
	p.create(&v1alpha1.VPCState{ObjectMeta: metav1.ObjectMeta{Name: "broken"}, Spec: v1alpha1.VPCStateSpec{Number: vpcNumber + 20, MTU: 1400,
		Subnets: []v1alpha1.SubnetState{{UID: "s", Number: vpcNumber + 21, IPv4: "10.0.1.0/24"}}}})
	eventually(t, "the hosts may read the other VPC", func() error {
		for _, a := range p.agents {
			hs, err := a.state()
			if err != nil {
				return err
			}
			hs.Spec.VPCs = []types.UID{theVPC, "broken"}
			if err := p.client.Update(t.Context(), &hs); err != nil {
				return err
			}
		}
		return nil
	})
	named := func(hs v1alpha1.HostState) bool {
		return ready(hs) && strings.Contains(hs.Status.Message, "VPC broken ")
	}
	one.says("which VPC is broken, and that it is ready", named)
	for i := range 2 {
		id, number := fmt.Sprintf("y-%d", i), int32(6+i)
		y := two.run(fmt.Sprintf("y%d", i), number, two.attach(id, number))
		e := p.endpoint(id, number, two, id)
		p.create(e)
		eventually(t, "x reaches "+id, func() error {
			if got := x.ask(y.v6); got != y.ns {
				return errors.New(got)
			}
			return nil
		})
		if i == 0 { // it takes up to a minute, as nothing happens on the other watches
			one.says("that this is in effect", func(hs v1alpha1.HostState) bool {
				return named(hs) && dataplane.Version{History: "one", ResourceVersion: e.ResourceVersion}.ReachedBy((*dataplane.Version)(hs.Status.Applied))
			})
		}
		one.kill()
		began := time.Now()
		one.start()
		one.says("the same after a restart", func(hs v1alpha1.HostState) bool { return named(hs) && hs.Status.RenewTime.After(began) })
	}
	one.order("x-1")
	one.says("that x is closed", closed("x-1"))
}

// Open vSwitch refuses the flows of OVN. The host says so and takes no new VM, and those that it has go on.
func TestNodeFlowsRefused(t *testing.T) {
	p := newProvider(t)
	one, two := p.agents["h1"], p.agents["h2"]
	x, y := one.run("x", 5, one.attach("x-1", 5)), two.run("y", 6, two.attach("y-1", 6))
	p.create(p.endpoint("x", 5, one, "x-1"), p.endpoint("y", 6, two, "y-1"))
	reached := func(from, to *vm) {
		t.Helper()
		eventually(t, from.name+" reaches "+to.name, func() error {
			if got := from.ask(to.v4); got != to.ns {
				return errors.New(got)
			}
			return nil
		})
	}
	reached(x, y)
	accept := refuseFlows(t, "h1")
	p.create(p.endpoint("z", 7, one, "z-1")) // something new for the host
	one.says("that it is not ready, and why", func(hs v1alpha1.HostState) bool {
		return !ready(hs) && strings.Contains(hs.Status.Message, "flows of OVN are not in Open vSwitch")
	})
	if _, err := one.tryAttach("z-1", 7); err == nil {
		t.Error("a new VM is attached to a host without its flows")
	}
	if got := x.ask(y.v4); got != y.ns {
		t.Errorf("the VM that was there asks y: %s answers", got)
	}
	accept()
	one.says("that it is ready", ready)
	reached(one.run("z", 7, one.attach("z-1", 7)), y)
}

// The agent is killed again and again, wherever it is, and core and the provider go on with their work.
func TestNodeKilled(t *testing.T) {
	p := newProvider(t)
	one, two := p.agents["h1"], p.agents["h2"]
	y := two.run("y", 6, two.attach("y-1", 6))
	p.create(p.endpoint("y", 6, two, "y-1"))
	stop, stopped := make(chan struct{}), make(chan int)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				stopped <- n
				return
			// An Attach needs one life in which the state gets into effect, about a second.
			case <-time.After(time.Duration(10+rand.IntN(2500)) * time.Millisecond):
				_ = one.cmd.Process.Kill()
				_ = one.cmd.Wait()
				one.start()
			}
		}
	}()
	var gone []string
	closedForGood := func() {
		t.Helper()
		ports := one.ports()
		for _, id := range gone {
			if slices.Contains(ports, node.TapName(id)) {
				t.Errorf("the host said that %s is closed, and its port is there", id)
			}
		}
	}
	for i := range 15 {
		id := fmt.Sprintf("x-%d", i)
		number := int32(20 + i)
		x := one.run(fmt.Sprintf("x%d", i), number, one.attach(id, number))
		e := p.endpoint(id, number, one, id)
		p.create(e)
		eventually(t, id+" reaches y", func() error {
			if got := x.ask(y.v6); got != y.ns {
				return errors.New(got)
			}
			return nil
		})
		one.order(id)
		one.says("that "+id+" is closed", closed(id))
		gone = append(gone, id)
		for range 5 {
			closedForGood()
			time.Sleep(50 * time.Millisecond)
		}
		if got := x.ask(y.v4); got != "nobody" {
			t.Errorf("%s is closed, and %s answers", id, got)
		}
		one.order()
		one.detach(id)
		closedForGood()
		must(t, p.client.Delete(t.Context(), e))
	}
	close(stop)
	t.Logf("killed %d times", <-stopped)
	one.says("that it is ready", ready)
	eventually(t, "no tap is left", func() error {
		if left := one.taps(); len(left) > 0 {
			return fmt.Errorf("%v", left)
		}
		return nil
	})
	closedForGood()
}
