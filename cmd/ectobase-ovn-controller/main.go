// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

// ectobase-ovn-controller decides for the OVN provider: it gives networks what they need, answers
// core for the VMs, and tells the hosts what concerns them (pkg/controller).
//
//	ectobase-ovn-controller [flags]           runs it. More than one may run, and one of them leads.
//	ectobase-ovn-controller restored [flags]  begins anew on a backup that was put into the provider's
//	                                          etcd, before the first API server starts.
//	ectobase-ovn-controller register [flags]  registers the ServiceAccount of the provider in
//	                                          central, as central lets no provider do that itself.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.etcd.io/etcd/client/pkg/v3/transport"
	clientv3 "go.etcd.io/etcd/client/v3"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	runtimev1alpha1 "github.com/ectobase/ectobase/api/runtime/v1alpha1"

	"github.com/ectobase/ectobase-provider-ovn/api/ovn"
	"github.com/ectobase/ectobase-provider-ovn/pkg/controller"
)

// once bounds the commands that do one thing.
const once = time.Minute

func main() { os.Exit(Main(ctrl.SetupSignalHandler(), os.Args[1:], os.Stderr)) }

// Main runs a command until it is done, or ctx is, and returns the exit code.
func Main(ctx context.Context, args []string, out io.Writer) int {
	name, does := "ectobase-ovn-controller", run
	if len(args) > 0 {
		if other, ok := map[string]func(context.Context, *flag.FlagSet, []string) error{"restored": restored, "register": register}[args[0]]; ok {
			name, does, args = name+" "+args[0], other, args[1:]
		}
	}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(out)
	var u usage
	switch err := does(ctx, fs, args); {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, &u):
		_, _ = fmt.Fprintf(out, "%s: %v\n", name, err)
		return 2
	default:
		_, _ = fmt.Fprintf(out, "%s: %v\n", name, err)
		return 1
	}
}

// usage is a mistake in the flags.
type usage struct{ error }

func (u usage) Unwrap() error { return u.error }

func parse(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	if err == nil && fs.NArg() > 0 {
		err = fmt.Errorf("there is no command or argument %q", fs.Arg(0))
	}
	if err != nil {
		return usage{err}
	}
	return nil
}

func central(fs *flag.FlagSet) func() (*rest.Config, error) {
	path := fs.String("kubeconfig", "", "Kubeconfig of central. Empty: that of the cluster it runs in, or $KUBECONFIG.")
	return func() (cfg *rest.Config, err error) {
		if *path != "" {
			cfg, err = clientcmd.BuildConfigFromFlags("", *path)
		} else {
			cfg, err = ctrl.GetConfig()
		}
		if err != nil {
			return nil, fmt.Errorf("the kubeconfig of central (--kubeconfig): %w", err)
		}
		return cfg, nil
	}
}

func run(ctx context.Context, fs *flag.FlagSet, args []string) error {
	var o controller.Options
	config := central(fs)
	own := fs.String("api-kubeconfig", "", "Kubeconfig of the provider's own API server. Required.")
	mtu := fs.Int("mtu", controller.DefaultMTU, "MTU of the VPCs: that of the network between the hosts, less 58 for Geneve over IPv4 and 78 over IPv6.")
	fs.Func("default-dns-servers", "DNS servers of each VPC that names none, with commas between them, or the flag several times. At most 8, IPv4 and IPv6 together. Empty: its VMs learn of none.", func(s string) error {
		if s != "" {
			o.DefaultDNSServers = append(o.DefaultDNSServers, strings.Split(s, ",")...)
		}
		return nil
	})
	fs.DurationVar(&o.CloseTimeout, "close-timeout", 30*time.Second, "How long a host has to close the port of a VM that left, before the others drop it.")
	fs.DurationVar(&o.ContactTimeout, "contact-timeout", 10*time.Second, "How long after its last sign of life a host gets no VM.")
	fs.DurationVar(&o.ResyncInterval, "resync-interval", 10*time.Second, "How often the grants of the VMs are looked at again.")
	o.NAT = controller.DefaultNAT
	fs.IntVar(&o.NAT.StartPorts, "nat-start-ports", o.NAT.StartPorts, "Public addresses for NAT: how many ports each interface of a VM gets at first, a power of two from 64 to 4096. When half of them are in use for one destination, it gets as many again as it has.")
	fs.IntVar(&o.NAT.MaxPorts, "nat-max-ports", o.NAT.MaxPorts, "Public addresses for NAT: how many it can have at most, for each address family.")
	fs.DurationVar(&o.NAT.Wait, "nat-wait", o.NAT.Wait, "Public addresses for NAT: how long nobody else gets ports that are closed. An answer that comes later than that can reach the next VM that has them.")
	fs.StringVar(&o.SharedPool, "nat-shared-pool", "", "Name of the AddressPool for shared NAT (NATGateway of type Shared): its VMs get ports of addresses of this pool, by the forwarders. Empty: they leave by the addresses of their hosts.")
	fs.StringVar(&o.ProviderLeaseNamespace, "provider-lease-namespace", runtimev1alpha1.DefaultProviderLeaseNamespace, "Namespace in central where core looks for the Lease of the provider.")
	fs.StringVar(&o.Namespace, "namespace", controller.DefaultNamespace, "Namespace of the Lease of the leader, in the provider's own API.")
	elect := fs.Bool("leader-elect", true, "Elect a leader. Only it works.")
	fs.StringVar(&o.MetricsBindAddress, "metrics-bind-address", "0", "Address of the metrics; 0 turns them off.")
	fs.StringVar(&o.HealthProbeBindAddress, "health-probe-bind-address", ":8091", "Address of /healthz and /readyz; 0 turns them off.")
	var level slog.Level
	fs.TextVar(&level, "log-level", slog.LevelInfo, "debug, info, warn or error.")
	o.Cells.BindFlags(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	wrong := ovn.ValidateDNSServers(o.DefaultDNSServers, field.NewPath("--default-dns-servers"))
	switch {
	case *own == "":
		return usage{errors.New("--api-kubeconfig is required")}
	case len(wrong) > 0:
		return usage{wrong.ToAggregate()}
	case *mtu < 1280 || *mtu > 65535:
		return usage{fmt.Errorf("--mtu %d: want 1280, the least that IPv6 allows, to 65535", *mtu)}
	case o.NAT.CheckSizes() != nil:
		return usage{fmt.Errorf("--nat-start-ports and --nat-max-ports: %w", o.NAT.CheckSizes())}
	case o.NAT.Wait <= 0:
		return usage{fmt.Errorf("--nat-wait %v: it has to be more than 0", o.NAT.Wait)}
	case o.CloseTimeout <= 0 || o.ContactTimeout <= 0 || o.ResyncInterval <= 0:
		return usage{errors.New("--close-timeout, --contact-timeout and --resync-interval have to be more than 0")}
	case o.Cells.CertificateDir == "" || o.Cells.KnownCells == "" || o.Cells.ConfigMap.Name == "":
		return usage{errors.New("--cell-certificate-dir, --known-cells and --known-cells-configmap are required: the provider serves each cell directly")}
	}
	// Without it no cell is served. Say so at once.
	if _, err := tls.LoadX509KeyPair(filepath.Join(o.Cells.CertificateDir, "tls.crt"), filepath.Join(o.Cells.CertificateDir, "tls.key")); err != nil {
		return fmt.Errorf("the certificate for the cells (--cell-certificate-dir): %w", err)
	}
	var err error
	if o.Central, err = config(); err != nil {
		return err
	}
	if o.Config, err = clientcmd.BuildConfigFromFlags("", *own); err != nil {
		return fmt.Errorf("the kubeconfig of the provider's own API (--api-kubeconfig): %w", err)
	}
	o.MTU, o.DisableLeaderElection = int32(*mtu), !*elect
	o.Log = slog.New(slog.NewTextHandler(fs.Output(), &slog.HandlerOptions{Level: level}))
	return controller.Run(ctx, o)
}

func register(ctx context.Context, fs *flag.FlagSet, args []string) error {
	config := central(fs)
	account := fs.String("service-account", "", "ServiceAccount of the provider, in central's namespace "+runtimev1alpha1.ProviderNamespace+". Required.")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *account == "" {
		return usage{errors.New("--service-account is required")}
	}
	cfg, err := config()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, once)
	defer cancel()
	c, err := client.New(cfg, client.Options{Scheme: controller.Scheme()})
	if err != nil {
		return err
	}
	return controller.Register(ctx, c, ovn.GroupName, *account)
}

func restored(ctx context.Context, fs *flag.FlagSet, args []string) error {
	// Named as those of the API server.
	servers := fs.String("etcd-servers", "", "The provider's etcd: URLs with commas between them. Required.")
	var files transport.TLSInfo
	fs.StringVar(&files.TrustedCAFile, "etcd-cafile", "", "CA of the etcd.")
	fs.StringVar(&files.CertFile, "etcd-certfile", "", "Certificate for the etcd.")
	fs.StringVar(&files.KeyFile, "etcd-keyfile", "", "Its key.")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *servers == "" {
		return usage{errors.New("--etcd-servers is required")}
	}
	cfg := clientv3.Config{Endpoints: strings.Split(*servers, ","), DialTimeout: 10 * time.Second}
	if !files.Empty() || files.TrustedCAFile != "" {
		var err error
		if cfg.TLS, err = files.ClientConfig(); err != nil {
			return fmt.Errorf("the certificates for the etcd: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, once)
	defer cancel()
	etcd, err := clientv3.New(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = etcd.Close() }()
	return controller.Restored(ctx, etcd)
}
