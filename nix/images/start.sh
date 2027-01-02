#!/bin/sh
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# What the containers of Open vSwitch and OVN run on a host:
#
#   start openvswitch-db       the database of Open vSwitch. It stays on the host
#   start vswitchd             ovs-vswitchd
#   start identify HOST IP     says in that database who the host is, and ends
#   start ovn-db nb|sb         a database of OVN. It begins empty with each pod, and the agent fills it
#   start northd
#   start ovn-controller FILE  waits for FILE: the agent makes it once the databases of OVN are filled
#
# Each program ends without cleaning up when it is asked to stop, so the packets of the VMs flow on.
set -eu

quiet="-vconsole:info -vsyslog:off -vfile:off"
export OVS_RUNDIR="${OVS_RUNDIR:-/run/openvswitch}" OVN_RUNDIR="${OVN_RUNDIR:-/run/ovn}"

# database FILE SCHEMA: makes it, or brings it to the schema of this version.
database() {
  if [ ! -e "$1" ]; then
    rm -f "$1.new"
    ovsdb-tool create "$1.new" "$2"
    mv "$1.new" "$1"
  elif [ "$(ovsdb-tool needs-conversion "$1" "$2")" = yes ]; then
    ovsdb-tool convert "$1" "$2"
  fi
}

case ${1:?what to start} in
--help)
  sed -n "s/^#   //p" "$0"
  ovs-vswitchd --version
  if command -v ovn-controller; then ovn-controller --version; fi
  ;;
openvswitch-db)
  database /var/lib/openvswitch/conf.db "$OVS_SCHEMA"
  # shellcheck disable=SC2086 # one word each
  exec ovsdb-server $quiet --pidfile "--remote=punix:$OVS_RUNDIR/db.sock" /var/lib/openvswitch/conf.db
  ;;
vswitchd)
  ovs-vsctl --retry --timeout=60 --no-wait init
  # It would throw the flows out of the kernel when it starts, and ovn-controller and the agent need a moment to put them back. So it keeps
  # them until each bridge that was there has its flows, for 10 seconds at most: meanwhile no new flow gets in. The flows of a bridge come all at once.
  # It ends soon after: from then on the kernel's flows may name a wrong meter.
  bridges=$(ovs-vsctl --retry --timeout=60 --no-wait list-br)
  if [ -n "$bridges" ]; then
    ovs-vsctl --retry --timeout=60 --no-wait set Open_vSwitch . other_config:flow-restore-wait=true
  fi
  # How many flows it caches in the kernel. By itself it begins with 10,000 after each start, and adds 1,000 each half second: with many public addresses most
  # packets would go through ovs-vswitchd for minutes. It still goes down by itself if it cannot keep up. There has to be a bridge first.
  limit() {
    ovs-appctl --timeout=5 upcall/show 2>/dev/null | grep -q limit && ovs-appctl --timeout=5 upcall/set-flow-limit 200000 >/dev/null
  }
  (
    if [ -n "$bridges" ]; then
      i=0
      # Before the flows, so that nothing keeps it once they are there.
      while [ $i -lt 200 ] && ! limit; do
        i=$((i + 1))
        sleep 0.05
      done
      for bridge in $bridges; do
        while [ $i -lt 200 ] && ! ovs-ofctl -O OpenFlow15 dump-flows "$bridge" table=0 2>/dev/null | grep -q priority=; do
          i=$((i + 1))
          sleep 0.05
        done
      done
      until ovs-vsctl --timeout=5 --no-wait remove Open_vSwitch . other_config flow-restore-wait; do sleep 0.2; done
    fi
    until limit; do sleep 1; done
  ) &
  # shellcheck disable=SC2086
  exec ovs-vswitchd $quiet --pidfile
  ;;
identify)
  exec ovs-vsctl --retry --timeout=60 --no-wait init -- set Open_vSwitch . \
    external_ids:system-id="${2:?HOST}" external_ids:hostname="$2" external_ids:ovn-encap-ip="${3:?IP}" \
    external_ids:ovn-encap-type=geneve external_ids:ovn-is-interconn=true external_ids:ovn-remote="unix:$OVN_RUNDIR/ovnsb_db.sock"
  ;;
ovn-db)
  database "$OVN_RUNDIR/$2.db" "$OVN_SCHEMAS/ovn-$2.ovsschema"
  # shellcheck disable=SC2086
  exec ovsdb-server $quiet --pidfile="$OVN_RUNDIR/ovsdb-$2.pid" --unixctl="$OVN_RUNDIR/ovsdb-$2.ctl" --remote="punix:$OVN_RUNDIR/ovn$2_db.sock" "$OVN_RUNDIR/$2.db"
  ;;
northd)
  # shellcheck disable=SC2086
  exec ovn-northd $quiet --pidfile --ovnnb-db="unix:$OVN_RUNDIR/ovnnb_db.sock" --ovnsb-db="unix:$OVN_RUNDIR/ovnsb_db.sock"
  ;;
ovn-controller)
  until [ -e "${2:?FILE}" ]; do sleep 0.2; done
  # shellcheck disable=SC2086
  exec ovn-controller $quiet --pidfile "unix:$OVS_RUNDIR/db.sock"
  ;;
*)
  echo "start: what is $1?" >&2
  exit 2
  ;;
esac
