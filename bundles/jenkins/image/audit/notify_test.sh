#!/usr/bin/env bash
# Self-test of audit.sh's notify step: it posts out/summary.json to the
# gateway (HATCHYARD_SCANS_URL) with the scans key as a bearer token, and never
# fails the build when the URL is unset or the gateway is unreachable.
set -u
cd "$(dirname "$0")"
here=$(pwd)
tmp=$(mktemp -d)
mkdir -p "$tmp/out"
echo '{"repo":"acme/site","commit":"a","verdict":"clean","blocking":false,"summary":{},"findings":[]}' > "$tmp/out/summary.json"
sha=$(printf 'a%.0s' {1..40})
common=(REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/heads/main GITEA_URL=https://x AUDIT="$here" PY=python3)

port=$(( 20000 + RANDOM % 20000 ))
python3 -I testdata/notify_server.py "$port" "$tmp/got.json" &
srv=$!
sleep 0.5
if ! ( cd "$tmp" && env "${common[@]}" HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_t0k bash "$here/audit.sh" notify ); then
  echo "notify_test: notify failed"; kill $srv 2>/dev/null; rm -rf "$tmp"; exit 1
fi
wait $srv
if ! grep -q '"auth": *"Bearer hy_t0k"' "$tmp/got.json" || ! grep -q '"repo": *"acme/site"' "$tmp/got.json" || ! grep -q '"path": *"/api/scans"' "$tmp/got.json" || ! grep -q '"content_type": *"application/json"' "$tmp/got.json"; then
  echo "notify_test: wrong request"; cat "$tmp/got.json"; rm -rf "$tmp"; exit 1
fi

# URL unset: one line, exit 0.
if ! ( cd "$tmp" && env "${common[@]}" HATCHYARD_SCANS_URL= bash "$here/audit.sh" notify | grep -q "not set" ); then
  echo "notify_test: an unset URL should be a no-op line"; rm -rf "$tmp"; exit 1
fi
# Gateway down: one line, exit 0.
if ! ( cd "$tmp" && env "${common[@]}" HATCHYARD_SCANS_URL="http://127.0.0.1:1/x" HATCHYARD_SCANS_KEY=t bash "$here/audit.sh" notify | grep -q "could not reach" ); then
  echo "notify_test: an unreachable gateway must not fail the step"; rm -rf "$tmp"; exit 1
fi
# The key never appears in the output.
if ( cd "$tmp" && env "${common[@]}" HATCHYARD_SCANS_URL="http://127.0.0.1:1/x" HATCHYARD_SCANS_KEY=hy_leakcheck bash "$here/audit.sh" notify 2>&1 | grep -q leakcheck ); then
  echo "notify_test: the key leaked into the output"; rm -rf "$tmp"; exit 1
fi
rm -rf "$tmp"
echo "notify_test: ok"
