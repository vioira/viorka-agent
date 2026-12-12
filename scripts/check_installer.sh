#!/usr/bin/env bash
# Keep the installer suites in separate processes (including their own PTYs).
set -euo pipefail
cd "$(dirname "$0")/.."
sh -n install.sh
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

lane() {
  local suite dir rc
  for suite in "$@"; do
    dir="$work/$suite"
    mkdir "$dir"
    rc=0
    TMPDIR="$dir" TEMP="$dir" TMP="$dir" python3 "scripts/test_$suite.py" >"$dir/log" 2>&1 || rc=$?
    printf '%s\n' "$rc" >"$dir/status"
  done
}

lane install native_install release &
first=$!
lane services uninstall &
second=$!
result=0
wait "$first" || result=1
wait "$second" || result=1
for suite in install services uninstall native_install release; do
  dir="$work/$suite"
  printf '\n--- test_%s.py ---\n' "$suite"
  cat "$dir/log" || result=1
  rc=$(cat "$dir/status") || rc=missing
  printf 'test_%s.py exit=%s\n' "$suite" "$rc"
  if [[ "$rc" != 0 ]]; then result=1; fi
done
exit "$result"
