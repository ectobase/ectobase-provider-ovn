#!/usr/bin/env bash
# Run TLC on one configuration: ./run.sh MCCutOff [cfg] [extra TLC flags]
set -euo pipefail
cd "$(dirname "$0")"
export JDK_JAVA_OPTIONS="${JDK_JAVA_OPTIONS:-} -Xmx${TLC_HEAP:-3g} -XX:MaxDirectMemorySize=${TLC_OFFHEAP:-2g}"
spec=$1; cfg=${2:-$1}; shift $(( $# >= 2 ? 2 : 1 ))
exec tlc -workers "${TLC_WORKERS:-auto}" -noGenerateSpecTE -cleanup -metadir "${TMPDIR:-/tmp}/tlc-$cfg-$$" -config "$cfg.cfg" "$spec.tla" "$@"
