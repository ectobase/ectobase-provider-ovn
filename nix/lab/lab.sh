# shellcheck shell=bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The command `lab`, only in the VM of nix/lab. It is root there.
#
#   lab up N                    N hosts: h1, h2 and so on, each with an OVN of its own, at 10.9.0.x and fd09::x
#   lab load DIR [PROGRAM]      takes our programs from DIR and starts them again, or only one of them
#   lab on HOST COMMAND...      runs a command on a host, or in a guest. `on` is the same
#   lab guest HOST NAME MAC ADDRESS...   a guest as a network namespace, connected to port NAME of OVN
#   lab guest-del HOST NAME
#   lab status                  what runs
#   lab stop|start HOST PROGRAM, for example: lab stop h1 ovn-controller
#
# Each program is a unit of systemd, named HOST-PROGRAM: journalctl -u h1-ovn-northd.
# (The nix wrapper sets the shell options, and OVS_SCHEMA and OVN_SCHEMAS.)

run=/run/lab
fail() { echo "lab: $*" >&2; exit 1; }
hosts() { ls "$run/hosts" 2>/dev/null; }

# Where the tools of OVN and Open vSwitch find the databases of host $1.
host_env() {
  local d=$run/hosts/$1
  echo "HOST=$1 OVS_RUNDIR=$d OVN_RUNDIR=$d OVS_DBDIR=$d OVN_NB_DB=unix:$d/nb.sock OVN_SB_DB=unix:$d/sb.sock"
}

on() {
  local h=$1; shift
  # shellcheck disable=SC2046 # one word each
  ip netns exec "$h" env $(host_env "$h") "$@"
}

# unit HOST PROGRAM COMMAND...: starts a program on a host, or beside the hosts if HOST is empty.
unit() {
  local h=$1 name=$1${1:+-}$2 flags=(--property=KillMode=mixed --property=TimeoutStopSec=10 --setenv=PATH=/run/current-system/sw/bin); shift 2
  if [ -n "$h" ]; then
    local v; for v in $(host_env "$h"); do flags+=("--setenv=$v"); done
    flags+=("--property=NetworkNamespacePath=/run/netns/$h")
  fi
  # So that `lab start` can start it again: systemd forgets a unit like this when it ends.
  printf '%q ' "${flags[@]}" --unit="$name" -- "$@" > "$run/units/$name"
  start "$name"
}
start() {
  local args; eval "args=($(cat "$run/units/$1"))"
  systemctl reset-failed "$1" 2>/dev/null || true
  systemd-run --quiet --collect "${args[@]}"
}

socket() {
  local i
  for i in $(seq 100); do [ -S "$1" ] && return; sleep 0.1; done
  fail "no $1 after 10 s (try: journalctl -b)"
}

host_up() {
  local i=$1 h=h$1 d=$run/hosts/h$1
  mkdir -p "$d"
  ip netns add "$h"
  ip -n "$h" link set lo up
  # Room for the header of the tunnel around a packet of 1500 bytes.
  ip link add "u-$h" mtu 1600 type veth peer name underlay mtu 1600 netns "$h"
  ip link set "u-$h" master underlay up
  ip -n "$h" addr add "10.9.0.$i/24" dev underlay
  ip -n "$h" addr add "fd09::$i/64" dev underlay nodad
  ip -n "$h" link set underlay up

  ovsdb-tool create "$d/conf.db" "$OVS_SCHEMA"
  ovsdb-tool create "$d/nb.db" "$OVN_SCHEMAS/ovn-nb.ovsschema"
  ovsdb-tool create "$d/sb.db" "$OVN_SCHEMAS/ovn-sb.ovsschema"
  local quiet=(-vconsole:info -vsyslog:off -vfile:off) db
  for db in ovs:conf:db nb:nb:nb sb:sb:sb; do
    IFS=: read -r name file sock <<<"$db"
    unit "$h" "ovsdb-$name" ovsdb-server "${quiet[@]}" --remote="punix:$d/$sock.sock" --unixctl="$d/ovsdb-$name.ctl" "$d/$file.db"
    socket "$d/$sock.sock"
  done
  on "$h" ovs-vsctl --no-wait init -- set Open_vSwitch . "external_ids:system-id=$h" "external_ids:hostname=$h" \
    "external_ids:ovn-remote=unix:$d/sb.sock" external_ids:ovn-encap-type=geneve "external_ids:ovn-encap-ip=10.9.0.$i" \
    external_ids:ovn-is-interconn=true
  # As its container starts it.
  unit "$h" ovs-vswitchd start-container vswitchd
  unit "$h" ovn-northd ovn-northd "${quiet[@]}" --pidfile
  unit "$h" ovn-controller ovn-controller "${quiet[@]}" --pidfile
  # The host is there when a change goes all the way to Open vSwitch.
  on "$h" ovn-nbctl --timeout=20 --wait=hv sync || fail "$h: OVN does not answer (lab status)"
}

up() {
  local n=${1:?lab up N} i pids=()
  [[ $n =~ ^[1-9]$ ]] || fail "1 to 9 hosts, not $n"
  [ ! -e "$run/hosts" ] || fail "the hosts are up already"
  mkdir -p "$run/hosts" "$run/units" "$run/data"
  ip link add underlay mtu 1600 type bridge mcast_snooping 0
  ip addr add 10.9.0.254/24 dev underlay
  ip addr add fd09::fe/64 dev underlay nodad
  ip link set underlay up
  for i in $(seq "$n"); do host_up "$i" & pids+=($!); done
  for i in "${pids[@]}"; do wait "$i" || fail "a host did not start"; done
  echo "hosts: $(hosts | paste -sd' '), each with $(ovn-controller --version | head -1) and $(ovs-vswitchd --version | head -1)"
}

load() {
  local dir=${1:?lab load DIR [PROGRAM]} only=${2:-} name where args found='' h
  [ -d "$run/hosts" ] || fail "no hosts yet: lab up N"
  ln -sfn "$dir" "$run/bin"
  while read -r name where args; do
    [[ -n $name && $name != \#* ]] || continue
    [ -z "$only" ] || [ "$only" = "$name" ] || continue
    found=1
    case $where in
      hosts) for h in $(hosts); do program "$h" "$name" "$args"; done ;;
      central) program "" "$name" "$args" ;;
      *) fail "programs: $name is for hosts or central, not for '$where'" ;;
    esac
  done < "$dir/programs"
  [ -n "$found" ] || [ -z "$only" ] || fail "$only is not in nix/lab/programs"
  # A program that ends at once is an error of now, not of the next test.
  sleep 1
  local bad=0 u
  for u in "$run"/units/*; do
    u=${u##*/}
    systemctl is-active --quiet "$u" && continue
    echo "lab: $u does not run:" >&2; journalctl --unit="$u" --invocation=0 --lines=15 --no-pager --output=cat >&2; bad=1
  done
  return $bad
}
program() {
  local h=$1 name=$2 args=$3 data path
  data=$run/data/$h${h:+-}$name; mkdir -p "$data"
  path=$run/bin/$name
  # Not where the link leads: the next build replaces that.
  if [ ! -x "$path" ]; then path=$(command -v "$name") || fail "$name: neither built by us nor in the VM"; fi
  args=${args//%H/$h}; args=${args//%D/$data}
  systemctl stop "$h${h:+-}$name" 2>/dev/null || true
  # shellcheck disable=SC2086 # the words of the file
  unit "$h" "$name" "$path" $args
  echo "started $h${h:+-}$name"
}

guest() {
  [ $# -ge 4 ] || fail "lab guest HOST NAME MAC ADDRESS..."
  local h=$1 name=$2 mac=$3 a; shift 3
  ip netns add "$name"
  ip -n "$name" link set lo up
  ip link add eth0 netns "$name" address "$mac" type veth peer name "t-$name" netns "$h"
  ip netns exec "$name" sysctl -qw net.ipv6.conf.eth0.accept_dad=0
  for a; do ip -n "$name" addr add "$a" dev eth0; done
  ip -n "$name" link set eth0 up
  ip netns exec "$h" sysctl -qw "net.ipv6.conf.t-$name.disable_ipv6=1"
  ip -n "$h" link set "t-$name" up
  on "$h" ovs-vsctl add-port br-int "t-$name" -- set interface "t-$name" "external_ids:iface-id=$name"
}
guest-del() {
  on "${1:?HOST}" ovs-vsctl --if-exists del-port br-int "t-${2:?NAME}"
  ip netns del "$2"
}

status() {
  local u
  for u in "$run"/units/*; do
    u=${u##*/}
    printf '%-28s %s\n' "$u" "$(systemctl is-active "$u" || true)"
  done
}

command=${1:-help}; [ $# = 0 ] || shift
case $command in
  up | load | guest | guest-del | status) "$command" "$@" ;;
  on) [ $# -ge 2 ] || fail "lab on HOST COMMAND..."; on "$@" ;;
  stop) systemctl stop "${1:?HOST}-${2:?PROGRAM}" ;;
  start) start "${1:?HOST}-${2:?PROGRAM}" ;;
  *) fail "up, load, on, guest, guest-del, status, stop or start" ;;
esac
