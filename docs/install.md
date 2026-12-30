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
- **A DHCP client and a network manager that leave `ovn-*`, `ovs-system`, `br-int` and `genev_sys_*` alone.** `ovn-*` are the network
  devices of the VMs: a DHCP client on one asks the VM for an address. For dhcpcd that is
  `denyinterfaces ovn-* ovs-system br-int genev_sys_*`.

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

    It has who owns which address, and which hosts are cut off. [After a loss](operate.md#restore) the provider finds much of it again from the
    running VMs, but not addresses that you only reserved, and no VPC without a VM.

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

## Settings { #settings }

`helm show values deploy/helm/ectobase-provider-ovn` has all of them with a comment. These are worth a look:

| Value | Default | Why |
|---|---|---|
| `node.flags.vm-bandwidth-per-vcpu`, `vm-bandwidth-max` | 1000, 10000 | [what a VM may send](how-it-works/limits.md#bandwidth), in Mbit/s |
| `node.flags.vm-packets-per-vcpu`, `vm-packets-max` | 0, no limit | [a VM that floods](how-it-works/limits.md#flood) |
| `node.flags.vm-connections-per-vcpu`, `vm-connections-max` | 8000, 32000 | [how many connections a VM may have](how-it-works/limits.md#connections) |
| `node.flags.vpc-group-flows` | 200000 | what the security groups and load balancers of one VPC may take of a host. What does not fit [stays closed](how-it-works/limits.md#groups) |
| `apiserver.replicas` | 2 | take 3 in production |
| `apiserver.etcdServers`, `etcdSecret` | the chart's own etcd, with one member | your own etcd. Start it with `--watch-progress-notify-interval=5s` |
| `certManager.enabled` | false | false: you fill three Secrets before the install. The comment in the values says which |

## Add a host or a cell later { #more }

Add the host to `node.hosts` and upgrade the release. For another cell install the second part there. The controller finds the cell by itself.
