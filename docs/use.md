---
title: "Use"
description: "Make a VPC and a subnet, give a VM an interface, let a VPC out, keep an address, give a VM a public one, and spread connections over VMs"
---

# Use

The operator has made the class `ovn` ([Install](install.md#class)). All objects are in your own namespace.

## A VPC with a subnet { #vpc }

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: VPC
metadata:
  name: shop
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Subnet
metadata:
  name: web
spec:
  vpcRef: {name: shop}
  ipv4: 10.0.1.0/24
  ipv6: fd12:3456:789a:1::/64
```

```sh
kubectl wait vpcs.ovn.ectobase.dev/shop subnets.ovn.ectobase.dev/web --for=condition=Ready --timeout=1m
```

- **All subnets of a VPC reach each other.** Another VPC is never reached, and may have the same addresses. The outside is reached only [with a `NATGateway`](#way-out).
- **IPv4 is a range from /8 to /29, IPv6 a /64 of `fd00::/8`.** A subnet has one of them or both. The first address of each is the gateway's.
- **Neither can be changed later.** Make another subnet for that.

### DNS servers { #dns }

Name the servers that the VMs of the VPC shall ask:

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: VPC
metadata:
  name: shop
spec:
  dnsServers: [10.0.1.53, "fd12:3456:789a:1::53"]
```

- **Each subnet hands out those of the families that it has**: IPv4 addresses by DHCP, IPv6 addresses by DHCPv6. At most 8, both families together, and the preferred one first. Many systems use only the first three.
- **Without `dnsServers` the VMs get those of the operator**, if there are any. If you name one, only yours count, and never a mix, also if you name only IPv4 ones. This shows which servers count:

    ```sh
    kubectl get vpcs.ovn.ectobase.dev/shop -o jsonpath='{.status.dnsServers}'
    ```

- **The VMs have to reach the server.**
    - *Inside the VPC*, it has to be reachable from all its subnets. If the server has a [security group](#groups), that lets them in at port 53, for UDP and TCP. A VM whose groups have `egress` has to be allowed to send there.
    - *Outside*, the VPC needs a [`NATGateway`](#way-out), or the VM an [address of its own](#own). For a private address the operator has to [open the range](install.md#dns) too.
- **If the operator has a server and your VPC has no way out**, its VMs ask in vain, unless they have an address of their own, and wait for each name until they give up. Name a server inside the VPC.

You can change the list at any time. VMs that run hear of it late:

| Changed server | When a running VM gets it |
|---|---|
| IPv4 | by itself, when it renews its lease: after about half an hour |
| IPv6 | only when its DHCPv6 client asks for a new lease. This is a [limit of OVN](how-it-works/limits.md#subnet) |

**For IPv6, a restart of the VM or of its client is enough only if the client has not stored its lease.** dhcpcd stores it, takes it up again, and goes on with the old server. Then have
the client release its lease first, so that it forgets it.

So let the old server run until all VMs know the new one, or give the new one [the same address](#keep).

## A VM in it { #machine }

```yaml
# in spec of the Machine
interfaces:
  - name: eth0
    attachment:
      className: ovn
      ref: {apiGroup: ovn.ectobase.dev, kind: Subnet, name: web}
```

The rest of the Machine is that of [The first Machine](https://ectobase.dev/operate/first-machine/). The guest gets its addresses, the gateway and the MTU
by DHCP and DHCPv6, and the [DNS servers](#dns) of the VPC.

The interface and its addresses go with the Machine. Until then they stay the same, also when it moves.

```sh
kubectl get networkinterfaces.ovn.ectobase.dev,ipaddresses.ovn.ectobase.dev
```

## The way out { #way-out }

A VPC is isolated: nobody outside reaches its VMs, and they reach nobody outside. There are three ways to change that:

| | `NATGateway` of type [`Shared`](#shared) | `NATGateway` of type [`Dedicated`](#dedicated) | [A public address for one VM](#own) |
|---|---|---|---|
| It is for | all VMs of the VPC | all VMs of the VPC | one VM |
| Others outside see | an address that VMs of other customers have too. It can change | addresses that only this VPC has. They stay the same | an address that only this VM has. It stays the same |
| Somebody outside can open a connection | no | no | yes, if a [security group](#groups) allows it |
| A live move | ends the connections to the outside | ends them too. New ones come from the same addresses | [ends nearly none](how-it-works/limits.md#own-move) |
| It needs | an operator who offers it | public addresses from a pool of the operator | the same |
| If all ports are in use | wait until others free some | name one more address | that cannot happen: the VM has all ports of its address |
| Take it | for updates, downloads and all else that only calls others | if somebody lets in only addresses that they know | for a service on the internet, or for connections that have to outlive a live move |

You can have a `NATGateway` and public addresses for some VMs in one VPC. A VM with one leaves by that, and the others by the `NATGateway`.

### Shared with others { #shared }

This lets all VMs of the VPC out:

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata:
  name: internet
spec:
  vpcRef: {name: shop}
  type: Shared
```

```sh
kubectl wait natgateways.ovn.ectobase.dev/internet --for=condition=Ready --timeout=1m
```

Then they reach public addresses, with IPv4 and IPv6, by TCP, UDP and ping. It is in effect within seconds, also for VMs that run. The operator decides whether
there is [this way out](install.md#way-out).

- **The outside sees an address that other VMs have too**, of other customers among them. It can change when the VM moves. So do not let anybody trust it.
  For an address that is only yours, take the type [`Dedicated`](#dedicated).
- **The operator decides whose address that is:** one of the host ([shared NAT by the host](install.md#way-out)), or a public one that is for VMs alone ([shared NAT from a pool](install.md#shared-pool)). For you both are
  `Shared`, and all that is said here holds for both. If the operator changes from one to the other, open connections go on.
- **Nobody outside can open a connection to a VM.**
- **If you delete it, the VPC is isolated again**, and its open connections to the outside end. The VMs run on.
- **A VPC has one at most.** If there are more, the oldest counts, and `Ready` of the others says `Taken`. If that one goes, the next one takes over. Open connections go on if both are `Shared`. If the
  one that goes is [`Dedicated`](#dedicated), they end.
- `vpcRef` and `type` cannot be changed.
- **It ends with the host.** When a VM moves or starts elsewhere, also live, its connections to the outside end. If the VM sends, it gets a reset at once. **One that only listens hears
  nothing**: use keepalives, or timeouts.
- **A VM can have about 4,000 connections at once to one destination**, an address with a port, and as many again to the next one. The operator may have chosen another number. It begins with few ports and gets more
  within about a second when it needs them. So **if a program opens hundreds of connections at the same moment, some of them take a second or two**. Keep connections open and use them again.
- **A connection that is silent is forgotten**: UDP after 30 seconds, or 2 minutes if there were answers, and TCP after 5 days.
- **To say where a VM may send**, use [`egress`](#groups) of a security group. Without a group that has it, everything is allowed.

If the VPC has a `NATGateway`, and a VM does not get out, its interface has the condition `NoWayOut`, and says why. The VM runs all the same, and reaches its VPC:

```sh
kubectl get networkinterfaces.ovn.ectobase.dev -o json |
  jq -r '.items[] | .metadata.name as $n | .status.conditions[]? | select(.type == "NoWayOut") | "\($n) \(.reason): \(.message)"'
```

| Reason | Why | It ends |
|---|---|---|
| `NotOffered` | the host has no way out for VMs, or none for IPv4 or for IPv6. The message says for which | when the operator changes that, or on another host |
| `NoBlock` | no ports are left for one more VM: of the host, or of the public addresses | by itself, as soon as others are free. With `Dedicated`, one more address helps at once |
| `NoMoreBlocks` | this VM needs more ports for one destination, and none are left. What is open goes on, and other destinations work | by itself, as soon as others are free, or once some of the connections ended. With `Dedicated`, one more address helps at once |
| `NoPort` | this VM has as many ports as one can get, and nearly all are in use for one destination. Other destinations work | by itself, once some of the connections ended |
| `HostAddress` | the VM has an address that its host has too | on another host, or with another address |
| `NoForwarder` | nothing passes on the packets of public addresses. You see this with `Dedicated`, with [an address of the VM](#own), and with `Shared` if it is from a pool | once the operator has a machine for it |

`Ready` of the `NATGateway` says what is missing for the whole VPC, by [these reasons](#gateway-ready).

### Public addresses of your own { #dedicated }

With the type `Dedicated`, the VMs of a VPC leave by public addresses that no other VPC has. They stay the same when a VM moves. So others can let exactly these in, for example a firewall at a partner.
First [reserve the addresses](#public), one for each family that your VMs have:

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata:
  name: internet
spec:
  vpcRef: {name: shop}
  type: Dedicated
  addresses: [shop, shop-v6]   # names of IPAddresses from a pool
  drainSeconds: 300            # the default
```

- **All VMs of the VPC share these addresses.** One address has 64,512 ports, which is enough for about 1,000 interfaces with few connections each. Name more addresses for more: a VM then leaves by any of them.
- **Connections that are open do not go on when the VM moves**, also not when it moves live. New ones come from the same addresses. All else from the list above is the same.
- **You can change `addresses` at any time.** One that you take out gets no new connections. Those that are open go on for `drainSeconds`, and with 0 they end at once.
- **To go from `Shared` to `Dedicated`**, make the second `NATGateway` and then delete the first one. The older one counts while both are there. Open connections may end at that moment. A VM that runs then can still leave by the old address for new connections until it has ports of the new ones: for seconds, or for as long as these are full.
- **It never falls back.** If there is no way out by these addresses, a VM does not leave by another one.
- **A VM with [an address of its own](#own) leaves by that one**, and needs no ports here for that family.

How many ports are where:

```sh
kubectl get natgateways.ovn.ectobase.dev/internet -o json | jq '.status.addresses'
```

| Field | What it is |
|---|---|
| `inUse` | ports that VMs have |
| `silent` | how many of these are on hosts that do not answer the provider. They come back once the host is back, or the operator removes it |
| `waiting` | ports that nobody gets for ten minutes, as late answers may come |
| `free` | what VMs can still get. **Name one more address before this gets near 0** |
| `draining` | the address is not in `addresses` any more, and goes once all its ports are free |

### What `Ready` of a `NATGateway` says { #gateway-ready }

| Reason | Why | It ends |
|---|---|---|
| `Taken` | the VPC has an older `NATGateway`, or another one has the address | once that is gone |
| `NoForwarder` | the operator has no [machine that passes packets on](install.md#forwarders), so no VM gets out | once there is one |
| `NotFound`, `NotReady` | an address that you named is not there, or is not yours yet. The others work. With `Shared`, `NotReady` says that the operator's pool is not there | once it is |
| `Full` | VMs asked for ports, and all are in use or wait. What is open goes on | by itself, as soon as some are free. With `Dedicated`, one more address helps at once. With `Shared`, only the operator can add one |

With shared NAT by the host you see only `Taken`, as each host has ports of its own. If they run out, `NoWayOut` of the interfaces says so.

## Say who may reach a VM { #groups }

Without a group, all VMs of the VPC reach a VM, and nobody from outside, also if it has [a public address](#own). It may send anywhere, and to the outside if the VPC has a [`NATGateway`](#way-out). A **security group** changes that. This one lets only the
members of `web` in, and only at one port:

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: SecurityGroup
metadata:
  name: web
spec:
  vpcRef: {name: shop}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: SecurityGroup
metadata:
  name: db
spec:
  vpcRef: {name: shop}
  ingress:
    - from: {group: {name: web}}       # or prefix: 10.0.1.0/24
      ports: [{protocol: TCP, port: 5432}]
```

A `NetworkInterface` names its groups. You can change them while the VM runs. For an interface that was made with the VM, look up its name first:

```sh
kubectl get networkinterfaces.ovn.ectobase.dev -o custom-columns=NAME:.metadata.name,VM:.status.usedBy.name
kubectl patch networkinterfaces.ovn.ectobase.dev <name> --type=merge -p '{"spec":{"securityGroups":["db"]}}'
```

- **Rules only allow.** With several groups, a VM may do what any of them allows. A group without `ingress` lets nobody in, as `web` here.
- **Answers need no rule.**
- **Sending is free until a group of the interface has `egress`.** From then on, only what its groups list is allowed. An empty `egress: []` allows nothing. DHCP
  always works.
- **Protocols are TCP, UDP and ICMP.** Without `ports`, all protocols are meant. A range is `{protocol: TCP, port: 6000, endPort: 6010}`.
- **For a whole subnet, name its prefix and not a group.** A group costs the hosts two flows or more for each address in it.
- **A change is in effect within seconds**, but nothing says when every host has it. A host that has lost contact keeps the old rules until it is back.
- **If you take a right away**, open TCP connections end too. For UDP, and after a live move, there are [exceptions](how-it-works/limits.md#groups).

`Ready` of the group says if a rule cannot be put into effect, for example as it names a group that is not there. That part stays closed. `Ready` of
the interface says if it names such a group.

## Keep an interface or an address { #keep }

Make them yourself, and name the interface in place of the subnet. Then the next VM with it has the same addresses and the same MAC.

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata:
  name: web-1
spec:
  subnetRef: {name: web}
  address: 10.0.1.10        # or family: IPv4 for any free one
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata:
  name: web-1
spec:
  subnetRef: {name: web}
  addresses: [web-1]        # leave it out for free ones
```

```yaml
      ref: {apiGroup: ovn.ectobase.dev, kind: NetworkInterface, name: web-1}
```

One VM at a time can have an interface. Another one that names it waits.

## Reserve a public address { #public }

If the operator has a pool for your namespace, you can take single public addresses from it. The operator tells you its name.

A [`NATGateway`](#dedicated) uses them as the way out of a VPC, and [a single VM](#own) as its own address, in and out. **A load balancer cannot have one yet**: one that names it says so in `Ready`, and leaves
it alone. That [comes later](status.md#order).

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata:
  name: shop
spec:
  poolRef: {name: internet}   # in place of subnetRef
  family: IPv4                # or address: 198.51.100.7 for that one
```

```sh
kubectl wait ipaddresses.ovn.ectobase.dev/shop --for=condition=Ready --timeout=1m
kubectl get ipaddresses.ovn.ectobase.dev/shop -o jsonpath='{.status.address}'
```

- **It is yours until you delete the `IPAddress`**, whatever the operator changes. If the pool no longer has it, the condition `NoRange` says so. Once you delete it, somebody else may get it.
- **Take it out of the `NATGateway` or the `NetworkInterface` before you delete it.** An address that is deleted while it is in use goes only once nobody uses it any more.
- **`address` is a wish.** The first one who asks gets it.
- Neither the pool, the family nor the address can be changed.

`Ready` says why there is none yet. All but `Invalid` end by themselves once the reason is gone:

| Reason | Why |
|---|---|
| `NotFound` | there is no such pool, it is not for your namespace, or it is being deleted |
| `Full` | no address of the pool is free |
| `Taken` | somebody else has the address that you asked for, or gave it back a moment ago |
| `Invalid` | the pool has no range of this family, or not the address that you asked for |
| `NotReady` | the provider does not know the labels of your namespace yet |

## A public address for one VM { #own }

Reserve [an address](#public), at most one for each family that the VM has, and name it in the interface of the VM. [Make that interface yourself](#keep), so that it stays when the VM goes:

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: SecurityGroup
metadata:
  name: https
spec:
  vpcRef: {name: shop}
  ingress:
    - from: {prefix: 0.0.0.0/0}
      ports: [{protocol: TCP, port: 443}]
    - from: {prefix: "::/0"}
      ports: [{protocol: TCP, port: 443}]
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata:
  name: web-1
spec:
  subnetRef: {name: web}
  securityGroups: [https]
  publicAddresses: [shop, shop-v6]   # names of IPAddresses from a pool. Can be changed while the VM runs
```

```sh
kubectl wait networkinterfaces.ovn.ectobase.dev/web-1 --for=condition=PublicAddresses --timeout=1m   # once the VM runs
```

Then the address is the VM's, in both directions. The guest does not see it: it keeps its address inside the VPC, and the host translates one to one. It needs no `NATGateway`.

- **Nobody gets in without a security group that says so.** Groups see the real address of the client. **Open only what you need, and only to whom you need it.** Somebody who floods an open port uses up the
  [connections that this VM may have](how-it-works/limits.md#connections), and then it gets no new ones. Other VMs do not notice.
- **The VM leaves by it too**, and by nothing else for this family. What it sends with the other family goes the usual way of its VPC: by its [`NATGateway`](#way-out), or not at all if it has none. Other VMs of the VPC
  never leave by it.
- **Only TCP, UDP and ping pass**, with the errors that belong to them. No GRE, ESP or SCTP. And no tunnels at the UDP ports 4789, 6081 and 8472, as those are the ports of the hosts' own: what the VM sends there is refused.
- **It stays with the interface**, also when the VM is off, starts again or moves.
- **A live move keeps open connections, from both sides.** New ones from outside wait for a moment. [What a live move ends](how-it-works/limits.md#own-move) has the rest. **Turn on keepalives in your programs**: if one side ends a
  connection that was silent since the move, the other side may not hear it.
- **A new address does not touch what is open.** Connections by the `NATGateway` go on, and new ones take the new address. **If you take an address away, its connections end at once.**
- **An address goes to another VM of the same VPC at once**, when you take it from one interface and name it in the other. A packet that comes late for the first VM then reaches the second. Before a VPC of somebody else can have
  it, ten minutes pass.
- **Clients with a private address get no answer**, unless the operator [allows that range](install.md#way-out).
- **After the operator restored the provider, or removed a host by force**, a public address can be interrupted for a while. It comes back by itself.

The VM starts also if something is wrong with the address. The condition `PublicAddresses` of the interface says what:

```sh
kubectl get networkinterfaces.ovn.ectobase.dev/web-1 -o json | jq '.status.conditions[] | select(.type == "PublicAddresses")'
```

| Reason | Why | It ends |
|---|---|---|
| `NotFound`, `NotReady` | there is no such `IPAddress`, or it has no address yet | once it has one |
| `NotPublic` | it is an address of a subnet | name one from a pool |
| `SameFamily` | another one of the same family comes first in the list. An interface has at most one of each | name only one |
| `InUse` | another interface or a `NATGateway` has it. The message says which | once you take it away there |
| `Waiting` | the host of the VM that had it before did not close it yet, or the ten minutes run. The message says which, and until when | by itself |
| `NoForwarder` | the operator has no [machine that passes packets on](install.md#forwarders) | once there is one |
| `NotOpen` | no VM is on the network with this interface, for example as it is off, or its host did not take the address yet | once the VM runs. **It is also there for a moment after each live move**, and that is no fault |

## One address for several VMs { #balancer }

A **load balancer** has an address of a subnet, and spreads the connections to it over the interfaces with a label. It is for the VMs of its VPC.

```yaml
apiVersion: ovn.ectobase.dev/v1alpha1
kind: LoadBalancer
metadata:
  name: api
spec:
  vpcRef: {name: shop}
  subnetRef: {name: web}                    # where its addresses come from
  ports: [{protocol: TCP, port: 443, targetPort: 8443}]
  targets: {matchLabels: {app: api}}
```

```sh
kubectl label networkinterfaces.ovn.ectobase.dev <name> app=api
kubectl wait loadbalancers.ovn.ectobase.dev/api --for=condition=Ready --timeout=1m
kubectl get loadbalancers.ovn.ectobase.dev/api -o jsonpath='{.status}'       # its addresses, and which targets are ill
```

- **It gets a free address of each family of the subnet.** To keep one, make an `IPAddress` of the subnet as [above](#keep) and name it in
  `addresses`. Then it has only those that you name.
- **A target sees the address of the client**, as if there were no load balancer. Only a VM that reaches itself through it sees the load balancer's.
- **Security groups judge the client and the target**, as without a load balancer. A target has to let in its clients at its `targetPort`, and a client with
  `egress` has to be allowed to send there. A VM may always reach itself through it, and the health checks need no rule.
- **Which target a connection gets depends on the addresses and ports of both sides.** With `sessionAffinity: ClientIP`, all connections of a client get the
  same one, for as long as the healthy targets stay the same.
- **The host of a target checks it every second**, with a TCP connection to `targetPort`, or to the port in `healthCheck: {port: 10256}`. A new target gets connections after its first good
  check. After two failed ones it gets no new ones, and those that it has go on.
- **For UDP without `healthCheck`, a target is ill only if it says that nothing listens there** (ICMP). One that is silent counts as healthy. So name a TCP port, if the VM has one.
- **If no target is healthy, or none is there, new connections are refused at once**, and `Ready` says why. Those that are open go on for as long as their target answers.
- **At most 250 targets and 16 ports.** If more interfaces have the label, the oldest 250 are targets, and `Ready` says so.
- `ports`, `targets`, `healthCheck` and `sessionAffinity` can be changed. The network, the subnet and the addresses cannot.

After a live move of a client, [some connections hang](how-it-works/limits.md#live-move).

## Delete { #delete }

Delete in any order. What is still in use stays, takes nobody new, and goes with its last user. Its condition `Ready` says who that is.
