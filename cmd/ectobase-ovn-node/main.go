// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// ectobase-ovn-node is the agent of a host: core's NetworkPlugin there, and what brings the host's OVN to
// what the provider says. With --forwarder it is that of a forwarder, which passes packets on between the hosts and the outside.
// One machine can be both. Whatever it made goes on without it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ectobase/ectobase/eri/socket"

	"github.com/ectobase/ectobase-provider-ovn/api/dataplane"
	"github.com/ectobase/ectobase-provider-ovn/api/dataplane/v1alpha1"
	ovnv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/ovn/v1alpha1"
	recordv1alpha1 "github.com/ectobase/ectobase-provider-ovn/api/record/v1alpha1"
	"github.com/ectobase/ectobase-provider-ovn/pkg/forward"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat"
	"github.com/ectobase/ectobase-provider-ovn/pkg/nat/ovs"
	"github.com/ectobase/ectobase-provider-ovn/pkg/node"
	"github.com/ectobase/ectobase-provider-ovn/pkg/ovnlocal"
)

type options struct {
	endpoint      string
	host, address string
	cert, key     string
	forwarder     forwarderOptions
	api           rest.Config
	ovn           ovnlocal.Config
	state, filled string
	sysctl        string
	renew         time.Duration
	patience      time.Duration
	limits        node.Limits
	probes        node.Probes
	nat           nat.Config
	natLimits     ovs.Limits
	level         slog.Level
	metrics       string
}

type forwarderOptions struct {
	name, cert, key, vrf string
	limits               forward.Limits
}

func parse(args []string) (*options, error) {
	o := &options{}
	fs := flag.NewFlagSet("ectobase-ovn-node", flag.ContinueOnError)
	fs.StringVar(&o.host, "host", "", "The name of this host, <cell>.<host>. Open vSwitch has to have it as external_ids:system-id, and the certificate has to be that of the host. Empty: this machine is only a forwarder.")
	fs.StringVar(&o.address, "tunnel-address", "", "The address that this host has the tunnels at: external_ids:ovn-encap-ip in Open vSwitch. Required for a host.")
	fs.StringVar(&o.api.Host, "server", "", "The URL of ectobase-ovn-apiserver. Required.")
	fs.StringVar(&o.api.CAFile, "server-ca-file", "", "The CA of its certificate. Required.")
	fs.StringVar(&o.cert, "cert-file", "", "The host's certificate, from the CA of its cell. It is read again when it changes. Required for a host.")
	fs.StringVar(&o.key, "key-file", "", "Its key. Required for a host.")
	fs.StringVar(&o.forwarder.name, "forwarder", "", "The name of the Forwarder that this machine is. If it is no host, Open vSwitch has to have that name as external_ids:system-id. Default: it is none.")
	fs.StringVar(&o.forwarder.cert, "forwarder-cert-file", "", "The certificate of the forwarder, forwarder:<name>, from the CA for forwarders. It is read again when it changes. Required for a forwarder.")
	fs.StringVar(&o.forwarder.key, "forwarder-key-file", "", "Its key. Required for a forwarder.")
	fs.StringVar(&o.forwarder.vrf, "forwarder-vrf", "", "The VRF that has the way to the outside, and gets the routes of the public addresses while the forwarder is ready. The device edge0 becomes a part of it. Default: none, all is in the main table.")
	o.forwarder.limits = forward.DefaultLimits
	fs.IntVar(&o.forwarder.limits.PingsEach, "forwarder-pings-per-address", o.forwarder.limits.PingsEach, "How many pings a second a forwarder passes on for each public address that several VMs share, for both directions together. The agent looks at each of these itself, and so at the errors of --forwarder-icmp-errors. What is above is dropped. At least 1.")
	fs.IntVar(&o.forwarder.limits.Pings, "forwarder-pings", o.forwarder.limits.Pings, "The same for all shared addresses together.")
	fs.IntVar(&o.forwarder.limits.Errors, "forwarder-icmp-errors", o.forwarder.limits.Errors, "How many ICMP errors a second a forwarder passes on for all shared addresses together, such as that a packet is too large. At least 1.")
	fs.StringVar(&o.endpoint, "endpoint", "unix:///run/ectobase/plugins/ovn-node.sock", "The socket of the NetworkPlugin, where the computelet looks for its plugins.")
	fs.StringVar(&o.state, "state-dir", "/var/lib/ectobase-ovn", "Where the agent keeps its record (node.json). It has to outlive the agent.")
	fs.StringVar(&o.ovn.Northbound, "northbound", "unix:/run/ovn/ovnnb_db.sock", "OVN's northbound database on this host.")
	fs.StringVar(&o.ovn.Southbound, "southbound", "unix:/run/ovn/ovnsb_db.sock", "OVN's southbound database on this host.")
	fs.StringVar(&o.ovn.OpenVSwitch, "openvswitch", "unix:/run/openvswitch/db.sock", "The database of Open vSwitch on this host.")
	fs.StringVar(&o.ovn.RunDir, "openvswitch-run-dir", "/run/openvswitch", "Where ovs-vswitchd has its pid file and its control socket.")
	fs.StringVar(&o.filled, "filled-file", "", "A file that the agent makes once OVN's databases have everything. ovn-controller may start only then, if they began empty. Put it where the databases are. Default: none.")
	fs.StringVar(&o.sysctl, "sysctl-dir", "/proc/sys/net", "The host's network sysctls. A container has them mounted elsewhere, as it may not write to its own.")
	fs.DurationVar(&o.renew, "renew-interval", 4*time.Second, "How often the host gives a sign of life. The controller counts it as lost after --contact-timeout, so this has to be well below.")
	fs.DurationVar(&o.patience, "ovn-timeout", 30*time.Second, "How long OVN and Open vSwitch have to follow a change, before the host says that it is not ready.")
	o.probes = node.DefaultProbes
	fs.DurationVar(&o.probes.Period, "probe-period", o.probes.Period, "How often a host looks at each forwarder, and a forwarder at its next routers, the hosts and its own OVN. All hosts and forwarders should have the same --probe-* values. Together they say how fast one that is lost is left: after --probe-failure-threshold times this, and --probe-timeout. That may be 10s at most.")
	fs.DurationVar(&o.probes.Timeout, "probe-timeout", o.probes.Timeout, "How long the answers to one look may take. At least 100ms, and shorter than --probe-period.")
	fs.DurationVar(&o.probes.Retry, "probe-retry-interval", o.probes.Retry, "When one look asks those again that did not answer yet, so that a few lost packets are no bad look. At least 50ms, and not longer than --probe-timeout.")
	fs.IntVar(&o.probes.Failures, "probe-failure-threshold", o.probes.Failures, "After how many bad looks in a row a host leaves a forwarder, and a forwarder takes back its routes.")
	fs.IntVar(&o.probes.Successes, "probe-success-threshold", o.probes.Successes, "After how many good looks in a row it comes back. With --probe-period that may be 1m at most.")
	d := node.DefaultLimits
	fs.IntVar(&o.limits.MbitsPerVCPU, "vm-bandwidth-per-vcpu", d.MbitsPerVCPU, "What a VM may send through each of its interfaces for each of its vCPUs, in Mbit/s. What is above is dropped. A VM with half a vCPU gets half of it, and one whose vCPUs core does not name gets that of one vCPU. 0: no limit. All hosts should have the same values, or a VM gets another limit when it moves.")
	fs.IntVar(&o.limits.MbitsMax, "vm-bandwidth-max", d.MbitsMax, "The most that a VM may send through each interface, however many vCPUs it has, in Mbit/s.")
	fs.IntVar(&o.limits.KpacketsPerVCPU, "vm-packets-per-vcpu", d.KpacketsPerVCPU, "The same as --vm-bandwidth-per-vcpu for packets, in 1000 packets a second. Both limits hold. 0: no limit.")
	fs.IntVar(&o.limits.KpacketsMax, "vm-packets-max", d.KpacketsMax, "The most packets, however many vCPUs it has, in 1000 packets a second.")
	fs.IntVar(&o.limits.ConnectionsPerVCPU, "vm-connections-per-vcpu", d.ConnectionsPerVCPU, "How many connections each interface of a VM may have at once for each of its vCPUs, those to it among them. At the limit new ones fail, and open ones go on. 0: no limit, and one VM can fill the host's table for all others.")
	fs.IntVar(&o.limits.ConnectionsMax, "vm-connections-max", d.ConnectionsMax, "The most connections, however many vCPUs it has. With more, each new one takes the host longer.")
	fs.IntVar(&o.ovn.GroupFlows, "vpc-group-flows", 200_000, "The most flows that the security groups and load balancers of one VPC may take on this host, so that no customer fills it for all others. The agent counts two for each address of a group that a rule names, for each subnet with a VM of the group with the rule, and for each address and port of a load balancer one for each target and two for each subnet. What does not fit stays closed, the largest first, and the SecurityGroup or LoadBalancer says so. 0: no limit.")
	o.nat = nat.DefaultConfig
	fs.StringVar(&o.nat.Interface, "nat-interface", "", "The interface of the host that VMs leave their VPCs by, with one of its addresses. Each interface of a VM gets some of the ports. Default: none, and VMs do not get out.")
	prefixes := func(to *[]netip.Prefix, name, usage string) {
		fs.Func(name, usage, func(s string) error {
			for p := range strings.FieldsFuncSeq(s, func(r rune) bool { return r == ',' }) {
				prefix, err := netip.ParsePrefix(p)
				if err != nil {
					return err
				}
				*to = append(*to, prefix)
			}
			return nil
		})
	}
	prefixes(&o.nat.Ranges, "nat-address-ranges", "Which of the addresses of that interface are used: prefixes, separated by commas. Default: the first one of IPv4 and of IPv6.")
	fs.Func("nat-ports", fmt.Sprintf("The ports of each address that VMs get, <first>-<last>. The host may use them too: what it takes, a VM lacks. Default: %d-%d.", o.nat.First, o.nat.Last), func(s string) error {
		first, last, _ := strings.Cut(s, "-")
		a, err1 := strconv.ParseUint(first, 10, 16)
		b, err2 := strconv.ParseUint(last, 10, 16)
		o.nat.First, o.nat.Last = uint16(a), uint16(b)
		return errors.Join(err1, err2)
	})
	fs.IntVar(&o.nat.StartPorts, "nat-start-ports", o.nat.StartPorts, "How many of them each interface of a VM gets at first: a power of two, from 64 to 4096. When half of them are in use for one destination, it gets as many again as it has.")
	fs.IntVar(&o.nat.MaxPorts, "nat-max-ports", o.nat.MaxPorts, "How many of them each interface of a VM can have at most: a power of two, up to 32768. It can have as many connections to one destination.")
	fs.IntVar(&o.nat.VMsPerHost, "nat-vms-per-host", o.nat.VMsPerHost, "How many interfaces have to get out. With fewer blocks of ports than that, none does, and the HostState says which values would fit.")
	prefixes(&o.nat.AllowPrivate, "nat-allow-private", "Private ranges that VMs may reach by it: prefixes, separated by commas. Never the hosts themselves. Default: none.")
	fs.Func("nat-local-ranges", fmt.Sprintf("Addresses that VMs have on the host itself when they leave by --nat-interface: one range of IPv4 and one of IPv6, separated by a comma, each of at least 4096 addresses. They are on no wire, and nothing else of the host may use them. With a change, the open connections of these VMs end. Default: %s,%s.", o.nat.Locals.V4, o.nat.Locals.V6), func(s string) (err error) {
		o.nat.Locals, err = nat.ParseLocals(s)
		return err
	})
	o.natLimits = ovs.DefaultLimits
	fs.IntVar(&o.natLimits.Pings, "nat-pings", o.natLimits.Pings, "How many pings a second this host takes for its VMs by public addresses that several VMs share. The agent looks at each of these itself, and so at the errors of --nat-icmp-errors. What is above is dropped. At least 1.")
	fs.IntVar(&o.natLimits.Errors, "nat-icmp-errors", o.natLimits.Errors, "How many ICMP errors a second this host takes by those addresses, such as that a packet is too large. At least 1.")
	fs.DurationVar(&o.nat.Wait, "nat-wait", o.nat.Wait, "For how long nobody else gets the ports of a VM that is gone, as late answers may come for it.")
	fs.DurationVar(&o.nat.Idle, "nat-idle", o.nat.Idle, "For how long a VM has not needed some of its ports before they go back to the host.")
	fs.StringVar(&o.metrics, "metrics-bind-address", "0", "Address of the metrics; 0 turns them off.")
	fs.TextVar(&o.level, "log-level", slog.LevelInfo, "debug, info, warn or error.")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	required := map[string]string{"server": o.api.Host, "server-ca-file": o.api.CAFile}
	if o.ovn.Host = o.host; o.host != "" {
		if _, _, ok := dataplane.SplitHostName(o.host); !ok {
			return nil, fmt.Errorf("--host=%q is not of the form <cell>.<host>", o.host)
		}
		if _, err := netip.ParseAddr(o.address); err != nil {
			return nil, fmt.Errorf("--tunnel-address: %w", err)
		}
		required["cert-file"], required["key-file"] = o.cert, o.key
	}
	if f := o.forwarder; f.name != "" {
		if msgs := validation.IsDNS1123Label(f.name); len(msgs) > 0 {
			return nil, fmt.Errorf("--forwarder=%q: %s", f.name, strings.Join(msgs, ", "))
		}
		required["forwarder-cert-file"], required["forwarder-key-file"] = f.cert, f.key
		if o.host == "" {
			o.ovn.Host = f.name
		}
	} else if o.host == "" {
		return nil, errors.New("--host, --forwarder or both are required")
	}
	for name, v := range required {
		if v == "" {
			return nil, fmt.Errorf("--%s is required", name)
		}
	}
	if o.renew <= 0 || o.patience <= 0 {
		return nil, errors.New("--renew-interval and --ovn-timeout have to be above 0")
	}
	if err := o.limits.Check(); err != nil {
		return nil, fmt.Errorf("--vm-bandwidth-*, --vm-packets-* or --vm-connections-*: %w", err)
	}
	if err := o.natLimits.Check(); err != nil {
		return nil, fmt.Errorf("--nat-pings or --nat-icmp-errors: %w", err)
	}
	if err := o.forwarder.limits.Check(); err != nil {
		return nil, fmt.Errorf("--forwarder-pings-per-address, --forwarder-pings or --forwarder-icmp-errors: %w", err)
	}
	if err := o.probes.Check(); err != nil {
		return nil, err
	}
	if err := o.nat.Check(); err != nil {
		return nil, fmt.Errorf("--nat-*: %w", err)
	}
	if o.ovn.GroupFlows < 0 {
		return nil, errors.New("--vpc-group-flows is below 0")
	}
	return o, nil
}

func main() {
	o, err := parse(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	log := logr.FromSlogHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: o.level}))
	klog.SetLogger(log)
	ctrllog.SetLogger(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, o, log); err != nil {
		log.Error(err, "ectobase-ovn-node ends")
		os.Exit(1)
	}
}

type connects = func(context.Context) (node.Local, error)

// hostConfig is for the agent of a host, by the flags.
func (o *options) hostConfig(api client.WithWatch, connect connects, log logr.Logger) node.Config {
	tunnels, buckets := &node.Tunnels{}, &node.Buckets{Sysctls: o.sysctl, Log: log}
	return node.Config{
		Host: o.host, TunnelAddress: o.address, StateDir: o.state, API: api, Taps: node.KernelTaps{SysctlDir: o.sysctl},
		Connect: connect,
		Table: func() error {
			buckets.Raise()
			return errors.Join(node.ConnectionTable(o.sysctl), tunnels.Forget())
		},
		Connections: func() (int, int, error) { return node.Connections(o.sysctl) },
		Filled:      o.filled,
		NAT:         o.nat, Translator: &ovs.Translator{Config: o.nat, SysctlDir: o.sysctl, RunDir: o.ovn.RunDir, Limits: o.natLimits, Log: log.WithName("nat")},
		Look:     forward.Forwarders,
		Renew:    o.renew,
		Patience: o.patience,
		Limits:   o.limits,
		Probes:   o.probes,
		Log:      log,
	}
}

// forwarderConfig is for the agent of a forwarder. n is that of the host, if the machine is one too.
func (o *options) forwarderConfig(api, ask client.WithWatch, connect connects, n *node.Node, log logr.Logger) node.ForwarderConfig {
	edge := &forward.Linux{SysctlDir: o.sysctl, RunDir: o.ovn.RunDir, VRF: o.forwarder.vrf, Limits: o.forwarder.limits, Log: log.WithName("forwarder")}
	if n != nil && o.nat.On() {
		edge.FirstNAT, edge.LastNAT = o.nat.First, o.nat.Last
	}
	c := node.ForwarderConfig{
		Name: o.forwarder.name, API: api, Ask: ask, CertFile: o.forwarder.cert,
		Edge:     edge,
		Connect:  connect,
		Node:     n,
		Patience: o.patience,
		Probes:   o.probes,
		Log:      log.WithName("forwarder"),
	}
	if n == nil {
		c.Filled = o.filled
	}
	return c
}

func run(ctx context.Context, o *options, log logr.Logger) error {
	scheme := runtime.NewScheme()
	if err := errors.Join(v1alpha1.AddToScheme(scheme), ovnv1alpha1.AddToScheme(scheme), recordv1alpha1.AddToScheme(scheme)); err != nil {
		return err
	}
	o.api.UserAgent = "ectobase-ovn-node"
	api := func(cert, key string, protocols ...string) (client.WithWatch, error) {
		c := o.api
		c.CertFile, c.KeyFile, c.NextProtos = cert, key, protocols
		return client.NewWithWatch(&c, client.Options{Scheme: scheme, Mapper: node.Mapper()})
	}
	o.ovn.Log = log.WithName("ovn")
	connect := shared(func(ctx context.Context) (node.Local, error) { return ovnlocal.New(ctx, o.ovn) })

	var n *node.Node
	var f *node.ForwarderAgent
	if o.host != "" {
		c, err := api(o.cert, o.key)
		if err != nil {
			return err
		}
		config := o.hostConfig(c, connect, log)
		if o.forwarder.name != "" {
			config.Forwarder = func() ovnlocal.PublicPort { return f.Port() }
		}
		if n, err = node.New(config); err != nil {
			return err
		}
		metrics.Registry.MustRegister(n)
	}
	if o.forwarder.name != "" {
		c, err := api(o.forwarder.cert, o.forwarder.key)
		if err != nil {
			return err
		}
		// With HTTP/1.1 an answer that does not come ends its connection, and the next question gets a new one.
		ask, err := api(o.forwarder.cert, o.forwarder.key, "http/1.1")
		if err != nil {
			return err
		}
		if f, err = node.NewForwarder(ctx, o.forwarderConfig(c, ask, connect, n, log)); err != nil {
			return err
		}
		metrics.Registry.MustRegister(f)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m, err := metricsserver.NewServer(metricsserver.Options{BindAddress: o.metrics}, &o.api, nil)
	if err != nil {
		return err
	}
	if m != nil { // else they are off
		go func() {
			if err := m.Start(ctx); err != nil {
				log.Error(err, "the metrics are not served")
			}
		}()
	}
	if n == nil {
		log.Info("this machine is a forwarder", "name", o.forwarder.name)
		f.Run(ctx)
		return nil
	}

	if path, ok := strings.CutPrefix(o.endpoint, "unix://"); ok {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
	}
	l, err := socket.Listen(o.endpoint)
	if err != nil {
		return err
	}
	srv := grpc.NewServer()
	n.Register(srv)
	ended := make(chan error, 1)
	go func() {
		defer cancel()
		ended <- srv.Serve(l)
	}()
	log.Info("serving the NetworkPlugin", "endpoint", o.endpoint, "host", o.host, "forwarder", o.forwarder.name)
	var both sync.WaitGroup
	if f != nil {
		both.Go(func() { f.Run(ctx) })
	}
	n.Run(ctx)
	both.Wait()
	srv.Stop()
	return <-ended // nil, unless it ended by itself
}

// shared connects once, for the host and the forwarder.
func shared(connect connects) connects {
	var mu sync.Mutex
	var l node.Local
	return func(ctx context.Context) (node.Local, error) {
		mu.Lock()
		defer mu.Unlock()
		if l != nil {
			return l, nil
		}
		got, err := connect(ctx)
		if err == nil {
			l = got
		}
		return got, err
	}
}
