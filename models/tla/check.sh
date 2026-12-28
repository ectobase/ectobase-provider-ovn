#!/usr/bin/env bash
# Runs the configurations of a set, and compares each outcome with the expected one: "pass", or the
# property that has to break. Needs tlc on PATH (core's dev shell has it).
#
#   ./check.sh            the full set
#   ./check.sh quick      a few minutes: with every change of what is modelled here
#   ./check.sh mutations  each drops one rule, and must break its property
set -uo pipefail
cd "$(dirname "$0")" || exit
mode=${1:-full}
export JDK_JAVA_OPTIONS="${JDK_JAVA_OPTIONS:-} -Xmx${TLC_HEAP:-3g} -XX:MaxDirectMemorySize=${TLC_OFFHEAP:-2g}"

# spec config expected
quick=(
  "MCCutOff CutOffTwoVMs pass"
  "MCCutOff CutOffRestart pass"
  "MCCutOff CutOffMove pass"
  "MCCutOff CutOffNextRun pass"
  "MCCutOff CutOffRestore pass"
  "MCCutOff CutOffLive pass"
  "MCCutOff CutOffLiveRestart pass"
  "MCCutOff CutOffRecorded CutOff"
  "MCCutOff CutOffRecordedLetter pass"
  "AddressReuse AddressReuse pass"
  "AddressReuse AddressReuseLive pass"
)
large=(
  "MCCutOff CutOffNextRunLarge pass"
  "MCCutOff CutOffMoveLarge pass"
  "MCCutOff CutOffMoveRestore pass"
  "MCCutOff CutOffRestoreLarge pass"
  "MCCutOff CutOffLiveMove pass"
  "MCCutOff CutOffLiveRestore pass"
  "MCCutOff CutOffRecordedLive pass"
  "AddressReuse AddressReuseLarge pass"
)
mutations=(
  "MCCutOff CutOff_byTime CutOff"
  "MCCutOff CutOff_ovnsWord CutOff"
  "MCCutOff CutOff_saysFirst CutOff"
  "MCCutOff CutOff_backTooEarly NoOldPortBack"
  "MCCutOff CutOff_backOnOldFacts NoOldPortBack"
  "MCCutOff CutOff_leansSilently NoOldPortBack"
  "MCCutOff CutOff_forgetsSource CutOff"
  "MCCutOff CutOff_openAtAttach CutOff"
  "MCCutOff CutOff_staleList CutOff"
  "MCCutOff CutOff_servesAtOnce CutOff"
  "MCCutOff CutOff_answersUnasked CutOff"
  "MCCutOff CutOff_numbersGoOn CutOff"
  "MCCutOff CutOff_neverGivesUp temporal"
  "MCCutOff CutOff_forgetsClosed pass"
  "AddressReuse AddressReuse_givesAtOnce NoOldRights"
  "AddressReuse AddressReuse_ovnsWord NoOldRights"
  "AddressReuse AddressReuse_countsAtOnce NoOldRights"
  "AddressReuse AddressReuse_claimsFromBackup OneOwner"
  "AddressReuse AddressReuse_chasesNewest temporal"
  "AddressReuse AddressReuse_neverGivesUp temporal"
  "AddressReuse AddressReuse_waitsForTheLate temporal"
)
case $mode in
  quick) runs=("${quick[@]}") ;;
  mutations) runs=("${mutations[@]}") ;;
  full) runs=("${quick[@]}" "${large[@]}" "${mutations[@]}") ;;
  *) echo "usage: $0 [quick|mutations]" >&2; exit 2 ;;
esac

# A configuration that is in no list is never run.
for f in *.cfg; do
  printf '%s\n' "${quick[@]}" "${large[@]}" "${mutations[@]}" | grep -q " ${f%.cfg} " || { echo "$f is in no set" >&2; exit 1; }
done

dir=$(mktemp -d); trap 'rm -rf "$dir"' EXIT
failed=0
for run in "${runs[@]}"; do
  read -r spec cfg want <<<"$run"
  start=$SECONDS
  tlc -workers "${TLC_WORKERS:-auto}" -noGenerateSpecTE -cleanup -metadir "$dir/$cfg" -config "$cfg.cfg" "$spec.tla" >"$dir/$cfg.log" 2>&1
  # TLC does not name the property of a temporal violation: a mutation's configuration has only one.
  case $? in
    0) got=pass ;;
    13) got=temporal ;;
    *) got=$(sed -n 's/^Error: Invariant \(.*\) is violated.*/\1/p' "$dir/$cfg.log"); got=${got:-error} ;;
  esac
  states=$(sed -n 's/.* generated, \([0-9]*\) distinct states found, .*/\1/p' "$dir/$cfg.log" | tail -1)
  if [ "$got" = "$want" ]; then r=ok; else r=WRONG; failed=1; fi
  printf '%-5s %-32s %-14s %9s states %4ds\n' "$r" "$cfg" "$got" "${states:-?}" $((SECONDS - start))
  [ "$r" = ok ] || tail -40 "$dir/$cfg.log"
done
exit $failed
