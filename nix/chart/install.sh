# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# In the machine kube of nix/chart, for test-install.sh and test-hosts.sh: how core and this provider are
# installed from their charts.
set -Eeuo pipefail

# On the console it is seen at once, and the output only at the end of a part.
say() { echo "[$SECONDS s] $*" | tee /dev/console; }
fail() {
  trap - ERR
  set +e
  say "FAIL: $*"
  kubectl get pods -A -o wide
  kubectl get machines.compute.ectobase.dev,volumes.storage.ectobase.dev -A -o json | jq -c '.items[] | {kind, name: (.metadata.namespace + "/" + .metadata.name), status}'
  kubectl get events -A --sort-by=.lastTimestamp | tail -n 30
  kubectl get pods -A -o json | jq -r '.items[] | select(.metadata.namespace | test("^ectobase")) | "\(.metadata.namespace) \(.metadata.name)"' |
    while read -r namespace pod; do
      echo "--- $namespace/$pod"
      kubectl -n "$namespace" logs "$pod" --all-containers --prefix --tail=15 < /dev/null
      kubectl -n "$namespace" logs "$pod" --all-containers --prefix --tail=15 --previous < /dev/null 2> /dev/null # before a restart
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

# The machine may be so new that it has none yet.
has_address() { ip=$(ip -4 -json address show eth1 | jq -er '.[0].addr_info[0].local'); }
until_ok 60 "the machine has no address" has_address
ns=ectobase-cell-a
# Of what runs on every host: a machine that is only a host has this taint.
on_hosts='tolerations=[{"key":"ectobase.dev/host","operator":"Exists"}]'
etcd=(--set etcd.persistence.enabled=false --set etcd.image=registry.k8s.io/etcd:v3.7.5)
# The way out of VMs: the machines have public addresses on eth2, beside a private one that is the first.
# shellcheck disable=SC2034 # the tests use it
way_out=(--set nat.enabled=true --set nat.interface=eth2 --set-json 'nat.addressRanges=["203.0.113.0/24","2001:db8:5::/64"]')
core() { # RELEASE NAMESPACE FLAG...
  helm install "$1" "$CORE/deploy/helm/ectobase" -n "$2" --create-namespace --set-string image.tag="$CORE_TAG" \
    --set certManager.enabled=true "${etcd[@]}" "${@:3}" > /dev/null
}
ovn() { # NAMESPACE FLAG...
  helm install ovn "$CHART" -n "$1" --create-namespace --set-string image.tag="$TAG" --set server="https://$ip:30643" \
    "${etcd[@]}" "${@:2}" --wait --timeout 2m > /dev/null
}

# nodes_ready COUNT
nodes_ready() { [ "$(kubectl get nodes -o json | jq '[.items[].status.conditions[] | select(.type == "Ready" and .status == "True")] | length')" = "$1" ]; }

install_central() { # the number of the machines
  local d
  until_ok 240 "Kubernetes does not start" nodes_ready "$1"
  kubectl apply -f "$CERT_MANAGER" > /dev/null
  for d in cert-manager cert-manager-cainjector cert-manager-webhook; do
    kubectl -n cert-manager rollout status "deployment/$d" --timeout=180s
  done
  echo '{"apiVersion": "cert-manager.io/v1", "kind": "Issuer", "metadata": {"name": "probe", "namespace": "default"}, "spec": {"selfSigned": {}}}' > /run/probe.json
  until_ok 60 "cert-manager's webhook does not answer" kubectl create --dry-run=server -f /run/probe.json
  say "cert-manager runs"

  core ectobase ectobase-system
  kubectl -n ectobase-system rollout status deployment/ectobase-apiserver --timeout=240s
  kubectl -n ectobase-system rollout status deployment/ectobase-controller-manager --timeout=120s
  until_ok 60 "central's API does not answer" kubectl get computecells
  until_ok 60 "central has no CA for providers" kubectl -n ectobase-providers wait issuer/ectobase-provider-ca --for=condition=Ready --timeout=1s
  say "central runs"

  before_central
  ovn ectobase-ovn-system --set certManager.enabled=true "${for_central[@]}"
  kubectl wait apiservice/v1alpha1.ovn.ectobase.dev --for=condition=Available --timeout=60s
  kubectl get networkplugin ovn.ectobase.dev > /dev/null
  # Central looks once a minute which kinds there are.
  until_ok 90 "central does not know the provider's kinds" kubectl get vpcs.ovn.ectobase.dev,subnets.ovn.ectobase.dev
}

# The controller waits for what it needs, and nobody has to restart it. Only without its certificate for the cells
# it ends at once and says so, which happens if cert-manager is slower.
controller_lives() {
  local pod
  for pod in $(kubectl -n ectobase-providers get pods -l app.kubernetes.io/instance=ovn,app.kubernetes.io/component=controller -o json |
    jq -r '.items[] | select(any(.status.containerStatuses[]; .restartCount > 0)) | .metadata.name'); do
    kubectl -n ectobase-providers logs "$pod" --previous > /run/before.log
    grep "the certificate for the cells" /run/before.log || fail "the controller $pod was restarted: $(tail -n 3 /run/before.log)"
  done
}

# The CA of the forwarders. It is not that of the provider: as if somebody else ran it.
pki=/run/forwarders
# The flags for both charts, with it.
# shellcheck disable=SC2034 # the tests use them
forwarders_in_central=(--set apiserver.forwarderCASecret=forwarders)
# shellcheck disable=SC2034
forwarders_in_cell=(--set certManager.enabled=true --set node.forwarderIssuer=forwarders)
forwarder_ca() { # for before_central
  mkdir -p $pki
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -keyout $pki/ca.key -subj "/CN=forwarders" -out $pki/ca.crt 2> /dev/null
  kubectl -n ectobase-providers create secret generic forwarders --from-file=ca.crt=$pki/ca.crt
}
forwarder_issuer() { # for before_cell
  kubectl -n "$ns" create secret tls forwarders --cert=$pki/ca.crt --key=$pki/ca.key
  kubectl -n "$ns" apply -f - <<'X'
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: forwarders}
spec: {ca: {secretName: forwarders}}
X
}

# What a test adds: flags for the chart of this provider in central and in a cell, and what has to be there before each of the two.
for_central=()
for_cell=()
before_central() { :; }
before_cell() { :; }

# install_cell HOST=NODE... -- FLAG...: the cell-a and this provider in it. The flags are for the chart of core.
install_cell() {
  local hosts='[]' h
  while [ "$1" != -- ]; do
    h=$(kubectl get node "${1#*=}" -o json | jq -c --arg name "${1%=*}" '{name: $name, node: .metadata.name,
      storageAddresses: [first(.status.addresses[] | select(.type == "InternalIP")).address]}')
    hosts=$(jq -c --argjson h "$h" '. + [$h]' <<< "$hosts")
    shift
  done
  shift
  kubectl create namespace $ns
  # Without the ranges of its hosts no provider serves the cell.
  jq -n --argjson hosts "$hosts" '{apiVersion: "compute.ectobase.dev/v1alpha1", kind: "ComputeCell", metadata: {name: "cell-a", labels: {cell: "cell-a"}},
    spec: {hostRanges: [$hosts[].storageAddresses[] + "/32"]}}' | kubectl apply -f -
  bash "$CORE/hack/cell-join.sh" --server "https://$ip:6443" --namespace $ns cell-a | kubectl apply -f -
  core cell-a $ns --set apiserver.mode=cell --set controllerManager.enabled=false \
    --set cell.name=cell-a --set cell.server="https://$ip:30443" --set-json "cell.hosts=$hosts" --set computelet.enabled=true --set-json "computelet.$on_hosts" "$@"
  kubectl -n $ns wait certificate --all --for=condition=Ready --timeout=120s > /dev/null
  kubectl -n $ns rollout status deployment/cell-a-apiserver --timeout=240s
  kubectl wait computecell/cell-a --for=condition=Trusted --timeout=180s
  say "the cell has joined"

  before_cell
  # NixOS has its modules at a place of its own.
  ovn $ns --set apiserver.enabled=false --set etcd.enabled=false --set controller.enabled=false \
    --set node.enabled=true --set-json "node.$on_hosts" --set node.cell=cell-a --set-json "node.hosts=$(jq -c 'map({name, node})' <<< "$hosts")" \
    --set node.modulesPath=/run/booted-system/kernel-modules/lib/modules --set node.hostNixStore=true "${for_cell[@]}"
}

# pem SECRET DIR: the files of a certificate, with which kubectl can ask as its owner.
pem() {
  local f
  install -d -m 700 "$2"
  for f in ca.crt tls.crt tls.key; do
    kubectl -n "${1%/*}" get secret "${1#*/}" -o go-template="{{index .data \"$f\" | base64decode}}" > "$2/$f"
  done
}
as() { # DIR ADDRESS COMMAND...
  kubectl --kubeconfig /dev/null --server "https://$2" --certificate-authority "$1/ca.crt" \
    --client-certificate "$1/tls.crt" --client-key "$1/tls.key" "${@:3}"
}
# Only the host and the controller may read what a host says, so this asks as the controller.
ovn_api() {
  [ -s /run/controller/tls.key ] || pem ectobase-providers/ovn-controller-api /run/controller
  as /run/controller "$ip:30643" "$@"
}
host() { ovn_api get hoststates.dataplane.ovn.ectobase.dev "cell-a.$1" -o json; }
# ready HOST SINCE: the agent said after this moment that the host is ready.
ready() { host "$1" | jq -e --arg since "$2" '.status.ready and .status.renewTime > $since'; }
now() { date -u +%Y-%m-%dT%H:%M:%S; }
