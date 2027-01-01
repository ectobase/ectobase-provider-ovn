---
title: "Status and order"
description: "What there is today, what was tried, and what is built in which order"
---

# Status and order

**There is no release.** You can [build and install](install.md) steps 2 and 3 below: VPCs, subnets and addresses, with moves and the cut-off, security groups, load balancers inside a VPC, and from step 4 the way out, by shared NAT or by public addresses of a VPC, and public addresses of single VMs, in and out.

| Tested | How |
|---|---|
| packets, moves, security groups, load balancers, the way out, the cut-off and restarts, with real OVN and Open vSwitch | hosts as network namespaces in one VM |
| core's scenarios, a restore, and programs that are killed all the time | [core's simulator](contribute.md#sim), with a fake in place of OVN |
| the installation from the chart | [a Kubernetes with one node](contribute.md#chart) |
| VMs of customers, with moves, security groups, a load balancer, the way out, restarts and three ways to lose a host | [two hosts with kernels of their own](contribute.md#hosts), but no live move |
| public addresses of a VPC and of single VMs: live moves, a forwarder or a host without power, one that is cut off, an attack, and a restore, with VMs of customers | [two hosts, three forwarders and a router](contribute.md#forwarders), each with a kernel of its own |
| live moves within a cell and between two cells | ectobase's end-to-end tests, with Cloud Hypervisor and Ceph, on one machine |

## What was tried { #tried }

Six experiments had to show whether the design holds, with OVN 26.09 in disposable VMs, with IPv4 and IPv6. It does.

| Experiment | Result |
|---|---|
| Cutting off a VM or a host | [works](how-it-works/index.md#cut-off), if the agent does not trust OVN's report alone |
| Size | [5,000 VMs](how-it-works/limits.md#size) for each host. The goal of less than 1 GB of memory there was missed: with both families and security groups it is 1.1 to 1.4 GB |
| Live move | [less than 0.1 seconds](how-it-works/limits.md#live-move) without a network, and nearly all connections go on |
| Restart | no gap, if it is done in the right order |
| Private service connect | works on the host of the consumer, without a gateway |
| Peering and multicast | both work. Multicast needs the help of the agents, as OVN's own way does not reach VMs on other hosts |

Not tried: network cards that offload, an update from one version of OVN to another, and thousands of real hosts.

## The order { #order }

1. A [model of the cut-off](https://github.com/ectobase/ectobase-provider-ovn/tree/main/models/tla), which checks the rules before there is code. **Done.**
2. VPCs, subnets and addresses, with moves and the cut-off. This is done when it passes the
   [conformance suite](https://ectobase.dev/providers/) and the end-to-end tests that evpn passes. **Built. The first
   end-to-end tests pass, those of the live move among them.**
3. Security groups, with a limit for the connections of a VM. **Built.** Not tried: network cards that track connections themselves.
4. Load balancers inside a VPC. **Built.** The way out for VPCs with a `NATGateway`: [shared NAT by the host](install.md#way-out). **Built.** With forwarders, [public addresses](use.md#dedicated) of a VPC, and [shared NAT from a pool](install.md#shared-pool). **Built.** Not tried: real network
   cards, routers other than Linux, and hosts or forwarders with real traffic. [A public address for a VM](use.md#own), in and out. **Built.** Then load balancers for the outside. **This is the first release.**
5. Private service connect.
6. Peering.
7. Multicast, and offloading to network cards.

There are no dates. [ectobase#9](https://github.com/ectobase/ectobase/issues/9) has the decisions, and is the place for questions and
for what you would need.
