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
#   way-out  a VPC is isolated until it has a NATGateway, and again without it, also beside one that has one. Then VMs of
#            both VPCs and hosts reach the outside, each by the address of its host, and nothing else. A connection
#            ends when its VM is on the other host, as after a live move
#   closed   host-2 is lost for core, but its agent hears of it: the VM starts again, and the old one is off the net
#   dropped  the same, but the agent and OVN of host-2 are dead too
#   balancer a load balancer with targets on both hosts: whom a client gets from each host, and what becomes of open
#            connections when the client or a target is on the other host
#   balancer-lost, balancer-back   host-2 has no power: its targets go, and come back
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

  nat=("${way_out[@]}")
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

# way VM: what the outside sees of 4 connections and 4 packets of a VM to each of its addresses.
way() {
  local at
  for at in 203.0.113.100 2001:db8:5::100; do guest "$1" "/carry who $at 7000 20000 4"; done
}
# public HOST: the addresses of a host on the network outside.
public() { sed -n "s/^$1 //p" /etc/ways; }
# gets_out VM HOST: the outside answers it, and knows it by the addresses of the host. It prints the ports, each with its family.
gets_out() {
  local seen v4 v6
  read -r v4 v6 < <(public "$2")
  seen=$(way "$1" | tr " " "\n" | grep -v "^\(TCP\|UDP\)$")
  [ "$(grep -c "^$v4:" <<< "$seen")" = 8 ] && [ "$(grep -cF "[$v6]:" <<< "$seen")" = 8 ] || return 1
  { sed -n "s/^$v4:/4 /p" <<< "$seen"; sed -n "s/^\[$v6\]:/6 /p" <<< "$seen"; } | sort -u
}
# opens TENANT: its VPC has a way out from now on.
opens() {
  kubectl -n "$1" apply -f - <<'Y'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NATGateway
metadata: {name: internet}
spec: {vpcRef: {name: vpc}, type: Shared}
Y
  kubectl -n "$1" wait natgateways.ovn.ectobase.dev/internet --for=condition=Ready --timeout=60s
}
# isolated VM: nobody outside answers it.
isolated() {
  local at
  for at in 203.0.113.100 2001:db8:5::100; do
    [ "$(guest "$1" "/carry who $at 7000 21000 1" | xargs)" = "TCP nobody UDP nobody" ] || return 1
  done
}
# no_way_out VM: the condition NoWayOut of its interface, or nothing.
no_way_out() {
  local nic
  nic=$(object "$1" | jq -r .metadata.uid).eth0
  [ "${1#*/}" != web ] && [ "${1#*/}" != other ] || nic=kept
  kubectl -n "${1%/*}" get networkinterfaces.ovn.ectobase.dev "$nic" -o json | jq -r ".status.conditions[] | select(.type == \"NoWayOut\") | .reason"
}
# blocks_of VM HOST: by which blocks of 64 ports it gets out, with IPv4 and with IPv6. It may have more than one of each.
blocks_of() { gets_out "$1" "$2" | awk "{print \"IPv\" \$1 \":\" int((\$2 - 32768) / 64)}" | sort -u | xargs; }
# common BLOCKS BLOCKS: those that are in both.
common() { comm -12 <(tr " " "\n" <<< "$1" | sort -u) <(tr " " "\n" <<< "$2" | sort -u) | xargs; }
# table_of HOST: the rules of its way out.
table_of() { kubectl -n "$ns" exec "deployment/ovn-node-$1" -c node -- nft list table inet ectobase-nat; }
# taken HOST: how many of its blocks are in use or wait, for IPv4.
taken() { host "$1" | jq ".status.wayOut.blocks[] | select(.family == \"IPv4\") | .total - .free"; }

way-out() {
  local vm a b at before
  boot one/app Subnet/back host-2
  isolated one/web || fail "one/web gets out, and its VPC has no NATGateway"
  opens one
  until_ok 30 "one/web does not get out" gets_out one/web host-1
  # The other VPC has the same addresses, on the same host.
  isolated two/other || fail "two/other gets out, and only the other VPC has a NATGateway"
  [ -z "$(no_way_out two/other)" ] || fail "two/other says $(no_way_out two/other), and nobody asked for a way out"
  opens two
  until_ok 30 "two/other does not get out" gets_out two/other host-1
  # Without it, the VMs run on, and their connections to the outside end.
  guest one/web "(/carry open 203.0.113.100 7000 23000 2 > /tmp/carry.log 2>&1) &"
  sleep 2
  before=$(guest one/web "/carry ask")
  [ "$(tr " " "\n" <<< "$before" | awk -F= "NF == 2 && \$1 == \$2" | wc -l)" = 2 ] || fail "the connections do not work: $before"
  kubectl -n one delete natgateways.ovn.ectobase.dev/internet --timeout=60s
  until_ok 30 "one/web still gets out" isolated one/web
  before=$(guest one/web "/carry ask")
  [ "$(tr " " "\n" <<< "$before" | awk -F= "NF == 2 && \$1 == \$2" | wc -l)" = 0 ] || fail "a connection of an isolated VPC goes on: $before"
  guest one/web "/carry freeze" > /dev/null
  gets_out two/other host-1 > /dev/null || fail "two/other does not get out any more"
  opens one
  until_ok 30 "one/web does not get out again" gets_out one/web host-1
  say "a VPC gets out with a NATGateway, and only then"
  until_ok 30 "one/app does not get out" gets_out one/app host-2
  # web and other have the same addresses. Each has blocks of its own.
  a=$(blocks_of one/web host-1) b=$(blocks_of two/other host-1)
  [ -n "$a" ] && [ -n "$b" ] && [ -z "$(common "$a" "$b")" ] || fail "one/web has the blocks $a, and two/other $b"
  [ "$(taken host-1)" -ge 2 ] || fail "$(taken host-1) blocks are taken on host-1" # those of VMs that ended before wait
  # Not the host, by any of its addresses, nor another one, nor its Kubernetes.
  for at in $ip:6443 $(public host-1 | cut -d" " -f1):6443 $(kubectl get node hostb -o json | jq -r ".status.addresses[0].address"):10250 10.43.0.1:443; do
    ! guest one/web "nc -w 2 ${at%:*} ${at#*:} < /dev/null" || fail "one/web reaches $at"
  done
  say "the VMs get out, and only there"

  # The interface goes to the other host with its open connections, as in a live move.
  kubectl -n one apply -f - <<'Y'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata: {name: mover}
spec: {subnetRef: {name: front}}
Y
  boot one/mover NetworkInterface/mover host-2 External
  until_ok 30 "one/mover does not get out" gets_out one/mover host-2
  b=$(blocks_of one/mover host-2)
  guest one/mover "(/carry open 203.0.113.100 7000 22000 4 > /tmp/carry.log 2>&1) &"
  sleep 2
  before=$(guest one/mover "/carry ask")
  [ "$(tr " " "\n" <<< "$before" | awk -F= "NF == 2 && \$1 == \$2" | wc -l)" = 4 ] || fail "the connections do not work: $before"
  a=$(frozen one/mover)
  elsewhere one/mover host-1
  give one/mover "$a"
  guest one/mover "(/carry thaw /tmp/state > /tmp/carry.log 2>&1) &"
  sleep 1
  before=$(guest one/mover "/carry ask")
  [ "$(grep -o "=closed" <<< "$before" | wc -l)" = 4 ] || fail "the VM is on another host, and its connections do not end at once: $before"
  until_ok 30 "one/mover does not get out of host-1" gets_out one/mover host-1
  say "after the move the old connections got a reset, and new ones get out by the other host"
  # Its block on host-2 waits for it, and for nobody else.
  elsewhere one/mover host-2
  until_ok 30 "one/mover does not get out of host-2 again" gets_out one/mover host-2
  a=$(blocks_of one/mover host-2)
  [ "$(common "$a" "$b")" = "$a" ] || fail "one/mover is back on host-2, and has the blocks $a and not one of $b"
  say "back on the first host it has a block that waited for it"
  gone one/mover
  kubectl -n one delete networkinterfaces.ovn.ectobase.dev/mover --timeout=60s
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

# --- A load balancer. The guests run /carry (test/carry), which can take open TCP connections along to another VM.

targets() { kubectl -n one get loadbalancers.ovn.ectobase.dev api -o json; }
# healthy N: the load balancer has N targets that take connections, and no others.
healthy() { targets | jq -e --argjson n "$1" '(.status.targets // 0) - (.status.unhealthy // [] | length) == $n'; }
is_ready() { targets | jq -e --arg is "$1" '.status.conditions[] | select(.type == "Ready") | .status == $is or .reason == $is'; }

# give VM STATE: writes it into /tmp/state, in lines that the console takes.
give() {
  local rest=$2
  guest "$1" 'rm -f /tmp/state'
  while [ -n "$rest" ]; do
    guest "$1" "printf %s ${rest:0:600} >> /tmp/state"
    rest=${rest:600}
  done
}
# serves VM [STATE]: it answers with its name, also at the connections of STATE.
serves() {
  local how="serve 7000 ${1#*/}"
  if [ -n "${2:-}" ]; then
    give "$1" "$2"
    how="thaw /tmp/state 7000 ${1#*/}"
  fi
  guest "$1" "/carry $how > /tmp/carry.log 2>&1 &"
  sleep 1
  ! guest "$1" 'grep carry: /tmp/carry.log' || fail "$1 does not serve"
}
# frozen VM: its /carry ends, and its connections stay open for the other side.
frozen() { guest "$1" '/carry freeze' | sed -n 's/^STATE //p'; }
# elsewhere VM HOST: another VM gets the interface, and so the addresses, at that host.
elsewhere() {
  gone "$1"
  boot "$1" "NetworkInterface/${1#*/}" "$2" External
}
# whom FIRST: who answers the client at both addresses, for some ports of its own.
whom() {
  local at
  for at in 10.0.1.80 fd00:0:0:1::80; do guest one/client "/carry who $at 80 $1 25"; done
}
# only_t1: new connections get to t1, and nowhere else. Each call takes ports that it did not have before: what the kernel knows from
# the last 30 seconds is no new connection to it, with UDP.
only_t1() {
  fresh=$((${fresh:-22975} + 25))
  now=$(whom $fresh)
  grep -q t1 <<< "$now" && ! grep -q 'nobody\|refused\|t2\|t3' <<< "$now"
}
# each WORDS: every connection of the client is with the one that it began with.
each() {
  local said
  said=$(guest one/client "/carry $1") || fail "the client does not $1"
  jq -en --arg said "$said" '$said | [splits("\\s+") | select(. != "") | split("=")] | length == 16 and all(.[0] == .[1])' > /dev/null || fail "$2: $said"
  say "$2: all 16 connections go on"
}

balancer() {
  local n before now state
  kubectl -n one apply -f - <<'Y'
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: api-v4}
spec: {subnetRef: {name: front}, address: 10.0.1.80}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: IPAddress
metadata: {name: api-v6}
spec: {subnetRef: {name: front}, address: "fd00:0:0:1::80"}
---
apiVersion: ovn.ectobase.dev/v1alpha1
kind: LoadBalancer
metadata: {name: api}
spec:
  vpcRef: {name: vpc}
  subnetRef: {name: front}
  addresses: [api-v4, api-v6]
  ports: [{protocol: TCP, port: 80, targetPort: 7000}, {protocol: UDP, port: 80, targetPort: 7000}]
  targets: {matchLabels: {app: api}}
Y
  for n in client t1 t2 t3; do
    kubectl -n one apply -f - <<Y
apiVersion: ovn.ectobase.dev/v1alpha1
kind: NetworkInterface
metadata: {name: $n, labels: {app: $([ $n = client ] && echo client || echo api)}}
spec: {subnetRef: {name: $([ $n = t3 ] && echo back || echo front)}}
Y
  done
  until_ok 30 "a load balancer without a healthy target does not say so" is_ready NoHealthyTarget
  boot one/client NetworkInterface/client host-2 External
  whom 20000 | grep -v '^\(TCP\|UDP\)\( refused\)*$' && fail "nobody is healthy, and not all is refused"
  boot one/t1 NetworkInterface/t1 host-1 External
  boot one/t2 NetworkInterface/t2 host-2 External
  boot one/t3 NetworkInterface/t3 host-2 External
  for n in t1 t2 t3; do serves one/$n; done
  until_ok 60 "the targets do not get healthy" healthy 3
  is_ready True || fail "the load balancer is not ready"

  # The client of host-2 and that of host-1 have the same addresses and use the same ports.
  before=$(whom 21000)
  for n in t1 t2 t3; do grep -q $n <<< "$before" || fail "nothing gets to $n: $before"; done
  ! grep -q nobody <<< "$before" || fail "some get nobody: $before"
  guest one/client '(/carry open 10.0.1.80 80 22000 8 > /tmp/carry.log 2>&1) &'
  sleep 3
  state=$(frozen one/client)
  guest one/client '(/carry open fd00:0:0:1::80 80 22000 8 > /tmp/carry.log 2>&1) &'
  sleep 3
  state=$(jq -rn --arg a "$state" --arg b "$(frozen one/client)" '[$a, $b | @base64d | fromjson] | add | tojson | @base64')
  elsewhere one/client host-1
  give one/client "$state"
  guest one/client '(/carry thaw /tmp/state > /tmp/carry.log 2>&1) &'
  sleep 1
  each ask "the client is on the other host, and sends"
  now=$(whom 21000)
  [ "$now" = "$before" ] || fail "host-1 chooses
$now
and host-2
$before"
  say "both hosts choose the same targets for 100 connections and packets"

  # A target goes to the other host. Once as it answers, and once as it is the first to send.
  state=$(frozen one/t2)
  elsewhere one/t2 host-1
  serves one/t2 "$state"
  until_ok 60 "the target does not get healthy again" healthy 3
  each ask "a target is on the other host, and the client sends"
  state=$(frozen one/t2)
  elsewhere one/t2 host-2
  serves one/t2 "$state"
  until_ok 60 "the target does not get healthy again" healthy 3
  guest one/t2 '/carry push'
  sleep 1
  now=$(guest one/client '/carry heard')
  # shellcheck disable=SC2015 # fail does not come back
  grep -q 't2=t2' <<< "$now" && ! grep -q 't2=nobody' <<< "$now" || fail "the target is back on its host, and what it sends does not get through: $now"
  each ask "it sent first, and then the client"
  now=$(whom 21000)
  [ "$now" = "$before" ] || fail "after the moves the hosts choose
$now
and not
$before"
  echo "$before" > /run/balancer.whom
}

balancer-lost() {
  local now began=$SECONDS
  # t2 and t3 were there, and t1 is here.
  until_ok 120 "the targets on the lost host stay" healthy 1
  say "the targets are gone $((SECONDS - began)) s after the test saw that host-2 has no power"
  # Central says it before the hosts have it. One that is busy with another change needs about a second, and until then a new
  # connection may still go to a lost target, and hang.
  began=$SECONDS
  until_ok 20 "with a lost host, not all new connections get to the target that is left" only_t1
  say "$((SECONDS - began)) s later all new connections get to the target that is left"
  now=$(guest one/client '/carry ask')
  # shellcheck disable=SC2015
  grep -q 't1=t1' <<< "$now" && ! grep -q 't1=[^t]' <<< "$now" || fail "the connections to the target that is left are gone: $now"
  say "the old connections to it go on"
}

balancer-back() {
  local n now
  until_ok 300 "host-2 does not come back" in_service host-2
  for n in t2 t3; do
    elsewhere one/$n host-2
    serves one/$n
  done
  until_ok 60 "the targets do not come back" healthy 3
  now=$(whom 21000)
  [ "$now" = "$(cat /run/balancer.whom)" ] || fail "the targets are back, and the client gets
$now
and not
$(cat /run/balancer.whom)"
  say "the targets have the places that they had"
  for n in client t1 t2 t3; do gone one/$n; done
  kubectl -n one delete loadbalancers.ovn.ectobase.dev/api networkinterfaces.ovn.ectobase.dev/{client,t1,t2,t3} --timeout=60s
  kubectl -n one delete ipaddresses.ovn.ectobase.dev api-v4 api-v6 --timeout=60s
}

before-lost() {
  opens one
  boot one/lost Subnet/back host-2
  asks_on one/lost
  # It needs more than the 64 ports that a VM begins with, so the record of the host has several blocks of it.
  until_ok 30 "one/lost does not get out" gets_out one/lost host-2
  guest one/lost "(/carry open 203.0.113.100 7000 23000 40 > /tmp/carry.log 2>&1) &"
  # shellcheck disable=SC2329 # until_ok calls it
  more() { [ "$(table_of host-2 | grep -F -A 20 -- "-$(address one/lost IPv4) {" | sed "/^\t}/q" | grep -c snat)" -ge 2 ]; }
  until_ok 30 "one/lost has 40 connections to one destination, and gets no more ports" more
  say "a VM has several blocks of ports"
  name one/lost > /run/lost.name
  epoch one/lost > /run/lost.epoch
}
lost() { replaced one/lost "$(cat /run/lost.name)" "$(cat /run/lost.epoch)" 0; }
back() {
  local before
  until_ok 300 "host-2 does not come back" in_service host-2
  say "host-2 is back"
  gone one/lost
  # The host has a new kernel. Its record still has all blocks of the lost run, which wait.
  [ "$(taken host-2)" -ge 2 ] || fail "host-2 forgot who had its blocks: $(taken host-2) are taken"
  boot one/app Subnet/back host-2
  reaches one/web one/app "$(name one/app)"
  reaches one/app one/web "$(name one/web)"
  until_ok 30 "one/app does not get out" gets_out one/app host-2
  before=$(blocks_of one/app host-2)
  opens two
  boot two/late Subnet/back host-2
  until_ok 30 "two/late does not get out" gets_out two/late host-2
  [ -z "$(common "$(blocks_of two/late host-2)" "$before")" ] || fail "two VMs have one block"
  say "both VPCs get out of the host that was lost"
  gone two/late
  gone one/app
}

for part; do
  say "--- $part"
  "$part"
done
