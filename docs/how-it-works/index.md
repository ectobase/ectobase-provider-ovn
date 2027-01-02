---
title: "How it works"
description: "An OVN on every host, one control plane above them, and how a VM is cut off"
---

# How it works

!!! note "Not all of it is built"

    VPCs, subnets, security groups, load balancers inside a VPC, the ways out, public addresses of VMs, moves and the cut-off are. Load balancers for the outside are planned. "Tried" means an experiment with OVN alone,
    in VMs on one laptop. [Status and order](../status.md) says what comes when.

**Every host runs a complete OVN of its own**: the databases, `northd`, `ovn-controller` and Open vSwitch. They know nothing of
each other. What joins them is the control plane of this provider.

```mermaid
flowchart TB
  u["user"]:::neutral --> k["central's API"]:::central
  subgraph central
    k --> api["API server<br/>of the provider"]:::central
    api --- e[("its own etcd")]:::central
    ctl["controller"]:::central --> api
  end
  c["cells: which VM<br/>is on which host"]:::cell --> ctl
  subgraph host
    ag["agent"]:::cell --> nb["OVN and<br/>Open vSwitch"]:::cell
    nb --- vm["VMs"]:::host
  end
  api -- "the state of its VPCs" --> ag
  classDef central fill:#FFE4D0,stroke:#D95F0E,color:#042D31
  classDef cell fill:#CFF1EC,stroke:#0D8A88,color:#042D31
  classDef host fill:#DCE9F5,stroke:#3F6E9A,color:#042D31
  classDef neutral fill:#EEF3F3,stroke:#647F84,color:#042D31
```

| Part | What it does |
|---|---|
| API server | serves the VPCs, subnets, security groups, load balancers and NAT gateways to users through central's API, and the state of the network to the hosts directly |
| controller | gives out addresses, of subnets and of the operator's pools, records where each VM is, and which targets a load balancer has |
| agent | watches the state of the VPCs of its host, and writes it into the local OVN |
| forwarder | the agent on a machine at the edge, for VPCs and VMs with [public addresses of their own](#gateways) |

A host reads only what concerns it: the VPCs that it has a VM in, their peers, and the list of all hosts. It knows every VM of these
VPCs, so it asks nobody for each packet.

What never changes for a VM, such as its addresses, comes with its attachment, through ectobase. Everything else is watched. So a
changed rule is one small change, and not one for each VM.

## Security groups { #groups }

The rules are in effect on the host of the VM that they protect or limit, before a packet gets to it or leaves it. OVN does it, with the kernel's memory of
connections: so answers need no rule. A host has the rules of a group only if it has a VM in it, and the addresses of a group only if one of these rules
names it. What no rule allows is dropped by a rule of its own.

A port and its rules come in one step, and closed. So a VM never runs without its groups, also not after a move.

## Load balancers inside a VPC { #balancers }

There is no machine in the middle: **the host of the client chooses the target**, in its own OVN, and sends each packet straight there.

```mermaid
flowchart LR
  ctl["controller"]:::central -- "targets, their places,<br/>who is healthy" --> h1
  ctl -- "the same" --> h2
  h2 -- "changes of health" --> ctl
  subgraph h1["host of the client"]
    c["client"]:::host --> o["OVN chooses"]:::cell
  end
  subgraph h2["host of the target"]
    k["OVN checks"]:::cell --> t["target"]:::host
  end
  o --> t
  classDef central fill:#FFE4D0,stroke:#D95F0E,color:#042D31
  classDef cell fill:#CFF1EC,stroke:#0D8A88,color:#042D31
  classDef host fill:#DCE9F5,stroke:#3F6E9A,color:#042D31
```

- **All hosts choose alike.** The controller gives each target a place in a list, and all hosts have the same list. A host computes the place from the
  addresses and ports of a connection. So a client that moves with an open connection gets the same target on its new host.
- **A place is kept**, in the record of the provider, over restarts. A restore brings back the places of the backup. If a target goes or gets ill, others fill its place until it is back or a new one takes it.
  Only the connections of that place are chosen anew. If more than half of the places are free, the last target takes one of them, so that the list does not stay long for ever.
- **Only the host of a target checks it**, however many clients there are, and reports only changes. What it says counts only for the run of the VM that it checked. If the host is
  recorded as dropped, its targets count as ill. If the provider is away, the last state stays.
- **The checks come from an address of their own**, one for each subnet with targets. It is there as the `IPAddress` `<subnet>.health.ipv4` or `.ipv6`, and goes with the subnet.

## When something is away { #away }

| Away | Goes on | Waits |
|---|---|---|
| central's API | all traffic, and the starts and moves that a cell does alone | changes by users |
| the whole provider | running traffic | new VMs, moves, cutting off, changed rules, a target that gets ill or well, the failover of a gateway |
| the agent on a host | the traffic of the host | changes on this host |
| a host | – | its VMs, until they have been cut off and start elsewhere |

Restarts of all of OVN on a host were tried with 5,000 known VMs, and no connection was lost. For that, Open vSwitch has to be held for
about 2 seconds, until its flows are back. New connections wait for up to 3 seconds. New is
also one that had no second answer yet when Open vSwitch stopped. If two hosts restart one after the other, a new connection between them
waits for both. An update from one version to another was not tried.

## Cutting off a VM { #cut-off }

Before a VM starts again on another host, its old run must have no way into the network any more. ectobase calls that a
[Fence](https://ectobase.dev/how-it-works/failure/). It has two steps:

```mermaid
flowchart TB
  f["the old run has to go"]:::central --> q{"does its host<br/>confirm in time?"}:::neutral
  q -- "yes" --> a["the host has closed<br/>the port of this VM"]:::cell
  q -- "no" --> b["it is recorded that all others<br/>drop the whole host"]:::cell
  a --> d["cut off"]:::central
  b --> d
  classDef central fill:#FFE4D0,stroke:#D95F0E,color:#042D31
  classDef cell fill:#CFF1EC,stroke:#0D8A88,color:#042D31
  classDef neutral fill:#EEF3F3,stroke:#647F84,color:#042D31
```

1. **Its own host closes the port.** Only this VM is hit. In the experiment it was silent 4 milliseconds after its tap went down, with all its
   open connections.
2. **If the host does not confirm, all others drop it.** They take it out of their list of hosts, so nobody sends to it, and what
   comes from it is thrown away. This hits every VM on that host. Of some 5,000 packets that a dropped host still sent, none
   reached a VM.

The Fence is over once the host confirmed, or once the provider has recorded that it is dropped. **Nobody waits until every other host has
applied that**, as one slow host of many would hold up the VM's new start. So there is a gap: if the old host still runs but does not
answer, the others take packets of the old run until each has dropped it, 1 to 3 seconds in the experiment. If the old host confirmed, or is really gone, there is none.

A host that is back first closes what it has to close. Then the others take it in again.

OVN reports a change as done while the kernel still has old flows: up to 1,600 packets came after that report. So the agent also
waits until Open vSwitch has gone through these.

## In and out { #gateways }

**Out, by an address of the host** ([shared NAT by the host](../install.md#way-out)): the host of the VM translates by itself, and nothing in the middle can fail. A VPC is isolated until it has a
[`NATGateway`](../use.md#way-out). The hosts learn that with the rest of the state of the VPC, as one word.

```mermaid
flowchart LR
  subgraph host
    vm["VM"]:::host --> o["OVN<br/>security groups"]:::cell
    o -- "one port for<br/>each VPC" --> b["Open vSwitch<br/>gives each VM<br/>an address of its own"]:::cell
    b --> l["nftables<br/>translates"]:::cell
  end
  l -- "an address of the host,<br/>a port of this VM" --> out["outside"]:::neutral
  classDef cell fill:#CFF1EC,stroke:#0D8A88,color:#042D31
  classDef host fill:#DCE9F5,stroke:#3F6E9A,color:#042D31
  classDef neutral fill:#EEF3F3,stroke:#647F84,color:#042D31
```

- **It is translated in two steps.** Two VPCs may have the same addresses, and Linux could not tell them apart. So Open vSwitch, which knows the port of the VPC, first gives each VM an address that only this host has. From there on
  a packet says by itself whose it is, whatever the rules of others do with it. Then Linux translates that to an address of the host, as only Linux knows which ports the host itself has in use.
- **An isolated VPC has nothing of this on the host**: no port, no flow, no rule and no block of ports. If its `NATGateway` goes, all of it goes, and its connections too. A host that was told nothing, or a
  word that it does not know, takes the VPC for isolated.
- **Each interface has blocks of ports of its own**, and nobody else uses these. So the port of an answer says whose it is, though all VPCs may have the same addresses.
- **It has few at first, and more as it needs them.** Open vSwitch counts what each VM begins. The agent asks for that twice a second, and counts
  only the connections of those that began many. All connections are counted every 10 seconds.
- **Who does not need a block gives it back while it runs:** it takes no new connections, it gets empty, its rule goes, and then it waits for ten minutes as one of a VM that went.
- **The host gives them out**, without asking anybody. So a wait for one ends also while the provider is away. Who has which blocks is on the disk of the host before the first packet goes, and outlives restarts of the
  agent and of the host.
- **When a VM goes, the order counts:** first its rule goes, then its connections are ended, and only then the block counts as free. After that, [nobody but the same interface gets it for ten minutes](limits.md#wait). If the agent finds a rule or a connection that its record does not know, it ends it, and the block waits too.
- **It is closed where nothing is said.** Whatever has no translation does not leave. An inner address never gets out of Open vSwitch, whose bridge lets nothing pass that no flow names. What comes from a
  VPC never reaches the host itself.

**Out, by public addresses** (the type [`Dedicated`](../install.md#forwarders), and [shared NAT from a pool](../install.md#shared-pool)): the host of the VM still translates, and remembers the connections. Only the address belongs to no host, so a few machines, the **forwarders**, pass the packets on.

```mermaid
flowchart LR
  subgraph host
    vm["VM"]:::host --> o["OVN"]:::cell --> l["Open vSwitch<br/>translates"]:::cell
  end
  l -- "tunnel" --> f["any forwarder:<br/>is this port the host's?"]:::cell
  f --> out["outside"]:::neutral
  out -- "answer" --> g["any forwarder:<br/>whose port is this?"]:::cell
  g -- "tunnel" --> l
  ctl["controller"]:::central -- "which host has<br/>which ports" --> f
  ctl --> g
  ctl -- "your ports" --> l
  classDef central fill:#FFE4D0,stroke:#D95F0E,color:#042D31
  classDef cell fill:#CFF1EC,stroke:#0D8A88,color:#042D31
  classDef host fill:#DCE9F5,stroke:#3F6E9A,color:#042D31
  classDef neutral fill:#EEF3F3,stroke:#647F84,color:#042D31
```

- **A forwarder remembers no connection.** It has one table: which host has which ports of which address. So each packet can take another one, and one that fails takes no connection with it.
- **The controller gives out the ports**, in pieces of 64 and more, each to one interface on one host. It writes that down first, and tells the host then.
- **A piece goes to somebody else only after its host said that it is closed, and ten minutes after that.** A host that says nothing keeps what it has. No time alone ends that, as it may still run.
- **A forwarder passes on only what fits its table**, in both directions. And a host takes from a forwarder only answers to connections that it knows, and what is for an address of a VM that it has. So one with an old table drops packets, and does not send them to somebody else.
- **Hosts and forwarders look at each other twice a second**, with packets as large as a VM can send. All numbers here are [defaults](../operate.md#probes). Who does not answer is asked up to three times more in that look, so a few lost packets are no bad look. After three bad looks a host leaves a forwarder, and a forwarder takes back its route. It needs ten good ones to come back. If a host gets
  no answer from any, it goes on with all.

**In and out, by [an address of a VM](../use.md#own)**, goes by the same forwarders. The VM has the whole address, with all its ports:

- **The host translates one to one**, the public address to that of the VM and back, and leaves the ports as they are. So it can go on with a connection that it never saw, and a live move keeps what is open.
- **A host lets new connections from outside in only to a whole address that it has itself.** So a forwarder with an old table, which still sends to the old host, reaches nobody there. The security groups of the VM judge what gets in.
- **In a live move the new host has the address before the VM comes**, but the forwarders send to it only after the switch. Of two hosts that have it, the one that got it last counts.
- **An address goes to another VM of the VPC as soon as the old host closed it or is cut off**, and to another VPC only ten minutes after the last host closed it.

**In, to load balancers**, is [what comes next](../status.md#order). [Load balancers inside a VPC](#balancers) need no forwarders.

## Read on

- [Limits](limits.md): what it does not do, how large it can get, and what a live move ends.
- [Status and order](../status.md): what there is today, and what comes first.
