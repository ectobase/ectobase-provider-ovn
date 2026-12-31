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
`cell-a`, as ectobase's guide does. With images that you built, add `--set image.tag=<revision>` to each `helm` command.

## What it needs { #needs }

**On each host:**

- **The kernel modules `openvswitch`, `geneve` and `tun`.** The chart loads them if they are not there. It was tried on NixOS only, whose modules
  are elsewhere: set `node.modulesPath: /run/booted-system/kernel-modules/lib/modules` and `node.hostNixStore: true`.
- **No other Open vSwitch.** The provider brings its own, and keeps its database in `/var/lib/openvswitch`.
- **A DHCP client and a network manager that leave `ovn-*`, `ovnout*`, `ovs-system`, `br-int` and `genev_sys_*` alone.** `ovn-*` are the network
  devices of the VMs: a DHCP client on one asks the VM for an address. For dhcpcd that is
  `denyinterfaces ovn-* ovnout* ovs-system br-int genev_sys_*`.

**Connections:**

| From | To | Port | For |
|---|---|---|---|
| each host | each other host, also of other cells | UDP 6081 | the traffic of the VMs, in Geneve |
| each host | the provider's API server | TCP 30643, or yours | what its VMs need |
| the controller | the API of central and of each cell | theirs | grants and fences |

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

A VM leaves its VPC only if **you** offer a way out on the hosts, and **the user** makes a [`NATGateway`](use.md#way-out) for the VPC. All other VPCs stay isolated. The host
translates what the VMs send to the outside to an address of its own (shared NAT). Nobody outside can open a connection to a VM. To offer it, add this to the values of a cell, and
upgrade its release:

```yaml
nat:
  enabled: true
  interface: bond0        # the interface of the hosts that leads out
```

**Each host needs:**

- **Forwarding:** `net.ipv4.ip_forward=1`, and `net.ipv6.conf.all.forwarding=1` for IPv6. The agent does not switch it on, as it makes the host a router for others
  too, and says if it is off. A host that gets its IPv6 routes from router advertisements also needs `accept_ra=2` on that interface, or it loses them.
- **An address on that interface.** The first one of each family is used. To use others or more of them, name their ranges in `nat.addressRanges`.
- **nftables in the kernel.** The kernel loads what it needs by itself. If it may not, load `nf_tables`, `nft_ct`, `nft_nat`, `nft_chain_nat`, `nft_reject_inet`,
  `nf_conntrack_netlink`, `sch_ingress`, `cls_matchall` and `act_skbedit`.
- **A firewall that lets the VMs through.** The agent has a table of its own, `inet ectobase-nat`, and changes no rule of others. What another table drops stays
  dropped. Docker drops all that it does not forward itself. Then let the devices `ovnout*` through:

    ```sh
    for c in iptables ip6tables; do $c -I DOCKER-USER -i ovnout+ -j ACCEPT; $c -I DOCKER-USER -o ovnout+ -j ACCEPT; done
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

**Size it like this.** Ports of an interface that is gone, or that gave them back, wait for ten minutes, as answers to them may still come. Only the same interface gets them back before that, for example when its VM starts again.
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

The agent uses these on the host. Leave them to it: the marks and routing tables from `0x5ec00000` to `0x5ec003ff`, the rules of policy routing with the preferences 90 to 93, and the conntrack zones from
64512 on. OVN gets the zones below. It also sets `fwmark_reflect`.

## Settings { #settings }

`helm show values deploy/helm/ectobase-provider-ovn` has all of them with a comment. These are worth a look:

| Value | Default | Why |
|---|---|---|
| `node.flags.vm-bandwidth-per-vcpu`, `vm-bandwidth-max` | 1000, 10000 | [what a VM may send](how-it-works/limits.md#bandwidth), in Mbit/s |
| `node.flags.vm-packets-per-vcpu`, `vm-packets-max` | 0, no limit | [a VM that floods](how-it-works/limits.md#flood) |
| `node.flags.vm-connections-per-vcpu`, `vm-connections-max` | 8000, 32000 | [how many connections a VM may have](how-it-works/limits.md#connections) |
| `node.flags.vpc-group-flows` | 200000 | what the security groups and load balancers of one VPC may take of a host. What does not fit [stays closed](how-it-works/limits.md#groups) |
| `node.flags.metrics-bind-address` | 0, off | [the metrics of the agent](operate.md#way-out-metrics), on the host |
| `nat.*` | off | [the way out of VMs](#way-out), for VPCs with a `NATGateway` |
| `controller.flags.metrics-bind-address` | "0", off | [how full the pools of public addresses are](operate.md#pools) |
| `apiserver.replicas` | 2 | take 3 in production |
| `apiserver.etcdServers`, `etcdSecret` | the chart's own etcd, with one member | your own etcd. Start it with `--watch-progress-notify-interval=5s` |
| `apiserver.forwarderCASecret` | none | the CAs of the forwarders for public addresses. Nothing uses them yet |
| `certManager.enabled` | false | false: you fill three Secrets before the install. The comment in the values says which |

## Add a host or a cell later { #more }

Add the host to `node.hosts` and upgrade the release. For another cell install the second part there. The controller finds the cell by itself.
