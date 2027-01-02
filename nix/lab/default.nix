# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The VM for local work: several hosts as network namespaces, each with a complete OVN and Open
# vSwitch, and our programs. `make dev` starts it and lets it run, `make test-ovn` throws it away.
# Everything in it is done by lab.sh. It has no disk.
{ pkgs, modulesPath, ... }:
let
  lab = pkgs.writeShellApplication {
    name = "lab";
    runtimeInputs = with pkgs; [ iproute2 jq openvswitch ovn procps systemd ];
    runtimeEnv = {
      OVS_SCHEMA = "${pkgs.openvswitch}/share/openvswitch/vswitch.ovsschema";
      OVN_SCHEMAS = "${pkgs.ovn}/share/ovn";
    };
    text = builtins.readFile ./lab.sh;
  };
in
{
  imports = [ "${modulesPath}/virtualisation/qemu-vm.nix" ];

  virtualisation = {
    memorySize = 4096;
    cores = 4;
    graphics = false;
    diskImage = null;
    writableStore = false;
  };
  boot.kernelModules = [ "bridge" "geneve" "nf_conntrack" "openvswitch" "veth" ];
  # The agent of a host does it, but here only the first network of the kernel may, and a host is another one.
  boot.kernel.sysctl."net.netfilter.nf_conntrack_max" = 1000000;
  networking.firewall.enable = false;
  # The networks of the tests are not its own. It asked for an address there, and a test took that for a packet of a VM.
  networking.dhcpcd.denyInterfaces = [ "wan*" ];
  documentation.enable = false;

  environment.systemPackages = [
    lab
    (pkgs.writeShellScriptBin "start-container" (builtins.readFile ../images/start.sh))
    (pkgs.writeShellScriptBin "on" ''exec lab on "$@"'')
  ] ++ (with pkgs; [
    # Programs of other people that ./programs may name go here.
    conntrack-tools
    curl
    dhcpcd
    etcd
    ethtool
    ipset
    iproute2
    iptables # for the rules of kube-proxy and Calico
    iputils
    jq
    nftables
    openvswitch
    ovn
    tcpdump
  ]);
  # Where `lab load` links our programs to.
  environment.extraInit = ''export PATH="/run/lab/bin:$PATH"'';
}
