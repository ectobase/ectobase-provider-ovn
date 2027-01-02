# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
{
  description = "ectobase-provider-ovn development environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    # Core, for the theme and the build of the documentation. make bump-core moves it with go.mod.
    ectobase = {
      url = "github:ectobase/ectobase/8ed80478f5b980b1e57d8d956a1f5e332c361c18";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.flake-utils.follows = "flake-utils";
    };
    # For the VMs of make test-hosts and make test-forwarders, and for nothing else.
    provider-ch = {
      url = "github:ectobase/ectobase-provider-cloud-hypervisor";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.flake-utils.follows = "flake-utils";
      inputs.ectobase.follows = "ectobase";
    };
    provider-local-ephemeral = {
      url = "github:ectobase/ectobase-provider-local-ephemeral";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.flake-utils.follows = "flake-utils";
      inputs.ectobase.follows = "ectobase";
    };
  };

  outputs = { self, nixpkgs, flake-utils, ectobase, provider-ch, provider-local-ephemeral, ... }:
    flake-utils.lib.eachSystem [ "x86_64-linux" ] (system:
      let
        pkgs = import nixpkgs {
          inherit system;
          # The OVN of the image and of the lab. The patch says what it is for, and when it can go.
          # OVN's own tests would add some ten minutes to a build, so they do not run here. nixpkgs runs them, without our
          # patch. If the patch changes, run them once with doCheck = true.
          overlays = [ (_: old: { ovn = old.ovn.overrideAttrs (o: { patches = o.patches or [ ] ++ [ ./nix/ovn-zone-limit.patch ]; doCheck = false; }); }) ];
        };
        inherit (pkgs) lib;
        # The machines of make test-install, test-hosts and test-forwarders.
        machines = import ./nix/chart {
          inherit pkgs;
          packages = self.packages.${system};
          core = ectobase.packages.${system};
          coreSource = ectobase;
          ch = provider-ch.packages.${system};
          chSource = provider-ch;
          localEphemeral = provider-local-ephemeral.packages.${system};
          localEphemeralSource = provider-local-ephemeral;
        };
      in
      {
        packages = import ./nix/packages.nix {
          inherit pkgs;
          rev = self.shortRev or self.dirtyShortRev or "unknown";
        } // {
          # The documentation site, with core's theme.
          docs = ectobase.lib.docs.mkSite {
            inherit pkgs;
            name = "ectobase-provider-ovn-docs";
            src = lib.fileset.toSource {
              root = ./.;
              fileset = lib.fileset.unions [ ./zensical.toml ./docs ];
            };
          };
          # What make test-sim needs: core's simulator, and what it runs of Kubernetes.
          sim = pkgs.runCommand "ectobase-provider-ovn-sim" { } ''
            mkdir $out
            ln -s ${ectobase.packages.${system}.ectoctl-sim}/bin/ectoctl-sim ${pkgs.etcd}/bin/etcd ${pkgs.kubernetes}/bin/kube-{apiserver,controller-manager} $out
          '';
          # The VM of make dev.
          dev-vm = (nixpkgs.lib.nixosSystem {
            modules = [ ./nix/lab ./nix/lab/dev-vm.nix { nixpkgs.pkgs = pkgs; } ];
          }).config.system.build.vm;
        };

        checks = {
          inherit (self.packages.${system}) docs ectobase-provider-ovn;
          # hack/test-chart.sh, offline (make test-chart runs it in the dev shell).
          chart = pkgs.callPackage ./nix/chart-check.nix {
            k8sSchemas = pkgs.callPackage ./nix/k8s-schemas.nix { };
            src = lib.cleanSource ./.;
            chart = "deploy/helm/ectobase-provider-ovn";
            namespace = "ectobase-ovn-system";
            golden = "cell";
            # `server` has no default.
            skipDefaults = true;
          };
          # make test-ovn runs it, with the binaries that it built.
          vm-ovn = ectobase.lib.vmtest.mkTest {
            inherit pkgs;
            name = "ovn";
            globalTimeout = 2 * 60 * 60; # an hour, as it is without this, is just enough on a quiet machine
            machines.lab = ./nix/lab;
            needsVMs = "Open vSwitch must not get into the kernel of the machine under them";
            testScript = builtins.readFile ./test/ovn/test-ovn.py;
          };
          # make test-install: core and this provider from their charts.
          vm-install = ectobase.lib.vmtest.mkTest {
            inherit pkgs;
            name = "install";
            machines = { inherit (machines) kube; };
            needsVMs = "Open vSwitch must not get into the kernel of the machine under them";
            testScript = builtins.readFile ./nix/chart/test-install.py;
          };
          # make test-hosts: two hosts with VMs of customers.
          vm-hosts = ectobase.lib.vmtest.mkTest {
            inherit pkgs;
            name = "hosts";
            machines = {
              kube.imports = with machines; [ kube guests hosts ];
              hostb.imports = with machines; [ node guests ];
              inherit (machines) outside;
            };
            needsVMs = "a host loses its power, and its kernel with it";
            testScript = builtins.readFile ./nix/chart/test-hosts.py;
          };
          # make test-forwarders: public addresses of a VPC, with two hosts, three forwarders and a router.
          vm-forwarders = ectobase.lib.vmtest.mkTest {
            inherit pkgs;
            name = "forwarders";
            globalTimeout = 2 * 60 * 60; # as above
            machines = {
              # Less than in make test-hosts, as there are more of them.
              kube = { lib, ... }: { imports = with machines; [ kube movingGuests hosts ]; virtualisation.memorySize = lib.mkForce 4608; };
              hostb = { lib, ... }: { imports = with machines; [ node movingGuests ]; virtualisation.memorySize = lib.mkForce 2048; };
              inherit (machines) edge1 edge2 edge3 router;
            };
            needsVMs = "a forwarder loses its power, and its kernel with it";
            testScript = builtins.readFile ./nix/chart/test-forwarders.py;
          };
        };

        # Serves the site while you edit it.
        apps.docs-serve = {
          type = "app";
          program = lib.getExe (ectobase.lib.docs.serve { inherit pkgs; });
        };

        devShells.default = pkgs.mkShell {
          packages = with pkgs; [
            go
            golangci-lint
            gnumake
            git
            kubernetes-helm
            kubeconform
            # For make dev and make test-ovn.
            openssh
            util-linux # flock and setsid
            (ectobase.lib.vmtest.program { inherit pkgs; })
            # TLC for models/tla. The package tlaplus is older, and lacks an option that check.sh uses.
            tlaplus18
          ];
          # hack/test-chart.sh validates against these.
          ECTOBASE_K8S_SCHEMAS = pkgs.callPackage ./nix/k8s-schemas.nix { };
        };
      });
}
