# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The groups of hack/ci.sh in this repository: NAME WHEN MINUTES DESCRIPTION. A draft pull request
# runs those with draft. A ready one and main run those with ready too. Once a week main runs all,
# those with weekly too. After the minutes the job is stopped.
# shellcheck disable=SC2034 # hack/ci.sh reads it
groups='
lint         draft  30  linters, workflows, scripts
generated    ready  30  go.mod, go.sum and the vendor hash are current
nix          ready  30  documentation, images and chart build with Nix, and each image starts
govulncheck  ready  20  known vulnerabilities that the Go code calls
unit         ready  20  every Go test
'

# Instead of the one in hack/ci.sh: nothing is released yet, and the release pull request, which
# raises the version, fails here.
run_nix() {
  if [ "$(cat version.txt)" != 0.0.0 ]; then say "there is nothing to release yet"; return 1; fi
  nix build --no-link --print-build-logs .#ectobase-provider-ovn .#docs .#checks.x86_64-linux.chart
  make test-images
}
