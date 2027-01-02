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
| the controller, the API server or the agent | `make test-sim` |
| what talks to OVN, or `nix/lab` | `make test-ovn` |
| a page | `nix run .#docs-serve` to see it, and `nix build .#docs` to check the links |

## Work with a real OVN { #dev }

OVN and Open vSwitch run in a VM, never on your machine. The VM has several hosts as network namespaces, each with an OVN and an Open
vSwitch of its own, as in production. It needs `/dev/kvm` and 4 GB of memory, but no root, disk or cluster.

```sh
nix develop
make dev                                  # half a minute. HOSTS=3 for a third host
make dev-load                             # after a change: seconds. PROG=<name> for one program
make dev-sh CMD='on h1 ovn-nbctl show'    # without CMD: a shell
make dev-stop                             # nothing is left
```

`make dev-load` builds the programs of `cmd/` and `test/ovn/` from your checkout and starts them again, while OVN goes on. If one does not
build, the VM keeps what it has. If one ends at once, you see its log. A change to `nix/lab` itself needs a new VM, except for
`nix/lab/programs`.

In the VM, `on <host> <command>` runs a command on a host, and `lab` lists the rest: what runs, a guest on a host, and how to stop one
program. Each program is a unit of systemd, so `journalctl -u h1-ovn-controller` has its log.

A new program needs a line in `nix/lab/programs`, which says where it runs and with which arguments. A program from nixpkgs, such as
etcd, has to be in the packages of `nix/lab/default.nix` as well.

`make test-ovn` runs the Go tests of `test/ovn` in a new VM, in about 55 minutes, and throws it away. It also checks that they fail when the
OVN of a host is stopped. `RUN=TestPing` runs one test, and `KEEP=1` keeps the log in `bin/test-ovn.log`. `RUN=TestMeasureFlood`
measures how many new flows a host manages, `RUN=TestMeasureGroups` what security groups cost, `RUN=TestMeasureBalancers` what load balancers do, `RUN=TestMeasureWayOut` what the way out does, and `RUN=TestMeasureBlocks` what it costs that VMs get more ports as they need them. No other run does that. `MEASURE_CPUS=8` gives the VM that many CPUs for it. While you write a test,
`make dev-load` and `make dev-sh CMD='ovn.test -test.v'` are faster. CI does not run them.

## The images and the chart { #chart }

Open vSwitch and OVN come from nixpkgs. OVN has one patch, `nix/ovn-zone-limit.patch`, for the images and for the VMs of the tests. It says at its top what it is for and when it can go. If an update of
`flake.lock` brings an OVN that it does not fit, the build of OVN fails.

`make test-chart` checks the chart, and `make test-images` builds the images and starts each once with `--help`. After a change of the
chart, `make chart-golden` writes down what it renders, so that the change is seen in a review.

`make test-install` installs core and the provider from their charts, as a user would, and takes about 5 minutes. It has a VM with a small
Kubernetes (k3s) that is central, the cell and its host in one. All images are in the VM from the start. The test makes a VPC, reserves a public address, waits until
the host is ready, restarts Open vSwitch and the agent, switches the way out on and off, gives the VPC a `NATGateway`, first with the address of the host and then with a public address of its own and the host as the forwarder,
reads the metrics of both programs, and goes through the steps of a restore. It starts no VM of a customer. CI does not run it.

## With VMs of customers on two hosts { #hosts }

`make test-hosts` has all of ectobase in a small Kubernetes over two VMs, and each of them is a host with a kernel of its own. Core, this
provider, Cloud Hypervisor and the local ephemeral disks come from their charts, and the VMs of customers are real, so the machine needs
nested virtualization. It takes about 33 minutes and 9 GB of memory. CI does not run it.

| Part | What it shows |
|---|---|
| `moves` | two VMs in two Subnets of a VPC reach each other over IPv4 and IPv6, before and after one of them moves to the other host and back. A customer with the same addresses reaches neither |
| `groups` | a security group closes a VM to all but the members of another group, over IPv4 and IPv6. It does so while both run, and after a move |
| `restarts` | Open vSwitch, and then OVN with the agent on each host, start again. Pings go on, with at most two seconds lost, and a TCP connection stays open |
| `way-out` | a VPC is isolated until it has a `NATGateway`, and again without it, also beside another one that gets out. With it, VMs of both customers on both hosts reach a third machine, each by the address of its host and ports of its own, and neither a host nor its Kubernetes. When a VM is on the other host, its open connections get a reset, and new ones get out |
| `closed` | a host is lost for core, but its agent runs. The VM starts again on the other host, and the old one, which still runs, is off the network |
| `dropped` | the same without the agent and OVN on the lost host: the other hosts drop what the old VM sends |
| `balancer` | VMs on both hosts are targets of a load balancer. A client gets the same targets from both hosts, over TCP and UDP. Open connections go on when the client or a target is on the other host. Then a host with targets loses its power: they go, and have their places again when they are back |
| `power` | a host loses its power. Its VM starts again on the other host, and the host serves VMs again once it is back. It still knows whose ports were whose, also of a VM that had several blocks |

`make test-hosts RUN="moves power"` runs some of them. It has no live move: the local ephemeral disks do not offer that. [`make test-forwarders`](#forwarders) has some.

So in `balancer`, a move is another VM with the same interface on the other host. `test/carry` in the guests takes the open TCP connections along: the kernel gives out their state and takes
it in again. For the network that is what a live move is, with a host that never saw the connection. It does not show how long the gap is, nor the [help](how-it-works/limits.md#help) of the agent,
as that is only for a move without a stop in between.

## With forwarders and a router { #forwarders }

`make test-forwarders` has the two hosts of above, three forwarders and a router with FRR, each a VM with a kernel of its own. One forwarder is a node of the Kubernetes, with the chart. One is a router
with Podman and one with Docker, both with the file in `deploy/router`. It takes about 55 minutes and 10 GB of memory. CI does not run it.

| Part | What it shows |
|---|---|
| `way` | two customers with the same addresses inside leave by public addresses of their own, with TCP, UDP and ping, IPv4 and IPv6. Large files arrive whole |
| `away` | a forwarder loses its power, comes back, and a third one is new. Then Open vSwitch of the third one is killed and starts again. Open connections from both hosts go on each time, and new ones work |
| `cut` | a forwarder loses its router, then the hosts, then only large packets. It takes back its route by itself each time. With a loss of 10% in each direction, for five minutes, it stays, and the hosts go on sending to it |
| `deaf` | a VM goes, answers for it still come, and another VM gets its ports and asks the same server from the same ports. It gets only its own answers, also while a forwarder hears nothing of all this |
| `restore` | the store is as it was before a VM was there. That VM has no way out any more, and all others go on |
| `own` | a VM has [public addresses of its own](use.md#own), and moves live from host to host while it is asked all the time. Open connections from both sides go on, and the log says for how long new ones had to wait. Then a forwarder is cut off, and somebody outside floods the VM, which a VM of somebody else on the same host does not notice. Last, its host is cut off: the VM starts again on the other one with its addresses, and the old one gets nothing any more |
| `host` | a host loses its power, and its ports stay with it. It comes back, loses its power again and is deleted, and the ports are free after the wait |

`make test-forwarders RUN="away cut"` runs some of them.

The live moves need disks that go along. These VMs have all that they run in memory, so the test lets the provider of the local ephemeral disks offer live moves (`nix/chart/default.nix`), and the
disk starts anew on the other host. Do not do that with a VM that uses its disk.

## With all of ectobase, but no OVN { #sim }

`make test-sim` runs the three programs in [core's simulator](https://ectobase.dev/providers/simulator/): central, two or more cells
and their hosts, with VMs that are not real. Each host has our agent, with a fake in place of OVN and the taps. It needs Nix, about 40
minutes and 8 GB of memory, but no root and no VM. CI does not run it.

| Test | What it shows |
|---|---|
| `TestScenarios`, `TestThreeCells`, `TestFourHosts`, `TestByAddress` | core's own scenarios with a network of ours: starts, moves, lost hosts and cells. At the end nothing of the VMs is left. One does not fit, and those that stop the network provider are skipped: see `leftOut` and `special` in `sim_test.go` |
| `TestCutOff` | the hosts of a cell that is cut off cannot reach us either, and their VMs run on |
| `TestUnrest` | the controller, the API server or an agent dies every few seconds, wherever it is with its work |
| `TestRestore` | a backup that is older than some VMs, put back while they run. Since then one moved, one was cut off with its host, and one is new, on a host that hears of nothing while another VM gets its address |
| `TestWaysOut` | VMs start again, and new ones come in place of others, on hosts with few blocks of ports. Each gets its own block back, or another one after the wait |
| `TestDedicated` | the controller gives VMs ports of public addresses, and the agents of the hosts open and close them. The forwarders are small stand-ins. VMs start, move and go, a host is lost, a forwarder hears of nothing any more, and the store is restored twice. Whoever answers from outside, also late, reaches the VM that asked, or nobody |
| `TestDedicatedScenarios` | core's scenarios of lost, silent and deleted hosts and of lost cells, with public addresses. No port goes to somebody else while its host may still have it |
| `TestDedicatedLeaders` | the controller that leads is stopped in the middle of its work, and goes on once another one leads. It takes no ports from a host |
| `TestOwn`, `TestOwnHostDeleted`, `TestOwnLeaders` | public addresses of single interfaces, in VPCs that are isolated and in such with a `NATGateway` of each type. An address comes and goes while the VM runs, moves with it, follows it away from a host that is lost or deleted, and goes to another VM of the VPC at once. Another VPC gets it only after the last host has closed it, and the wait. Whoever answers from outside reaches a VM of the VPC that has the address, or nobody |
| `TestOutside`, `TestOutsideHostDeleted` | public load balancers, which the API server does not offer yet: these tests have one that does. The agents do not take their addresses yet, so a stand-in does that for each host. Targets join, get ill, leave and move, hosts are lost and deleted, a forwarder and the provider are away, and the store is restored. New connections go to the healthy targets alone, open ones go on, and a packet reaches a target of the VPC that has the address, or nobody |
| `TestWaysGrow` | VMs need many ports now and few then, on hosts that have too few for all, while they move and programs die. Each gets what it needs or is told that there is no more, none of its open connections ends for it, and at the end it has given back all but its first block |

In all of them, no two hosts have the port of one interface or of one address open, unless one of them is cut off, and no agent takes the tap of a VM away
that core did not give back. No block of ports ever has two VMs, or goes to another interface before its wait is over or while a connection by it is open. An interface that comes
back gets a block that waits for it, and at the end all of them are free.

`make test-sim RUN=TestScenarios SCENARIO='host-loss cell-loss'` runs a part. `OVN_RESTORES=3 make test-sim RUN=TestRestoreTimes` measures how long the hosts need
after a restore until they have done what the backup says, three times for each of three cases. No other run does that. In `test/apiserver`, `OVN_HOSTS=1000` gives `TestHostsComeBack`, `TestManyPorts`, `TestManyOwnAddresses` and `TestManyBalancers` the size
that we plan for: all hosts read a restored store at once, and the controller gives out 100,000 pieces of ports, or 10,000 whole addresses. With more hosts, the load balancers stay 1,000. After a failure the logs of our programs and of the
simulator are in a directory that the test names, or in `$ECTOBASE_SIM_LOGS`. `KEEP=1` keeps ours always.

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
