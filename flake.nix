# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
{
  description = "ectobase-provider-ovn development environment";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    flake-utils.url = "github:numtide/flake-utils";
    # Core, for the theme and the build of the documentation. make bump-core moves it with go.mod.
    ectobase = {
      url = "github:ectobase/ectobase/1320380eb70ef5bc23387a7123d40de46471ee44";
      inputs.nixpkgs.follows = "nixpkgs";
      inputs.flake-utils.follows = "flake-utils";
    };
  };

  outputs = { self, nixpkgs, flake-utils, ectobase, ... }:
    flake-utils.lib.eachSystem [ "x86_64-linux" ] (system:
      let
        pkgs = import nixpkgs { inherit system; };
        inherit (pkgs) lib;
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
          # The VM of make dev.
          dev-vm = (nixpkgs.lib.nixosSystem {
            modules = [ ./nix/lab ./nix/lab/dev-vm.nix { nixpkgs.pkgs = pkgs; } ];
          }).config.system.build.vm;
        };

        checks = {
          inherit (self.packages.${system}) docs ectobase-provider-ovn;
          # make test-ovn runs it, with the binaries that it built.
          vm-ovn = ectobase.lib.vmtest.mkTest {
            inherit pkgs;
            name = "ovn";
            machines.lab = ./nix/lab;
            needsVMs = "Open vSwitch must not get into the kernel of the machine under them";
            testScript = builtins.readFile ./test/ovn/test-ovn.py;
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
            # For make dev and make test-ovn.
            openssh
            util-linux # flock and setsid
            (ectobase.lib.vmtest.program { inherit pkgs; })
            # TLC for models/tla. The package tlaplus is older, and lacks an option that check.sh uses.
            tlaplus18
          ];
        };
      });
}
