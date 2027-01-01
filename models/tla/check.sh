#!/usr/bin/env bash
# Runs the configurations of a set, and compares each outcome with the expected one: "pass", or the
# property that has to break. Needs tlc on PATH (nix develop has it).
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
  "MCCutOff CutOffMove pass"
  "MCCutOff CutOffNextRun pass"
  "MCCutOff CutOffRestore pass"
  "MCCutOff CutOffHandOver pass"
  "MCCutOff CutOffLeave pass"
  "MCCutOff CutOffGap NoGap"
  "MCCutOff CutOffLive pass"
  "MCCutOff CutOffLiveFaults pass"
  "MCCutOff CutOffLiveLeave pass"
  "AddressReuse AddressReuse pass"
  "AddressReuse AddressReuseLive pass"
  "Translate Translate pass"
  "Translate TranslateWhole pass"
  "Translate TranslateNoCheck pass"
  "Translate TranslateWrongDelete pass"
  "Translate TranslateNoRestore pass"
  "Translate TranslateWholeNoRestore pass"
  "Translate TranslateLate NotEvenLate"
  "Translate TranslateTwoFaults NoForeignData"
  "Translate TranslateRunsOut pass"
  "Translate TranslateNewer NoForeignData"
  "Translate TranslateNewerOnly pass"
  "Translate TranslateVPC pass"
  "Translate TranslateVPCNoRestore pass"
  "Translate TranslateVPCNext NotTheNext"
  "Translate TranslateVPCBefore NotTheOneBefore"
)
large=(
  "MCCutOff CutOffMoveLarge pass"
  "MCCutOff CutOffNextRunLarge pass"
  "MCCutOff CutOffAllRuns pass"
  "MCCutOff CutOffRestoreLarge pass"
  "MCCutOff CutOffMoveRestore pass"
  "MCCutOff CutOffNextRunRestore pass"
  "MCCutOff CutOffHandOverMove pass"
  "MCCutOff CutOffHandOverRestore pass"
  "MCCutOff CutOffLeaveRestore pass"
  "MCCutOff CutOffLiveMove pass"
  "MCCutOff CutOffLiveNextRun pass"
  "MCCutOff CutOffLiveRestore pass"
  "AddressReuse AddressReuseLarge pass"
  "Translate TranslateLarge pass"
  "Translate TranslateWholeRunsOut pass"
  "Translate TranslateWholeLarge pass"
  "Translate TranslateLive pass"
  "Translate TranslateWholeLive pass"
  "Translate TranslateVPCRunsOut pass"
  "Translate TranslateVPCLarge pass"
  "Translate TranslateVPCLive pass"
)
mutations=(
  "MCCutOff CutOff_byTime AnswerHolds"
  "MCCutOff CutOff_saysFirst AnswerHolds"
  "MCCutOff CutOff_openAtAttach AnswerHolds"
  "MCCutOff CutOff_forgetsSource AnswerHolds"
  "MCCutOff CutOff_keepsHosts AnswerHolds"
  "MCCutOff CutOff_handsOverEarly OneMachine"
  "MCCutOff CutOff_joinsAtOnce NoOldPortBack"
  "MCCutOff CutOff_joinsWithOpenPort NoOldPortBack"
  "MCCutOff CutOff_staleList StaysSilent"
  "MCCutOff CutOff_backWithOpenPort NoOldPortBack"
  "MCCutOff CutOff_backOnOldFacts NoOldPortBack"
  "MCCutOff CutOff_leansSilently NoOldPortBack"
  "MCCutOff CutOff_backBehind BackUpToDate"
  "MCCutOff CutOff_ovnsWord BackUpToDate"
  "MCCutOff CutOff_numbersGoOn BackUpToDate"
  "MCCutOff CutOff_waitsForAll temporal"
  "MCCutOff CutOff_forgetsClosed pass"
  "AddressReuse AddressReuse_givesAtOnce NoOldRights"
  "AddressReuse AddressReuse_ovnsWord NoOldRights"
  "AddressReuse AddressReuse_countsAtOnce NoOldRights"
  "AddressReuse AddressReuse_keepsHosts NoOldRights"
  "AddressReuse AddressReuse_chasesNewest temporal"
  "AddressReuse AddressReuse_neverGivesUp temporal"
  "AddressReuse AddressReuse_skipsSilently NoOldRights"
  "Translate Translate_byTime OneUser"
  "Translate Translate_forwardersWord OneUser"
  "Translate Translate_saysFirst SaysTrue"
  "Translate Translate_noHold NoForeignData"
  "Translate Translate_wholeNoHold NoForeignData"
  "Translate Translate_toOtherVPC NoForeignData"
  "Translate Translate_shared NoForeignData"
  "Translate Translate_goesOnAfterStart NoForeignData"
  "Translate Translate_restsNot NoForeignData"
  "Translate Translate_wholeRestsNot NoForeignData"
  "Translate Translate_opensAtOnce NoForeignData"
  "Translate Translate_keepsAll SaysTrue"
  "Translate Translate_closesAll Quiet"
  "Translate Translate_restoreNoCheck NoForeignData"
  "Translate Translate_listsAll NoForeignData"
  "Translate Translate_skipsRestore NoForeignData"
  "Translate Translate_deletedIsClean NoForeignData"
  "Translate Translate_deletesRunning NoForeignData"
  "Translate Translate_deletesRunningNoCheck NoForeignData"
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
  # TLC names an invariant or a step that is violated, but not a temporal property: there, the
  # configuration of a mutation has only one.
  rc=$?
  got=$(sed -n 's/^Error: \(Invariant\|Action property\) \([A-Za-z]*\) is violated.*/\2/p' "$dir/$cfg.log")
  case $rc in
    0) got=pass ;;
    13) got=${got:-temporal} ;;
    *) got=${got:-error} ;;
  esac
  states=$(sed -n 's/.* generated, \([0-9]*\) distinct states found, .*/\1/p' "$dir/$cfg.log" | tail -1)
  if [ "$got" = "$want" ]; then r=ok; else r=WRONG; failed=1; fi
  printf '%-5s %-32s %-14s %9s states %4ds\n' "$r" "$cfg" "$got" "${states:-?}" $((SECONDS - start))
  [ "$r" = ok ] || tail -40 "$dir/$cfg.log"
done
exit $failed
