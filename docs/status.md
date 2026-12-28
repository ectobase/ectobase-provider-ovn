---
title: "Status and order"
description: "What there is today, what was tried, and what is built in which order"
---

# Status and order

**There is nothing to install.** Today this repository has these pages, the tools around the code, and the three programs for
step 2 below: the API server, the controller, and the agent of a host. Together they pass core's scenarios in
[its simulator](contribute.md#sim), with a fake in place of OVN. They were not yet run together on real hosts. There is no release, no
image and no chart.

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

Not tried: network cards that offload, an update from one version of OVN to another, hosts with kernels of their own, and thousands of
real hosts.

## The order { #order }

1. A [model of the cut-off](https://github.com/ectobase/ectobase-provider-ovn/tree/main/models/tla), which checks the rules before there is code. **Done.**
2. VPCs, subnets and addresses, with moves and the cut-off. This is done when it passes the
   [conformance suite](https://ectobase.dev/providers/) and the end-to-end tests that evpn passes.
3. Security groups.
4. Load balancers, NAT and public addresses. **This is the first release.**
5. Private service connect.
6. Peering.
7. Multicast, and offloading to network cards.

There are no dates. [ectobase#9](https://github.com/ectobase/ectobase/issues/9) has the decisions, and is the place for questions and
for what you would need.
