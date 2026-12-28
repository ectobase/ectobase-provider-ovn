---
icon: lucide/network
title: "Home"
description: "VPCs for the VMs of ectobase, on OVN. Designed and tried out, and not built yet."
hide:
  - navigation
  - toc
---

<div class="ectobase-hero" markdown="1">
<div class="ectobase-hero__content" markdown="1">

# VPCs with OVN

A network provider that will give the VMs of [ectobase](https://ectobase.dev) full VPCs: subnets with routing, security
groups, load balancers, and a way in and out.

[How it will work :material-arrow-right:](how-it-works/index.md){ .md-button .md-button--primary }
[Status and order](status.md){ .md-button }

</div>
<div class="ectobase-hero__logo" markdown="1">

![The logo of ectobase, an octopus in an astronaut's helmet](assets/logo.svg)

</div>
</div>

!!! warning "There is nothing to install yet"

    The design is decided, and its open questions were tried out with OVN. The code begins now. So these pages say what is
    planned, and what the experiments showed. For networks today, take [evpn](https://evpn.ectobase.dev/), which is small and
    a demonstration.

    ectobase itself is a prototype too. [Status and limits](https://ectobase.dev/get-started/status/) says what works.

## What it will do

| You will get | With |
|---|---|
| **VPCs and subnets** | routing between the subnets of a VPC, and addresses that may overlap with those of another VPC |
| **IPv4 and IPv6** | from the start, and one address management for everything that has an address |
| **Security groups** | rules in both directions, by address or by group |
| **Load balancers** | inside a VPC, or on a public address, with health checks |
| **In and out** | a shared way out (NAT), and public addresses |
| **Moves** | a VM keeps its addresses when it moves, also to another cell and while it runs |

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

[How it will work](how-it-works/index.md) goes on from here, and [Limits](how-it-works/limits.md) says what it will not do.
