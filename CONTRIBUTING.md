# Contributing

Questions, ideas and bug reports are welcome. The code is only beginning, so please open an issue before you write a pull request. What is planned is in [Status and order](https://ovn.ectobase.dev/status/).

You need Linux on x86-64 and [Nix](https://nixos.org/download/) with flakes. The development shell has every tool:

```sh
nix develop
make build lint test
make ci                  # lists what CI runs
make ci GROUP=unit       # runs one group of it
```

This provider follows the rules of [ectobase](https://ectobase.dev/contribute/). In short:

- The title of a pull request is a [Conventional Commit](https://www.conventionalcommits.org/).
- Sign off every commit with `git commit -s`. With it you certify the [Developer Certificate of Origin](https://developercertificate.org/). The sign-off names the author of the commit and is its only trailer.
- Sign every commit with a GPG or SSH key. [Conventions](https://ectobase.dev/contribute/conventions/#signed-commits) has the settings.
- You may write a change with the help of an AI tool. The person who signs it off answers for it, like for any other change.
- Report a vulnerability [privately](SECURITY.md), not in an issue.

This repository is licensed under the [Apache License 2.0](LICENSE), and so is every contribution.
