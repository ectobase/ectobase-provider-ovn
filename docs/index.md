---
icon: lucide/network
title: "Home"
description: "VPCs for the VMs of ectobase, on OVN, with ways in and out. Not released yet."
hide:
  - navigation
  - toc
---

<div class="ectobase-hero" markdown="1">
<div class="ectobase-hero__content" markdown="1">

# VPCs with OVN

A network provider that gives the VMs of [ectobase](https://ectobase.dev) VPCs and subnets with routing, security groups and load
balancers, and with ways in and out. Load balancers for the outside come next.

[Install :material-arrow-right:](install.md){ .md-button .md-button--primary }
[Status and order](status.md){ .md-button }

</div>
<div class="ectobase-hero__logo" markdown="1">

![The logo of ectobase, an octopus in an astronaut's helmet](assets/logo.svg)

</div>
</div>

!!! warning "There is no release yet"

    All of the first table below is built. It was tested in VMs and in a simulator, but not yet
    with VMs of customers on several real hosts. For networks today, take [evpn](https://evpn.ectobase.dev/), which is small
    and a demonstration.

    ectobase itself is a prototype too. [Status and limits](https://ectobase.dev/get-started/status/) says what works.

## What it does

| You get | With |
|---|---|
| **VPCs and subnets** | routing between the subnets of a VPC, and addresses that may overlap with those of another VPC |
| **IPv4 and IPv6** | in each subnet, and one address management for everything that has an address |
| **Security groups** | rules in both directions, by address or by group |
| **Load balancers** | inside a VPC, with health checks |
| **A way out** | for each VPC that asks for it: shared NAT, by the host or from a pool, or public addresses of its own. All others are isolated |
| **A way in** | a public address for a VM, in and out |
| **Moves** | a VM keeps its addresses when it moves, also to another cell and while it runs |

Until the first release:

| You will get | With |
|---|---|
| **Load balancers for the outside** | on a public address |

After the first release:

| You will get | With |
|---|---|
| **Private service connect** | one service of a VPC, offered to another VPC that may have the same addresses |
| **Peering** | two VPCs that do not overlap reach each other as if they were one |
| **Multicast** | between VMs of a subnet |

## Three decisions behind it { #decisions }

- **Every host runs a complete OVN of its own.** No OVN database is shared between hosts. The provider's control plane above
  them knows every VPC, and where every VM is.
- **If the provider is away, running traffic goes on**, because each host has what it needs. New VMs, moves and changes wait.
- **A lost host is cut off by all others**, without its help.

[How it works](how-it-works/index.md) goes on from here, and [Limits](how-it-works/limits.md) says what it does not do.
