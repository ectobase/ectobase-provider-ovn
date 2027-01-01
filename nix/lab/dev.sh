#!/usr/bin/env bash
# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0
#
# The developer's loop: make dev, dev-load, dev-sh, dev-stop, test-ovn, test-install, test-hosts and test-forwarders. It never
# starts Open vSwitch, OVN or one of our programs on this machine, only in the VMs of nix/lab or of nix/chart.
#
# Everything of the VM is in one directory below /var/tmp, as /tmp is in memory on some machines, and
# bin/dev is a link to it.
set -euo pipefail
cd "$(dirname "$0")/../.."

say() { echo ">> $*" >&2; }
fail() { say "$*"; exit 1; }

# needs TARGET MEMORY DISK: says what a target takes, in GB, and ends if it is not there.
needs() {
  local memory disk
  say "$1 takes $2 GB of memory. It leaves nothing but the VM's programs in /nix/store, up to $3 GB the first time"
  memory=$(awk '/^MemAvailable/ { print int($2 / 1048576) }' /proc/meminfo)
  disk=$(df --output=avail -k /nix/store | awk 'NR == 2 { print int($1 / 1048576) }')
  [ -w /dev/kvm ] || fail "it needs /dev/kvm"
  [ "$memory" -ge $(($2 + 2)) ] || fail "$memory GB of memory are free. It starts with $(($2 + 2))"
  [ "$disk" -ge "$3" ] || fail "$disk GB of disk are free for /nix/store. It starts with $3"
}

# build DIR [PROGRAM]: our programs and the tests for the VM, or only one program.
build() {
  local dir=$1 only=${2:-} at=(./test/ovn/...) mains
  mkdir -p "$dir"
  [ ! -d cmd ] || at+=(./cmd/...)
  export CGO_ENABLED=0
  mapfile -t mains < <(go list -f '{{if eq .Name "main"}}{{.ImportPath}}{{end}}' "${at[@]}" | awk -F/ -v only="$only" 'NF && (only == "" || $NF == only)')
  # Each says itself that it failed: the shell goes on after an error in a function that is a condition.
  [ ${#mains[@]} = 0 ] || go build -o "$dir/" "${mains[@]}" || return
  [ -n "$only" ] || go test -c -o "$dir/ovn.test" ./test/ovn || return
  cp --remove-destination nix/lab/programs "$dir/programs"
}

# alive DIR: whether the VM of a directory runs. After a reboot its process id may be that of another program.
alive() { grep -qsz "^TMPDIR=$1\$" "/proc/$(cat "$1/pid" 2>/dev/null)/environ"; }

# The directory of the running VM. Fails if none runs.
running() { local dir; dir=$(readlink bin/dev) && alive "$dir" && echo "$dir"; }

in_vm() { local dir=$1; shift; ssh -F "$dir/ssh" lab "$@"; }

# Ends the VM of a directory, with the processes that serve it, and removes the directory.
remove() {
  local dir=$1 pid
  if alive "$dir"; then
    pid=$(cat "$dir/pid")
    kill -- "-$pid" || true
    for _ in $(seq 50); do kill -0 -- "-$pid" 2>/dev/null || break; sleep 0.1; done
    kill -KILL -- "-$pid" 2>/dev/null || true
  fi
  rm -rf "$dir"
  rm -f bin/dev
}

start() {
  local dir port began=$SECONDS
  # A second one at the same moment would remove the directory of the first.
  mkdir -p bin
  exec 9> bin/dev.lock
  flock -n 9 || fail "another make dev is starting"
  if dir=$(running); then fail "it runs already, in $dir (make dev-load, dev-sh, dev-stop)"; fi
  needs "make dev" 4 3
  if dir=$(readlink bin/dev); then remove "$dir"; fi # of a VM that died
  dir=$(mktemp -d /var/tmp/ovn-dev.XXXX)
  # shellcheck disable=SC2064 # the directory of now
  trap "say 'it did not start, and is removed'; remove $dir" EXIT
  mkdir -p "$dir/share"
  ln -sfn "$dir" bin/dev # now, so that dev-stop finds it whatever happens

  say "building the VM and our programs"
  build "$dir/share/build.1" &
  local go=$!
  # The link keeps a garbage collection away from the VM.
  nix build --out-link "$dir/vm" .#dev-vm
  wait $go || fail "our programs do not build"
  ssh-keygen -q -t ed25519 -N '' -C ovn-dev -f "$dir/key"
  cp "$dir/key.pub" "$dir/share/"
  port=$(free_port)
  cat > "$dir/ssh" <<X
Host lab
  HostName 127.0.0.1
  Port $port
  User root
  IdentityFile $dir/key
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  ConnectTimeout 3
X

  say "starting the VM"
  ECTOBASE_DEV_SHARE=$dir/share TMPDIR=$dir USE_TMPDIR=1 QEMU_NET_OPTS="hostfwd=tcp:127.0.0.1:$port-:22" \
    setsid "$dir"/vm/bin/run-*-vm > "$dir/console.log" 2>&1 < /dev/null 9>&- &
  echo $! > "$dir/pid"
  disown
  until in_vm "$dir" true 2>/dev/null; do
    if ! kill -0 "$(cat "$dir/pid")" 2>/dev/null || [ $((SECONDS - began)) -gt 300 ]; then
      tail -n 30 "$dir/console.log" >&2; fail "no answer from the VM"
    fi
    sleep 0.5
  done
  in_vm "$dir" lab up "${HOSTS:-2}"
  in_vm "$dir" lab load /dev-share/build.1
  trap - EXIT
  say "up after $((SECONDS - began)) s. Next: make dev-load after a change, make dev-sh, make dev-stop"
}

free_port() {
  local port
  while :; do
    port=$((20000 + RANDOM % 10000))
    (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null || { echo "$port"; return; }
  done
}

load() {
  local dir old new began=$SECONDS
  dir=$(running) || fail "no VM runs: make dev"
  old=$(echo "$dir"/share/build.*)
  # A name that the VM has not seen, as it remembers files. The links save what did not change.
  new=${old%.*}.$((${old##*.} + 1))
  cp -al "$old" "$new"
  if ! build "$new" "$@"; then rm -rf "$new"; fail "it does not build. The VM goes on with what it has"; fi
  local rc=0
  in_vm "$dir" lab load "/dev-share/${new##*/}" "$@" || rc=$?
  rm -rf "$old"
  [ $rc = 0 ] || fail "not everything runs"
  say "loaded after $((SECONDS - began)) s"
}

shell() {
  local dir
  dir=$(running) || fail "no VM runs: make dev"
  if [ -z "${CMD:-}" ]; then in_vm "$dir"; else in_vm "$dir" "$CMD"; fi
}

stop() {
  local dir
  dir=$(readlink bin/dev) || { say "no VM runs"; return; }
  remove "$dir"
  say "it is gone"
}

check() {
  local dir began=$SECONDS rc=0
  needs "make test-ovn" 4 3
  dir=$(mktemp -d /var/tmp/ovn-test.XXXX)
  # shellcheck disable=SC2064 # the directory of now
  trap "rm -rf $dir" EXIT
  build "$dir/build"
  # The last -smp counts.
  if [ -n "${MEASURE_CPUS:-}" ]; then export QEMU_OPTS="${QEMU_OPTS:-} -smp $MEASURE_CPUS"; fi
  VMTEST_DIR=/var/tmp ECTOBASE_VMTEST_BIN=$dir/build ECTOBASE_VMTEST_RUN=${RUN:-} vmtest vm-ovn 2>&1 | tee "$dir/log" || rc=$?
  if [ -n "${KEEP:-}" ]; then mkdir -p bin; mv "$dir/log" bin/test-ovn.log; say "the log is bin/test-ovn.log"; fi
  [ $rc = 0 ] || fail "test-ovn FAILED after $((SECONDS - began)) s"
  say "test-ovn passed after $((SECONDS - began)) s"
}

install() {
  needs "make test-install" 6 20
  VMTEST_DIR=/var/tmp vmtest vm-install
}

hosts() {
  needs "make test-hosts" 9 25
  VMTEST_DIR=/var/tmp ECTOBASE_VMTEST_RUN=${RUN:-} vmtest vm-hosts
}

forwarders() {
  needs "make test-forwarders" 10 25
  VMTEST_DIR=/var/tmp ECTOBASE_VMTEST_RUN=${RUN:-} vmtest vm-forwarders
}

case ${1:-} in
  start) start ;;
  load) load "${@:2}" ;;
  sh) shell ;;
  stop) stop ;;
  test) check ;;
  install) install ;;
  hosts) hosts ;;
  forwarders) forwarders ;;
  *) fail "start, load [PROGRAM], sh (CMD=COMMAND), stop, test, install, hosts or forwarders" ;;
esac
