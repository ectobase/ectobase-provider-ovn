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
| [a restore](#restore) of the provider's etcd | nothing that is open, if the network of the VM and the `NATGateway` [are in the backup](#restore). New VMs wait, and a block whose wait is over is not given out yet | until each host has read everything anew |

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

**The backup is the truth.** After a restore there is what the backup has, and nothing is guessed: neither by the provider nor by you.

| | After the restore |
|---|---|
| a VM whose network is in the backup | keeps it, wherever it runs by now, also if it moved or started again since |
| a VM whose network is newer than the backup | runs on without a network. `NetworkReady` of the Machine says what is missing |
| any object that is newer than the backup, such as a VPC, or an address that you only reserved | is lost. Its address may go to somebody else |
| a VPC whose `NATGateway` is newer than the backup | is isolated, and its open connections to the outside end |
| what you changed or deleted since the backup | is as it was. Look at the rules of your security groups, and for each `NATGateway` that you deleted: the way out is open again |
| a VM that was cut off | stays cut off |

So **a backup is only as good as it is recent**.

If central is lost too, restore central first. If you restore central later, do all of this once more. The steps are the same in both cases.

1. Stop the provider in central:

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

**What breaks meanwhile.** While the provider is stopped, all goes on as [without it](how-it-works/index.md#away). Then each host reads the state anew, and closes the ports of VMs that it does not name. Until it is done, the
other hosts do not talk to it: **VMs on different hosts do not reach each other for about a minute** (59 and 61 seconds in the simulator). Those on one host do, and so do connections to the outside. The controller waits up to 10 seconds for the cells to say where their VMs run. The VMs of a cell that takes longer
have no network until it does.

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

1. Delete the Machines with an interface here, then the VPCs, subnets, interfaces and addresses. Only the controller can let go of them.
2. Uninstall the release in each cell, then in central.
3. Delete what no uninstall does, because every grant names it: `kubectl --context central delete networkplugin ovn.ectobase.dev`. Then the class.
4. On each host, the database and the switches stay:

    ```sh
    rm -r /var/lib/ectobase-ovn /var/lib/openvswitch
    ```

    The devices go with a restart of the host.
