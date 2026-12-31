# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The Go code and the images (dockerTools). nix/vendor-hash pins its modules, and rev tags the images.
{ pkgs, rev }:
let
  inherit (pkgs) lib;
  binaries = [ "ectobase-ovn-apiserver" "ectobase-ovn-controller" "ectobase-ovn-node" ];
  ovn = pkgs.buildGoModule {
    pname = "ectobase-provider-ovn";
    version = rev;
    src = lib.cleanSource ../.;
    vendorHash = lib.fileContents ./vendor-hash;
    # One name at every revision: the modules are fetched again only when
    # go.mod or go.sum change.
    overrideModAttrs = _: { name = "ectobase-provider-ovn-go-modules"; };
    env.CGO_ENABLED = "0";
    # make test runs the tests.
    doCheck = false;
  };
  # One program each, so that an image holds only its own.
  bin = name: pkgs.runCommand name { meta.mainProgram = name; } "install -Dm755 ${ovn}/bin/${name} $out/bin/${name}";
  image = { name, config, ... }@args: pkgs.dockerTools.buildLayeredImage (removeAttrs args [ "config" ] // {
    name = "ghcr.io/ectobase/${name}";
    tag = rev;
    config = config // {
      # The registry shows them, and links the image to its repository.
      Labels = {
        "org.opencontainers.image.source" = "https://github.com/ectobase/ectobase-provider-ovn";
        "org.opencontainers.image.revision" = rev;
      };
    };
  });
  ours = name: user: config: image { inherit name; config = { Entrypoint = [ "${bin name}/bin/${name}" ]; User = user; } // config; };

  start = pkgs.runCommand "ectobase-ovn-start" { nativeBuildInputs = [ pkgs.shellcheck-minimal ]; } ''
    shellcheck ${./images/start.sh}
    install -Dm755 ${./images/start.sh} $out/bin/start
  '';
  # For the init container that loads the kernel's modules. It is outside /nix/store, as on NixOS the chart
  # mounts that of the host over it (node.hostNixStore), and static.
  modprobe = ''
    mkdir -p opt/ectobase/bin
    cp ${pkgs.pkgsStatic.busybox}/bin/busybox opt/ectobase/bin/sh
    cp ${pkgs.pkgsStatic.kmod}/bin/kmod opt/ectobase/bin/modprobe
  '';
  switch = { name, packages, env ? [ ], extraCommands ? "" }: image {
    inherit name extraCommands;
    contents = [ start pkgs.busybox ];
    config = {
      Entrypoint = [ "/bin/start" ];
      User = "0:0";
      Env = [
        "PATH=${lib.makeBinPath (packages ++ [ pkgs.busybox ])}"
        # So that ovs-appctl and the like find the sockets in kubectl exec.
        "OVS_RUNDIR=/run/openvswitch"
        "OVN_RUNDIR=/run/ovn"
      ] ++ env;
    };
  };
in
lib.genAttrs binaries bin // {
  ectobase-provider-ovn = ovn;
  image-ectobase-ovn-apiserver = ours "ectobase-ovn-apiserver" "65532:65532" { };
  image-ectobase-ovn-controller = ours "ectobase-ovn-controller" "65532:65532" { };
  # Root, for the taps. nft is for the way out of VMs.
  image-ectobase-ovn-node = ours "ectobase-ovn-node" "0:0" { Env = [ "PATH=${lib.makeBinPath [ pkgs.nftables ]}" ]; };
  # Open vSwitch and OVN are two images, as they restart apart.
  image-ectobase-ovn-openvswitch = switch {
    name = "ectobase-ovn-openvswitch";
    packages = [ pkgs.openvswitch ];
    env = [ "OVS_SCHEMA=${pkgs.openvswitch}/share/openvswitch/vswitch.ovsschema" ];
    extraCommands = modprobe;
  };
  image-ectobase-ovn-ovn = switch {
    name = "ectobase-ovn-ovn";
    # ovsdb-server is Open vSwitch's.
    packages = [ pkgs.ovn pkgs.openvswitch ];
    env = [ "OVN_SCHEMAS=${pkgs.ovn}/share/ovn" ];
  };
}
