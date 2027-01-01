# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# make test-install: installs core and this provider, and checks that a VPC gets Ready, that a public address
# can be reserved, and that the host is ready by the word of its agent, also after each of its pods was replaced.

# shellcheck source=nix/chart/install.sh
source "$(dirname "$0")/install.sh"

for_central=("${forwarders_in_central[@]}")
before_central() { forwarder_ca; }
before_cell() { forwarder_issuer "$ns"; }
install_central 1
kubectl create namespace tenant
kubectl apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: VPC
metadata: {name: vpc, namespace: tenant}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Subnet
metadata: {name: subnet, namespace: tenant}
spec: {vpcRef: {name: vpc}, ipv4: 10.0.0.0/24, ipv6: "fd00:0:0:1::/64"}
X
kubectl -n tenant wait vpc/vpc subnet/subnet --for=condition=Ready --timeout=60s
controller_lives
say "the central part of the provider runs"

# Public addresses. The namespace may have one once it has the label.
kubectl apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: AddressPool
metadata: {name: internet}
spec: {ranges: [198.51.100.0/24, "2001:db8:a::/64"], namespaces: {matchLabels: {public: "yes"}}}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: shop, namespace: tenant}
spec: {poolRef: {name: internet}, family: IPv4}
X
public() { kubectl -n tenant wait ipaddresses.ovn.ectobase.dev/shop --for="$1" --timeout=60s; }
public 'jsonpath={.status.conditions[?(@.type=="Ready")].reason}=NotFound'
kubectl label namespace tenant public=yes
public condition=Ready
address=$(kubectl -n tenant get ipaddresses.ovn.ectobase.dev/shop -o jsonpath='{.status.address}')
kubectl wait addresspools.ovn.ectobase.dev/internet --for=jsonpath='{.status.ipv4.inUse}'=1 --timeout=60s
kubectl get addresspools.ovn.ectobase.dev
say "the public address $address is reserved"

install_cell host-1="$(hostname)" -- --set-string computelet.flags.cpu=4 --set computelet.flags.memory=4Gi
until_ok 120 "the host does not get ready" ready host-1 0
say "the host is ready: $(host host-1 | jq -c .status)"

for pods in daemonset/ovn-openvswitch deployment/ovn-node-host-1; do
  kubectl -n "$ns" rollout restart "$pods"
  kubectl -n "$ns" rollout status "$pods" --timeout=120s
  until_ok 60 "the host does not get ready again after a restart of $pods" ready host-1 "$(now)"
  say "ready again after a restart of $pods"
done

# The way out of VMs. There is none until the operator says so.
says() { host host-1 | jq -e ".status | .ready and ($1)"; }
upgrade() { helm upgrade ovn "$CHART" -n "$ns" --reuse-values "$@" --wait --timeout 2m > /dev/null; }
table() { kubectl -n "$ns" exec deployment/ovn-node-host-1 -c node -- nft list table inet ectobase-nat; }
no_table() { ! nft_says=$(table 2>&1) && grep -q "No such file" <<< "$nft_says"; }
says ".wayOut == null"
kubectl -n "$ns" exec deployment/ovn-node-host-1 -c node -- nft list table inet ectobase-tunnels | grep "udp dport 6081 .*notrack" || fail "the kernel remembers the tunnels: $(host host-1 | jq -c .status)"
no_table || fail "there are rules for a way out, and nobody wants one"
upgrade "${way_out[@]}"
until_ok 60 "the host has no blocks for VMs" says ".wayOut | (.message // \"\") == \"\" and (.blocks | length == 2 and all(.total == 512 and .free == 512))"
table | grep -q "chain translate"
# The metrics are off until somebody wants them.
metrics() { curl -sf --max-time 5 http://127.0.0.1:9464/metrics; }
! metrics > /dev/null || fail "the agent serves metrics, and nobody asked for them"
upgrade --set-string node.flags.metrics-bind-address=127.0.0.1:9464
free() { metrics | grep "^ectobase_ovn_way_out_ports{family=\"IPv6\",state=\"free\"} 32768"; }
until_ok 60 "the agent does not say in its metrics how many ports are free" free
upgrade --set-string node.flags.metrics-bind-address=0
upgrade --set nat.startPorts=1024 --set nat.vmsPerHost=40
until_ok 60 "the host does not say which values would fit" says ".wayOut.message // \"\" | test(\"startPorts 512\")"
upgrade --set nat.enabled=false
until_ok 60 "the way out stays" says ".wayOut == null"
until_ok 30 "its rules stay" no_table
say "the way out came and went"
# A VPC has one once a user says so, and the hosts are told.
told() { [ "$(ovn_api get vpcstates.dataplane.ovn.ectobase.dev -o json | jq -r ".items[] | .spec.nat // \"none\"")" = "$1" ]; }
told none || fail "a VPC has a way out, and nobody asked for it"
kubectl -n tenant apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata: {name: internet}
spec: {vpcRef: {name: vpc}, type: Shared}
X
kubectl -n tenant wait natgateways.ovn.ectobase.dev/internet --for=condition=Ready --timeout=60s
told Shared || fail "the hosts are not told that the VPC has a way out"
say "the VPC has a way out"

# The same by a public address of its own, with the one host as the forwarder.
upgrade "${forwarders_in_cell[@]}" --set-json "node.forwarders=[{\"name\":\"edge-1\",\"node\":\"$(hostname)\"}]" --set-string node.flags.metrics-bind-address=127.0.0.1:9464
kubectl apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Forwarder
metadata: {name: edge-1}
spec: {host: cell-a.host-1}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata: {name: own, namespace: tenant}
spec: {vpcRef: {name: vpc}, type: Dedicated, addresses: [shop]}
X
kubectl wait forwarders.ovn.ectobase.dev/edge-1 --for=condition=Ready --timeout=120s || fail "$(kubectl get forwarders.ovn.ectobase.dev -o yaml)"
ip route show proto 94 | grep "198.51.100.0/24 dev edge0" || fail "there is no route to the public addresses"
# The init container of a forwarder sets how packets are spread.
policy() { sysctl -n net.ipv4.fib_multipath_hash_policy net.ipv6.fib_multipath_hash_policy | xargs; }
[ "$(policy)" = "1 1" ] || fail "the hash policy is $(policy), and the chart had to set it"
kubectl -n tenant delete natgateways.ovn.ectobase.dev/internet
kubectl -n tenant wait natgateways.ovn.ectobase.dev/own --for=condition=Ready --timeout=60s
told Dedicated || fail "the hosts are not told that the VPC has addresses of its own"
metrics | grep "^ectobase_ovn_forwarder_ready 1" || fail "the forwarder does not say in its metrics that it is ready"
say "the VPC has a public address of its own"

# What docs/how-it-works/limits.md tells an operator to run.
on_host() { kubectl -n "$ns" exec daemonset/ovn-openvswitch -c vswitchd -- "$@"; }
on_host ovs-appctl dpctl/show | grep "lookups:"
on_host ovs-ofctl -O OpenFlow15 dump-ports br-int > /dev/null

# What docs/operate.md says after a restore. The etcd is the same here, so nothing is lost.
providers=ectobase-providers
kubectl -n $providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas=0
kubectl -n $providers wait pod --for=delete -l 'app.kubernetes.io/instance=ovn,app.kubernetes.io/component in (controller,apiserver)' --timeout=2m
kubectl -n $providers create job --from=cronjob/ovn-restored ovn-restored-1
kubectl -n $providers wait job/ovn-restored-1 --for=condition=Complete --timeout=2m
kubectl -n $providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas=2
served() { ovn_api get histories.record.ovn.ectobase.dev history -o json | jq -e .spec.served; }
until_ok 120 "nothing is served after a restore" served
until_ok 60 "the host does not get ready after a restore" ready host-1 "$(now)"
kubectl wait forwarders.ovn.ectobase.dev/edge-1 --for=condition=Ready --timeout=60s
kubectl -n tenant wait vpc/vpc subnet/subnet natgateways.ovn.ectobase.dev/own --for=condition=Ready --timeout=60s
told Dedicated || fail "after a restore the VPC has no way out"
public condition=Ready
public "jsonpath={.status.address}=$address"
controller_lives
say "it serves again after a restore"

on_ovn() { kubectl -n "$ns" exec deployment/ovn-node-host-1 -c ovn-controller -- "$@"; }
on_ovn ovn-nbctl show | grep -q ectobase-marker

# A forwarder goes, and its route with it.
kubectl -n tenant delete natgateways.ovn.ectobase.dev/own
kubectl delete forwarders.ovn.ectobase.dev/edge-1
no_route() { [ -z "$(ip route show proto 94)" ]; }
until_ok 30 "the route stays" no_route

# A pool goes with its last address.
kubectl delete addresspools.ovn.ectobase.dev/internet --wait=false
kubectl wait addresspools.ovn.ectobase.dev/internet --for='jsonpath={.status.conditions[?(@.type=="Ready")].reason}=Deleting' --timeout=60s
kubectl -n tenant delete ipaddresses.ovn.ectobase.dev/shop --timeout=60s
kubectl wait addresspools.ovn.ectobase.dev/internet --for=delete --timeout=60s

kubectl get pods -A -l app.kubernetes.io/name=ectobase-provider-ovn -o wide
say "all is well"
