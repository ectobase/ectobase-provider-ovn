# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# make test-install: installs core and this provider, and checks that a VPC gets Ready, and that the host is
# ready by the word of its agent, also after each of its pods was replaced.

# shellcheck source=nix/chart/install.sh
source "$(dirname "$0")/install.sh"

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
no_table || fail "there are rules for a way out, and nobody wants one"
upgrade "${way_out[@]}"
until_ok 60 "the host has no blocks for VMs" says ".wayOut | (.message // \"\") == \"\" and (.blocks | length == 2 and all(.total == 32 and .free == 32))"
table | grep -q "chain translate"
upgrade --set nat.vmsPerHost=40
until_ok 60 "the host does not say which values would fit" says ".wayOut.message // \"\" | test(\"portsPerVM 512\")"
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

# What docs/how-it-works/limits.md tells an operator to run.
on_host() { kubectl -n "$ns" exec daemonset/ovn-openvswitch -c vswitchd -- "$@"; }
on_host ovs-appctl dpctl/show | grep "lookups:"
on_host ovs-ofctl -O OpenFlow15 dump-ports br-int > /dev/null

# What docs/operate.md says after a restore. The etcd is the same here, so nothing is lost.
central=ectobase-providers
kubectl -n $central scale deployment/ovn-controller deployment/ovn-apiserver --replicas=0
kubectl -n $central wait pod --for=delete -l 'app.kubernetes.io/instance=ovn,app.kubernetes.io/component in (controller,apiserver)' --timeout=2m
kubectl -n $central create job --from=cronjob/ovn-restored ovn-restored-1
kubectl -n $central wait job/ovn-restored-1 --for=condition=Complete --timeout=2m
kubectl -n $central scale deployment/ovn-controller deployment/ovn-apiserver --replicas=2
served() { ovn_api get histories.record.ovn.ectobase.dev history -o json | jq -e .spec.served; }
until_ok 120 "nothing is served after a restore" served
until_ok 60 "the host does not get ready after a restore" ready host-1 "$(now)"
ovn_api patch histories.record.ovn.ectobase.dev history --type=merge -p '{"spec":{"goneCells":["cell-b"]}}' --dry-run=server
kubectl -n tenant wait vpc/vpc subnet/subnet natgateways.ovn.ectobase.dev/internet --for=condition=Ready --timeout=60s
told Shared || fail "after a restore the VPC has no way out"
controller_lives
say "it serves again after a restore"

on_ovn() { kubectl -n "$ns" exec deployment/ovn-node-host-1 -c ovn-controller -- "$@"; }
on_ovn ovn-nbctl show | grep -q ectobase-marker

kubectl get pods -A -l app.kubernetes.io/name=ectobase-provider-ovn -o wide
say "all is well"
