# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The VM of make test-install: a Kubernetes (k3s) that is central, a cell and its host in one. All
# images are in it before it starts, so nothing is pulled.
#
# core: core's packages. coreSource: its source, for its chart and scripts.
{ pkgs, packages, core, coreSource }:
let
  inherit (pkgs) lib;
  imagesOf = all: lib.attrValues (lib.filterAttrs (name: _: lib.hasPrefix "image-" name) all);
  certManagerImages = "${core.cert-manager}/images";
  # That of both charts. test.sh names it by its tag alone, as an image that was not pulled has no digest.
  etcd = pkgs.dockerTools.pullImage {
    imageName = "registry.k8s.io/etcd";
    imageDigest = "sha256:330f243d2836a7d6af3d0468c64d308b7db17cc932e0836fabb0f2e28518c58b";
    finalImageName = "registry.k8s.io/etcd";
    finalImageTag = "v3.7.5";
    hash = "sha256-w8B7oHHvm/ltL4iH6SO8+aS12ahC1FmVgpka6jKDwaQ=";
  };
in
{ config, ... }: {
  virtualisation = {
    memorySize = 6144;
    cores = 4;
    diskSize = 16384;
  };
  # Not openvswitch, geneve and tun: the chart loads them.
  services.k3s = {
    enable = true;
    role = "server";
    extraFlags = [
      "--disable=traefik,servicelb,metrics-server"
      # Not one of the addresses that QEMU gives to its other interface.
      "--node-ip=${config.networking.primaryIPAddress}"
      "--flannel-iface=eth1"
      # Core's central needs it.
      "--kube-apiserver-arg=requestheader-uid-headers=X-Remote-Uid"
    ];
    images = [ config.services.k3s.package.airgap-images etcd ] ++ imagesOf core ++ imagesOf packages
      ++ map (name: pkgs.runCommand name { } "ln -s ${certManagerImages}/${name} $out") (lib.attrNames (builtins.readDir certManagerImages));
  };
  environment.systemPackages = with pkgs; [
    jq
    kubectl
    kubernetes-helm
    openssl
    (writeShellScriptBin "test-install" (builtins.readFile ./test.sh))
  ];
  environment.variables = {
    KUBECONFIG = "/etc/rancher/k3s/k3s.yaml";
    CERT_MANAGER = "${core.cert-manager}/cert-manager.yaml";
    CORE = "${coreSource}";
    CORE_TAG = core.image-ectobase-apiserver.imageTag;
    CHART = "${../../deploy/helm/ectobase-provider-ovn}";
    TAG = packages.image-ectobase-ovn-node.imageTag;
  };
}
