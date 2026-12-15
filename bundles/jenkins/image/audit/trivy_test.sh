#!/usr/bin/env bash
# Self-test of the shared trivy cache: audits and image scans that start
# together take turns on it. trivy writes its vulnerability database into the
# cache, and two runs downloading it at once left one reading the other's
# half-written metadata ("json decode error: EOF"). A fake trivy logs when it
# starts and ends; the runs must never overlap.
set -u
cd "$(dirname "$0")"
here=$(pwd)
build="$here/../build"
sha=$(printf 'a%.0s' {1..40})
tmp=$(mktemp -d)
mkdir -p "$tmp/fakebin" "$tmp/cache"

# The fake: scans log start and end around a pause and write their --output;
# convert only writes its --output.
cat > "$tmp/fakebin/trivy" <<'EOF'
#!/bin/bash
out=""
prev=""
for a in "$@"; do [ "$prev" = --output ] && out=$a; prev=$a; done
if [ "$1" != convert ]; then
  echo "start $$ $TRIVY_CACHE_DIR" >> "$TRIVY_LOG"
  sleep 1
  echo "end $$" >> "$TRIVY_LOG"
fi
[ -n "$out" ] && echo '{}' > "$out"
exit 0
EOF
chmod +x "$tmp/fakebin/trivy"

# Each "start" must be followed by its own "end" before the next "start".
no_overlap() { # name, log
  python3 - "$2" <<'PYEOF' || { echo "trivy_test: $1: runs overlapped"; cat "$2"; exit 1; }
import sys
lines = [l.split() for l in open(sys.argv[1]) if l.strip()]
starts = [l for l in lines if l[0] == "start"]
assert len(starts) == 2, lines
for i in range(0, len(lines), 2):
    assert lines[i][0] == "start" and lines[i + 1] == ["end", lines[i][1]], lines
PYEOF
}

# Two audits of the same repository started together.
for n in 1 2; do mkdir -p "$tmp/a$n/src"; done
for n in 1 2; do
  ( cd "$tmp/a$n" && env PATH="$tmp/fakebin:$PATH" TRIVY_LOG="$tmp/audit.log" TRIVY_CACHE_DIR="$tmp/cache" \
      REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/heads/main GITEA_URL=https://gitea.example AUDIT="$here" PY=python3 \
      bash "$here/audit.sh" deps > "$tmp/a$n.log" 2>&1 ) &
done
wait
for n in 1 2; do [ -f "$tmp/a$n/out/trivy.json" ] || { echo "trivy_test: audit $n wrote no trivy.json"; cat "$tmp/a$n.log"; exit 1; }; done
no_overlap audits "$tmp/audit.log"
grep -q "start .* $tmp/cache\$" "$tmp/audit.log" || { echo "trivy_test: audit did not use TRIVY_CACHE_DIR"; cat "$tmp/audit.log"; exit 1; }

# Two image scans started together (and an audit's cache is the same one).
port=$(( 20000 + RANDOM % 20000 ))
python3 -I "$build/testdata/fake_server.py" "$port" "$tmp/fake.jsonl" &
fake=$!
sleep 0.5
for n in 1 2; do
  mkdir -p "$tmp/b$n/out"
  echo "gitea.example/acme/site@sha256:$(printf '0%.0s' {1..64})" > "$tmp/b$n/out/image-ref.txt"
done
scans=()
for n in 1 2; do
  ( cd "$tmp/b$n" && env PATH="$tmp/fakebin:$PATH" TRIVY_LOG="$tmp/build.log" TRIVY_CACHE_DIR="$tmp/cache" \
      REPO_FULL_NAME=Acme/Site SHA="$sha" REF=refs/heads/main REGISTRY=gitea.example AUDIT="$here" BUILD="$build" PY=python3 \
      GITEA_URL="http://127.0.0.1:$port" HATCHYARD_REGISTRY_TOKEN_URL="http://127.0.0.1:$port/api/registry/build-tokens" \
      HATCHYARD_SCANS_KEY=hy_k-secret-3 POLICY_BLOCK_ON=critical bash "$build/build.sh" scan > "$tmp/b$n.log" 2>&1 ) &
  scans+=($!)
done
wait "${scans[@]}"
curl -fsS -o /dev/null -X POST "http://127.0.0.1:$port/__stop" 2>/dev/null || true
wait $fake 2>/dev/null
for n in 1 2; do [ -f "$tmp/b$n/out/trivy-image.json" ] || { echo "trivy_test: scan $n wrote no trivy-image.json"; cat "$tmp/b$n.log"; exit 1; }; done
no_overlap scans "$tmp/build.log"

rm -rf "$tmp"
echo "trivy_test: ok"
