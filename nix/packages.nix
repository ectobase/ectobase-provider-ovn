# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The Go code. nix/vendor-hash pins its modules.
{ pkgs, rev }:
let
  inherit (pkgs) lib;
in
{
  ectobase-provider-ovn = pkgs.buildGoModule {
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
}
