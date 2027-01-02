---
title: "Limits"
description: "What the first release will not have, how large it can get, and which connections end when a VM moves"
---

# Limits

These are the limits of the design. They come from decisions, and from experiments with OVN 26.09 and Open vSwitch 4.0 in VMs on one
laptop. **Nothing was measured with real hosts yet.** Our image has OVN 26.09 with
[one patch](https://github.com/ectobase/ectobase-provider-ovn/blob/main/nix/ovn-zone-limit.patch), for the [limit of connections](#connections).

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

### For the outside { #public-balancers }

The API server does not offer these yet. The controller has them, and with it these limits:

- **A target that leaves keeps its open connections for `drainSeconds`**, 300 by default, but at most 250 that are leaving are kept. If more leave within that time, such as when a large group is replaced twice, those that
  left first are dropped first, and their connections end. A new target never waits for that.
- **The address of a load balancer that is deleted is free ten minutes after the last host closed it**, also for another load balancer of the same VPC. Until a lost host is back or you [remove it](../operate.md#remove-host), that is not so.
  A new one with the same name gets another address at once, unless it names the `IPAddress`.
- **If all forwarders restart one after the other**, they have forgotten which connection is at which target. Of those that are older than the last change of the targets, about one of n ends, with n targets. So change no targets while you update them.
- **After a restore** nothing gets to the targets until the forwarders have read the new numbers of the hosts. In tests without packets that was 50 ms.

How fast the controller is was measured with the programs on one machine, 50 hosts that are not real, and 1,000 load balancers with two targets each, the slower of two runs:

| What happens | Until the hosts and forwarders are told |
|---|---|
| all 1,000 are made at once | 4.8 s for the last one |
| one target leaves, or comes back | 11 ms at most, of 50 each |
| a host with 50 targets is recorded as lost | 88 ms for the last one |
| another controller leads | 0.6 s |

## How many connections a VM may have { #connections }

The kernel remembers each open connection of a VM, TCP, UDP and others, in one table for all VMs of a host.

**Each interface of a VM may have 8,000 connections at once for each vCPU, and at most 32,000,** those to the VM among them, and those from outside to its [public address](#own) too. At the limit,
new ones fail, and open ones go on. `--vm-connections-per-vcpu` and `--vm-connections-max` of `ectobase-ovn-node` change it, and 0 for each vCPU turns it off: then one VM can
fill the table, and no VM of the host gets a new connection. The agent changes three settings of the host. The first two it puts back if somebody changes them:

- **The table has at least 1,000,000 places** (`nf_conntrack_max`), which take about 300 MB if they are all in use. A larger one stays. Many VMs together can still fill it, and so can an attack on a [public address](#own).
  Then the kernel makes room by throwing out connections that are not established yet, and the others go on. A new connection may need a second try, one second later: 4 of 6,000 did in
  our measurement, with an attack of 35,000 packets a second. [A metric](../operate.md#own-metrics) says how full it is.
- **A closed TCP connection keeps its place for 30 seconds** (`nf_conntrack_tcp_timeout_time_wait`), and not for 2 minutes. So 32,000 places are about 1,000
  short connections a second. A shorter time stays.
- **The table has at least 1,000,000 buckets** (`nf_conntrack_buckets`), 8 MB that are always taken. With fewer, each packet takes longer the fuller the table is. With 800,000 connections, one CPU did 360,000 packets a second, 250,000 with the 262,144 buckets that Linux takes above 4 GB of memory, and 95,000 with the 65,536 of a smaller machine. With 20,000 connections there was no difference. A larger number stays. The agent looks at this one only when it starts, as all packets wait while the kernel moves the connections. With 765,000 of them that was 0.2 seconds, and about a quarter of the packets in that time got lost. With `net.netfilter.nf_conntrack_buckets` set before, it does not happen. If the agent may not change it, it says so in its log, and all goes on.

If another of them fails, or a limit does not come into effect in the kernel, the VMs go on without it, and the message in the host's `HostState` says so.

The limits need the OVN of our image. An OVN 24.09 or later without our patch can set and remove the limit of a VM some thousand times a second, without an end, once a VM
comes at the moment another one goes. That takes almost two cores of the host.

**Why not more for each VM?** With a limit, the kernel walks through the VM's connections for each new one. In our measurement a new one took 0.15 ms with 16,000
open ones, 0.4 ms with 32,000 and 1.3 ms with 55,000. Without a limit it took 0.02 ms, whatever the number.

## The way out { #way-out }

This is about shared NAT by the host. Most of it holds for public addresses too, and [what differs there](#dedicated) comes after it. [How many VMs get out](../install.md#way-out) is a question of ports. Beyond that:

- **It is for a whole VPC.** A [`NATGateway`](../use.md#way-out) lets all its subnets out. To keep single VMs in, use [`egress`](../use.md#groups) of a security group.
- **Which address a VM has outside is not fixed**, and several VMs share it. A VPC can have [addresses of its own](#dedicated), and [so can a single VM](#own).
- **What gets out:** TCP, UDP and ping. No other protocols. FTP and others that name an address inside their data do not work.
- **If VPCs on one host have different MTUs**, a VM in one with a smaller MTU may not get large answers by UDP: those that come from outside in parts which are too large for its VPC. The user sees names that do not resolve, mostly with DNSSEC, while others do.
  Give all VPCs the same MTU, or take a DNS server that answers by TCP when an answer is too large. TCP and answers in one packet are not affected.
- **Nothing of it is offloaded to a network card.** The kernel of the host translates each packet, also if a card could take the traffic inside a VPC.
- **A port is looked for by chance**, more often where more are free. With more than nine tenths of its ports in use for one destination, a new connection of a VM may get none, though there is one. Most programs try again.
  So a VM gets more from the half on.
- **More ports come within about a second**, as the agent looks each half second at who opens many connections. On a host with 200,000 connections on which many VMs are busy all the time it can take 3 seconds. Until then a new
  connection beyond the ports that the VM has gets no answer, and most programs ask again after a second.
- **With public addresses, answers to new ports get in a moment later**, as the forwarders have to hear of them too. With 3,000 blocks in use that took 0.2 to 0.3 seconds, with 100,000 about 0.9 and at most 1.9. A first answer that comes sooner is lost.
- **A VM has several blocks of ports, and may leave by several addresses** of its host, if that has more than one. A server sees them by chance.
- **Ports go back only once they are empty.** A block with one TCP connection that stays open for days stays with the VM.
- **What is missing is looked at every 10 seconds.** A shorter time without a port is not reported.
- **UDP to port 53 gives its port back after 5 seconds**, as a DNS client uses a new one for each question.
- **Each connection to the outside takes three places** in [the host's table](#connections): one for OVN, and two for the translation, which is done in two steps. With a public address it is one step, and so two places.

### Who gets the ports of a VM that is gone { #wait }

Its connections are ended first. Then the ports are kept from everybody for ten minutes, as an answer may still come from outside, and must not reach another VM, also not one
of the same VPC. Only the same interface gets them back at once, for example when its VM starts again. All others get the lowest block that is free, so that large ones stay whole. So [plan some room](../install.md#way-out)
for new VMs. The same ten minutes are for a block that a running VM gives back. Three cases differ:

- **After a restart of the host** all waits begin anew, as nobody knows for how long it was off.
- **During a restore** of the provider's etcd no wait ends, until the host has read everything anew.
- **A VM that starts again** has as many ports as each new one. The others that it had wait for it, and it gets them back first when it needs more.

An answer that comes after more than ten minutes may reach the next VM with these ports, if that asks the same destination from the same port. And if you give the `NetworkInterface` of a VM to another VM, that one gets
its ports at once too, as it gets its addresses.

### What ends connections to the outside { #ends }

[When something fails](../operate.md#way-out-fails) says for how long, and who mends it.

| What happens | Open connections |
|---|---|
| the VM moves, also live, or starts elsewhere | end. If the VM sends, TCP gets a reset. If it only listens, it hears nothing |
| the agent, OVN or Open vSwitch starts again | go on |
| the provider is away | go on |
| its etcd is [restored](../operate.md#restore) | go on, if the backup has the network of the VM and the `NATGateway`. By forwarders they [stand still for about a minute](../operate.md#restore-forwarders) first |
| a security group takes the right away | end, [as inside the VPC](#groups) |
| the host is lost or starts again | end |
| the `NATGateway` is deleted | end. They go on if it is `Shared`, and the next one of the VPC is too |
| `nat.enabled` is switched off, or the host loses the address | those by the address of the host end |
| shared NAT [goes over to a pool or back](../install.md#shared-pool-change), or to another pool, or a pool loses a range | go on, if `nat.enabled` stays on |

### What it costs { #costs }

Measured with `RUN=TestMeasureWayOut` in one VM with 4 CPUs on a laptop, with other work beside it. All hosts and the outside shared **one kernel**, so real hosts and cards may
differ a lot. **With a kernel for each host, nothing of this was measured.**

| Measured, one kernel | To the outside | Same host, inside the VPC | Another host, inside the VPC |
|---|---|---|---|
| one TCP connection, IPv4 | 26 to 27 Gbit/s | 35 to 40 Gbit/s | 25 to 26 Gbit/s |
| one TCP connection, IPv6 | 25 to 26 Gbit/s | 34 to 38 Gbit/s | 24 to 25 Gbit/s |
| a new TCP connection, IPv4: median, slowest of 100 | 62 µs, 193 µs | 48 µs, 151 µs | 68 µs, 299 µs |
| a new TCP connection, IPv6: median, slowest of 100 | 68 µs, 164 µs | 50 µs, 115 µs | 68 µs, 196 µs |

- **Connections to one destination:** all 1,024 of a block, and 1,024 more to the next destination. The first attempt that failed was number 936 to 997.

What it costs that a VM gets more ports as it needs them, measured with `RUN=TestMeasureBlocks` in the same way, twice: 1,000 interfaces with IPv4 and IPv6 on one host, with five blocks of ports each.

| Entries in the host's table | 3,000 | 54,000 | 203,000 |
|---|---|---|---|
| who opens many connections, each half second | 0.06 and 0.3 ms | 0.07 and 0.3 ms | 0.06 and 0.3 ms |
| count those of one VM, only when it opens many | 9 ms | 17 ms | 40 ms |
| count those of four VMs | 33 ms | 67 ms | 154 ms |
| count all, each 10 seconds | 21 and 23 ms | 0.17 and 0.22 s | 0.6 and 0.7 s |
| close a block of a VM | 70 and 84 ms | 0.15 s | 0.2 s |

The agent spends a sixth of the time on that at most: if it takes long, it looks less often. All rules were written in 0.3 and 0.8 s, and a change of one VM in about 20 ms. In the first run, a new connection took 94 µs, and 79 µs with one VM on the host. The second one,
with a slower clock in the VM, showed no difference.
- **Memory:** 60 to 80 MB for 100,000 connections to the outside.

## Public addresses of a VPC { #dedicated }

This is for the type `Dedicated`, and for [shared NAT from a pool](../install.md#shared-pool). What [the way out](#way-out) says of protocols, of ports and of silent connections holds here too. Beyond that:

- **Only the way out of a whole VPC.** Nobody outside can open a connection. For that, give a single VM [an address of its own](#own).
- **The ports of an address are for all hosts together**, 64,512 for each family. Nothing is added by itself when they are full, but for shared NAT from a pool, for which the next address comes from the pool.
- **No new ports while the provider is away.** VMs keep those that they have. Once the provider is back, a host hears of what is new within a minute, of ports and of a new VM: after 23 and 51 seconds in two runs. If a VM starts before that, it has no network until then. With shared NAT by the host, VMs that run get more meanwhile, as the host gives them out itself.
- **A host that is lost keeps its ports** until it is back or [you remove it](../operate.md#remove-host), however long that takes. Nobody can know whether it still runs.
- **A host that does not reach one forwarder, which all others reach,** loses the answers that your router sends by that one. The host sends nothing by it, but cannot keep your router from it. An alert says so.
- **A forwarder that announces and passes nothing on** takes its part of all packets with it. It looks at its router, at hosts, at OVN and at whether its flows are there, but not at a kernel that is broken in another way.
- **A router of yours that goes on announcing and passes nothing on** is up to you. A forwarder sees only whether its next router answers.
- **A packet in parts** gets through only if all parts reach the same forwarder. That is up to your router.
- **An answer later than ten minutes** may reach the next VM with the port, if that one asks the same destination. That VM may be another one of the same VPC, or, if the address was given back, of another customer. With shared NAT, by the host or from a pool, it may always be one of another customer.
- **After a restore** there are [three cases](../operate.md#restore-forwarders) in which an answer can reach the wrong VM.
- **Pings of an address that several VMs share** work up to the size of one packet. Larger ones get no answer. And there is [a limit in each forwarder](../operate.md#forwarder-icmp).
- **Containers on the machine of a forwarder do not reach public addresses of VMs**, if they leave by the address of the machine, as with Docker and most networks of Kubernetes. Linux keeps no connections for these addresses, or a flood from outside would fill its table. The machine itself reaches them, and so do its VMs if it is a host too. Who needs it for containers gives the forwarders machines of their own.
- **What a forwarder needs:** about 0.2 GB of memory for Open vSwitch with 5,000 pieces of ports, and up to 2 GB with 100,000 that are all in use at once. With that many, also [CPUs that the packets leave free](../operate.md#forwarder-cpus).
- **Nothing is offloaded to a network card**, neither on the host nor on the forwarder.

## A public address of one VM { #own }

[How to give a VM one](../use.md#own) has what every user should know. Beyond that:

- **One of each family for each interface**, and no load balancer can have one yet.
- **Each connection takes two places** in [the host's table](#connections), as with the other ways out. There is no limit for new connections in a second. In an attack, the VM's own limit of connections is used up first, and the other VMs of the host go on. An attack that is more than your links carry hits all behind them, and only your network can stop it.
- **The ports that the VM had before**, by shared NAT or of a `NATGateway`, take no new connections while it has the address, and go back once they are empty.
- **The host is no hop in a traceroute**, in neither direction. From outside the way ends at the forwarder, and then the VM answers.
- **A forwarder that is cut off from the provider** goes by what it knows. What it sends to an address that came or moved since then is lost, until it hears again or you take it out. It never gets to another VPC.

**Who can get what is for somebody else:**

| What | Who gets it |
|---|---|
| an address goes to another customer, and somebody outside still sends to it | the new owner. No wait changes that, a new entry in DNS does |
| the same by a [restore](../operate.md#restore): the address was given out, or moved, after the backup | who has it in the backup, or whoever gets it next |
| an address goes to another VM of the same VPC, which needs no wait | the second VM gets late packets for the first |
| a host was cut off and its VM still runs, and a forwarder did not hear that yet | that VM, for a short time. What it sends gets out by this forwarder too. If the address went to another VM of the VPC meanwhile, the old one still gets packets for it. It is never a VM of another VPC |
| you [delete a host](../operate.md#remove-host) that still runs, a forwarder hears nothing of it for more than ten minutes, and then the address has a new owner | the VM on that host. So a host has to be off before you delete it |
| [after a restore](../operate.md#restore-forwarders), a forwarder has the old state for more than 30 seconds, and the old host does not hear of it either | the VM that had the address before |

### What a live move does to it { #own-move }

| Connection by the public address | After a live move |
|---|---|
| TCP that is open, from either side | goes on, whoever sends first |
| **TCP on which nothing was sent since the move, and one side ends it** | the other side may not hear that, [as inside a VPC](#live-move) |
| new ones from outside | wait until the VM's port on the new host is open, which can be [some seconds after the VM goes on](#live-move). The forwarders did not add to that, also when one of them was cut off |
| UDP from outside | goes on, but is a new connection for the security groups: if you took the right to it away since it began, it ends |
| ping | goes on |

The forwarders hear of the switch, and send to the new host once they have written that. They write changes that come close together at once, so it takes longer while others get ports or move. In 40 moves beside 5 other changes a second, packets still went to the old host for 0.2 to 0.3 seconds, and for 0.9 at most. In 20 moves with nothing beside them it was 0.05 at most. Measured with 3,000 port blocks in a small VM on a laptop. What goes to the old host is lost, and TCP sends it again.

## Public addresses { #public }

- **A [`NATGateway`](../use.md#dedicated) and [single VMs](../use.md#own) use them**, no load balancer yet.
- **There is no limit for a namespace.** Whoever may use a [pool](../operate.md#pools) can take all of it. A `ResourceQuota` for
  `count/ipaddresses.ovn.ectobase.dev` does not help: central passes these requests on to the provider's API server, which knows no quotas. With a limit of 1, we got a second address.
- **A free address may go to anybody who may use the pool**, once every host has said that it read that it was given back. That takes up to about a minute. If VMs used it, it takes ten minutes more. Whoever still sends to it from outside then
  reaches the next owner.
- **Nobody checks that the ranges are yours**, or that they are used nowhere else.

## Inside a subnet { #subnet }

**VMs in one subnet trust each other's IPv6 router and neighbour messages.** A VM can say that it is the router, or that another VM's
link-local address is its own, and the others may believe it. It cannot claim an address that another VM was given, and nothing of this
reaches another subnet or another VPC. Put VMs that do not trust each other into different subnets.

**A running VM does not hear of another IPv6 [DNS server](../use.md#dns)** until its DHCPv6 client asks for a new lease. OVN 26.09 gives out IPv6 addresses for
ever, and does not answer a client that renews one. Seen with dhcpcd: without a stored lease it gets the new servers when it starts. With one it only has OVN confirm the lease, and keeps the old servers. IPv4 addresses are
for an hour, and clients renew them after half of it.

## What a live move ends { #live-move }

In the experiment, the network was away for less than 0.1 seconds. In ectobase's end-to-end test the VM
itself also pauses, while its memory is copied. Until it answered again took 1.7 seconds within a cell and 2.9 seconds between two
cells. That was one run of each, with all hosts on one machine. In `make test-forwarders`, whose hosts are VMs themselves, it
was 5 to 8 seconds by the way between two cells. A part of that is ours: the VM already goes on while its port on the new host is still closed, in these tests for up to 4 seconds.
What it sends meanwhile is lost, and TCP sends it again. [ectobase#116](https://github.com/ectobase/ectobase/issues/116) is about making it shorter.

Most open connections go on, but not all:

| Connection | After a live move |
|---|---|
| one through a load balancer inside the VPC, and its target moves | goes on |
| one through a load balancer, and the client moves | goes on if the client is the next to send: its new host then chooses the same target. If only the target sends, such as in a **download, it hangs** or is reset, and has to be started again. It also ends if its target got ill or went since it was opened, as the new host then chooses another one |
| any other that the VM opened, and in which only the other side sends, such as a download | goes on with TCP, by [the help](#help). With UDP it hangs until the VM sends again |
| one through private service connect | ends. A new one works at once |
| one to the [outside](#way-out), by a `NATGateway` | ends. The new host has another address, or other ports |
| one by [a public address of the VM](#own-move), to or from the outside | goes on |
| any that was silent since the move, and then one side ends it | the other side may not hear it. It takes the connection for open until it sends something, or until its keepalive gets no answer. A keepalive in the program every few minutes helps. The default of Linux is 2 hours |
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
