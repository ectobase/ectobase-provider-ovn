# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# What `make dev` needs on top: root's shell by SSH, and the directory of dev.sh as /dev-share, read-only.
{ lib, ... }:
{
  networking.hostName = "lab";
  virtualisation.sharedDirectories.dev = { source = "$ECTOBASE_DEV_SHARE"; target = "/dev-share"; };
  # The key is made for each VM, so it is not in the Nix store.
  services.openssh = {
    enable = true;
    authorizedKeysFiles = lib.mkForce [ "/dev-share/key.pub" ];
    settings = { PermitRootLogin = "prohibit-password"; StrictModes = false; UseDns = false; };
  };
  # The key of the host is new at each start, and rsa takes seconds.
  services.openssh.hostKeys = [ { type = "ed25519"; path = "/etc/ssh/ssh_host_ed25519_key"; } ];
  system.stateVersion = "26.11";
}
