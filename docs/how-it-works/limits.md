---
title: "Limits"
description: "What the first release will not have, how large it can get, and which connections end when a VM moves"
---

# Limits

These are the limits of the design. They come from decisions, and from experiments with OVN 26.09 and Open vSwitch 4.0 in VMs on one
laptop. **Nothing was measured with real hosts yet.**

## What the first release will not have

- **No broadcast**, also not later. ARP, IPv6 neighbours, DHCP and router advertisements are answered on the VM's own host, and all
  else is dropped.
- **No multicast, private service connect or peering.** They [follow](../status.md#order).
- **No NAT from IPv6 to IPv4** (NAT64), no VPN and no flow logs.
- **No encryption between the hosts.** It is a [question of its own](https://github.com/ectobase/ectobase/issues/7) for all
  providers.
- **No offloading to network cards.** The design keeps it possible, but it was not tried.

## Size { #size }

What counts is how many VMs one host knows: those of all VPCs that it has a VM in, with the VPCs that these are peered with. **5,000 is
the planned limit**, with 1,000 hosts.

Measured on one host, with IPv4, IPv6 and 20 security groups:

| VMs that the host knows | Memory for OVN and Open vSwitch | A VM is new, moves or goes | An empty OVN is filled |
|---|---|---|---|
| 5,000 | 1.4 GB | 10 to 15 ms | 6 s |
| 10,000 | 2.6 GB | 20 to 40 ms | 15 s |

The other hosts existed only as entries in its database. At 5,000 VMs, another host that is dropped took 1 to 3 seconds, and one
that is taken in 3 to 8 seconds.

## One VM can disturb the others on its host { #flood }

**A VM that sends very many packets to ever new addresses keeps other VMs on its host from opening connections**, also those in other
VPCs. Connections that are already open go on.

The kernel knows the way of a packet only once Open vSwitch has seen one like it. So the first packet of each new flow goes to
`ovs-vswitchd`, which takes much longer. It has one thread for this for each CPU of the host.

**How much is harmless:** 10,000 new flows a second from one VM. In our measurement with 4, 8 and 14 CPUs, a new flow of
another VM then took 5 ms at most, and none got lost. Your hosts will have other numbers.

**Whom it hits beyond that:** only the VMs whose packets are handled on the same CPU as the flood. There first packets get lost, whoever they
are from. Linux moves the work of a VM between CPUs, so a long flood can reach many VMs in turn. With 8 or more CPUs it took more
than 20,000 a second until others noticed.

**How you see it:** the number after `lost` grows.

```sh
kubectl -n <namespace of the cell> exec daemonset/<release>-openvswitch -c vswitchd -- ovs-appctl dpctl/show
```

`missed` counts the first packets that reached `ovs-vswitchd`, and `lost` those that did not. A few get lost too while `ovs-vswitchd` restarts. The log of `ovs-vswitchd` says `lost packet on
handler` then. To find the VM, look for the port with the most received packets in `ovs-ofctl -O OpenFlow15 dump-ports br-int`.

**What helps:**

- **`ovs-vswitchd` has no limit for memory and CPU** in the chart, and should not get one. A flood makes it grow: in a VM with
  4 CPUs from 8 to 390 MB in the first minute and to 630 MB in the second, and it kept most of that. If it were killed for its memory, all
  VMs of the host would have no new connections until it runs again, and the flood would go on.
- **A limit for packets**, `--vm-packets-per-vcpu` and `--vm-packets-max` of `ectobase-ovn-node`. It is off by default. One that is low enough to
  protect the host, about 10,000 a second for each VM in our measurement, also slows down a normal busy VM. Within the limit, a VM may
  still send every packet to a new address.

Open vSwitch has no setting that limits the new flows of one VM alone.

## What a VM may send { #bandwidth }

**Each interface of a VM may send 1 Gbit/s for each vCPU, and at most 10 Gbit/s.** What is above is dropped. What a VM receives has no
limit. The flags `--vm-bandwidth-per-vcpu` and `--vm-bandwidth-max` of `ectobase-ovn-node` change it, in Mbit/s, and 0 for each vCPU turns it
off. Give all hosts the same values, or a VM gets another limit when it moves.

If a limit does not come into effect, for example as the kernel has no meters, the VM runs without it, and the message in the
host's `HostState` says so.

## Security groups { #groups }

**What large groups cost:** for each rule that names a group, two flows for each address of a member, for each subnet that has a VM on the host. Measured with
5,000 VMs in 10 subnets, IPv4 and IPv6:

| On one host | Flows | Memory for all of OVN |
|---|---|---|
| no groups, 200 VMs here | 65,000 | 1.1 GB |
| 20 groups of 250, each lets in one other, 200 VMs here | 270,000 | 1.5 GB |
| one group with all 5,000, one rule for it, 10 VMs here in 10 subnets | 254,000 | 1.6 GB |

**A VPC may have 200,000 such flows on a host** (`--vpc-group-flows`), with those of its [load balancers](#balancers), as all VPCs share its OVN. What does not fit, the largest groups first, stays
closed, and `Ready` of the `SecurityGroup` says so. A prefix costs next to nothing.

**A right that is taken away** ends open TCP connections at once. For UDP, a connection in which only the other side of the one that opened it still sends goes on
until the one that opened it sends again. After a live move there is [more](#help).

## Load balancers { #balancers }

Every host with a VM of the VPC has all load balancers of the VPC. **For each address and port that is a flow for each target, two for each subnet, and two more.** Measured
on one host with 100 VMs, in a VPC with 5,000 in 10 subnets, with one port, IPv4 and IPv6. The times are for OVN to follow, from the faster of
two runs. Other work ran on the machine, and the slower one took up to twice as long for all, up to 0.6 seconds for one that gets ill, and up to 2 seconds for a new one:

| Load balancers, targets of each | Flows more, on 59,000 | Memory more | All are new | A target gets ill or well | One is new |
|---|---|---|---|---|---|
| 1, 10 | 1,300 | none | 0.9 s | below 0.1 s | 0.3 s |
| 100, 10 | 7,800 | none | 2.3 s | below 0.1 s | 0.2 s |
| 1,000, 10 | 66,000 | 150 MB | 14 s | 0.1 s | 0.8 s |
| 100, 100 | 26,000 | 150 MB | 5.5 s | below 0.1 s | 0.3 s |
| 100, 250 | 56,000 | 160 MB | 11 s | 0.1 s | 0.7 s |

They count for the 200,000 flows of a VPC on a host, together with the [groups](#groups). If a load balancer does not fit, that host refuses all connections to it, and `Ready` says so.

- **A new connection takes longer** until the first answer: 1.3 ms instead of 0.9 in one run, 2.4 instead of 0.8 in another, both on a busy machine. Each one is new to
  the kernel, so its first packet goes to `ovs-vswitchd`, as in a [flood](#flood). How fast data flows after that was not measured.
- **A refused connection costs `ovn-controller` work**, as it writes the answer. It is one program for all VMs of the host, which also answers their DHCP. So for each port of a load balancer, a
  subnet gets at most 1,000 such answers a second on a host. Beyond that a client hears nothing, and tries again. Without this limit, one VM that knocked at a load balancer without targets kept a VM of another VPC
  from its addresses.
- **UDP health checks see little.** A target is ill only if it answers that nothing listens at the port. One that hangs or drops everything counts as healthy.
- **A UDP client that always sends from the same port stays with its target**, also if that is ill or gone, until it was silent for 30 seconds, or 2 minutes if there were answers. To
  the kernel it is one connection.
- **There is no draining.** Take the label away, and the target gets no new connections. Those that it has go on.
- **The health of a VM that restarts at once on the same host may be the old one for a few seconds.** Until then new connections to it may be refused by its own system.

Which connections end:

| What happens | Open connections |
|---|---|
| a target gets ill, or is none any more | go on for as long as it answers |
| a target moves live | go on |
| the client moves live | [go on if the client sends next](#live-move) |
| the host of a target is lost | hang. New ones get to the others once the host is recorded as dropped, and about a second later. Until then those hang too that would get to its targets. A client that tries again gets through then |
| the load balancer goes | end |

## How many connections a VM may have { #connections }

The kernel remembers each open connection of a VM, TCP, UDP and others, in one table for all VMs of a host.

**Each interface of a VM may have 8,000 connections at once for each vCPU, and at most 32,000,** those to the VM among them. At the limit,
new ones fail, and open ones go on. `--vm-connections-per-vcpu` and `--vm-connections-max` of `ectobase-ovn-node` change it, and 0 for each vCPU turns it off: then one VM can
fill the table, and no VM of the host gets a new connection. The agent changes two settings of the host, and puts them back if somebody changes them:

- **The table has at least 1,000,000 places** (`nf_conntrack_max`), which take about 300 MB if they are all in use. A larger one stays. Many VMs together can still fill it.
- **A closed TCP connection keeps its place for 30 seconds** (`nf_conntrack_tcp_timeout_time_wait`), and not for 2 minutes. So 32,000 places are about 1,000
  short connections a second. A shorter time stays.

If that fails, or a limit does not come into effect in the kernel, the VMs go on without it, and the message in the host's `HostState` says so.

**Why not more for each VM?** With a limit, the kernel walks through the VM's connections for each new one. In our measurement a new one took 0.15 ms with 16,000
open ones, 0.4 ms with 32,000 and 1.3 ms with 55,000. Without a limit it took 0.02 ms, whatever the number.

## Inside a subnet { #subnet }

**VMs in one subnet trust each other's IPv6 router and neighbour messages.** A VM can say that it is the router, or that another VM's
link-local address is its own, and the others may believe it. It cannot claim an address that another VM was given, and nothing of this
reaches another subnet or another VPC. Put VMs that do not trust each other into different subnets.

## What a live move ends { #live-move }

In the experiment, the network was away for less than 0.1 seconds. In ectobase's end-to-end test the VM
itself also pauses, while its memory is copied. Until it answered again took 1.7 seconds within a cell and 2.9 seconds between two
cells. That was one run of each, with all hosts on one machine.

Most open connections go on, but not all:

| Connection | After a live move |
|---|---|
| one through a load balancer inside the VPC, and its target moves | goes on |
| one through a load balancer, and the client moves | goes on if the client is the next to send: its new host then chooses the same target. If only the target sends, such as in a **download, it hangs** or is reset, and has to be started again. It also ends if its target got ill or went since it was opened, as the new host then chooses another one |
| any other that the VM opened, and in which only the other side sends, such as a download | goes on with TCP, by [the help](#help). With UDP it hangs until the VM sends again |
| one through private service connect | ends. A new one works at once |
| one through NAT or a public address | should go on, as a gateway host translates it, and that does not move. Not tried |
| any other that a rule allows | goes on |

### The help for open TCP connections { #help }

The new host does not know the open connections of the VM. So for 5 minutes its rules also let the answers of TCP connections through:
packets that begin no connection, and go to a port of a client, from 32768 on. What goes on by that goes on after the 5 minutes too.

The help does not give a right back that you took away before the move: a service on a port below 32768 stays closed for who lost the right to it. For a
VM with `egress` rules, only the answers get in that these rules allow now.

**If something is taken away from the VM, the help ends at once:** a rule that goes or changes, a group that the VM leaves, or a VM that leaves a
group which a rule names. What goes on by the help already stays. A connection that was silent until then may hang.

What stays open:

- **A service of the VM on a port from 32768 on.** If you took away the right to it before the move, an open connection may go on again. It cannot
  if the VM has `egress` rules that do not let it send to that client. To end it for sure, end it in the VM.
- **A connection that went on by the help, or in which only the VM sent after the move, does not end when its rule goes later.** To the new
  host, the other side opened it, or the VM.
- **During the 5 minutes, others can find out that the VM is there,** by a packet to a high port. With `egress` rules, only those can that the
  VM may send to.

What may hang:

- a client that uses a port below 32768
- **a connection to a VM with groups that is silent for the 5 minutes, and in which the VM is the first to send again.** It goes on once the other
  side sends. TCP keepalives help, on either side, if they come more often than every 5 minutes. The default of Linux is 2 hours
- one whose rule finds no more room: the help counts for the flows of a VPC (`--vpc-group-flows`), and comes after all rules.

A host that learns of the move later has a longer gap for what it sends to the VM.

Open connections through a **gateway host** end when that host fails.

## After a VM was cut off { #cut-off }

If a host still runs but does not answer, the other hosts may take packets of a VM's old run for 1 to 3 seconds after its new one may
start, and longer on a host that knows very many VMs. [Cutting off a VM](index.md#cut-off) says why. A host that has lost the provider
keeps its last state until it is back.

## On a host

- **OVN comes in containers of this provider.** The released versions in Ubuntu and Debian are too old: each new VM elsewhere
  made OVN compute everything again.
- **The kernel needs Open vSwitch and Geneve.**
- **A VPC that the host cannot write into its OVN holds up only itself.** That takes a mistake of the provider. The VMs of that VPC
  keep what they have, but for what the provider took back, and nothing new of it gets in effect. New VMs of it do not start there, and
  the message in the host's `HostState` names the VPC. All other VPCs go on.
- **If Open vSwitch refuses what OVN installs, the whole host gets nothing new until that ends.** OVN takes back all of it and tries
  again, for as long as it takes. VMs that run keep their network. The host is not ready, the message in its `HostState` says why, and
  new VMs do not start there. For that, Open vSwitch or its kernel part has to be out of memory, or set up wrongly.
- **It can run next to evpn**, as they use different ports. A cluster network that uses Open vSwitch itself, or Geneve on the same
  port, needs care.
