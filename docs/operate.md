---
title: "Operate"
description: "Updates, restarts, public addresses, a lost host, a restore of the provider's etcd, and the removal"
---

# Operate

The commands have the names of [the installation](install.md): the release `ovn`, and `ectobase-system` as the namespace of the cell.

## Update { #update }

Upgrade central's part first, then each cell and the [forwarders](#forwarders). Running VMs keep their network.

An agent from before the security groups refuses a VM with groups. But it does not see a group that you give to a VM that runs there already. So make the
first `SecurityGroup` only once all cells are upgraded. The same goes for the first `LoadBalancer`: an agent from before knows none, so its VMs do not reach it, and targets on
that host stay ill.

```sh
helm --kube-context central upgrade ovn deploy/helm/ectobase-provider-ovn -n ectobase-ovn-system -f ovn-central.yaml --wait
helm --kube-context cell-a  upgrade ovn deploy/helm/ectobase-provider-ovn -n ectobase-system -f ovn-cell-a.yaml --wait
```

| What restarts | How | Meanwhile |
|---|---|---|
| Open vSwitch | one host after the other | known connections go on, but for a moment in which a VM with a [limit](how-it-works/limits.md#bandwidth) can hardly send: mostly up to a quarter of a second, and 0.6 seconds were seen. New ones wait until OVN's flows are back, for 10 seconds at most |
| OVN and the agent | **on all hosts of the cell at once** | traffic goes on. The hosts take no new VM until they are ready again |

**To update Open vSwitch or OVN without any gap, empty the machine first:** [drain the host](https://ectobase.dev/operate/machines/), or [take the forwarder out](#forwarders). The chart does not do that for you: an upgrade restarts OVN and the agent
on all hosts of a cell at once, and Open vSwitch on one host after the other, and waits for no drain.

An update to another version of OVN or Open vSwitch was not tried yet.

**From a build without [#57](https://github.com/ectobase/ectobase-provider-ovn/pull/57), on hosts and on forwarders:** empty the machine, update, then `rm -r /var/lib/openvswitch` there, and restart it. Else the new agent cannot make its devices, as the old ones
have their names, and nothing gets out. This way was not tried as a whole.

## When something is down { #away }

[When something is away](how-it-works/index.md#away) says what goes on and what waits. Nothing needs a step of yours: each part goes on where it was once it
is back.

**A host may need about a minute.** One that the others stopped talking to, as a VM of it was fenced, takes part again by itself within about a minute after its connection is back. A new host gets its first VM after about a minute too.
It was 49 to 61 seconds in our measurement: when nothing changes, the provider's API tells a host only about once a minute how far it is, and the host waits for that.

**Public addresses of VMs can be interrupted** after a [restore](#restore), or after you removed a host by force. They come back by themselves.

## Look at a host { #host }

```sh
kubectl --kubeconfig cell-a-admin.kubeconfig get hostproviderstatuses -o yaml         # is it ready, and why not
kubectl --context cell-a -n ectobase-system logs deployment/ovn-node-host-1 -c node   # the agent
kubectl --context cell-a -n ectobase-system exec deployment/ovn-node-host-1 -c ovn-controller -- ovn-nbctl show
```

Do not change anything in OVN by hand: the agent puts it back.

## The way out of the VMs { #way-out }

This is about [shared NAT by the host](install.md#way-out). What leaves by public addresses needs no ports of a host: [watch the forwarders and the addresses](#dedicated-metrics) for that, also with [shared NAT from a pool](install.md#shared-pool).

Only VPCs with a [`NATGateway`](use.md#way-out) of type `Shared` take part. To see which these are:

```sh
kubectl --context central get natgateways.ovn.ectobase.dev -A
```

How many blocks of ports a host has, how many are free, and which VMs have none or too few, [as the controller](#as-controller):

```sh
ovn get hoststates.dataplane.ovn.ectobase.dev cell-a.host-1 -o jsonpath='{.status.wayOut}'
```

A block here is what a VM has [at first](install.md#way-out), 64 ports. `free` counts what every VM may have. The others are in use, or wait for ten minutes after a VM went or gave them back. If something is wrong, such as forwarding that is off, `message` says so. The host
stays ready for VMs, as they still reach their VPC.

**If `free` gets near 0**, the next new VM may find no block, and one that needs more ports may not get them. Both run on, and their interfaces say `NoBlock` or `NoMoreBlocks`. They get ports by
themselves when a wait ends, who has nothing first. To have more, name more addresses in `nat.addressRanges`, or set a smaller `nat.maxPorts`: [how to size it](install.md#way-out).

| What you do | What happens |
|---|---|
| restart or update the agent, OVN or Open vSwitch | open connections go on |
| change `nat.startPorts`, `nat.maxPorts` or `nat.ports` | it takes nothing from a VM that runs. The first counts for new VMs, the others also for what a VM gets from then on |
| take away an address of the host, or leave it out of `nat.addressRanges` | the connections by that address end, and its VMs get ports of another one |
| `nat.enabled: false` | all connections by the addresses of the hosts end, and the interfaces that need them say `NotOffered`. What goes by forwarders goes on |

| What a user does | What happens |
|---|---|
| make a `NATGateway` of type `Shared` | all interfaces of the VPC get a block at once, on every host. Watch `free` if it is a large VPC |
| delete the last one of a VPC | its connections to the outside end, and its blocks wait for ten minutes |
| make it again before that | each interface gets the block that it had |

### Watch it { #way-out-metrics }

The agent of each host has metrics for Prometheus. They are off, as those of the controller are. This turns them on, at a port of the host that you choose. Everybody who reaches that port
can read them:

```yaml
node:
  flags:
    metrics-bind-address: ":9464"
```

| Metric | What it is |
|---|---|
| `ectobase_ovn_way_out_ports{family, state}` | how many ports are `used`, `waiting` for ten minutes after that, or `free` |
| `ectobase_ovn_way_out_interfaces{family}` | how many interfaces have ports |
| `ectobase_ovn_way_out_interfaces_at_most{family}` | how many of them have the most that one can get |
| `ectobase_ovn_way_out_interfaces_without{family, reason}` | how many have no way out, or not for all that they want, by [reason](use.md#way-out) |

The same agents say [how full the host's table of connections is](#own-metrics).

None has a label for a VM, as these would grow without end. Which VMs it is, is in the `HostState`, and in the condition `NoWayOut` of their interfaces. These alerts are a good start:

```yaml
groups:
  - name: ectobase-ovn
    rules:
      - alert: WayOutIsMissing            # somebody notices it now
        expr: sum by (instance, family, reason) (ectobase_ovn_way_out_interfaces_without) > 0
        for: 5m
      - alert: WayOutNearlyFull           # name more addresses before that
        expr: >
          sum by (instance, family) (ectobase_ovn_way_out_ports{state="free"})
            / sum by (instance, family) (ectobase_ovn_way_out_ports) < 0.2
        for: 10m
      - alert: WayOutOneTakesMuch         # a VM with thousands of connections to one destination: is it meant to?
        expr: ectobase_ovn_way_out_interfaces_at_most > 0
        for: 1h
```

`NotOffered` does not end by itself. If you offer only one of IPv4 and IPv6 on purpose, leave out `NotOffered` in the first one.

### When something fails { #way-out-fails }

All of this mends itself:

| What fails | What breaks | For how long |
|---|---|---|
| a host is lost | the connections of its VMs to the outside end | they get out again once they run on another host |
| a host starts again | the same. All blocks that were in use or waited there wait anew, each for its own interface. Others get only those that were free | ten minutes from the start |
| the agent stops | nothing that is open. New VMs, more ports for a VM that needs them, changes, and the repair of rules that somebody removed wait | until it runs again |
| the provider is away | nothing that is open. A `NATGateway` that is made or deleted has no effect yet. [New VMs wait](how-it-works/index.md#away), with or without a way out. Blocks go on to VMs that the host knows of | until it is back |
| the agent starts again while the provider is away, and then Open vSwitch does too | all that the VMs of this host have open to the outside, also by public addresses. An agent knows what to write into Open vSwitch only once it has heard from the provider. So while the provider is away, do not update the hosts | until it is back |
| [a restore](#restore) of the provider's etcd | nothing that is open, if the network of the VM and the `NATGateway` [are in the backup](#restore). What goes by forwarders [stands still](#restore-forwarders) for about a minute. New VMs wait, and a block whose wait is over is not given out yet | until each host has read everything anew |

A block never goes to somebody else too early in any of these cases: a wait may only take longer.

**Many VMs lose their ports at once while the host's table of connections is nearly full:** the host can take 10 to 20 seconds to end their connections and give the ports back. It may say
`context deadline exceeded` for the way out meanwhile, and goes on by itself. We saw that with 800,000 connections.

**Something on the host removes all rules**, such as `nft flush ruleset` or a restart of `nftables.service`: the agent puts its own back within 10 seconds. Until then no VM gets answers by
an address of the host, and **a VM may reach services of its host in this time**. What goes by public addresses goes on. So reload your firewall in a way that touches only your own tables.

**You install a host anew, and it keeps its address:** wait ten minutes before a VM starts there. The new host does not know which ports the old one gave out, and a late answer to a VM of before could
reach a new one.

## Public addresses { #pools }

An `AddressPool` has public addresses, of which customers [take single ones](use.md#public), for the [way out of a VPC](use.md#dedicated) or for [a VM](use.md#own). [Forwarders](#forwarders) tell your network of them.

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: AddressPool
metadata:
  name: internet
spec:
  ranges: [198.51.100.0/24, "2001:db8:a::/64"]
  namespaces: {matchLabels: {public: "yes"}}
```

```sh
kubectl --context central label namespace shop public=yes
kubectl --context central get addresspools.ovn.ectobase.dev                   # how many of its addresses are in use
kubectl --context central get ipaddresses.ovn.ectobase.dev -A                 # who has which
```

- **Every address of a range is given out**, also the first and the last. To keep some for yourself, such as that of a router, name smaller ranges. There can be 100.
- **Who may take one is decided by the labels of the namespace in central.** Without `namespaces` nobody may, and `namespaces: {}` lets everybody. Whoever may not is told that there is no such pool.
- **What was given out stays with its owner**, also if you change the labels, `namespaces` or `ranges`. To get it back, delete the `IPAddress`.

| What you do | What happens |
|---|---|
| add a range | those that wait get an address at once |
| take a range away | nothing more is given out from it. The `IPAddress`es that have one of its addresses keep it, and say `NoRange`. The forwarders keep the way to those that VMs use |
| delete the pool | it gives out nothing more, and goes once the last address was given back. Until then `Ready` says how many are left |
| two pools have some of the same addresses | none is given out twice. The younger pool has the condition `Overlaps`. Both go on, and an address that is in both counts as in use in both |

**With [shared NAT from a pool](install.md#shared-pool)**, the provider takes addresses of that pool itself. They count as in use, but they have no `IPAddress`, so the list above does not show them. This does, [as the controller](#as-controller):

```sh
ovn get addressports.record.ovn.ectobase.dev -o json | jq -r '.items[].spec | select(.object == "AddressPool//shared-nat") | .address'   # shared-nat is the pool
```

| What you do with that pool | What happens |
|---|---|
| add a range | VMs that wait for ports get some |
| take a range away | the VMs get ports of other addresses. What is open goes on, and each address goes back once it is empty. Without another range, VMs that start later do not get out |
| delete it | no further address is taken. Those in use go on, also for new VMs, so the pool stays for as long as a VM has ports of it. [Name another pool](install.md#shared-pool-change) first |

**Customers must not write pools.** A pool is in no namespace, so a `RoleBinding` gives nobody a right to it, whatever its role says. A `ClusterRoleBinding` to a role with
`resources: ["*"]` in `ovn.ectobase.dev` does. So give customers their rights with a `RoleBinding` in each of their namespaces.

**One namespace can take a whole pool**, and nothing stops it: see the [limits](how-it-works/limits.md#public). Make a pool of its own for customers whom you do not trust with yours.

**Before a pool is full**, you want to know. `kubectl get` shows how many addresses are in use, and the controller has it as metrics. They are off until you set
`controller.flags.metrics-bind-address`, for example to `":8080"`. Then `/metrics` of its pods has them there, without a password. Only the replica that leads has these two:

| Metric | Labels | What it says |
|---|---|---|
| `ectobase_ovn_address_pool_addresses` | `pool`, `family` | how many addresses the ranges have |
| `ectobase_ovn_address_pool_addresses_in_use` | `pool`, `family` | how many of them nobody can get now |

```yaml
# a rule of Prometheus
- alert: AddressPoolNearlyFull
  expr: ectobase_ovn_address_pool_addresses_in_use / ectobase_ovn_address_pool_addresses > 0.9
  for: 10m
  annotations:
    summary: "The AddressPool {{ $labels.pool }} has few {{ $labels.family }} addresses left. Add a range."
```

## Forwarders { #forwarders }

[Forwarders](install.md#forwarders) pass on all packets of public addresses: those [of a VPC](use.md#dedicated), those [of a VM](use.md#own), and those of [shared NAT from a pool](install.md#shared-pool). All of them do the same, so one can go at any time if others are there.
**Run at least two, spread them over failure domains, and update them one after another, each once the one before is `Ready`.**

```sh
kubectl --context central get forwarders.ovn.ectobase.dev       # which are ready, and why not
ovn get addressports.record.ovn.ectobase.dev 198.51.100.7 -o yaml   # who has which ports of an address
```

The second one is [as the controller](#as-controller). **A forwarder that is off stays as it last said it was.** Whether it works, the hosts know: `ectobase_ovn_way_out_forwarder_answers`.

| What you do | What happens |
|---|---|
| add one: `Forwarder`, then the program | once it is ready, hosts and your router use it too. Open connections may change their forwarder, and none ends |
| take one out: **delete the `Forwarder` first**, and stop the program after 10 seconds | its route goes at once, and it passes on for 10 seconds what still comes. Nothing ends |
| update or restart its agent | flows and route stay, and nothing ends. Only pings and ICMP errors of addresses that several VMs share stop until it runs again |
| update or restart its OVN or Open vSwitch, or the machine | the others take over. To lose no packet, take it out before. Its route goes within about 1.5 seconds and comes back once all its flows are in, [which takes longer the more port blocks there are](#forwarder-restart) |
| take out the last one | no VM gets out by a public address, or is reached at one. The `NATGateway`s and interfaces say `NoForwarder` |

| Reason in `Ready` | What is missing |
|---|---|
| `Waiting` | nothing. It begins once all was well for 5 seconds, [with the defaults](#probes) |
| `Starting`, `NoTable` | it is not connected to OVN, or did not hear from the provider yet which host has which ports |
| `MachineNotReady` | a setting of the kernel, which the message names |
| `NoNextRouter` | a default route, or the next router on it does not answer to ARP or ND |
| `NoHostAnswers` | no host answers through the tunnel: UDP port 6081, or the MTU between the machines |
| `NoRules` | its flows in Open vSwitch. It writes them again by itself |
| `OVNNotReady` | OVN or Open vSwitch do not answer on this machine |
| `Deleted` | the `Forwarder` was deleted |

### How long a restart of Open vSwitch takes { #forwarder-restart }

With 50,000 port blocks the route went 1.4 seconds after Open vSwitch had ended, and was away for about 8 seconds: 4 until all flows were in, and 4 until all had been well for long enough. Measured in a VM with 4 CPUs and 4 GB on a busy laptop.
Nothing gets in or out by this forwarder meanwhile. So have at least two.

### Leave CPUs free for Open vSwitch { #forwarder-cpus }

The kernel passes a packet on by itself once it remembers the flow for its port block. Until then `ovs-vswitchd` looks at the packet, and what is too much for it is lost. So a forwarder is slow while many port blocks come into use at once, as when it starts or comes back. If another one is lost it is less, as routers spread connections, and a busy block has some at each forwarder.

Measured with 100,000 port blocks that all began in the same second, and one CPU for the packets:

| CPUs for Open vSwitch and all other programs | Packets a second in the first seconds | Full rate, about 0.9 million, after |
|---|---|---|
| 3 | 0.7 million | 5 to 10 seconds |
| 1 | 0.56 million | 40 seconds |

It takes longer while VMs get and give back ports, as Open vSwitch checks all that it remembers after each change. Measured with 200,000 packets a second and one such change a second:

| Port blocks that began at once | CPUs for Open vSwitch and all other programs | Full rate after |
|---|---|---|
| 10,000 or 30,000 | 1 | about 10 seconds |
| 100,000 | 1 | about a minute. Until then a quarter to 43% of the packets were lost, and 61% in the first 5 seconds |
| 100,000 | 4 | not for good within the minute that we measured: 7% were lost in its second half |

So plan for 30,000 blocks in use at a forwarder. With 100,000 it can lose a part of the packets for a minute or longer, and more CPUs alone do not prevent that. Once all blocks were remembered, 50 changes a second cost nothing, also with 100,000 blocks and one CPU.

Bring forwarders back one after the other, and wait with the next one until the rate is full again: `forwarder_uncached_packets_lost_total` does not grow any more, and `forwarder_cached_flows` stays below its limit, `forwarder_cached_flows_limit`.

With too little CPU, Open vSwitch also lowers the number of flows that the kernel may remember, and raises it again by about 2,000 a second. The [metrics](#dedicated-metrics) show both. If `forwarder_cached_flows` stays at its limit and `forwarder_uncached_packets_lost_total` grows for more than a minute, give the machine more CPUs, or add a forwarder.

A scan of all ports of some 100 shared addresses fills the cache too, as each port block that somebody tries needs a place in it, also one that no VM has. Meanwhile the packets of VMs that were quiet for a while take the slow way. The same metrics show it.

### Watch them { #dedicated-metrics }

The agents of hosts and forwarders have these at [`metrics-bind-address`](#way-out-metrics), and the controller at [its own](#pools):

| Metric (`ectobase_ovn_...`) | Of | What it is |
|---|---|---|
| `nat_gateway_ports{namespace, name, family, state}` | controller | the ports of the addresses of a `NATGateway`: `in_use`, `waiting` or `free` |
| `shared_nat_ports{pool, family, state}` | controller | the same for [shared NAT from a pool](install.md#shared-pool), of the addresses that it has of the pool now |
| `forwarder_old_table{forwarder}` | controller | 1 while a forwarder goes by what was there before the last restore |
| `way_out_forwarder_answers{forwarder}` | each host | 0 for a forwarder that does not answer this host. Only hosts with a VM that uses a public address have it |
| `forwarder_ready` | each forwarder | 1 while it is ready |
| `forwarder_contact_seconds` | each forwarder | how long ago the provider last answered it |
| `forwarder_certificate_seconds` | each forwarder | how long its certificate is valid |
| `forwarder_dropped_packets_total{reason}` | each forwarder | `no_piece`: no VM has the port or the address, or the VM is off. Scanners from outside are here, so it always grows. `wrong_sender`: a host sent something that is not its own. `unsupported`: not TCP, UDP or ping, or a ping of a shared address that is [larger than one packet](#forwarder-icmp). `too_many_pings`, `too_many_icmp_errors`: [more than it passes on](#forwarder-icmp) |
| `forwarder_cached_flows`, `forwarder_cached_flows_limit` | each forwarder | the flows that the kernel remembers, and how many Open vSwitch [allows at the moment](#forwarder-cpus) |
| `forwarder_uncached_packets_total`, `forwarder_uncached_packets_lost_total` | each forwarder | packets that the kernel remembered no flow for, and those of them that were lost. They grow when many port blocks come into use at once |

```yaml
groups:
  - name: ectobase-ovn-forwarders
    rules:
      - alert: ForwarderNotReady          # Ready of the Forwarder says why
        expr: ectobase_ovn_forwarder_ready == 0
        for: 1m
      - alert: ForwarderIsAway            # no host gets an answer. If only some do not: the next one
        expr: max by (forwarder) (ectobase_ovn_way_out_forwarder_answers) == 0
        for: 2m
      - alert: HostLacksForwarder         # some answers to its VMs are lost. Take this forwarder out, or mend the network between the two
        expr: ectobase_ovn_way_out_forwarder_answers == 0 and on (forwarder) max by (forwarder) (ectobase_ovn_way_out_forwarder_answers) == 1
        for: 2m
      - alert: ForwarderHearsNothing      # it goes by what it knows. What VMs got since does not work by it
        expr: ectobase_ovn_forwarder_contact_seconds > 300
      - alert: ForwarderCertificateEnds
        expr: ectobase_ovn_forwarder_certificate_seconds < 20 * 86400
      - alert: ForwarderHasOldTable       # after a restore: stop this forwarder
        expr: ectobase_ovn_forwarder_old_table > 0
        for: 1m
      - alert: NATGatewayNearlyFull       # the customer has to name one more address
        expr: >
          sum by (namespace, name, family) (ectobase_ovn_nat_gateway_ports{state="free"})
            / sum by (namespace, name, family) (ectobase_ovn_nat_gateway_ports) < 0.2
        for: 10m
      - alert: SharedNATNearlyFull        # it has few ports left, and the pool no address. Add a range to the pool
        expr: >
          sum by (pool, family) (ectobase_ovn_shared_nat_ports{state="free"})
            / sum by (pool, family) (ectobase_ovn_shared_nat_ports) < 0.2
          and on (pool, family)
            ectobase_ovn_address_pool_addresses - ectobase_ovn_address_pool_addresses_in_use == 0
        for: 10m
```

`WayOutIsMissing` [from above](#way-out-metrics) is for these VPCs too. cert-manager renews a certificate after two thirds of its time, which is 30 days before the end of one of 90 days. The alert for it has to be later than that.

### Watch the addresses of VMs { #own-metrics }

| Metric (`ectobase_ovn_...`) | Of | What it is |
|---|---|---|
| `public_addresses{state}` | controller | how many [public addresses of VMs](use.md#own) are `open`, `waiting` as somebody else had them, or `not_open`: the host did not take them yet, or there is no forwarder. **One whose VM is off is in none of them** |
| `host_connections` | each host | how many places of the host's [table of connections](how-it-works/limits.md#connections) are taken. All VMs share it, whatever they use |
| `host_connections_max` | each host | how many there are |

```yaml
groups:
  - name: ectobase-ovn-addresses
    rules:
      - alert: PublicAddressNotOpen       # the condition PublicAddresses of the interface says why
        expr: ectobase_ovn_public_addresses{state="not_open"} > 0
        for: 5m
      - alert: ConnectionsNearlyFull      # an attack, or a table that is too small: nf_conntrack_max
        expr: ectobase_ovn_host_connections / ectobase_ovn_host_connections_max > 0.9
        for: 5m
```

**Take the metric for an alert, and not the condition:** that is `NotOpen` for a moment after each live move, and for as long as a VM is off. So are the five minutes.

To see which ones it is:

```sh
kubectl --context central get networkinterfaces.ovn.ectobase.dev -A -o json |
  jq -r '.items[] | . as $i | .status.conditions[]? | select(.type == "PublicAddresses" and .status == "False") | "\($i.metadata.namespace)/\($i.metadata.name) \(.reason): \(.message)"'
```

### Who had this address and port? { #who-was-it }

The controller writes a line for each piece of ports that an interface gets, and one when it is closed. That is so for public addresses of a `NATGateway`, for shared NAT from a pool, and for an address that one interface or one load balancer has alone. A load balancer has
a line for each host with a target, with `loadbalancer=shop/web` in place of `interface=`:

```text
level=INFO msg="ports given" address=203.0.113.7 ports=1024-1087 vpc=shop/main interface=shop/web-1 host=cell-a.host-1 id=0d6c... giving=52
level=INFO msg="ports closed" address=203.0.113.7 ports=1024-1087 vpc=shop/main interface=shop/web-1 host=cell-a.host-1 id=0d6c... giving=52
```

`giving` is the same in both, and is never used again for that address. **Keep the log of both replicas for as long as you have to answer that question**, as the provider itself knows only who has the ports now:
`kubectl logs` ends with the pod. Shared NAT by the host has no such lines. A line can be missing if the controller is killed in the moment after it gave the ports. After a restore, lines that are newer than the backup are of
ports that nobody has any more.

### When something fails { #dedicated-fails }

All of this mends itself, but for the last two:

| What fails | What breaks | For how long |
|---|---|---|
| a forwarder loses its power | what goes by it, for all VPCs. Open connections go on by the others | hosts leave it after 1.5 to 2 seconds, [with the defaults](#probes). Your router does as fast as BGP or BFD sees it |
| a forwarder loses its router, the hosts, or all large packets | the same. It takes back its route by itself | with the defaults 2 seconds at most until the route is gone, and as long again until the hosts leave it. Then your router's time for a route |
| all forwarders are away | no VM gets out by a public address, or is reached at one. Open connections go on if one is back in time | until one is ready |
| a forwarder does not hear from the provider | nothing that is open, unless its VM moves. **New ports do not work by it**, so some of the new connections of new VMs, or of those that needed more ports, fail. **Nor does an address of a VM that came or moved since** | until it hears again. Take it out if that takes long |
| the provider is away | nothing that is open. VMs that are new, or need more ports, get none. No address of a VM comes, goes or follows a move | until it is back |
| a host is lost | its VMs get other ports elsewhere, of the same addresses. Those that they had stay `silent`: nobody gets them, as the host may still run. An address of a VM follows it to its new host | until the host is back, or you [remove it](#remove-host) |
| one host does not reach one forwarder, and all others do | the host sends nothing by it, but answers that your router sends there are lost | until you mend the network, or take that forwarder out |
| a forwarder that announces but passes nothing on, as its kernel is broken | a part of all packets | until you take it out |

### How fast a loss is noticed { #probes }

Each host looks at each forwarder again and again, and each forwarder at its next routers, at some of the hosts, and at its own OVN. These are flags of `ectobase-ovn-node`: `node.flags` in the chart, and [`PROBE_PERIOD` and so on](https://github.com/ectobase/ectobase-provider-ovn/blob/main/deploy/router/env.example) on a router.

| Flag | Default | What it does | A higher value |
|---|---|---|---|
| `probe-period` | 500ms | the time from one look to the next | fewer packets, and a loss is noticed later |
| `probe-timeout` | 400ms, at least 100ms | how long the answers to a look may take. Shorter than the period | slow answers count, and a loss is noticed a little later |
| `probe-retry-interval` | 100ms, at least 50ms | when a look asks those again that did not answer yet | fewer packets to one that is lost, and lost packets make more looks bad |
| `probe-failure-threshold` | 3 | bad looks in a row until it is left | a short disturbance changes nothing, and a loss is noticed later |
| `probe-success-threshold` | 10 | good looks in a row until it is used again | one that comes and goes is used less, and a new one begins later |

- **A loss is noticed after `probe-failure-threshold` × `probe-period` + `probe-timeout` at most**, with the defaults 1.9 seconds. More than 10 seconds are refused: so long a forwarder that is deleted passes packets on, and until then all hosts have to leave it.
- **It is used again after `probe-success-threshold` × `probe-period`**, 5 seconds. More than a minute is refused, as [the alert](#dedicated-metrics) would come at each start.
- **Hosts and forwarders should have the same values.** `flags` of one entry of `node.forwarders` changes them for one machine, for example if its next router answers slowly. How fast the hosts leave it is still up to theirs.
- **What it costs:** with 1,000 hosts, a forwarder gets 2,000 packets a second and answers as many, 24 Mbit/s each way. While it is lost, the hosts send 8,000, which is 96 Mbit/s. With the lowest values that are allowed these are 10,000 and 20,000 packets, 120 and 240 Mbit/s.

### Pings and ICMP errors of shared addresses { #forwarder-icmp }

Several VMs share an address with shared NAT from a pool, and with a `NATGateway`. A ping has no port that says whose it is, and with an ICMP error the port is in the packet inside. So the agent looks at each of these itself, and has limits for them. They do not count for [an address of one VM](use.md#own).

| Flag | Default | What it is for |
|---|---|---|
| `forwarder-pings-per-address` | 200 a second | pings of one address, both ways together. So 100 VMs behind one address can each ping once a second |
| `forwarder-pings` | 1000 a second | the same for all shared addresses |
| `forwarder-icmp-errors` | 1000 a second | errors, such as that a packet is too large, or that nobody listens on a port |

- **Raise them if `forwarder_dropped_packets_total`** with `too_many_pings` or `too_many_icmp_errors` grows while nobody floods you, for example if many VMs watch something outside by ping. They hold for each forwarder, and nothing else of it gets slower at the limit.
- **If errors are lost**, a connection may hang that needs smaller packets, until its sender finds that out by itself.
- **A ping that is larger than one packet** gets no answer at such an address, and is counted as `unsupported`. Large UDP packets go through.
- **Each host has limits too**, for what comes back to its VMs by these addresses: `nat-pings` and `nat-icmp-errors` in `node.flags`, both 1000 a second. While its agent is away, nothing of that gets to the VMs.

### A host that does not come back { #remove-host }

A host that is lost keeps its ports of public addresses, as it may still run and use them, and no other customer gets an address that a VM there had. To get them back, [remove the host](https://ectobase.dev/operate/remove-host/).

!!! danger "To delete a host says that it is off"

    From then on others get its ports and addresses after ten minutes. If it still runs, two VMs use the same ones, and one may get what is for the other. So switch the machine off before.

## A lost host { #lost-host }

**There is nothing to do.** ectobase orders a [Fence](https://ectobase.dev/operate/fences/) for each VM of the host. If the host does not confirm within
`controller.flags.close-timeout` (30 seconds), all other hosts stop talking to it: [Cutting off a VM](how-it-works/index.md#cut-off). When it is back, it closes its
old ports, and then the others take it in again by themselves.

!!! warning "A host that still runs loses all its VMs' network"

    The second step cuts off the whole host, not one VM. It is taken only if the host does not answer.

## Restore the provider's etcd { #restore }

**The backup is the truth.** After a restore there is what the backup has, and nothing is guessed: neither by the provider nor by you.

| | After the restore |
|---|---|
| a VM whose network is in the backup | keeps it, wherever it runs by now, also if it moved or started again since |
| a VM whose network is newer than the backup | runs on without a network. `NetworkReady` of the Machine says what is missing |
| any object that is newer than the backup, such as a VPC, or an address that you only reserved | is lost. Its address may go to somebody else |
| a public address that is newer than the backup | is lost too, and nobody has it. Its owner can ask for it again with `spec.address`, and gets it if nobody was faster |
| a VPC whose `NATGateway` is newer than the backup | is isolated, and its open connections to the outside end |
| a VM that got its ports of a public address after the backup | gets others. Its open connections to the outside end |
| a VM that got [an address of its own](use.md#own) after the backup, or gave it away | the address is where it was. Look at the interfaces from which you took one |
| what you changed or deleted since the backup | is as it was. Look at the rules of your security groups, and for each `NATGateway` that you deleted: the way out is open again |
| a VM that was cut off | stays cut off |

So **a backup is only as good as it is recent**.

**With [forwarders](#forwarders), look at step 1 twice.** If one goes on by what was there before the restore, an answer may reach the wrong VM: see [below](#restore-forwarders).

If central is lost too, restore central first. If you restore central later, do all of this once more. The steps are the same in both cases.

1. Stop each forwarder that you added after the backup, or shortly before it: the containers on the router, or its Deployment. The backup does not know it, so nobody would wait for it. If you do not know which, stop all
   that you can spare. Then stop the provider in central:

    ```sh
    kubectl --context central -n ectobase-providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas=0
    kubectl --context central -n ectobase-providers wait pod --for=delete -l 'app.kubernetes.io/instance=ovn,app.kubernetes.io/component in (controller,apiserver)' --timeout=2m
    ```

2. Restore the etcd as [its documentation](https://etcd.io/docs/latest/op-guide/recovery/) says.
3. Say that it was restored. **This has to come before the API server starts.** It removes where the VMs ran and which hosts took part at the time of the backup:

    ```sh
    kubectl --context central -n ectobase-providers create job --from=cronjob/ovn-restored ovn-restored-1
    kubectl --context central -n ectobase-providers wait job/ovn-restored-1 --for=condition=Complete --timeout=2m
    ```

    With an empty etcd there is nothing to say, and the job fails. Go on with step 4: all networks are lost.

4. Start it again, with the numbers of your values:

    ```sh
    kubectl --context central -n ectobase-providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas=2
    ```

5. Look for the VMs that lost their network:

    ```sh
    kubectl --context central get machines.compute.ectobase.dev -A -o json |
      jq -r '.items[] | . as $m | .status.conditions[]? | select(.type == "NetworkReady" and .status == "False") | "\($m.metadata.namespace)/\($m.metadata.name): \(.message)"'
    kubectl --context central get networkinterfaces.ovn.ectobase.dev -A -o json |
      jq -r '.items[] | . as $i | .status.conditions[]? | select(.type == "OffNetwork") | "\($i.metadata.namespace)/\($i.metadata.name): \(.message)"'
    ```

    Make again what is missing. The provider makes its own interfaces again by itself. Then give each of these VMs a new run, with
    [`ectoctl move`](https://ectobase.dev/reference/cli/ectoctl/#move). To switch it off and on is not enough: that is still the same run for ectobase, with the interface that is gone.

6. Make the `Forwarder`s again that the backup does not have, and then start their programs. See that none has an old table:

    ```sh
    kubectl --context central get forwarders.ovn.ectobase.dev
    kubectl --context central get forwarders.ovn.ectobase.dev -o json | jq -r '.items[] | "\(.metadata.name) \(.status.applied.history)"'   # the same for all
    ```

    One that names another life than the others, and does not change that within a minute, has to be stopped.

**What breaks meanwhile.** While the provider is stopped, all goes on as [without it](how-it-works/index.md#away). Then each host reads the state anew, and closes the ports of VMs that it does not name. A host asks for the state every 5 to 10 seconds while the API server is away, so all that reach it were done within 11 seconds after it was back: 4 and 6 hosts in the simulator, and 1,000 in a test. Until it is done, the
other hosts do not talk to it: **VMs on different hosts do not reach each other for about a minute** (59 and 61 seconds in the simulator). Those on one host do. Connections to the outside go on, but those by [forwarders](#forwarders)
stand still for the same minute, as forwarders do not talk to the host either. **A new VM gets its network after about a minute too** (65 seconds). The controller waits up to 10 seconds for the cells to say where their VMs run. The VMs of a cell that takes longer
have no network until it does.

### Public addresses after a restore { #restore-forwarders }

Hosts and forwarders get the new state one after the other. **The controller gives out no ports of public addresses, and no address to a VM, until each forwarder that it knows has the new state, for 30 seconds at most.** Open connections of VMs that are in the backup
stand still for about a minute, and then they go on. TCP tries again ever more rarely, so a connection that sent something meanwhile may need up to two minutes. A program that does not wait that long for an answer gives up. New connections wait as long.

This is what remains. In each case it takes a VM that has a connection with the same public address, port and protocol to the same address and port outside:

| What | Who gets something wrong | What you can do |
|---|---|---|
| a VM got ports after the backup, and an answer for it comes late | the VM that has these ports now gets this answer, also if it is of another customer | nothing. Take backups often |
| an address went to a VM after the backup, and somebody outside still uses it | who has it by the backup, or whoever gets it next | the same |
| a forwarder has the old state for more than 30 seconds, and the host of the VM from before does not hear of the restore either | each of the two VMs can get answers for the other, until one of them hears of it | **stop that forwarder.** The alert `ForwarderHasOldTable` names it |
| a forwarder that the backup does not have, or that had not reported when it was made | the same, without the 30 seconds | stop it before the restore, as in step 1 |

**While such a forwarder is cut off, each new leader of the controller waits for it again**, up to 30 seconds. That ends once it is back, or once you delete its `Forwarder`.

**A host that nobody can reach** needs nothing. No other host talks to it before it has closed what the state does not name. Its own VMs still reach each other until then.

## The provider's own objects { #as-controller }

What the hosts follow, and what the controller remembers, is not in central's API. An administrator of central can read it with the certificate of the
controller:

```sh
umask 077; mkdir ovn-controller
for f in ca.crt tls.crt tls.key; do
  kubectl --context central -n ectobase-providers get secret ovn-controller-api -o go-template="{{index .data \"$f\" | base64decode}}" > ovn-controller/$f
done
ovn() {
  kubectl --kubeconfig /dev/null --server https://<address>:30643 --certificate-authority ovn-controller/ca.crt \
    --client-certificate ovn-controller/tls.crt --client-key ovn-controller/tls.key "$@"
}
ovn get hoststates.dataplane.ovn.ectobase.dev cell-a.host-1 -o yaml
```

Change nothing there, and delete the files when you are done.

## Remove it { #remove }

1. Delete the Machines with an interface here, then the VPCs, subnets, interfaces and addresses, and last the pools. Only the controller can let go of them.
2. Uninstall the release in each cell, then in central.
3. Delete what no uninstall does, because every grant names it: `kubectl --context central delete networkplugin ovn.ectobase.dev`. Then the class.
4. On each host, and on each forwarder, the database, the switches and the tables of nftables stay, as VMs go on while an agent is updated:

    ```sh
    rm -r /var/lib/ectobase-ovn /var/lib/openvswitch
    for t in "inet ectobase-tunnels" "inet ectobase-nat" "netdev ectobase-nat" "inet ectobase-forwarder"; do
      nft "delete table $t" 2>/dev/null
    done
    ```

    The devices, the routes and the rules of routing go with a restart. So do the tables, if there is no `nft`.
