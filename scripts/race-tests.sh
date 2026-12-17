#!/usr/bin/env bash
# race-tests.sh runs the tests of the repository under the race detector, as
# ci does, and fails if any test fails.
#
# internal/console and internal/gateway have most of the tests, and their
# tests run one at a time, so either alone would set the length of the run
# on one core. Each one's test binary is built once and run as SHARDS
# processes at the same time (default 3), each with every SHARDS-th test of
# the list it prints, so every test runs in exactly one of them. The other
# packages run in one go test beside them.
#
# ci runs it in two parts on two machines, which together run every test:
#
#   bash scripts/race-tests.sh console   internal/console
#   bash scripts/race-tests.sh rest      everything else
#
# With no part it runs both on this machine.
#
# Usage, from the repository root: bash scripts/race-tests.sh [console|rest]
set -euo pipefail

shards=${SHARDS:-3}
part=${1:-all}
mod=github.com/hatch-work/hatchyard
console=internal/console
gw=internal/gateway
case "$part" in
  console) sharded=("$console") others=no ;;
  rest) sharded=("$gw") others=yes ;;
  all) sharded=("$console" "$gw") others=yes ;;
  *)
    echo "Unknown part $part: give console, rest, or nothing for both."
    exit 2
    ;;
esac
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

export CGO_ENABLED=1
pids=()
names=()
starts=()

# start runs the command after it in the background, its output to
# $tmp/<name>.log and the time it ended to $tmp/<name>.end.
start() {
  local name=$1
  shift
  (
    rc=0
    "$@" > "$tmp/$name.log" 2>&1 || rc=$?
    date +%s > "$tmp/$name.end"
    exit "$rc"
  ) &
  pids+=($!)
  names+=("$name")
  starts+=("$(date +%s)")
}

if [ "$others" = yes ]; then
  mapfile -t rest < <(go list ./... | grep -vx -e "$mod/$console" -e "$mod/$gw")
  start others go test -race -timeout 25m "${rest[@]}"
fi
for pkg in "${sharded[@]}"; do
  base=${pkg##*/}
  go test -race -c -o "$tmp/$base.test" "./$pkg"
  (cd "$pkg" && "$tmp/$base.test" -test.list '.*') > "$tmp/$base.list"
  if ! [ -s "$tmp/$base.list" ]; then
    echo "$pkg listed no tests, so the run stopped."
    exit 1
  fi
  for ((i = 0; i < shards; i++)); do
    run=$(awk -v n="$shards" -v i="$i" '(NR - 1) % n == i' "$tmp/$base.list" | paste -sd '|' -)
    if [ -z "$run" ]; then
      continue
    fi
    start "$base$i" bash -c 'cd "$1" && exec "$2" -test.timeout 25m -test.run "^($3)\$"' _ "$pkg" "$tmp/$base.test" "$run"
  done
done

fail=0
for k in "${!pids[@]}"; do
  n=${names[$k]}
  if wait "${pids[$k]}"; then
    status=passed
  else
    status=FAILED
    fail=1
  fi
  # The time each one took, so the slowest is easy to find when the split
  # needs changing.
  took=$(($(cat "$tmp/$n.end" 2>/dev/null || date +%s) - starts[k]))
  echo "::group::$n $status in ${took}s"
  cat "$tmp/$n.log"
  echo "::endgroup::"
  if [ "$status" = FAILED ]; then
    # Shown again outside the folded group, so the failure is easy to find.
    echo "$n FAILED; its output is above."
  fi
done
if [ "$fail" -ne 0 ]; then
  echo "Some tests failed under the race detector."
fi
exit "$fail"
