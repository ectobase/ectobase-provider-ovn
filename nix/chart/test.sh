# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# In the VM of nix/chart: installs core and this provider from their charts, and checks that a VPC gets
# Ready, and that the host is ready by the word of its agent, also after each of its pods was replaced.
set -Eeuo pipefail

say() { echo "[$SECONDS s] $*"; }
fail() {
  trap - ERR
  set +e
  say "FAIL: $*"
  kubectl get pods -A -o wide
  kubectl get events -A --sort-by=.lastTimestamp | tail -n 30
  kubectl get pods -A -o json | jq -r '.items[] | select(.metadata.namespace | test("^ectobase")) | "\(.metadata.namespace) \(.metadata.name)"' |
    while read -r namespace pod; do
      echo "--- $namespace/$pod"
      kubectl -n "$namespace" logs "$pod" --all-containers --prefix --tail=15 < /dev/null
    done
  exit 1
}
trap 'fail "line $LINENO: $BASH_COMMAND"' ERR
until_ok() { # SECONDS WHAT COMMAND...
  local deadline=$((SECONDS + $1)) what=$2
  shift 2
  until "$@" > /dev/null 2>&1; do
    [ $SECONDS -lt $deadline ] || fail "$what"
    sleep 1
  done
}

node=$(hostname)
until_ok 180 "Kubernetes does not start" kubectl wait node "$node" --for=condition=Ready --timeout=1s
ip=$(kubectl get node "$node" -o json | jq -r 'first(.status.addresses[] | select(.type == "InternalIP")).address')
kubectl apply -f "$CERT_MANAGER" > /dev/null
for d in cert-manager cert-manager-cainjector cert-manager-webhook; do
  kubectl -n cert-manager rollout status "deployment/$d" --timeout=180s
done
echo '{"apiVersion": "cert-manager.io/v1", "kind": "Issuer", "metadata": {"name": "probe", "namespace": "default"}, "spec": {"selfSigned": {}}}' > /run/probe.json
until_ok 60 "cert-manager's webhook does not answer" kubectl create --dry-run=server -f /run/probe.json
say "cert-manager runs"

etcd=(--set etcd.persistence.enabled=false --set etcd.image=registry.k8s.io/etcd:v3.7.5)
core() { # RELEASE NAMESPACE FLAG...
  helm install "$1" "$CORE/deploy/helm/ectobase" -n "$2" --create-namespace --set image.tag="$CORE_TAG" \
    --set certManager.enabled=true "${etcd[@]}" "${@:3}" > /dev/null
}
ovn() { # NAMESPACE FLAG...
  helm install ovn "$CHART" -n "$1" --create-namespace --set image.tag="$TAG" --set server="https://$ip:30643" \
    "${etcd[@]}" "${@:2}" --wait --timeout 2m > /dev/null
}

core ectobase ectobase-system
kubectl -n ectobase-system rollout status deployment/ectobase-apiserver --timeout=240s
kubectl -n ectobase-system rollout status deployment/ectobase-controller-manager --timeout=120s
until_ok 60 "central's API does not answer" kubectl get computecells
until_ok 60 "central has no CA for providers" kubectl -n ectobase-providers wait issuer/ectobase-provider-ca --for=condition=Ready --timeout=1s
say "central runs"

ovn ectobase-ovn-system --set certManager.enabled=true
kubectl wait apiservice/v1alpha1.ovn.ectobase.dev --for=condition=Available --timeout=60s
kubectl get networkplugin ovn.ectobase.dev > /dev/null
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
say "the central part of the provider runs"

ns=ectobase-cell-a
kubectl create namespace $ns
echo '{"apiVersion": "compute.ectobase.dev/v1alpha1", "kind": "ComputeCell", "metadata": {"name": "cell-a"}}' | kubectl apply -f -
bash "$CORE/hack/cell-join.sh" --server "https://$ip:6443" --namespace $ns cell-a | kubectl apply -f -
core cell-a $ns --set apiserver.mode=cell --set controllerManager.enabled=false \
  --set cell.name=cell-a --set cell.server="https://$ip:30443" \
  --set-json "cell.hosts=[{\"name\":\"host-1\",\"node\":\"$node\",\"storageAddresses\":[\"$ip\"]}]" \
  --set computelet.enabled=true --set-string computelet.flags.cpu=4 --set computelet.flags.memory=4Gi
kubectl -n $ns wait certificate --all --for=condition=Ready --timeout=120s > /dev/null
kubectl -n $ns rollout status deployment/cell-a-apiserver --timeout=240s
kubectl wait computecell/cell-a --for=condition=Trusted --timeout=180s
say "the cell has joined"

# NixOS has its modules at a place of its own.
ovn $ns --set apiserver.enabled=false --set etcd.enabled=false --set controller.enabled=false \
  --set node.enabled=true --set node.cell=cell-a --set-json "node.hosts=[{\"name\":\"host-1\",\"node\":\"$node\"}]" \
  --set node.modulesPath=/run/booted-system/kernel-modules/lib/modules --set node.hostNixStore=true
# Only the host and the controller may read what the host says, so this asks as the controller.
mkdir -p -m 700 /run/controller
for f in ca.crt tls.crt tls.key; do
  kubectl -n ectobase-providers get secret ovn-controller-api -o go-template="{{index .data \"$f\" | base64decode}}" > /run/controller/$f
done
ovn_api() {
  kubectl --kubeconfig /dev/null --server "https://$ip:30643" --certificate-authority /run/controller/ca.crt \
    --client-certificate /run/controller/tls.crt --client-key /run/controller/tls.key "$@"
}
host() { ovn_api get hoststates.dataplane.ovn.ectobase.dev cell-a.host-1 -o json; }
# ready SINCE: the agent said after this moment that the host is ready.
ready() { host | jq -e --arg since "$1" '.status.ready and .status.renewTime > $since'; }
until_ok 120 "the host does not get ready" ready 0
say "the host is ready: $(host | jq -c .status)"

for pods in daemonset/ovn-openvswitch deployment/ovn-node-host-1; do
  kubectl -n $ns rollout restart $pods
  kubectl -n $ns rollout status $pods --timeout=120s
  until_ok 60 "the host does not get ready again after a restart of $pods" ready "$(date -u +%Y-%m-%dT%H:%M:%S)"
  say "ready again after a restart of $pods"
done

# What docs/how-it-works/limits.md tells an operator to run.
on_host() { kubectl -n $ns exec daemonset/ovn-openvswitch -c vswitchd -- "$@"; }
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
until_ok 60 "the host does not get ready after a restore" ready "$(date -u +%Y-%m-%dT%H:%M:%S)"
ovn_api patch histories.record.ovn.ectobase.dev history --type=merge -p '{"spec":{"goneCells":["cell-b"]}}' --dry-run=server
kubectl -n tenant wait vpc/vpc subnet/subnet --for=condition=Ready --timeout=60s
say "it serves again after a restore"

on_ovn() { kubectl -n $ns exec deployment/ovn-node-host-1 -c ovn-controller -- "$@"; }
on_ovn ovn-nbctl show | grep -q ectobase-marker

kubectl get pods -A -l app.kubernetes.io/name=ectobase-provider-ovn -o wide
say "all is well"
