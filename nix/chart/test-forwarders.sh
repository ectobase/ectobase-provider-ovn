# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# make test-forwarders: VPCs with public addresses of their own. Two hosts, three forwarders and a router, each with a kernel of its own.
# test-forwarders.py runs it with one word after the other, and takes the power from machines in between:
#
#   start       as in make test-hosts, and edge-1 from the chart, by a release that knows of no cell. The other forwarders are machines without Kubernetes
#   open        two customers get public addresses. Their VMs get out by these, and by no others
#   way         what a VM sends and gets is whole, and goes by each forwarder. Nobody outside reaches it first
#   connect     VMs on both hosts open connections by IPv4 and IPv6, which stay
#   go-on       all of them still work
#   new-ones    and so do new ones, each of them
#   third       edge-3 is there for the first time
#   ask_all_the_time, one_less   two VMs open something new all the time. Then a forwarder is gone, and it says for how long some of that had no answer
#   first       a VM asks a server that answers late too
#   late        it goes, answers for it still come, and another VM gets its ports and asks the same server from the same ports
#   out-of-date edge-3 hears nothing of that: nobody gets what is for somebody else
#   up-to-date  edge-3 hears of it
#   restore     a backup from before some VMs
#   own-start   one/own gets public addresses of its own, and so does two/beside, a VM of somebody else. Both can be asked from outside
#   own-move    one/own moves live to the other host
#   own-works   new connections by both addresses work, from both sides, and nobody else leaves by them
#   own-before, own-again   host-2 is cut off, and not without power: one/own starts again on host-1, with its addresses
#   own-back    host-2 is back, and the addresses stay where they are
#   own-end     everything is as before
#   shared      both customers have shared NAT, by the hosts. The operator turns on the pool for it, and off again. All open connections go on,
#               and it says for how long new ones had no answer
#   before-lost, lost, back, deleted   host-2 has no power: its VM starts again on host-1. Then it is back, and then it is deleted

# shellcheck source=nix/chart/guests.sh
source "$(dirname "$0")/guests.sh"

machines=3
live=true
wait=40 # seconds until somebody else gets ports that were closed, in place of ten minutes
outside=(203.0.113.200 2001:db8:5::200)

before_central() { forwarder_ca; }

# issued NAME: a certificate for a forwarder outside of Kubernetes.
issued() {
  mkdir -p "$pki/$1"
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$pki/$1/tls.key" -subj "/CN=forwarder:$1" -out "$pki/$1/csr" 2> /dev/null
  openssl x509 -req -in "$pki/$1/csr" -CA "$pki/ca.crt" -CAkey "$pki/ca.key" -days 1 -extfile <(echo extendedKeyUsage=clientAuth) -out "$pki/$1/tls.crt" 2> /dev/null
  kubectl -n ectobase-providers get secret ovn-apiserver-tls -o go-template='{{index .data "ca.crt" | base64decode}}' > "$pki/$1/provider-ca.crt"
}

# edge_1: as in a Kubernetes that has nothing else of ectobase. Its namespace has only what docs/install.md puts there.
edge_1() {
  kubectl create namespace ectobase-edge
  kubectl -n ectobase-edge create configmap ectobase-central-trust --from-file="$pki/edge-2/provider-ca.crt"
  forwarder_issuer ectobase-edge
  ovn ectobase-edge --set apiserver.enabled=false --set etcd.enabled=false --set controller.enabled=false \
    --set node.enabled=true --set-json "node.$on_hosts" --set-json 'node.forwarders=[{"name":"edge-1","node":"edge1"}]' "${forwarders_in_cell[@]}" \
    --set node.modulesPath=/run/booted-system/kernel-modules/lib/modules --set node.hostNixStore=true
}

start() {
  # The etcd keeps its data on this machine, as `restore` puts an older one there.
  for_central=("${forwarders_in_central[@]}" --set "controller.flags.nat-wait=${wait}s" --set etcd.persistence.enabled=true)
  for_cell=(--set-string node.flags.metrics-bind-address=:9464)
  up
  echo "https://$ip:30643" > $pki/server
  issued edge-2
  issued edge-3
  edge_1
  kubectl apply -f - <<'X'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: AddressPool
metadata: {name: internet}
spec: {ranges: [198.51.100.0/25, "2001:db8:f::/120"], namespaces: {}}
X
}

# named NAME ADDRESS: makes the Forwarder.
named() {
  kubectl apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Forwarder
metadata: {name: $1}
spec: {address: $2}
X
}

# forwarder NAME ADDRESS
forwarder() {
  named "$@"
  kubectl wait "forwarders.ovn.ectobase.dev/$1" --for=condition=Ready --timeout=120s
  say "$1 is ready"
}

# dedicated TENANT: its VPC gets a public address of each family.
dedicated() {
  kubectl -n "$1" apply -f - <<'X'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: out-4}
spec: {poolRef: {name: internet}, family: IPv4}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: out-6}
spec: {poolRef: {name: internet}, family: IPv6}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata: {name: internet}
spec: {vpcRef: {name: vpc}, type: Dedicated, addresses: [out-4, out-6]}
X
  kubectl -n "$1" wait natgateways.ovn.ectobase.dev/internet --for=condition=Ready --timeout=60s
}
# public TENANT 4|6
public() { kubectl -n "$1" get "ipaddresses.ovn.ectobase.dev/out-$2" -o jsonpath='{.status.address}'; }

# seen VM [PORT]: by which addresses and ports the outside sees 4 connections and 4 packets of the VM, for each family. They are from this port and the next ones.
seen() { asks "$@" | tr " " "\n" | grep -v "^\(TCP\|UDP\)$"; }
# asks: the same as carry says it, with TCP and UDP before their four.
asks() {
  local at
  for at in "${outside[@]}"; do guest "$1" "/carry who $at 7000 ${2:-20000} 4 2> /dev/null"; done
}
# leaves_by VM IPV4 IPV6 [PORT]: all of them are answered, and come from these addresses. Who fails for it names $answers: by then, the same may work again.
leaves_by() {
  local all
  answers=$(asks "$1" "${4:-}" | xargs)
  all=$(tr " " "\n" <<< "$answers")
  [ "$(grep -c "^$2:" <<< "$all")" = 8 ] && [ "$(grep -cF "[$3]:" <<< "$all")" = 8 ]
}
# gets_out VM: by the addresses of its VPC.
gets_out() { leaves_by "$1" "$(public "${1%/*}" 4)" "$(public "${1%/*}" 6)"; }
isolated() { [ "$(seen "$1" | sort -u)" = nobody ]; }

open() {
  forwarder edge-1 "$(kubectl get node edge1 -o json | jq -r 'first(.status.addresses[] | select(.type == "InternalIP")).address')"
  forwarder edge-2 192.168.1.2
  isolated one/web || fail "one/web gets out, and its VPC has no NATGateway"
  dedicated one
  until_ok 30 "one/web does not get out" gets_out one/web
  # The other VPC has the same addresses inside, on the same host.
  isolated two/other || fail "two/other gets out, and only the other VPC has a NATGateway"
  dedicated two
  until_ok 30 "two/other does not get out" gets_out two/other
  # External, as the two others are: to boot a VM on one host drains the other, and that would start these again.
  boot one/app Subnet/back host-2 External
  until_ok 30 "one/app does not get out" gets_out one/app
  say "one is $(public one 4) and $(public one 6) outside, two is $(public two 4) and $(public two 6)"
}

way() {
  local vm at sum
  for vm in one/web one/app two/other; do
    for at in "${outside[0]}" "[${outside[1]}]"; do
      sum=$(guest "$vm" "wget -qO- -T 5 http://$at/sum")
      [ -n "$sum" ] && [ "$(guest "$vm" "wget -qO- -T 20 http://$at/large | md5sum")" = "$sum" ] || fail "$vm gets a large file from $at, and it is not whole"
    done
    guest "$vm" "ping -c 3 -W 2 ${outside[0]}" || fail "$vm gets no answer to a ping"
    guest "$vm" "ping -c 3 -W 2 ${outside[1]}" || fail "$vm gets no answer to a ping with IPv6"
  done
  say "large files and pings are whole, by IPv4 and IPv6"
  for at in edge-1 edge-2; do
    curl -sf --max-time 5 "http://$ip:9464/metrics" | grep "^ectobase_ovn_way_out_forwarder_answers{forwarder=\"$at\"} 1" || fail "host-1 does not say in its metrics that $at answers"
  done
  # Each address is for a thousand interfaces, and not for 63.
  kubectl -n one get natgateways.ovn.ectobase.dev/internet -o json | jq -c '.status.addresses[]'
  kubectl -n one get natgateways.ovn.ectobase.dev/internet -o json |
    jq -e '.status.addresses | length == 2 and all(.inUse + .waiting + .free == 64512 and .inUse <= 64 * 20)' || fail "the addresses of one are nearly full"
}

connect() {
  local vm at
  for vm in one/web:0 one/app:1; do
    at=${vm#*:} vm=${vm%:*}
    guest "$vm" "/carry freeze" > /dev/null || true # those of before
    guest "$vm" "(/carry open ${outside[$at]} 7000 24000 20 > /tmp/carry.log 2>&1) &"
    until_ok 20 "the connections of $vm do not work" all_work "$vm"
  done
  say "one/web has 20 connections open by IPv4, and one/app by IPv6"
}
all_work() { [ "$(guest "$1" "/carry ask" | tr " " "\n" | awk -F= 'NF == 2 && $1 == $2' | wc -l)" = 20 ]; }
go-on() { # [SECONDS]
  local vm
  for vm in one/web one/app; do until_ok "${1:-30}" "a connection of $vm is gone" all_work "$vm"; done
  say "all open connections go on"
}
new-ones() {
  local vm
  for vm in one/web one/app two/other; do until_ok 15 "$vm does not get out" gets_out "$vm"; done
  for _ in 1 2 3; do
    for vm in one/web one/app two/other; do gets_out "$vm" || fail "$vm got out, and then some of its new connections did not: $answers"; done
  done
  say "all new connections work"
}
# Here it is there before its program starts on a machine whose Open vSwitch is new: then it gets its port at once, and not after the bridge.
known() { named edge-3 192.168.1.3; }
third() { forwarder edge-3 192.168.1.3; }

# endpoint VM: how the provider names its interface.
endpoint() { kubectl -n "${1%/*}" get networkinterfaces.ovn.ectobase.dev -o json | jq -r --arg vm "${1#*/}" '.items[] | select(.status.usedBy.name == $vm) | .status.id'; }
# ports_of ENDPOINT [HOST]: its pieces on record, as ADDRESS:FIRST, and whether they wait. An interface that had some on another host is there
# with those too, until that host has closed them.
ports_of() {
  ovn_api get addressports.record.ovn.ectobase.dev -o json |
    jq -r --arg who "$1" --arg host "${2:+cell-a.$2}" '.items[].spec | .address as $a | .pieces[] | select(.endpoint == $who and ($host == "" or .host == $host)) | "\($a):\(.first)\(if .waits then " waits" else "" end)"' | sort
}
# ask_by_name VM: it says its name to the server whose answers also come late, from 8 ports, which are the same for each VM.
ask_by_name() {
  guest "$1" "(/carry named ${outside[0]} 7001 30000 8 $(name "$1") > /tmp/named.log 2>&1) &"
  until_ok 30 "nobody answers $1: $(guest "$1" "/carry names; cat /tmp/named.log")" answered "$1"
}
answered() { [ "$(guest "$1" "/carry names" | awk '{print $2}')" -gt 20 ]; }
# no_others VM: it got answers, and none was for somebody else.
no_others() {
  local says
  says=$(guest "$1" "/carry names")
  [[ $says = own\ *\ others\ map\[\]* ]] || fail "$1 got what is for somebody else: $says"
  say "$1 got its own answers only: $says"
}

first() {
  boot one/first Subnet/back host-2
  ask_by_name one/first
  ports_of "$(endpoint one/first)" > /run/first.ports
}
late() {
  local had got
  had=$(cat /run/first.ports)
  gone one/first
  say "one/first had $had"
  sleep $((wait + 5)) # the server says the last thing to it 20 s after it was asked
  boot one/second Subnet/back host-1
  ask_by_name one/second
  got=$(ports_of "$(endpoint one/second)")
  [ "$had" = "$got" ] || fail "one/second has the ports $got, and not those of one/first, $had: so this shows nothing"
  no_others one/second
}
out-of-date() {
  local at
  # edge-3 takes these ports for those of one/first on host-2. What one/second sends by it is dropped, and so are the answers that come
  # by it, at host-2. That of others works by all of them.
  sleep 20
  no_others one/second
  for at in one/web two/other; do gets_out "$at" || fail "$at does not get out while edge-3 hears nothing: $answers"; done
}
up-to-date() {
  until_ok 60 "one/second does not get out by edge-3" gets_out one/second
  no_others one/second
  gone one/second
}

# The data of the provider's etcd on this machine.
etcd_data() {
  kubectl get pv "$(kubectl -n ectobase-providers get pvc data-ovn-etcd-0 -o jsonpath='{.spec.volumeName}')" -o json | jq -r '.spec | .local.path // .hostPath.path'
}
# provider REPLICAS
provider() {
  kubectl -n ectobase-providers scale deployment/ovn-controller deployment/ovn-apiserver --replicas="$1"
  [ "$1" != 0 ] || kubectl -n ectobase-providers wait pod --for=delete -l 'app.kubernetes.io/instance=ovn,app.kubernetes.io/component in (controller,apiserver)' --timeout=2m
}
etcd_runs() { # REPLICAS
  kubectl -n ectobase-providers scale statefulset/ovn-etcd --replicas="$1"
  [ "$1" != 0 ] || kubectl -n ectobase-providers wait pod/ovn-etcd-0 --for=delete --timeout=2m
  [ "$1" = 0 ] || kubectl -n ectobase-providers rollout status statefulset/ovn-etcd --timeout=2m
}

restore() {
  local data new
  connect
  data=$(etcd_data)
  provider 0
  etcd_runs 0
  rm -rf /run/backup
  cp -a "$data" /run/backup
  etcd_runs 1
  provider 2
  until_ok 120 "a host does not get ready after the backup" both_in_service
  # Once the provider is back, a host may need up to a minute to hear of a new VM (docs/how-it-works/limits.md).
  tries=60 boot one/new Subnet/back host-2 External
  ask_by_name one/new
  new=$(name one/new)
  say "one/new, which is not in the backup, had $(ports_of "$(endpoint one/new)")"

  # As docs/operate.md says it.
  provider 0
  etcd_runs 0
  rm -rf "$data"
  cp -a /run/backup "$data"
  etcd_runs 1
  kubectl -n ectobase-providers create job --from=cronjob/ovn-restored ovn-restored-1
  kubectl -n ectobase-providers wait job/ovn-restored-1 --for=condition=Complete --timeout=2m
  provider 2
  until_ok 120 "a host does not get ready after a restore" both_in_service
  say "the backup is back"
  # They stand still until the hosts take part again, which needs about a minute, and go on then.
  go-on 150
  until_ok 30 "one/new still gets out, and it is newer than the backup" isolated one/new
  kubectl wait forwarders.ovn.ectobase.dev --all --for=condition=Ready --timeout=60s
  new-ones
  boot one/after Subnet/back host-1
  ask_by_name one/after
  say "one/after has $(ports_of "$(endpoint one/after)"): $(guest one/after "/carry names")"
  # The accepted case is over 20 s after the host of one/new closed its ports: what comes late is for that VM and for no other.
  [[ "$(guest one/after "/carry names")" =~ others\ map\[($new:[0-9]+)?\] ]] || fail "one/after got what is for somebody else"
  gone one/after
  gone one/new
}

# own VM: its interface, with public addresses of its own, and a group that lets everybody in at the ports from 7000 to 7999.
own() {
  kubectl -n "${1%/*}" apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: own-4}
spec: {poolRef: {name: internet}, family: IPv4}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: own-6}
spec: {poolRef: {name: internet}, family: IPv6}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: SecurityGroup
metadata: {name: seven}
spec:
  vpcRef: {name: vpc}
  ingress:
  - {from: {prefix: 0.0.0.0/0}, ports: [{protocol: TCP, port: 7000, endPort: 7999}, {protocol: UDP, port: 7000, endPort: 7999}]}
  - {from: {prefix: "::/0"}, ports: [{protocol: TCP, port: 7000, endPort: 7999}, {protocol: UDP, port: 7000, endPort: 7999}]}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata: {name: ${1#*/}}
spec: {subnetRef: {name: front}, securityGroups: [seven], publicAddresses: [own-4, own-6]}
X
}
# The addresses are open at the host of the VM.
own_open() { kubectl -n "${1%/*}" wait "networkinterfaces.ovn.ectobase.dev/${1#*/}" --for=condition=PublicAddresses --timeout=30s; }
own_address() { kubectl -n "${1%/*}" get "ipaddresses.ovn.ectobase.dev/own-$2" -o jsonpath='{.status.address}'; }
# leaves_by_own VM: all that it sends to the outside comes from its own addresses.
leaves_by_own() { leaves_by "$1" "$(own_address "$1" 4)" "$(own_address "$1" 6)"; }
# own_set_up VM [NAME]: what each run of it needs. It answers with its name.
own_set_up() {
  guest "$1" "(/carry serve 7000 ${2:-${1#*/}} > /tmp/serve.log 2>&1) &"
  own_open "$1"
  until_ok 30 "$1 does not leave by its own addresses: $(seen "$1" | sort -u | xargs)" leaves_by_own "$1"
}
# The VM opens 10 connections for each family, and keeps them.
own_connects() {
  guest one/own "(CARRY=/tmp/out4 /carry open ${outside[0]} 7000 24000 10 > /tmp/out4.log 2>&1) &"
  guest one/own "(CARRY=/tmp/out6 /carry open ${outside[1]} 7000 24010 10 > /tmp/out6.log 2>&1) &"
  until_ok 20 "the connections of one/own do not work" own_goes_on
}
own_goes_on() { [ "$(guest one/own "CARRY=/tmp/out4 /carry ask; CARRY=/tmp/out6 /carry ask" | tr " " "\n" | awk -F= 'NF == 2 && $1 == $2' | wc -l)" = 20 ]; }

own-start() {
  # The VM of somebody else is at the same host while one/own is attacked.
  own one/own
  own two/beside
  boot two/beside NetworkInterface/beside host-1 External
  own_set_up two/beside
  boot one/own NetworkInterface/own host-2
  own_set_up one/own
  own_connects
  local vm
  for vm in one/own two/beside; do echo "$(own_address $vm 4) $(own_address $vm 6)"; done > /run/own.addresses
  say "one/own and two/beside have $(xargs < /run/own.addresses)"
}
own-move() {
  local from to
  from=$(object one/own | jq -r .status.host)
  [ "$from" = host-1 ] && to=host-2 || to=host-1
  # It says to the outside that it is there, all the time.
  guest one/own "(/carry beat ${outside[0]} 7101 & /carry beat ${outside[1]} 7102) > /dev/null 2>&1 &"
  sleep 2
  ectoctl -n one move own --to cell-a --live --timeout 3m
  object one/own | jq -e --arg to $to '.status | .host == $to and .state == "Running"' > /dev/null || fail "one/own is not on $to"
  own_open one/own
  sleep 3
  guest one/own "kill \$(ps | awk '/carry beat/ && !/awk/ {print \$1}')"
  say "one/own moved live from $from to $to"
}
own-works() {
  until_ok 10 "a connection that one/own opened is gone" own_goes_on
  leaves_by_own one/own || fail "one/own does not leave by its own addresses: $answers"
  gets_out one/web || fail "one/web does not get out by the addresses of its NATGateway: $answers"
  say "one/own leaves by its own addresses, what it opened goes on, and one/web leaves by those of its VPC"
}
own-before() {
  [ "$(object one/own | jq -r .status.host)" = host-2 ] || own-move
  epoch one/own > /run/own.epoch
}
own-again() {
  until_ok 300 "one/own does not start again" runs one/own host-1 "$(cat /run/own.epoch)"
  set_up one/own
  own_set_up one/own again
}
own-back() {
  until_ok 300 "host-2 does not come back" in_service host-2
  say "host-2 is back"
}
own-end() {
  local vm
  for vm in one/own two/beside; do
    gone $vm
    kubectl -n "${vm%/*}" delete "networkinterfaces.ovn.ectobase.dev/${vm#*/}" ipaddresses.ovn.ectobase.dev/own-4 ipaddresses.ovn.ectobase.dev/own-6 securitygroups.ovn.ectobase.dev/seven --timeout=60s
  done
}

# The pool for shared NAT has one address of each family, so both customers share it.
in_pool=(198.51.100.128 2001:db8:f::100)
# What the VM sent from the same port a moment ago is open, and would go on by the old way. So each look has ports of its own.
port=26000
by_pool() {
  port=$((port + 4))
  leaves_by "$1" "${in_pool[@]}" $port
}
by_host() {
  local v4 v6
  port=$((port + 4))
  read -r v4 v6 < <(sed -n "s/^$(object "$1" | jq -r .status.host) //p" /etc/ways)
  leaves_by "$1" "$v4" "$v6" $port
}
# all_by pool|host: all new connections of all VMs leave by that, from soon on.
all_by() {
  local vm
  for vm in one/web one/app two/other; do until_ok 60 "$vm does not leave by the $1" "by_$1" "$vm"; done
  for _ in 1 2 3; do
    for vm in one/web one/app two/other; do "by_$1" "$vm" || fail "$vm left by the $1, and then some of its new connections did not: $answers"; done
  done
  say "all new connections are by the $1"
}
# shared_from POOL: as the operator does it. An empty one is none.
shared_from() { helm upgrade ovn "$CHART" -n ectobase-ovn-system --reuse-values --set "nat.shared.pool=$1" --wait --timeout 3m > /dev/null; }
# ask_all_the_time: one/web and one/app open something new every 250 ms, by IPv4 and by IPv6. Each counts as a connection for 30 s, so they take
# 120 ports at a time. With the 50 ms of carry it would be 600, and this would measure how fast a VM gets more ports.
ask_all_the_time() {
  local vm at
  for vm in one/web:0 one/app:1; do
    at=${vm#*:} vm=${vm%:*}
    guest "$vm" "(CARRY=/tmp/new /carry new ${outside[$at]} 7000 7102 250 > /tmp/new.log 2>&1) &"
  done
  sleep 45 # they have all the ports that they need for that, so what is missing later is for the change
}
# Milliseconds without an answer that are allowed. The old way stays until the new one is there, so there is no gap by design. The first run had 250, which is one question.
without=2000
# without_answer WHEN: for how long the new ones of the two had none. It ends them.
without_answer() {
  local vm says
  for vm in one/web one/app; do
    says=$(guest "$vm" "CARRY=/tmp/new /carry gap")
    [[ $says =~ lost\ ([0-9]+)\ .*of\ ([0-9]+)\ none\ ([0-9]+) ]] || fail "$1, $vm says: $says"
    say "$1, new connections of $vm had no answer for ${BASH_REMATCH[1]} ms at most: ${BASH_REMATCH[3]} of ${BASH_REMATCH[2]}"
    [ "${BASH_REMATCH[1]}" -le "$without" ] || fail "$1, $vm had no way out for new connections for ${BASH_REMATCH[1]} ms"
  done
}
# one_less: a forwarder is gone, and the others are not. So some of the new ones have no answer as long as anybody still sends to it: the router outside,
# or a host. Each of them has to hear of it within this many milliseconds.
missing=3000
one_less() {
  local vm says
  for vm in one/web one/app; do
    says=$(guest "$vm" "CARRY=/tmp/new /carry gap")
    [[ $says =~ of\ ([0-9]+)\ none\ ([0-9]+)\ within\ ([0-9]+) ]] || fail "with one forwarder less, $vm says: $says"
    say "with one forwarder less, ${BASH_REMATCH[2]} of ${BASH_REMATCH[1]} new connections of $vm had no answer, within ${BASH_REMATCH[3]} ms"
    [ "${BASH_REMATCH[3]}" -le "$missing" ] || fail "some new connections of $vm had no answer for ${BASH_REMATCH[3]} ms"
  done
}
pool_works() { [ "$(guest "$1" "CARRY=/tmp/pool /carry ask" | tr " " "\n" | awk -F= 'NF == 2 && $1 == $2' | wc -l)" = 20 ]; }

shared() {
  local tenant vm at
  [ "$(object one/app | jq -r .status.host)" = host-2 ] || fail "one/app is not on host-2 any more: this has to be before the part own"
  for tenant in one two; do
    kubectl -n $tenant delete natgateways.ovn.ectobase.dev/internet --timeout=60s
    kubectl -n $tenant apply -f - <<'X'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata: {name: internet}
spec: {vpcRef: {name: vpc}, type: Shared}
X
  done
  all_by host
  connect
  kubectl apply -f - <<X
apiVersion: ovn.ectobase.dev/v1alpha1
kind: AddressPool
metadata: {name: shared-nat}
spec: {ranges: [${in_pool[0]}/32, "${in_pool[1]}/128"]}
X

  ask_all_the_time
  shared_from shared-nat
  all_by pool
  without_answer "when the pool was turned on"
  go-on
  for vm in one/web:0 one/app:1; do
    at=${vm#*:} vm=${vm%:*}
    guest "$vm" "(CARRY=/tmp/pool /carry open ${outside[$at]} 7000 25000 20 > /tmp/pool.log 2>&1) &"
    until_ok 20 "the connections of $vm by the pool do not work" pool_works "$vm"
  done

  ask_all_the_time
  shared_from ""
  all_by host
  without_answer "when the pool was turned off"
  go-on
  for vm in one/web one/app; do until_ok 30 "a connection of $vm by the pool is gone" pool_works "$vm"; done
  say "what was open by the pool goes on too"

  # Once nobody has a connection by them, the addresses go back. Else the pool would stay.
  for vm in one/web one/app; do guest "$vm" "kill \$(ps | awk '/carry open/ && !/awk/ {print \$1}')"; done
  kubectl delete addresspools.ovn.ectobase.dev/shared-nat --timeout=400s
  say "nobody has a port of the pool any more"
  for tenant in one two; do
    kubectl -n $tenant delete natgateways.ovn.ectobase.dev/internet --timeout=60s
    dedicated $tenant
  done
  new-ones
}

# silent TENANT: how many ports of its addresses are on hosts that nobody hears of.
silent() { kubectl -n "$1" get natgateways.ovn.ectobase.dev/internet -o json | jq '[.status.addresses[].silent // 0] | add'; }
is_silent() { [ "$(silent one)" -gt 0 ]; }
none_silent() { [ "$(silent one)" = 0 ]; }
before-lost() {
  local id had now
  boot one/lost Subnet/back host-2
  ask_by_name one/lost
  endpoint one/lost > /run/lost.endpoint
  epoch one/lost > /run/lost.epoch
  ports_of "$(endpoint one/lost)" host-2 > /run/lost.ports
}
lost() {
  until_ok 300 "one/lost does not start again" runs one/lost host-1 "$(cat /run/lost.epoch)"
  set_up one/lost
  ask_by_name one/lost
  no_others one/lost
  until_ok 60 "the status does not say that host-2 still has ports" is_silent
  id=$(endpoint one/lost)
  had=$(cat /run/lost.ports)
  now=$(ports_of "$id" host-1)
  if [ -z "$had" ] || [ -z "$now" ] || grep -qxF "$had" <<< "$now"; then
    fail "one/lost had the ports $(xargs <<< "$had") on the host that is lost, which may still use them, and has $(xargs <<< "$now")"
  fi
  say "$(silent one) ports are on the host that is lost. one/lost had $(xargs <<< "$had"), and has $(xargs <<< "$now")"
  sleep $((wait + 10)) # and that does not change with time
  [ "$(ports_of "$id" host-2)" = "$had" ] || fail "the lost host had $(xargs <<< "$had"), and now it is $(ports_of "$id" host-2 | xargs)"
  is_silent || fail "the ports of a host that nobody hears of are somebody else's"
}
back() {
  until_ok 300 "host-2 does not come back" in_service host-2
  until_ok 60 "host-2 is back, and its ports are not" none_silent
  gone one/lost
  boot one/stays Subnet/back host-2
  ask_by_name one/stays
  say "host-2 is back, and gives its VMs a way out"
  epoch one/stays > /run/stays.epoch
}
deleted() {
  local uid
  until_ok 300 "one/stays does not start again" runs one/stays host-1 "$(cat /run/stays.epoch)"
  is_silent || fail "host-2 is lost, and has no ports"
  uid=$(cell get host host-2 -o jsonpath='{.metadata.uid}')
  cell annotate host host-2 "runtime.ectobase.dev/force-delete=$uid" --overwrite
  cell delete host host-2 --timeout=5m
  until_ok 120 "host-2 is deleted, and still has ports" none_silent
  set_up one/stays
  ask_by_name one/stays
  no_others one/stays
  # Each has waited, and is free.
  until_ok $((wait * 2 + 30)) "ports still wait" none_waits
  new_after_all
}
none_waits() { kubectl -n one get natgateways.ovn.ectobase.dev/internet -o json | jq -e 'all(.status.addresses[]; (.waiting // 0) == 0)'; }
new_after_all() {
  local vm
  for vm in one/web two/other; do gets_out "$vm" || fail "$vm does not get out: $answers"; done
  say "the host is deleted, and its ports are free"
}

for part; do
  say "--- $part"
  "$part"
done
