#!/usr/bin/env bash
# race-tests.sh runs every test in the repository under the race detector,
# as ci does, and fails if any test fails.
#
# internal/console has most of the tests and its tests run one at a time, so
# alone it would set the length of the run on one core. Its test binary is
# built once and run as SHARDS processes at the same time (default 3), each
# with every SHARDS-th test of the list it prints, so every test runs in
# exactly one of them. The other packages run in one go test beside them.
#
# Usage, from the repository root: bash scripts/race-tests.sh
set -euo pipefail

shards=${SHARDS:-3}
console=github.com/hatch-work/hatchyard/internal/console
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

export CGO_ENABLED=1
mapfile -t others < <(go list ./... | grep -vx "$console")
go test -race -c -o "$tmp/console.test" ./internal/console
(cd internal/console && "$tmp/console.test" -test.list '.*') > "$tmp/list"
if ! [ -s "$tmp/list" ]; then
  echo "internal/console listed no tests, so the run stopped."
  exit 1
fi

pids=()
names=()
go test -race -timeout 25m "${others[@]}" > "$tmp/others.log" 2>&1 &
pids+=($!)
names+=(others)
for ((i = 0; i < shards; i++)); do
  run=$(awk -v n="$shards" -v i="$i" '(NR - 1) % n == i' "$tmp/list" | paste -sd '|' -)
  if [ -z "$run" ]; then
    continue
  fi
  (cd internal/console && "$tmp/console.test" -test.timeout 25m -test.run "^($run)\$") > "$tmp/console$i.log" 2>&1 &
  pids+=($!)
  names+=("console$i")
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
  echo "::group::$n $status"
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
