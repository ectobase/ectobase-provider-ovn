---
title: "Operate"
description: "Updates, restarts, public addresses, a lost host, a restore of the provider's etcd, and the removal"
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

**A host may need about a minute.** One that the others stopped talking to, as a VM of it was fenced, takes part again by itself within about a minute after its connection is back. A new host gets its first VM after about a minute too.
It was 49 to 61 seconds in our measurement: when nothing changes, the provider's API tells a host only about once a minute how far it is, and the host waits for that.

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
| `nat.enabled: false` | all connections to the outside end, and all rules go. The interfaces of VPCs with a `NATGateway` say `NotOffered` |

| What a user does | What happens |
|---|---|
| make a `NATGateway` | all interfaces of the VPC get a block at once, on every host. Watch `free` if it is a large VPC |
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

`HostAddress` and `NotOffered` do not end by themselves. If you offer only one of IPv4 and IPv6 on purpose, leave out `NotOffered` in the first one.

### When something fails { #way-out-fails }

All of this mends itself:

| What fails | What breaks | For how long |
|---|---|---|
| a host is lost | the connections of its VMs to the outside end | they get out again once they run on another host |
| a host starts again | the same. All blocks that were in use or waited there wait anew, each for its own interface. Others get only those that were free | ten minutes from the start |
| the agent stops | nothing that is open. New VMs, more ports for a VM that needs them, changes, and the repair of rules that somebody removed wait | until it runs again |
| the provider is away | nothing that is open. A `NATGateway` that is made or deleted has no effect yet. [New VMs wait](how-it-works/index.md#away), with or without a way out. Blocks go on to VMs that the host knows of | until it is back |
| [a restore](#restore) of the provider's etcd | nothing that is open, if the network of the VM and the `NATGateway` [are in the backup](#restore). New VMs wait, and a block whose wait is over is not given out yet | until each host has read everything anew |

A block never goes to somebody else too early in any of these cases: a wait may only take longer.

**Something on the host removes all rules**, such as `nft flush ruleset` or a restart of `nftables.service`: the agent puts its own back within 10 seconds. Until then nothing of a VM gets out, not even
with its inner address, but **a VM may reach services of its host in this time**. So reload your firewall in a way that touches only your own tables.

**You install a host anew, and it keeps its address:** wait ten minutes before a VM starts there. The new host does not know which ports the old one gave out, and a late answer to a VM of before could
reach a new one.

## Public addresses { #pools }

An `AddressPool` has public addresses, of which customers [take single ones](use.md#public). They can only reserve them: **nothing uses one so far**, and the provider announces none.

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
| take a range away | nothing more is given out from it. The `IPAddress`es that have one of its addresses keep it, and say `NoRange` |
| delete the pool | it gives out nothing more, and goes once the last address was given back. Until then `Ready` says how many are left |
| two pools have some of the same addresses | none is given out twice. The younger pool has the condition `Overlaps`. Both go on, and an address that is in both counts as in use in both |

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

**What breaks meanwhile.** While the provider is stopped, all goes on as [without it](how-it-works/index.md#away). Then each host reads the state anew, and closes the ports of VMs that it does not name. A host asks for the state every 5 to 10 seconds while the API server is away, so all that reach it were done within 11 seconds after it was back: 4 and 6 hosts in the simulator, and 1,000 in a test. Until it is done, the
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

1. Delete the Machines with an interface here, then the VPCs, subnets, interfaces and addresses, and last the pools. Only the controller can let go of them.
2. Uninstall the release in each cell, then in central.
3. Delete what no uninstall does, because every grant names it: `kubectl --context central delete networkplugin ovn.ectobase.dev`. Then the class.
4. On each host, the database and the switches stay:

    ```sh
    rm -r /var/lib/ectobase-ovn /var/lib/openvswitch
    ```

    The devices go with a restart of the host.
