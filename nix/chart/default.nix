# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The machines of make test-install and make test-hosts: a Kubernetes (k3s) with core and this provider from
# their charts. All images are in them before they start, so nothing is pulled.
#
#   kube    central, a cell and its host in one
#   node    one more host of the cell
#   guests  what a host needs on top to run VMs, with disks of its own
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
  scripts = lib.fileset.toSource { root = ./.; fileset = lib.fileset.fileFilter (f: f.hasExt "sh") ./.; };
  script = name: pkgs.writeShellScriptBin name ''exec ${pkgs.runtimeShell} ${scripts}/${name}.sh "$@"'';
  # Not openvswitch, geneve and tun: the chart loads them.
  k3s = { config, ... }: {
    # Not the devices of pods, of Open vSwitch and of the VMs.
    networking.dhcpcd.allowInterfaces = [ "eth0" ];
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
in
{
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

  guests = { ... }: {
    services.k3s.images = imagesOf ch ++ imagesOf localEphemeral;
    # The provider of the disks clones their image, for which it needs XFS or btrfs.
    virtualisation.emptyDiskImages = [ 2048 ];
    virtualisation.fileSystems."/var/lib/ectobase/local-ephemeral" = { device = "/dev/vdb"; fsType = "xfs"; autoFormat = true; };
  };

  # On the machine kube only: the registry with the disk of the guests, which pods too find by the name of the
  # node, and the test.
  hosts = { ... }: {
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
    environment.systemPackages = [ core.ectoctl pkgs.oras (script "test-hosts") ];
    environment.variables = {
      CH = "${chSource}/deploy/helm/ectobase-provider-cloud-hypervisor";
      CH_TAG = ch.image-ectobase-ch-machineruntime.imageTag;
      DISKS = "${localEphemeralSource}/deploy/helm/ectobase-provider-local-ephemeral";
      DISKS_TAG = localEphemeral.image-ectobase-local-ephemeral-volumeplugin.imageTag;
      GUEST = "${guest}/disk.raw";
    };
  };
}
