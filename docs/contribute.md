---
title: "Contribute"
description: "Build and test the provider, and where the rules for a change are"
---

# Contribute

The rules are those of ectobase: [Conventions](https://ectobase.dev/contribute/conventions/),
[Testing](https://ectobase.dev/contribute/testing/), [Continuous integration](https://ectobase.dev/contribute/ci/) and
[Dependencies](https://ectobase.dev/contribute/dependencies/). This page has what is different here.

The code is only beginning, so please [open an issue](https://github.com/ectobase/ectobase-provider-ovn/issues) before you write a
pull request. What is planned is in [Status and order](status.md).

## Build and test

[Nix](https://nixos.org/download/) brings every tool:

```sh
nix develop
make build lint test
```

`make ci` lists what CI runs, and `make ci GROUP=<name>` runs a group as CI does. Every group runs on each pull request that is ready
for review.

| You changed | Run |
|---|---|
| `go.mod` | `make generated` |
| a page | `nix run .#docs-serve` to see it, and `nix build .#docs` to check the links |

## Follow core { #follow-core }

The workflow `bump-core` opens a pull request that moves [core](https://github.com/ectobase/ectobase), at once when core is
released, and each Monday to its newest commit. There is one such pull request, and a newer run updates it. By hand:

```sh
make bump-core generated REV=<a commit of core>
```

This changes `go.mod` and the flake's input together. To build against a checkout of core beside this one, run
`make dev-workspace` ([Work across the repositories](https://ectobase.dev/contribute/repositories/)).

## Releases { #releases }

There is none before there is something to install. The release pull request may be open before that, as the workflow is the same as in
the other providers. The group `nix` fails on it as long as there is no image.
