---
title: "Operate"
description: "Updates, restarts, a lost host, a restore of the provider's etcd, and the removal"
---

# Operate

The commands have the names of [the installation](install.md): the release `ovn`, and `ectobase-system` as the namespace of the cell.

## Update { #update }

Upgrade central's part first, then each cell. Running VMs keep their network.

An agent from before the security groups refuses a VM with groups. But it does not see a group that you give to a VM that runs there already. So make the
first `SecurityGroup` only once all cells are upgraded. The same goes for the first `LoadBalancer`: an agent from before knows none, so its VMs do not reach it, and targets on
that host stay ill.

```sh
helm --kube-context central upgrade ovn deploy/helm/ectobase-provider-ovn -n ectobase-ovn-system -f ovn-central.yaml --wait
helm --kube-context cell-a  upgrade ovn deploy/helm/ectobase-provider-ovn -n ectobase-system -f ovn-cell-a.yaml --wait
```

| What restarts | How | Meanwhile |
|---|---|---|
| Open vSwitch | one host after the other | known connections go on, but for up to a quarter of a second in which a VM with a [limit](how-it-works/limits.md#bandwidth) can hardly send. New ones wait until OVN's flows are back, for 10 seconds at most |
| OVN and the agent | **on all hosts of the cell at once** | traffic goes on. The hosts take no new VM until they are ready again |

An update to another version of OVN or Open vSwitch was not tried yet.

## When something is down { #away }

[When something is away](how-it-works/index.md#away) says what goes on and what waits. Nothing needs a step of yours: each part goes on where it was once it
is back.

## Look at a host { #host }

```sh
kubectl --kubeconfig cell-a-admin.kubeconfig get hostproviderstatuses -o yaml         # is it ready, and why not
kubectl --context cell-a -n ectobase-system logs deployment/ovn-node-host-1 -c node   # the agent
kubectl --context cell-a -n ectobase-system exec deployment/ovn-node-host-1 -c ovn-controller -- ovn-nbctl show
```

Do not change anything in OVN by hand: the agent puts it back.

## The way out of the VMs { #way-out }

Only VPCs with a [`NATGateway`](use.md#way-out) take part in this. To see which these are:

```sh
kubectl --context central get natgateways.ovn.ectobase.dev -A
```

How many blocks of ports a host has, how many are free, and which VMs have none, [as the controller](#as-controller):

```sh
ovn get hoststates.dataplane.ovn.ectobase.dev cell-a.host-1 -o jsonpath='{.status.wayOut}'
```

`free` counts what every VM may have. The others are in use, or wait for ten minutes after their VM went. If something is wrong, such as forwarding that is off, `message` says so. The host
stays ready for VMs, as they still reach their VPC.

**If `free` gets near 0**, the next new VM may find no block. It runs, its interface says `NoBlock`, and it gets one by itself when a wait ends. To have more, name more addresses in
`nat.addressRanges`, or set a smaller `nat.portsPerVM`: [how to size it](install.md#way-out).

| What you do | What happens |
|---|---|
| restart or update the agent, OVN or Open vSwitch | open connections go on |
| change `nat.portsPerVM` or `nat.ports` | it counts for new VMs. One that runs keeps its ports |
| take away an address of the host, or leave it out of `nat.addressRanges` | the connections by that address end, and its VMs get ports of another one |
| `nat.enabled: false` | all connections to the outside end, and all rules go. The interfaces of VPCs with a `NATGateway` say `NotOffered` |

| What a user does | What happens |
|---|---|
| make a `NATGateway` | all interfaces of the VPC get a block at once, on every host. Watch `free` if it is a large VPC |
| delete the last one of a VPC | its connections to the outside end, and its blocks wait for ten minutes |
| make it again before that | each interface gets the block that it had |

**When something fails**, all of this mends itself:

| What fails | What breaks | For how long |
|---|---|---|
| a host is lost | the connections of its VMs to the outside end | they get out again once they run on another host |
| a host starts again | the same. All blocks that were in use or waited there wait anew, each for its own interface. Others get only those that were free | ten minutes from the start |
| the agent stops | nothing that is open. New VMs, changes, and the repair of rules that somebody removed wait | until it runs again |
| the provider is away | nothing that is open. A `NATGateway` that is made or deleted has no effect yet. [New VMs wait](how-it-works/index.md#away), with or without a way out. Blocks go on to VMs that the host knows of | until it is back |
| [a restore](#restore) of the provider's etcd | nothing that is open, if the `NATGateway` [is in the backup](#restore). New VMs wait, and a block whose wait is over is not given out yet | until each host has read everything anew, about half a minute in the simulator |

A block never goes to somebody else too early in any of these cases: a wait may only take longer.

**Something on the host removes all rules**, such as `nft flush ruleset` or a restart of `nftables.service`: the agent puts its own back within 10 seconds. Until then nothing of a VM gets out, not even
with its inner address, but **a VM may reach services of its host in this time**. So reload your firewall in a way that touches only your own tables.

**You install a host anew, and it keeps its address:** wait ten minutes before a VM starts there. The new host does not know which ports the old one gave out, and a late answer to a VM of before could
reach a new one.

## A lost host { #lost-host }

**There is nothing to do.** ectobase orders a [Fence](https://ectobase.dev/operate/fences/) for each VM of the host. If the host does not confirm within
`controller.flags.close-timeout` (30 seconds), all other hosts stop talking to it: [Cutting off a VM](how-it-works/index.md#cut-off). When it is back, it closes its
old ports, and then the others take it in again by themselves.

!!! warning "A host that still runs loses all its VMs' network"

    The second step cuts off the whole host, not one VM. It is taken only if the host does not answer.

## Restore the provider's etcd { #restore }

A backup is older than what runs. So the provider asks central and all cells which VMs there are, before it serves anybody. It makes
again what running VMs use and the backup lacks. **It has to know that it was restored**, so follow these steps. Running VMs keep their network
meanwhile.

1. Stop the provider in central:

    ```sh
    kubectl --context central -n ectobase-providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas=0
    kubectl --context central -n ectobase-providers wait pod --for=delete -l 'app.kubernetes.io/instance=ovn,app.kubernetes.io/component in (controller,apiserver)' --timeout=2m
    ```

2. Restore the etcd as [its documentation](https://etcd.io/docs/latest/op-guide/recovery/) says. An empty one counts as a restore too.
3. Say that it was restored. **This has to come before the API server starts:**

    ```sh
    kubectl --context central -n ectobase-providers create job --from=cronjob/ovn-restored ovn-restored-1
    kubectl --context central -n ectobase-providers wait job/ovn-restored-1 --for=condition=Complete --timeout=2m
    ```

4. Start it again, with the numbers of your values:

    ```sh
    kubectl --context central -n ectobase-providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas=2
    ```

5. Read the log of the controller. **It waits for every cell.** If one is gone for good, say so, [as the controller](#as-controller):

    ```sh
    ovn patch histories.record.ovn.ectobase.dev history --type=merge -p '{"spec":{"goneCells":["cell-b"]}}'
    ```

6. Look for what was made again, and for what could not be:

    ```sh
    kubectl --context central get vpcs.ovn.ectobase.dev,subnets.ovn.ectobase.dev,networkinterfaces.ovn.ectobase.dev,ipaddresses.ovn.ectobase.dev -A -o json |
      jq -r '.items[] | select(.metadata.annotations["ovn.ectobase.dev/made-again"] or any(.status.conditions[]?; .type == "NameTaken" or .type == "OffNetwork"))
        | "\(.kind) \(.metadata.namespace)/\(.metadata.name) \([.status.conditions[]? | select(.type != "Ready") | .message] | join(" "))"'
    ```

    A `SecurityGroup` is not made again, and one of the backup has the rules of then. Until you make it again it allows nothing, and the `NetworkInterface`
    that names it says `GroupNotFound` in `Ready`. Look at the rules that you changed since the backup.

    A `LoadBalancer` is not made again either. One of the backup has its targets at the places that they had. If a VM has got its address since, the VM keeps it, and `Ready`
    of the load balancer says so.

    A `NATGateway` is not made again either. If the backup does not have it, the VPC is isolated once the hosts read the restored state, and its open connections to the outside end. Make it
    again. One that was deleted after the backup is back, and opens the way out again: delete it.

    An object that was made again has lost its labels, and stays until you delete it. A VM with `OffNetwork` runs without its network: start it anew.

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

Change nothing there but `goneCells`, and delete the files when you are done.

## Remove it { #remove }

1. Delete the Machines with an interface here, then the VPCs, subnets, interfaces and addresses. Only the controller can let go of them.
2. Uninstall the release in each cell, then in central.
3. Delete what no uninstall does, because every grant names it: `kubectl --context central delete networkplugin ovn.ectobase.dev`. Then the class.
4. On each host, the database and the switches stay:

    ```sh
    rm -r /var/lib/ectobase-ovn /var/lib/openvswitch
    ```

    The devices go with a restart of the host.
