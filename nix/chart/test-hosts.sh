# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# make test-hosts: VMs of customers on two hosts, each with a kernel of its own.
# test-hosts.py runs it with one word after the other, as it alone can take the power from a host:
#
#   up       core, this provider, one for VMs and one for disks, two VPCs with the same addresses, and the VMs
#            web (tenant one) and other (tenant two), both on host-1
#   moves    a VM on host-2 has the network of its subnet, moves to host-1 and back
#   groups   who reaches web, as its security group says: a rule comes while the VMs run, and one of them moves
#   restarts Open vSwitch and OVN start again under open connections
#   closed   host-2 is lost for core, but its agent hears of it: the VM starts again, and the old one is off the net
#   dropped  the same, but the agent and OVN of host-2 are dead too
#   lost     host-2 has no power: its VM starts again on host-1
#   back     host-2 has started again, and gets a VM
#
# The part `lost` finds the VM that `before-lost` made.

# shellcheck source=nix/chart/install.sh
source "$(dirname "$0")/install.sh"

cell() { as /run/admin "$ip:30443" "$@"; }

# --- VMs. Each has the name of its tenant's namespace in front: one/web.

object() { kubectl -n "${1%/*}" get machines.compute.ectobase.dev "${1#*/}" -o json; }
epoch() { object "$1" | jq '.status.executionEpoch // 0'; }
# runs VM HOST EPOCH: it runs on the host, in a later run than that.
runs() { object "$1" | jq -e --arg host "$2" --argjson after "$3" '.status | .state == "Running" and .host == $host and (.executionEpoch // 0) > $after'; }

# guest VM LINE: runs a line in the shell that the guest has on its console.
guest() { ectoctl -n "${1%/*}" console "${1#*/}" -- "$2" | tr -d '\r'; }

address() { # VM IPv4|IPv6
  kubectl -n "${1%/*}" get networkinterfaces.ovn.ectobase.dev -o json | jq -r --arg vm "${1#*/}" --arg in "$([ "$2" = IPv6 ] && echo : || echo .)" \
    '.items[] | select(.status.usedBy.name == $vm) | .status.addresses[] | select(contains($in))'
}

# boot VM KIND/NAME HOST [External]: makes a VM with an interface on a Subnet or with a NetworkInterface, sees
# that it runs on the host, and sets it up.
boot() {
  local other='host-1'
  [ "$3" = host-1 ] && other='host-2'
  # Nothing new comes to a host that is drained. web and other stay where they are: they are External.
  drain $other true
  kubectl apply -f - <<Y
apiVersion: storage.ectobase.dev/v1alpha1
kind: Volume
metadata: {name: ${1#*/}, namespace: ${1%/*}}
spec: {volumeClassRef: {name: local-ephemeral}, size: 256Mi, source: {image: {reference: "kube:5000/guest:v1"}}}
---
apiVersion: compute.ectobase.dev/v1alpha1
kind: Machine
metadata: {name: ${1#*/}, namespace: ${1%/*}}
spec:
  power: "On"
  machineClassRef: {name: tiny}
  evictionStrategy: ${4:-}
  interfaces: [{name: eth0, attachment: {className: ovn, ref: {apiGroup: ovn.ectobase.dev, kind: ${2%/*}, name: ${2#*/}}}}]
  volumes: [{name: root, volumeRef: {name: ${1#*/}}}]
Y
  until_ok 180 "$1 does not run on $3" runs "$1" "$3" 0
  drain $other false
  set_up "$1"
}
drain() { cell patch host "$1" --type=merge -p "{\"spec\":{\"drain\":$2}}"; }

# set_up VM: the guest asks for its address, and serves its name and the number of its run. It begins anew
# with each run, as its disk does. Who asks it for /cgi-bin/hit?NAME is written down in /tmp/hits.
set_up() {
  local vm=$1 six
  until_ok 120 "$vm has no shell" guest "$vm" true
  # shellcheck disable=SC2016 # for the guest
  guest "$vm" 'printf "%s\n" "#!/bin/sh" "[ \$1 = bound ] || exit 0" "ip addr add \$ip/\$mask dev eth0" "ip link set eth0 mtu \$mtu" "ip route add default via \$router" > /tmp/dhcp; chmod +x /tmp/dhcp'
  guest "$vm" 'modprobe af_packet; ip link set lo up; ip link set eth0 up; udhcpc -i eth0 -n -q -O mtu -s /tmp/dhcp -t 10 -T 1'
  # The guest has no client for DHCPv6. The route comes from OVN.
  six=$(address "$vm" IPv6)
  [ -z "$six" ] || guest "$vm" "ip -6 addr add $six/64 dev eth0"
  # shellcheck disable=SC2016
  guest "$vm" 'mkdir -p /www/cgi-bin; printf "%s\n" "#!/bin/sh" "echo \$QUERY_STRING >> /tmp/hits" "printf \"Content-Type: text/plain\\r\\n\\r\\nok\\n\"" > /www/cgi-bin/hit; chmod +x /www/cgi-bin/hit'
  guest "$vm" "echo $(name "$vm") > /www/index.html; touch /tmp/hits; httpd -h /www"
  say "$vm runs on $(object "$vm" | jq -r .status.host) as $(name "$vm"), with $(address "$vm" IPv4) and $six"
}
name() { echo "${1/\//-}-$(epoch "$1")"; }

gone() {
  kubectl -n "${1%/*}" delete machines.compute.ectobase.dev "${1#*/}" --timeout=180s
  kubectl -n "${1%/*}" delete volumes.storage.ectobase.dev "${1#*/}" --timeout=60s
}

# asked FROM ADDRESS WHO: it is WHO that answers there.
asked() { [ "$(guest "$1" "wget -qO- -T 2 http://$2/")" = "$3" ]; }

# reaches FROM TO WHO: at both addresses of the VM TO answers WHO, as FROM sees it.
reaches() {
  local family at
  for family in IPv4 IPv6; do
    at=$(address "$2" $family)
    [ $family = IPv4 ] || at="[$at]"
    until_ok 30 "$1 asks $2 at $at, and it is not $3 who answers" asked "$1" "$at" "$3"
  done
  say "$1 reaches $3 at $2's addresses"
}

# --- The parts.

up() {
  install_central 2
  cat > /run/classes.yaml <<'Y'
apiVersion: compute.ectobase.dev/v1alpha1
kind: MachineClass
metadata: {name: tiny}
spec: {resources: {cpu: 250m, memory: 256Mi}}
---
apiVersion: storage.ectobase.dev/v1alpha1
kind: VolumeClass
metadata: {name: local-ephemeral}
spec: {provisioner: local-ephemeral.ectobase.dev}
---
apiVersion: networking.ectobase.dev/v1alpha1
kind: NetworkAttachmentClass
metadata: {name: ovn}
spec: {plugin: ovn.ectobase.dev, liveMigration: true}
Y
  kubectl apply -f /run/classes.yaml
  helm install disks "$DISKS" -n ectobase-system --set image.tag="$DISKS_TAG" --set certManager.enabled=true \
    --set volumeprovider.enabled=true --set volumeprovider.flags.pool=local-ephemeral --set volumeprovider.flags.capacity=100Gi \
    --set-json 'volumeprovider.flags.plain-http-registry=["kube:5000"]' \
    --set volumeplugin.enabled=true --set-json "volumeplugin.$on_hosts" --set-json 'volumeplugin.flags.plain-http-registry=["kube:5000"]' > /dev/null

  # A lost host is given up sooner than by the defaults.
  install_cell host-1="$(hostname)" host-2=hostb -- --set computelet.consolePort=9444 \
    --set-string computelet.flags.cpu=2 --set computelet.flags.memory=2Gi --set computelet.flags.lease-duration=20s \
    --set computelet.flags.machine-runtime-endpoint=unix:///run/ectobase/eri/machine.sock
  helm install ch "$CH" -n "$ns" --set image.tag="$CH_TAG" --set machineruntime.flags.vm-writable-paths=/var/lib/ectobase/local-ephemeral/disks \
    --set-json "machineruntime.$on_hosts" --set-json 'machineruntime.hosts=[{"name":"host-1","node":"kube"},{"name":"host-2","node":"hostb"}]' > /dev/null
  kubectl apply -f - <<Y
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: admin, namespace: $ns}
spec:
  secretName: admin
  commonName: admin
  subject: {organizations: ["ectobase:cell-admins"]}
  usages: [digital signature, client auth]
  privateKey: {algorithm: ECDSA, size: 256}
  issuerRef: {kind: Issuer, name: ectobase-cell-ca-a}
Y
  kubectl -n "$ns" wait certificate/admin --for=condition=Ready --timeout=60s
  pem "$ns/admin" /run/admin
  cell apply -f - <<'Y'
apiVersion: runtime.ectobase.dev/v1alpha1
kind: CellConfiguration
metadata: {name: local}
spec: {hostGracePeriod: 10s, maxClockSkew: 2s}
Y
  local h
  for h in host-1 host-2; do until_ok 180 "$h does not get ready" in_service $h; done
  say "both hosts are ready"

  cd "$(dirname "$GUEST")" || fail "there is no image for the guests"
  oras push --plain-http --artifact-type application/vnd.ectobase.disk.v1 --annotation dev.ectobase.disk.virtual-size="$(stat -Lc %s "$GUEST")" \
    kube:5000/guest:v1 disk.raw:application/vnd.ectobase.disk.v1.raw > /dev/null
  local tenant
  for tenant in one two; do
    kubectl create namespace $tenant
    kubectl -n $tenant apply -f - <<'Y'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: VPC
metadata: {name: vpc}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Subnet
metadata: {name: front}
spec: {vpcRef: {name: vpc}, ipv4: 10.0.1.0/24, ipv6: "fd00:0:0:1::/64"}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: Subnet
metadata: {name: back}
spec: {vpcRef: {name: vpc}, ipv4: 10.0.2.0/24, ipv6: "fd00:0:0:2::/64"}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: four}
spec: {subnetRef: {name: front}, address: 10.0.1.10}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: six}
spec: {subnetRef: {name: front}, address: "fd00:0:0:1::10"}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata: {name: kept}
spec: {subnetRef: {name: front}, addresses: [four, six]}
Y
    kubectl -n $tenant wait vpc/vpc subnet/front subnet/back --for=condition=Ready --timeout=60s
  done
  boot one/web NetworkInterface/kept host-1 External
  boot two/other NetworkInterface/kept host-1 External
}
# in_service HOST: it takes VMs, by the word of core and of our agent.
in_service() {
  cell get host "$1" -o json | jq -e '[.status.conditions[] | {(.type): .status}] | add | .Ready == "True" and .Lost != "True"' && ready "$1" "$(date -u -d '-20 seconds' +%Y-%m-%dT%H:%M:%S)"
}
both_in_service() { in_service host-1 && in_service host-2; }

moves() {
  local before
  boot one/app Subnet/back host-2
  reaches one/web one/app "$(name one/app)"
  reaches one/app one/web "$(name one/web)"
  # two has the same addresses. At those of web it finds its own VM, and at those of app nobody.
  [ "$(address one/web IPv4)" = "$(address two/other IPv4)" ] || fail "the test needs the same address in both VPCs"
  reaches two/other two/other "$(name two/other)"
  ! guest two/other "ping -c 3 -W 1 $(address one/app IPv4)" || fail "two/other reaches a VM of another VPC"

  local host
  for host in host-2 host-1; do
    before=$(epoch one/app)
    drain $host true
    until_ok 180 "one/app does not leave $host" runs one/app "$([ $host = host-1 ] && echo host-2 || echo host-1)" "$before"
    drain $host false
    set_up one/app
    reaches one/web one/app "$(name one/app)"
    reaches one/app one/web "$(name one/web)"
  done
  gone one/app
}

# in_groups VM GROUP...: gives the interface of a VM these groups, and no others.
in_groups() {
  local nic
  nic=$(kubectl -n "${1%/*}" get networkinterfaces.ovn.ectobase.dev -o json | jq -r --arg vm "${1#*/}" '.items[] | select(.status.usedBy.name == $vm) | .metadata.name')
  kubectl -n "${1%/*}" patch networkinterfaces.ovn.ectobase.dev "$nic" --type=merge -p "$(jq -cn '{spec: {securityGroups: $ARGS.positional}}' --args "${@:2}")"
}
# silent_for FROM TO: none of the two addresses of TO answers FROM.
silent_for() { ! asks "$1" "$(address "$2" IPv4)" && ! asks "$1" "[$(address "$2" IPv6)]"; }
asks() { guest "$1" "wget -qO- -T 2 http://$2/"; }
pings() { guest "$1" "ping -c 2 -W 1 $(address "$2" IPv4)"; }

groups() {
  local before
  kubectl -n one apply -f - <<'Y'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: SecurityGroup
metadata: {name: apps}
spec: {vpcRef: {name: vpc}}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: SecurityGroup
metadata: {name: web}
spec: {vpcRef: {name: vpc}, ingress: [{from: {group: {name: apps}}, ports: [{protocol: TCP, port: 80}]}]}
Y
  kubectl -n one wait securitygroups.ovn.ectobase.dev/apps securitygroups.ovn.ectobase.dev/web --for=condition=Ready --timeout=60s
  boot one/app Subnet/back host-2
  reaches one/app one/web "$(name one/web)"
  pings one/app one/web || fail "without a group, one/app does not reach one/web"

  in_groups one/web web
  until_ok 30 "one/web is open to all, though its group is not" silent_for one/app one/web
  reaches one/web one/app "$(name one/app)" # sending is free
  in_groups one/app apps
  reaches one/app one/web "$(name one/web)"
  ! pings one/app one/web || fail "the rule is for TCP, and a ping gets through"

  before=$(epoch one/app)
  drain host-2 true
  until_ok 180 "one/app does not leave host-2" runs one/app host-1 "$before"
  drain host-2 false
  set_up one/app
  reaches one/app one/web "$(name one/web)"
  ! pings one/app one/web || fail "after a move the rule is not the same"

  in_groups one/app
  until_ok 30 "one/app has left the group, and still reaches one/web" silent_for one/app one/web
  in_groups one/web
  reaches one/app one/web "$(name one/web)"
  gone one/app
  kubectl -n one delete securitygroups.ovn.ectobase.dev apps web --timeout=60s
  say "the groups decide who reaches one/web"
}

restarts() {
  local pods web sent
  boot one/app Subnet/back host-2
  web=$(address one/web IPv4)
  guest one/web 'nc -l -p 9 > /tmp/stream 2>/dev/null &'
  guest one/app "(while :; do date +%s; sleep 1; done | nc $web 9) >/dev/null 2>&1 &"
  for pods in daemonset/ovn-openvswitch deployment/ovn-node-host-1 deployment/ovn-node-host-2; do
    guest one/app "ping -i 0.2 -c 300 $web > /tmp/ping 2>&1 &"
    # The kernel knows a connection from its second answer on. A new one has to wait for Open vSwitch.
    # shellcheck disable=SC2329 # until_ok calls it
    known() { guest one/app 'grep seq=5 /tmp/ping'; }
    until_ok 30 "the pings do not begin" known
    kubectl -n "$ns" rollout restart "$pods"
    kubectl -n "$ns" rollout status "$pods" --timeout=120s
    until_ok 60 "a host does not get ready again" both_in_service
    pinged() { guest one/app 'grep transmitted /tmp/ping'; }
    until_ok 120 "the pings do not end" pinged
    sent=$(pinged)
    say "over a restart of $pods: $sent"
    if [ "$(awk '{print $1 - $4}' <<< "$sent")" -gt 10 ]; then
      guest one/app 'grep -o seq=.* /tmp/ping' | awk -F '[= ]' '$2 > last + 1 {print "no answer to ping " last + 1 " to " $2 - 1} {last = $2}'
      fail "more than two seconds without a network"
    fi
  done
  # shellcheck disable=SC2016 # for the guest
  guest one/web '[ $(($(date +%s) - $(tail -n 1 /tmp/stream))) -lt 10 ]' || fail "the open connection is gone"
  say "a TCP connection stayed open over all of it"
  gone one/app
}

# asks_on VM: the guest asks web again and again, and says which run it is.
asks_on() { guest "$1" "(while :; do wget -qO- -T 1 'http://$(address one/web IPv4)/cgi-bin/hit?$(name "$1")'; sleep 0.2; done) >/dev/null 2>&1 &"; }
hits() { guest one/web "grep -c '^$1\$' /tmp/hits; true"; }

# replaced VM OLD EPOCH SECONDS: the VM starts again on host-1. The guest of the old run still runs on host-2,
# and does not reach web any more, at the latest these seconds after.
replaced() {
  local count began=$SECONDS
  until_ok 300 "$1 does not start again on host-1" runs "$1" host-1 "$3"
  say "$1 runs again, $((SECONDS - began)) s later"
  sleep "$4"
  count=$(hits "$2")
  sleep 5
  [ "$count" -gt 0 ] || fail "$2 never reached web, so this shows nothing"
  [ "$(hits "$2")" = "$count" ] || fail "$2, which was lost, still reaches web"
  set_up "$1"
  reaches one/web "$1" "$(name "$1")"
  say "the old run is off the network"
}

closed() { silent closed 0 cell-a-computelet-host-2; }
dropped() { silent dropped 5 cell-a-computelet-host-2 ovn-node-host-2; }
# silent NAME SECONDS DEPLOYMENT...: host-2 is lost as these end, and its VM runs on.
silent() {
  local vm=one/$1 old d before
  boot "$vm" Subnet/back host-2
  asks_on "$vm"
  old=$(name "$vm") before=$(epoch "$vm")
  for d in "${@:3}"; do kubectl -n "$ns" scale "deployment/$d" --replicas=0; done
  replaced "$vm" "$old" "$before" "$2"
  for d in "${@:3}"; do kubectl -n "$ns" scale "deployment/$d" --replicas=1; done
  until_ok 180 "host-2 does not come back" in_service host-2
  say "host-2 is back"
  gone "$vm"
}

before-lost() {
  boot one/lost Subnet/back host-2
  asks_on one/lost
  name one/lost > /run/lost.name
  epoch one/lost > /run/lost.epoch
}
lost() { replaced one/lost "$(cat /run/lost.name)" "$(cat /run/lost.epoch)" 0; }
back() {
  until_ok 300 "host-2 does not come back" in_service host-2
  say "host-2 is back"
  gone one/lost
  boot one/app Subnet/back host-2
  reaches one/web one/app "$(name one/app)"
  reaches one/app one/web "$(name one/web)"
  gone one/app
}

for part; do
  say "--- $part"
  "$part"
done
