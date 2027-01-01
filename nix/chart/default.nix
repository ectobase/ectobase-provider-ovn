# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The machines of make test-install, test-hosts and test-forwarders: a Kubernetes (k3s) with core and this provider from
# their charts. All images are in them before they start, so nothing is pulled.
#
#   kube    central, a cell and its host in one
#   node    one more host of the cell
#   guests  what a host needs on top to run VMs, with disks of its own. With movingGuests they can move live
#   outside what the VMs reach by the way out, on a network of its own. It answers on port 7000 with who asks
#
# core, ch and localEphemeral: the packages of core and of two of its providers, each with its source.
{ pkgs, packages, core, coreSource, ch, chSource, localEphemeral, localEphemeralSource }:
let
  inherit (pkgs) lib;
  imagesOf = all: lib.attrValues (lib.filterAttrs (name: _: lib.hasPrefix "image-" name) all);
  certManagerImages = "${core.cert-manager}/images";
  # That of both charts. install.sh names it by its tag alone, as an image that was not pulled has no digest.
  etcd = pkgs.dockerTools.pullImage {
    imageName = "registry.k8s.io/etcd";
    imageDigest = "sha256:330f243d2836a7d6af3d0468c64d308b7db17cc932e0836fabb0f2e28518c58b";
    finalImageName = "registry.k8s.io/etcd";
    finalImageTag = "v3.7.5";
    hash = "sha256-w8B7oHHvm/ltL4iH6SO8+aS12ahC1FmVgpka6jKDwaQ=";
  };
  # test/carry, for the guests.
  carry = pkgs.runCommand "carry" { nativeBuildInputs = [ pkgs.go ]; } ''
    export HOME=$TMPDIR GO111MODULE=off CGO_ENABLED=0
    go build -trimpath -ldflags="-s -w" -o $out ${../../test/carry/main.go}
  '';
  # That of the tests of Cloud Hypervisor, with what a DHCP client needs.
  guest = ch.test-guest.override {
    makeInitrd = args: pkgs.makeInitrd (args // { contents = args.contents ++ [ { object = carry; symlink = "/carry"; } ]; });
    makeModulesClosure = args: pkgs.makeModulesClosure (args // { rootModules = args.rootModules ++ [ "af_packet" ]; });
  };
  # The provider of the disks as make test-forwarders has it, whose VMs move live. The real one offers no live moves, as a disk does not go
  # along. This one offers them, and says that every write arrived. The disk starts anew on the other host. That is good enough, as these
  # guests have all that they run in memory, and write nothing to it.
  movingDisks = import "${localEphemeralSource}/nix/packages.nix" {
    pkgs = pkgs // {
      buildGoModule = args: pkgs.buildGoModule (args // {
        postPatch = ''
          substituteInPlace pkg/backend/backend.go --replace-fail 'capability.Delegation: "true"}' 'capability.Delegation: "true", capability.VolumeWriterHandoff: "true"}'
          substituteInPlace pkg/backend/attachments.go --replace-fail 'resp.PreviousWriter = v.epochs.PreviousWriter(a.Epoch)' \
            'if resp.PreviousWriter = v.epochs.PreviousWriter(a.Epoch); resp.PreviousWriter != nil {
              resp.PreviousWriter.Outcome = corev1alpha1.ReleaseOutcome_RELEASE_OUTCOME_FLUSHED
            }'
        '';
      });
    };
    rev = localEphemeral.image-ectobase-local-ephemeral-volumeprovider.imageTag;
  };
  withImages = images: { ... }: {
    services.k3s.images = images;
    # The provider of the disks clones their image, for which it needs XFS or btrfs.
    virtualisation.emptyDiskImages = [ 2048 ];
    virtualisation.fileSystems."/var/lib/ectobase/local-ephemeral" = { device = "/dev/vdb"; fsType = "xfs"; autoFormat = true; };
    environment.systemPackages = [ pkgs.nftables ]; # to cut it off
  };
  scripts = lib.fileset.toSource { root = ./.; fileset = lib.fileset.fileFilter (f: f.hasExt "sh") ./.; };
  script = name: pkgs.writeShellScriptBin name ''exec ${pkgs.runtimeShell} ${scripts}/${name}.sh "$@"'';
  public = n: {
    ipv4.addresses = [ { address = "203.0.113.${toString n}"; prefixLength = 24; } ];
    ipv6.addresses = [ { address = "2001:db8:5::${toString n}"; prefixLength = 64; } ];
  };
  # Not openvswitch, geneve and tun: the chart loads them.
  k3s = { config, ... }: {
    # Not the devices of pods, of Open vSwitch and of the VMs.
    networking.dhcpcd.allowInterfaces = [ "eth0" ];
    # The way out of the VMs is a network of its own, with public addresses.
    virtualisation.vlans = [ 1 2 ];
    networking.interfaces.eth2 = public config.virtualisation.test.nodeNumber;
    boot.kernel.sysctl = { "net.ipv4.ip_forward" = 1; "net.ipv6.conf.all.forwarding" = 1; };
    services.k3s = {
      enable = true;
      token = "a-test";
      extraFlags = [
        # Not one of the addresses that QEMU gives to its other interface.
        "--node-ip=${config.networking.primaryIPAddress}"
        "--flannel-iface=eth1"
      ];
      images = [ config.services.k3s.package.airgap-images ];
    };
  };
  # To the router, for the forwarders and for it.
  transit = n: {
    ipv4.addresses = [ { address = "10.3.0.${toString n}"; prefixLength = 24; } ];
    ipv6.addresses = [ { address = "fd03::${toString n}"; prefixLength = 64; } ];
  };
  # The numbers that the test driver gives edge1, edge2 and edge3, as their names come first.
  edges = [ "1" "2" "3" ];
  # What every forwarder needs of its machine: docs/install.md.
  edge = { config, ... }: {
    virtualisation.vlans = lib.mkForce [ 1 3 ];
    networking = {
      interfaces.eth2 = lib.mkForce (transit config.virtualisation.test.nodeNumber);
      # Its own way out, and not that of QEMU.
      dhcpcd.enable = lib.mkForce false;
      defaultGateway = { address = "10.3.0.254"; interface = "eth2"; };
      defaultGateway6 = { address = "fd03::254"; interface = "eth2"; };
      firewall.enable = false;
    };
    boot.kernel.sysctl = { "net.ipv4.ip_forward" = lib.mkDefault 1; "net.ipv6.conf.all.forwarding" = lib.mkDefault 1; };
    services.frr = {
      bgpd.enable = true;
      config = builtins.readFile ../../deploy/router/frr.conf.example;
    };
    environment.systemPackages = with pkgs; [ nftables tcpdump curl ];
  };
  # A router that runs the forwarder with this program for compose files.
  container = compose: { ... }: {
    virtualisation = {
      memorySize = 768;
      diskSize = 4096;
    };
    boot.kernelModules = [ "openvswitch" "geneve" "nft_tproxy" ];
    environment.systemPackages = [ compose ];
    environment.etc."forwarder/compose.yaml".source = ../../deploy/router/compose.yaml;
    environment.variables = {
      TAG = packages.image-ectobase-ovn-node.imageTag;
      IMAGES = lib.concatStringsSep " " [ packages.image-ectobase-ovn-node packages.image-ectobase-ovn-openvswitch packages.image-ectobase-ovn-ovn ];
    };
  };
in
rec {
  kube = { ... }: {
    imports = [ k3s ];
    virtualisation = {
      memorySize = 6144;
      cores = 4;
      diskSize = 16384;
    };
    services.k3s = {
      role = "server";
      extraFlags = [
        "--disable=traefik,servicelb,metrics-server"
        # Core's central needs it.
        "--kube-apiserver-arg=requestheader-uid-headers=X-Remote-Uid"
      ];
      images = [ etcd ] ++ imagesOf core ++ imagesOf packages
        ++ map (name: pkgs.runCommand name { } "ln -s ${certManagerImages}/${name} $out") (lib.attrNames (builtins.readDir certManagerImages));
    };
    environment.systemPackages = with pkgs; [ jq kubectl kubernetes-helm openssl (script "test-install") ];
    environment.variables = {
      KUBECONFIG = "/etc/rancher/k3s/k3s.yaml";
      CERT_MANAGER = "${core.cert-manager}/cert-manager.yaml";
      CORE = "${coreSource}";
      CORE_TAG = core.image-ectobase-apiserver.imageTag;
      CHART = "${../../deploy/helm/ectobase-provider-ovn}";
      TAG = packages.image-ectobase-ovn-node.imageTag;
    };
  };

  node = { nodes, ... }: {
    imports = [ k3s ];
    virtualisation = {
      memorySize = 3072;
      cores = 2;
      diskSize = 8192;
    };
    services.k3s = {
      role = "agent";
      serverAddr = "https://${nodes.kube.networking.primaryIPAddress}:6443";
      # Central has to outlive this machine. install.sh knows the taint.
      extraFlags = [ "--node-taint=ectobase.dev/host=:NoSchedule" ];
      images = [ core.image-ectobase-computelet packages.image-ectobase-ovn-node packages.image-ectobase-ovn-openvswitch packages.image-ectobase-ovn-ovn ];
    };
  };

  guests = withImages (imagesOf ch ++ imagesOf localEphemeral);
  movingGuests = withImages (imagesOf ch ++ imagesOf movingDisks);

  outside = { ... }: {
    virtualisation = {
      memorySize = 512;
      vlans = [ 2 ];
    };
    networking.interfaces.eth1 = public 100;
    networking.firewall.enable = false;
    systemd.services.answers = {
      wantedBy = [ "multi-user.target" ];
      serviceConfig.ExecStart = "${carry} serve 7000 -";
    };
  };


  # The machines of make test-forwarders. Each has one network to the hosts, where the tunnels are, and one to the router (10.3.0.0/24
  # and fd03::/64). The router is the outside too: its address 203.0.113.200 and 2001:db8:5::200 answers, on port 7000 with who asks, on
  # 7001 also late, and on 80 with a large file.
  #
  #   edge1   a node of the Kubernetes, with the chart
  #   edge2   a router with Podman, edge3 one with Docker: deploy/router
  #   router  FRR, with a path by each of them
  edge1 = { ... }: {
    imports = [ node edge ];
    virtualisation.memorySize = lib.mkForce 1024;
  };
  edge2 = { ... }: {
    imports = [ edge (container pkgs.podman-compose) ];
    virtualisation.podman.enable = true;
    # It starts the containers again after a start of the machine, as Docker does by itself.
    systemd.services.podman-restart.wantedBy = [ "multi-user.target" ];
  };
  edge3 = { ... }: {
    imports = [ edge (container pkgs.docker-compose) ];
    virtualisation.docker.enable = true;
    environment.systemPackages = [ pkgs.iptables ];
  };
  router = { ... }: {
    virtualisation = {
      memorySize = 384;
      vlans = [ 3 ];
    };
    networking = {
      interfaces.eth1 = transit 254;
      interfaces.lo = {
        ipv4.addresses = [ { address = "203.0.113.200"; prefixLength = 32; } ];
        ipv6.addresses = [ { address = "2001:db8:5::200"; prefixLength = 128; } ];
      };
      firewall.enable = false;
    };
    boot.kernel.sysctl = {
      "net.ipv4.ip_forward" = 1;
      "net.ipv6.conf.all.forwarding" = 1;
      "net.ipv4.fib_multipath_hash_policy" = 1;
      "net.ipv6.fib_multipath_hash_policy" = 1;
      # BGP takes its own ports from here. The test names those from which it asks, and they are all lower.
      "net.ipv4.ip_local_port_range" = "61000 65535";
    };
    services.frr = {
      bgpd.enable = true;
      config = lib.concatLines ([
        # It asks from its public address, as nobody with a private one gets an answer.
        "route-map outside permit 10"
        "set src 203.0.113.200"
        "exit"
        "ip protocol bgp route-map outside"
        "router bgp 65000"
        "no bgp ebgp-requires-policy"
        "bgp bestpath as-path multipath-relax"
        "timers bgp 1 3"
      ] ++ lib.concatMap (n: [ "neighbor 10.3.0.${n} remote-as 65001" "neighbor fd03::${n} remote-as 65001" ]) edges
      ++ [ "address-family ipv4 unicast" "maximum-paths 3" ] ++ map (n: "no neighbor fd03::${n} activate") edges
      ++ [ "exit-address-family" "address-family ipv6 unicast" "maximum-paths 3" ] ++ map (n: "neighbor fd03::${n} activate") edges);
    };
    environment.systemPackages = [ pkgs.nftables pkgs.tcpdump (pkgs.writeShellScriptBin "carry" ''exec ${carry} "$@"'') ];
    systemd.services = lib.mapAttrs (_: command: { wantedBy = [ "multi-user.target" ]; serviceConfig.ExecStart = command; }) {
      answers = "${carry} serve 7000 -";
      late = "${carry} late 7001 20";
      files = "${pkgs.busybox}/bin/httpd -f -p 80 -h ${pkgs.runCommand "files" { } "mkdir $out; seq 1000000 > $out/large; md5sum < $out/large > $out/sum"}";
    };
  };

  # On the machine kube only: the registry with the disk of the guests, which pods too find by the name of the
  # node, and the test.
  hosts = { nodes, ... }: {
    systemd.services.registry = {
      wantedBy = [ "multi-user.target" ];
      environment.OTEL_TRACES_EXPORTER = "none";
      serviceConfig.ExecStart = "${pkgs.distribution}/bin/registry serve ${pkgs.writeText "registry.yml" (builtins.toJSON {
        version = "0.1";
        storage.filesystem.rootdirectory = "/var/lib/registry";
        http.addr = "0.0.0.0:5000";
      })}";
    };
    systemd.tmpfiles.rules = [ "d /var/lib/registry 0755" ];
    # The addresses of each host on the network outside.
    environment.etc.ways.text = lib.concatStrings (lib.mapAttrsToList (host: node: let n = toString nodes.${node}.virtualisation.test.nodeNumber; in "${host} 203.0.113.${n} 2001:db8:5::${n}\n") { host-1 = "kube"; host-2 = "hostb"; });
    environment.systemPackages = [ core.ectoctl pkgs.oras (script "test-hosts") (script "test-forwarders") ];
    environment.variables = {
      CH = "${chSource}/deploy/helm/ectobase-provider-cloud-hypervisor";
      CH_TAG = ch.image-ectobase-ch-machineruntime.imageTag;
      DISKS = "${localEphemeralSource}/deploy/helm/ectobase-provider-local-ephemeral";
      DISKS_TAG = localEphemeral.image-ectobase-local-ephemeral-volumeplugin.imageTag;
      GUEST = "${guest}/disk.raw";
    };
  };
}
