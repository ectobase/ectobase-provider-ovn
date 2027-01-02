---
title: "Install"
description: "What the provider needs, its two parts, and the class that users name"
---

# Install

!!! warning "Only tried in a test"

    The tests [`make test-install`](contribute.md#chart) and [`make test-hosts`](contribute.md#hosts) do what this page says, the second one
    with VMs of customers on two hosts. There is no release: [build the images](contribute.md#chart) first.

There is one chart, and you install it twice or more:

| Part | Where | What runs |
|---|---|---|
| central's | the Kubernetes of central | the API server with its etcd, and the controller |
| the hosts' | the Kubernetes of each cell | Open vSwitch, OVN and the agent, on each host |

You need central and a cell, [installed with cert-manager](https://ectobase.dev/operate/install/). The commands call their contexts `central` and
`cell-a`, as ectobase's guide does. With images that you built, add `--set-string image.tag=<revision>` to each `helm` command.

## What it needs { #needs }

**On each host:**

- **The kernel modules `openvswitch`, `geneve` and `tun`.** The chart loads them if they are not there. It was tried on NixOS only, whose modules
  are elsewhere: set `node.modulesPath: /run/booted-system/kernel-modules/lib/modules` and `node.hostNixStore: true`.
- **nftables in the kernel.** The kernel loads what it needs by itself. If it may not, load `nf_tables`, `nft_ct` and `nft_fib_inet`. Without them the VMs go on, and the message in the host's `HostState` says so.
- **No other Open vSwitch.** The provider brings its own, and keeps its database in `/var/lib/openvswitch`.
- **A DHCP client and a network manager that leave `ovn-*`, `nat0`, `pub0`, `refuse0`, `ovs-system`, `br-int`, `br-nat` and `genev_sys_*` alone.** `ovn-*` are the network
  devices of the VMs: a DHCP client on one asks the VM for an address. For dhcpcd that is
  `denyinterfaces ovn-* nat0 pub0 refuse0 ovs-system br-int br-nat genev_sys_*`.

**Connections:**

| From | To | Port | For |
|---|---|---|---|
| each host | each other host, also of other cells | UDP 6081 | the traffic of the VMs, in Geneve |
| each host | the provider's API server | TCP 30643, or yours | what its VMs need |
| the controller | the API of central and of each cell | theirs | grants and fences |

**The tunnels are not in the kernel's table of connections.** Geneve sends each connection of a VM from another port, so each would take two places more there, one for each direction. The table `inet ectobase-tunnels` of nftables prevents that, on every host. Your firewall needs nothing else because of it:
both directions go to port 6081, so no packet counts as the answer to another one, and the port has to be open by its number anyway.

**MTU:** Geneve adds 58 bytes to each packet over IPv4, and 78 over IPv6. With 1500 between the hosts, VMs get 1422, which fits both. If your
network has more, set `controller.flags.mtu` before you make the first VPC.

## 1. Central's part { #central }

1. Choose the address of the API server. The hosts reach it from outside of central's Kubernetes: by the address of a node, or of a load
   balancer that passes TLS through as it is. Write `ovn-central.yaml`:

    ```yaml
    server: https://<address>:30643
    certManager:
      enabled: true
    ```

2. Install it, in another namespace than `ectobase-providers`. Its programs run there, but whatever registers a provider must not:

    ```sh
    helm --kube-context central install ovn deploy/helm/ectobase-provider-ovn \
      -n ectobase-ovn-system --create-namespace -f ovn-central.yaml --wait
    ```

3. See that central has the new kinds, and takes the provider for ready:

    ```sh
    kubectl --context central wait apiservice/v1alpha1.ovn.ectobase.dev --for=condition=Available --timeout=2m
    kubectl --context central get networkplugin ovn.ectobase.dev
    kubectl --context central api-resources --api-group=ovn.ectobase.dev
    ```

    The last one lists nothing at first: central looks only once a minute which kinds there are. Until then it says `no matches for kind "VPC"`.

!!! danger "The etcd of the provider needs a backup"

    It has who owns which address, and which hosts are cut off. [After a loss](operate.md#restore) there is only what the last backup has. A VM whose
    network is newer has none until you make it again. So make a backup often.

## 2. The hosts of a cell { #hosts }

1. Write `ovn-cell-a.yaml`. The hosts have the names and nodes of `cell.hosts` in [the cell's values](https://ectobase.dev/operate/cell/):

    ```yaml
    server: https://<address>:30643   # the same as in central
    apiserver: {enabled: false}
    etcd: {enabled: false}
    controller: {enabled: false}
    node:
      enabled: true
      cell: cell-a
      hosts:
        - {name: host-1, node: worker-1}
        - {name: host-2, node: worker-2, tunnelAddress: 10.0.0.12}
      tolerations:
        - {key: ectobase.dev/host, operator: Exists, effect: NoSchedule}
    ```

    `tunnelAddress` is where the other hosts send the traffic of the VMs. Without it that is the IP of the node.

2. Install it in the namespace of the cell. The host's certificate is there, and the agent uses it:

    ```sh
    helm --kube-context cell-a install ovn deploy/helm/ectobase-provider-ovn \
      -n ectobase-system -f ovn-cell-a.yaml --wait
    ```

3. See that the hosts are ready for it, as an [administrator of the cell](https://ectobase.dev/operate/cell/#become-a-cell-admin):

    ```sh
    kubectl --kubeconfig cell-a-admin.kubeconfig get hostproviderstatuses -o yaml
    ```

    If a host is not, the message says why.

If central and the cell share one Kubernetes, use another namespace for the cell. The release can have the same name.

## 3. The class { #class }

Users name it in the interfaces of their VMs:

```sh
kubectl --context central apply -f - <<X
apiVersion: networking.ectobase.dev/v1alpha1
kind: NetworkAttachmentClass
metadata:
  name: ovn
spec:
  plugin: ovn.ectobase.dev
  liveMigration: true
X
```

Then [make a VPC](use.md).

## 4. Let the VMs out { #way-out }

A VM leaves its VPC only if **you** offer a way out, and **the user** makes a [`NATGateway`](use.md#way-out) for the VPC. All other VPCs stay isolated. The simplest way is **shared NAT by the host**: the host
translates what the VMs send to the outside to an address of its own. Nobody outside can open a connection to a VM. If you have [forwarders](#forwarders), you can offer [shared NAT from a pool](#shared-pool) in its place.

For shared NAT by the host, add this to the values of a cell, and upgrade its release:

```yaml
nat:
  enabled: true
  interface: bond0        # the interface of the hosts that leads out
```

**Each host needs:**

- **Forwarding:** `net.ipv4.ip_forward=1`, and `net.ipv6.conf.all.forwarding=1` for IPv6. The agent does not switch it on, as it makes the host a router for others
  too, and says if it is off. A host that gets its IPv6 routes from router advertisements also needs `accept_ra=2` on that interface, or it loses them.
- **IPv6 in the kernel**, also if your hosts and VMs use only IPv4: no `ipv6.disable=1`, and no `disable_ipv6` for all devices. Linux has an IPv6 address on the device `nat0`.
- **An address on that interface.** The first one of each family is used. To use others or more of them, name their ranges in `nat.addressRanges`.
- **nftables in the kernel.** The kernel loads what it needs by itself. If it may not, load `nf_tables`, `nft_ct`, `nft_nat`, `nft_chain_nat`, `nft_numgen`, `nft_reject_inet`, `nft_reject_netdev`,
  `nf_conntrack_netlink` and `nfnetlink_cttimeout`.
- **A firewall that lets the VMs through.** The agent has tables of its own, and changes no rule of others. What another table drops stays
  dropped. Docker drops all that it does not forward itself. Then let the device `nat0` through:

    ```sh
    for c in iptables ip6tables; do $c -I DOCKER-USER -i nat0 -j ACCEPT; $c -I DOCKER-USER -o nat0 -j ACCEPT; done
    ```

**How many VMs get out.** Each interface of a VM has 64 ports of an address of the host at first. With so many ports it can have as many connections at once **to the same destination**, which is an
address with a port, and as many again to the next one. When half of them are in use for one destination, it gets as many again as it has, up to 4,096. What it has not needed for five minutes
goes back. A VM with two interfaces counts twice. **Only interfaces of a VPC with a `NATGateway` count**: those of an isolated one take none.

| Connections to one destination at the same time | Ports that the interface has |
|---|---|
| up to 31 | 64 |
| up to 63 | 128 |
| up to 127 | 256 |
| up to 255 | 512 |
| up to 511 | 1,024 |
| up to 1,023 | 2,048 |
| more | 4,096 |

An address has 32,768 ports with the default of `nat.ports`. So this many interfaces get out at once, if none needs more than it has at first:

| `nat.startPorts` | one address | two addresses | four addresses |
|---|---|---|---|
| 64 | 512 | 1,024 | 2,048 |
| 128 | 256 | 512 | 1,024 |
| 256 | 128 | 256 | 512 |

**Size it like this.** Ports of an interface that is gone, or that gave them back, [wait for ten minutes](how-it-works/limits.md#wait). Only the same interface gets them back before that.
So for each family:

> ports = those of all interfaces of VPCs with a `NATGateway` on the host at the same time + those of different ones that went from it within ten minutes

An interface that moves in from another host counts as new, and so do all interfaces of a VPC that gets its `NATGateway`. Two more things to know:

- **First come, first served.** There is no reserve for new VMs. A few VMs with very many connections can take what is there, and then a new one has no way out until something is free. The interface says `NoBlock`, or
  `NoMoreBlocks` if it has some and needs more. [Watch it](operate.md#way-out-metrics), and have some room.
- **If it is too little**, take more addresses in `nat.addressRanges`, or a smaller `nat.maxPorts`, so that one VM takes less. A larger `nat.startPorts` is for VMs that open more than about 30 connections to one
  destination at once: those beyond their ports wait for about a second, as most programs ask again then.

*Example:* up to 40 such interfaces run on a host, and at busy times 20 new ones come within ten minutes, in place of others. Five of them have 500 connections to one database each, the others few. That is
55 × 64 + 5 × 1,024 = 8,640 ports. One address has 32,768, which is enough, also if ten more VMs begin to need 1,024. *Many VMs:* 400 on a host, and 50 new ones within ten minutes, take
450 × 64 = 28,800 ports at first. That leaves room for only about four VMs with 1,024. Take two addresses.

- **IPv4 and IPv6 count apart**, each with its own addresses.
- **Set `nat.vmsPerHost` to how many interfaces have to get out of a host at first**, 24 by default. If the values are not enough for that, no VM of the host gets a way out, and its
  [`HostState`](operate.md#way-out) says which values would do. The agent never gives a VM less than that by itself, unless nothing else is left.
- **`nat.ports` may be ports that the host uses too**, as the default is. Neither gets the answers of the other. What the host has in use for a destination, a VM lacks there.

**What VMs reach:** public addresses. Not private, link-local, shared (`100.64.0.0/10`) and multicast ones, and also not by the detour of an IPv6 address that contains one. Open private
ranges with `nat.allowPrivate`, for example for your DNS server. **Never open are** the host itself, the addresses at which hosts have their tunnels, UDP ports 4789, 6081 and
8472 anywhere, and Services of Kubernetes and ports of Docker on the host. No VPC reaches another one this way.

!!! warning "A VM comes from the address of its host"

    Whoever trusts the address of a host, such as an NFS server or a firewall in front of the hosts, trusts all VMs on it. Think of that before you open a private range, and use
    addresses that nobody trusts in `nat.addressRanges`.

**These are the agent's:**

- **The bridge `br-nat`** in Open vSwitch, with the devices `nat0`, `pub0` and `refuse0`, and the tables `inet ectobase-nat` and `netdev ectobase-nat` of nftables.
- **The addresses `169.254.128.0/20` and `fdc8:6bbb:4fad::/64`.** Each VM has one of them on its host, and Linux translates that. They never leave the host, and every host has the same. Nothing else of the host may use them:
  the agent offers no way out if an interface has one, such as the link to a router. Then [take others](#local-ranges).
- **The conntrack zones from 63488 on.** OVN gets those below.


It uses no marks, no rules of policy routing and no routing table of its own, so what the rules of others do with these changes nothing. It is tested beside the rules of Calico and kube-proxy, by iptables and by nftables. Cilium is not tested.
Four things of others get in the way:

- **Rules that drop what the host forwards.** Let `nat0` through, as with Docker above.
- **Rules that give what comes by the way out another conntrack zone, or no connection (`notrack`).** Then no answer finds its VM. Calico does that for a policy with `doNotTrack` on a host endpoint.
- **Rules that translate before ours**, at a priority before 99 of `postrouting`. Then a VM leaves by any port of the host, and not only by its own ones. It still gets its own answers, and nobody else does. Calico, kube-proxy and Docker come after ours.
- **Something else with addresses of `169.254.128.0/20`**, such as the links of BGP to your routers. The address for metadata (`169.254.169.254`), NodeLocal DNS, Calico's gateway and what OVN-Kubernetes takes by default are not among them.

**To take others**{ #local-ranges }, name a range of IPv4 and one of IPv6 with at least 4,096 addresses each (`/20` and `/116`), which your hosts need for nothing else:

```yaml
node:
  flags:
    nat-local-ranges: 169.254.64.0/20,fdc8:6bbb:4fad::/64
```

Do it before the hosts have VMs, if you can. Later it ends the open connections of those that leave by an address of their host. Linux forgets its half of them only when it times out, and until then a VM cannot use the same port for the same destination again.

### DNS servers for all VPCs { #dns }

A user names the DNS servers of a VPC [in the VPC](use.md#dns). You can set some for all VPCs that name none, in the values of central:

```yaml
controller:
  flags:
    default-dns-servers: [198.51.100.53, "2001:db8::53"]
```

- **The users see them** in `status.dnsServers` of the VPC. One that names a server of its own gets none of yours.
- **The questions come from the address after the translation**: that of the host or of the [pool for shared NAT](#shared-pool), a public one of the VPC with the type `Dedicated`, or the VM's [own](use.md#own). Your server has to let these in.
- **If the server has a private address**, or one of `100.64.0.0/10`, open it with `nat.allowPrivate` in the values of each cell, and [on the forwarders](#forwarder-needs).
- **VMs without a way out get them too, and never an answer**: those of a VPC without a `NATGateway`, if they have no address of their own. They wait for each name until they give up. Tell the users of such VPCs to name a server inside.
- **A change is in effect once the controller has started again**, which the upgrade of the release does. VMs that run [hear of it late](use.md#dns), for IPv6 perhaps never by themselves, so keep the old server or its address.

## 5. Give VPCs and VMs public addresses of their own { #forwarders }

With the type [`Dedicated`](use.md#dedicated) a `NATGateway` has public addresses that no other VPC has, and [a VM can have one for itself](use.md#own), in and out. They belong to no host. So you need **forwarders**: a few Linux machines that pass
packets on between the hosts and the outside. Each of them has all addresses, so any can fail. Take two or more.

```mermaid
flowchart LR
  h1["host"]:::host <-- "tunnel" --> f1["forwarder"]:::cell
  h1 <-- "tunnel" --> f2["forwarder"]:::cell
  f1 <--> r["your router"]:::neutral
  f2 <--> r
  r <--> out["outside"]:::neutral
  classDef cell fill:#CFF1EC,stroke:#0D8A88,color:#042D31
  classDef host fill:#DCE9F5,stroke:#3F6E9A,color:#042D31
  classDef neutral fill:#EEF3F3,stroke:#647F84,color:#042D31
```

Forwarders belong to no cell. One can be a node of any Kubernetes, a host of ectobase, or a router without Kubernetes. The steps are the same but for the third.

1. **Make a CA for forwarders**, and name it in central. Take one of its own: whoever has a certificate `forwarder:<name>` from it can read which host has which public port.

    ```sh
    kubectl --context central -n ectobase-providers create secret generic ovn-forwarder-ca --from-file=ca.crt
    ```

    ```yaml
    # the values of central
    apiserver:
      forwarderCASecret: ovn-forwarder-ca
    ```

2. **Make a `Forwarder` for each machine**, and a [pool](operate.md#pools) with the addresses:

    ```sh
    kubectl --context central apply -f - <<X
    apiVersion: ovn.ectobase.dev/v1alpha1
    kind: Forwarder
    metadata: {name: edge-1}
    spec: {address: 10.0.0.21}    # where the hosts send to. For a host of ectobase: {host: cell-a.host-1}
    X
    ```

3. **Start the program there**: [with the chart](#forwarder-chart) or [on a router](#forwarder-router).
4. **Tell your network the way** to the addresses: [below](#forwarder-route).
5. See that it is ready. If not, the message says what is missing:

    ```sh
    kubectl --context central wait forwarders.ovn.ectobase.dev/edge-1 --for=condition=Ready --timeout=2m
    kubectl --context central get forwarders.ovn.ectobase.dev -o wide
    ```

### What the machines need { #forwarder-needs }

**A forwarder:**

- **Linux with the modules** `openvswitch` and `geneve`, and `nf_tables`, `nft_ct` and `nft_fib_inet`, which the kernel loads by itself if it may. On a node the chart loads the first two, if it may.
- **These are the agent's:** the bridge `br-edge` in Open vSwitch, the device `edge0`, the routing table `0x5f000000`, the rules of policy routing with the preference 94, routes with the protocol 94, and the table `ectobase-forwarder` of nftables. It sets no marks.
  The table of nftables keeps the kernel from remembering the connections that pass here. So kube-proxy does not masquerade them, and a flood does not fill the kernel's table of connections.
- **Forwarding:** `net.ipv4.ip_forward=1`, and `net.ipv6.conf.all.forwarding=1` for IPv6. The agent says if it is off, and changes nothing.
- **A default route for each family** that the pools have, in the main table or in a VRF. The next routers of this route are those that it looks at. It may be static, or come from BGP.
- **`net.ipv4.fib_multipath_hash_policy=1`, and the same for `ipv6`**, if that route has more than one next router. Otherwise all packets from one address to another take the same one. The chart sets both if they are 0.
  `node.multipathHashPolicy: false` leaves that to you, and the agent says if it is missing.
- **UDP port 6081** open from and to all hosts, and a way to the provider's API server.
- **A firewall that lets the packets through**, from and to the device `edge0`. The agent changes no rule of others. **Docker drops all that it does not forward itself**, unless forwarding was on before it started. So on a
  machine with Docker:

    ```sh
    for c in iptables ip6tables; do $c -I DOCKER-USER -i edge0 -j ACCEPT; $c -I DOCKER-USER -o edge0 -j ACCEPT; done
    ```

**Each host of the cells**, for both:

- **`net.ipv6.conf.all.forwarding=1`** for IPv6. For IPv4 nothing is needed. `nat.enabled` can stay off: it is for shared NAT by the host.
- **`nat.allowPrivate`** counts here too, also if `nat.enabled` is off. The other values of `nat` in a cell are for shared NAT by the host. It also says which clients with a private address get an answer from a VM with a public one.
- **`net.netfilter.nf_conntrack_tcp_loose=1`**, the default of Linux, so that open connections to [an address of a VM](how-it-works/limits.md#own-move) go on after a live move. With 0 they end. Nobody checks it.

**MTU:** a packet of a VM has to fit through the tunnel, as between hosts. Nothing else is to be set. If a packet from outside is too large for a VPC, the sender hears it from the forwarder.

### On a node, with the chart { #forwarder-chart }

```yaml
# the values of the release on the Kubernetes of these nodes
certManager:
  enabled: true
node:
  forwarderIssuer: ovn-forwarders     # an Issuer in this namespace, with the CA of step 1
  forwarders:
    - {name: edge-1, node: worker-9, tunnelAddress: 10.0.0.21}
```

- `name` is that of the `Forwarder`. Without `tunnelAddress` it is the IP of the node, and has to be `spec.address`.
- **The Kubernetes may have nothing else of ectobase**: [install a release there](#forwarder-alone).
- **On the node of a host**, name the node and nothing else: the agent of the host does both. The `Forwarder` names the host then. If its VMs leave by the address of the host, a service of the machine on one of [`nat.ports`](#way-out) is not there for VMs with public addresses of their own: what comes from them for these ports is dropped, unless it answers.
- `vrf` names the VRF with the way to the outside, if it is not in the main table.
- `flags` has those of `node.flags` that differ on this machine.
- Without cert-manager, fill the Secret `<release>-forwarder-<name>-tls` with `tls.crt` and `tls.key`.

#### In a Kubernetes that has nothing else of ectobase { #forwarder-alone }

Write `ovn-edge.yaml`. It names neither a cell nor hosts:

```yaml
server: https://<address>:30643   # the same as in central
apiserver: {enabled: false}
etcd: {enabled: false}
controller: {enabled: false}
certManager: {enabled: true}
node:
  enabled: true
  forwarderIssuer: ovn-forwarders
  forwarders:
    - {name: edge-1, node: worker-9, tunnelAddress: 10.0.0.21}
```

The agent has to know the CA of the provider's API server. In a cell core puts it there, and here you do. Make the Issuer in this namespace too, before the last command:

```sh
kubectl --context central -n ectobase-providers get secret ovn-apiserver-tls -o go-template='{{index .data "ca.crt" | base64decode}}' > provider-ca.crt
kubectl --context edge create namespace ovn-forwarders
kubectl --context edge -n ovn-forwarders create configmap ectobase-central-trust --from-file=provider-ca.crt
helm --kube-context edge install ovn deploy/helm/ectobase-provider-ovn -n ovn-forwarders -f ovn-edge.yaml --wait
```

If that Kubernetes restricts pods by [Pod Security](https://kubernetes.io/docs/concepts/security/pod-security-admission/), the namespace needs the level `privileged`. These pods use the network of the machine.

### On a router, with containers { #forwarder-router }

[`deploy/router`](https://github.com/ectobase/ectobase-provider-ovn/tree/main/deploy/router) has a file for `docker compose` and `podman-compose`. It starts what the chart starts, in the network of the router.

1. Load the modules at each start of the machine, and allow forwarding:

    ```sh
    printf '%s\n' openvswitch geneve > /etc/modules-load.d/ectobase.conf
    printf '%s\n' net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1 > /etc/sysctl.d/ectobase.conf
    ```

2. Put three files into `/etc/ectobase/forwarder`: `tls.crt` and `tls.key` with the name `forwarder:edge-1` and the usage "client authentication", from the CA of step 1, and `provider-ca.crt`, the CA of the provider's API server.
   That one is `ca.crt` of the Secret `ovn-apiserver-tls` in central. To renew the certificate, replace the files. The agent reads them again.
3. Copy `compose.yaml` and `env.example`, this one as `.env`, and fill it in.
4. `docker compose up -d`, or `podman-compose up -d`. Podman starts the containers again after a start of the machine only with `systemctl enable podman-restart`.

**An Open vSwitch that runs on the router already cannot stay beside this one**, as the kernel has room for one.

### The way to the addresses { #forwarder-route }

While a forwarder is ready, and only then, its kernel has a route for each range of the pools, to the device `edge0` and with the protocol number 94. **Pass that route on to your network.** The provider speaks no BGP itself.

The addresses of a range belong to VMs, whoever asks on this machine, also in another VRF. **Only a route for a part of the range comes first**, such as the one for the network of the uplink with your next router. What comes here for these addresses reaches no VM, so leave them out of the
pool. The agent looks for such routes every 10 seconds, and its log names each.

- **With FRR:** `redistribute kernel` with a list of your ranges. [`frr.conf.example`](https://github.com/ectobase/ectobase-provider-ovn/blob/main/deploy/router/frr.conf.example) is a complete one, for IPv4 and IPv6.
- **Without BGP:** let keepalived look whether the route is there, and move an address that your router sends to.

Your router should spread connections over all forwarders (ECMP), by addresses and ports. On Linux that is again `fib_multipath_hash_policy=1`. Two things to know:

- **How fast it notices a lost forwarder is up to your router.** One that is well takes back its route by itself. One without power cannot, and your router sends to it until BGP or BFD says that it is gone: 3 seconds with the timers of the
  example.
- **All parts of a cut packet have to reach the same forwarder.** A Linux router does that. Ask the maker of another one.

### How many VMs one address of a VPC serves { #dedicated-size }

An address has 64,512 ports for each family, for all hosts together. An interface has 64 at first, and [gets more](#way-out) as it needs them, as with shared NAT by the host. So **one address is enough for about 1,000 interfaces** that need few. `controller.flags.nat-start-ports`,
`nat-max-ports` and `nat-wait` are for this what `nat.startPorts`, `nat.maxPorts` and the ten minutes are for shared NAT by the host. The customer names more addresses when one is too little.

### Shared NAT from a pool { #shared-pool }

With [shared NAT by the host](#way-out), VMs leave by an address of their host. With forwarders, they can leave by public addresses of a pool instead. Make an [`AddressPool`](operate.md#pools) for it, and name it in the values of **central**:

```yaml
nat:
  shared:
    pool: shared-nat
```

Nothing changes for the customers: their `NATGateway` is of type `Shared` as before. The controller takes an address from the pool when a VM needs ports and no address in use has any left, and gives it back once nobody has ports of it. VMs of several VPCs share an
address, and a port belongs to one of them at a time. With 64 ports for each VM, 10,000 VMs need 10 addresses. Those that need more take more.

| | Shared NAT by the host | Shared NAT from a pool |
|---|---|---|
| The hosts need | a public address each, and a way out of their own | the tunnel to the forwarders |
| The outside sees | the address of a machine of yours | an address that is for VMs alone |
| When a VM needs more ports | its host gives them | the provider gives them. While it is away, nobody gets more |
| All forwarders are away | nothing changes | no VM gets out |
| Who had this address and port? | the host knows, as long as it is there | the log of the controller, [for all](operate.md#who-was-it) |

- **If the pool is full or no forwarder is there, nobody goes back to the address of the host.** A VM without ports has no way out then, and its interface and the `NATGateway` say why. Only VMs from before the change [keep the old way](#shared-pool-change) for a while.
- **How many ports a VM gets** is as for [the addresses of a VPC](#dedicated-size), by the same flags.
- **Let the pool select no namespaces.** If it does, customers and shared NAT take from the same one. That is safe, but it is full sooner.
- **Look at [how full it is](operate.md#pools)**, as no customer can add an address here.

#### Turn it on and off { #shared-pool-change }

You can do that while VMs run. First check that the [forwarders](#forwarders) are `Ready`, and leave `nat.enabled` of the cells on. If you name another pool, what is open goes on as well.

- What a VM has open goes on by the old way. Everything new goes by the new way, as soon as the VM has ports there: within seconds, but not while the pool is full or not there. Until then a VM that ran before you turned it on
  goes on by the address of its host. One that starts later never does.
- Its old ports are free once nobody has a connection by them. An open connection keeps them for as long as it lasts, or until the VM moves.
- **Switch `nat.enabled` off only once the old ports are empty**: then `ectobase_ovn_way_out_ports{state="used"}` is 0 on [each host](operate.md#way-out-metrics). `nat.enabled: false` ends at once what still goes by the address of a host.

## Settings { #settings }

`helm show values deploy/helm/ectobase-provider-ovn` has all of them with a comment. These are worth a look:

| Value | Default | Why |
|---|---|---|
| `node.flags.vm-bandwidth-per-vcpu`, `vm-bandwidth-max` | 1000, 10000 | [what a VM may send](how-it-works/limits.md#bandwidth), in Mbit/s |
| `node.flags.vm-packets-per-vcpu`, `vm-packets-max` | 0, no limit | [a VM that floods](how-it-works/limits.md#flood) |
| `node.flags.vm-connections-per-vcpu`, `vm-connections-max` | 8000, 32000 | [how many connections a VM may have](how-it-works/limits.md#connections) |
| `node.flags.vpc-group-flows` | 200000 | what the security groups and load balancers of one VPC may take of a host. What does not fit [stays closed](how-it-works/limits.md#groups) |
| `node.flags.probe-*` | 2 seconds | [how fast a lost forwarder or router is noticed](operate.md#probes) |
| `node.flags.forwarder-pings-per-address`, `forwarder-pings`, `forwarder-icmp-errors` | 200, 1000, 1000 a second | [pings and errors of addresses that several VMs share](operate.md#forwarder-icmp) |
| `node.flags.metrics-bind-address` | 0, off | [the metrics of the agent](operate.md#way-out-metrics), on the host |
| `nat.*` | off | [shared NAT by the host](#way-out), in the values of a cell |
| `nat.shared.pool` | none | [shared NAT from a pool](#shared-pool) in its place, in the values of central |
| `controller.flags.default-dns-servers` | none | [the DNS servers](#dns) of VPCs that name none |
| `controller.flags.metrics-bind-address` | "0", off | [how full the pools](operate.md#pools) and the [addresses of `NATGateway`s](operate.md#dedicated-metrics) are, and whether [those of VMs](operate.md#own-metrics) are open |
| `apiserver.replicas` | 2 | take 3 in production |
| `apiserver.etcdServers`, `etcdSecret` | the chart's own etcd, with one member | your own etcd. Start it with `--watch-progress-notify-interval=5s` |
| `apiserver.forwarderCASecret` | none | the CAs of the [forwarders](#forwarders). Without it there are none |
| `node.forwarders`, `node.forwarderIssuer` | none | [which machines are forwarders](#forwarder-chart), and who makes their certificates |
| `node.multipathHashPolicy` | true | [spreads the connections over the forwarders](#forwarder-needs). It counts for all that the machine sends |
| `controller.flags.nat-start-ports`, `nat-max-ports`, `nat-wait` | 64, 4096, 10m | [the ports of public addresses](#dedicated-size), for `Dedicated` and for shared NAT from a pool. A shorter wait lets late answers reach the next VM |
| `certManager.enabled` | false | false: you fill three Secrets before the install. The comment in the values says which |

## Add a host or a cell later { #more }

Add the host to `node.hosts` and upgrade the release. For another cell install the second part there. The controller finds the cell by itself.
