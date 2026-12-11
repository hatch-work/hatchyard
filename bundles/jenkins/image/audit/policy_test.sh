#!/usr/bin/env bash
# Self-test of audit.sh's validate and report steps under the install's
# policy: validate refuses bad webhook values and the orgs in AUDIT_SKIP_ORGS;
# report turns the scanners' output into a verdict and a Gitea status without
# the token leaking, and only the policy decides what blocks.
set -u
cd "$(dirname "$0")"
here=$(pwd)
sha=$(printf 'a%.0s' {1..40})

check() { # name, expected-exit, env..., -- args...
  local name=$1 want=$2; shift 2
  local envs=()
  while [ "$1" != "--" ]; do envs+=("$1"); shift; done; shift
  local out code
  out=$(env "${envs[@]}" GITEA_URL=https://gitea.example AUDIT="$here" PY=python3 bash "$here/audit.sh" "$@" 2>&1); code=$?
  if [ "$code" -ne "$want" ]; then echo "policy_test: $name: exit $code, want $want"; echo "$out"; exit 1; fi
  echo "$out"
}

# validate
check "good webhook values" 0 REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/heads/main -- validate >/dev/null
check "bad sha" 2 REPO_FULL_NAME=acme/site SHA=abc REF=refs/heads/main -- validate | grep -q "not a commit" || { echo "policy_test: bad sha message"; exit 1; }
check "deleted branch" 2 REPO_FULL_NAME=acme/site SHA="$(printf '0%.0s' {1..40})" REF=refs/heads/main -- validate >/dev/null
check "skipped org" 2 REPO_FULL_NAME=infra/site SHA="$sha" REF=refs/heads/main AUDIT_SKIP_ORGS="infra,platform" -- validate | grep -q "not audited" || { echo "policy_test: skip-orgs message"; exit 1; }
check "tag ref" 2 REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/tags/v1 -- validate >/dev/null

# report, with a fake Gitea that records the status it is sent
tmp=$(mktemp -d); mkdir -p "$tmp/out"
cp testdata/summary/gitleaks.json testdata/summary/trivy.json "$tmp/out/"
port=$(( 20000 + RANDOM % 20000 ))
python3 -I testdata/notify_server.py "$port" "$tmp/status.json" &
srv=$!
sleep 0.5
set +e
( cd "$tmp" && env REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/heads/main GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=tok-secret AUDIT="$here" PY=python3 POLICY_BLOCK_ON=critical BUILD_URL=https://ci/7/ bash "$here/audit.sh" report > "$tmp/report.log" 2>&1 )
code=$?
set -e
wait $srv
if [ "$code" -eq 0 ]; then echo "policy_test: a blocked report must fail the step"; cat "$tmp/report.log"; exit 1; fi
grep -q '"auth": *"token tok-secret"' "$tmp/status.json" || { echo "policy_test: status not posted with the token"; cat "$tmp/status.json"; exit 1; }
grep -q '"state": *"failure"' "$tmp/status.json" || { echo "policy_test: state should be failure"; cat "$tmp/status.json"; exit 1; }
grep -q '"context": *"hatchyard/audit"' "$tmp/status.json" || { echo "policy_test: context"; cat "$tmp/status.json"; exit 1; }
grep -q 'repos/acme/site/statuses/' "$tmp/status.json" || { echo "policy_test: path"; cat "$tmp/status.json"; exit 1; }
grep -q 'tok-secret' "$tmp/report.log" && { echo "policy_test: the token leaked into the log"; exit 1; }
grep -q '"verdict": *"blocked"' "$tmp/out/summary.json" || { echo "policy_test: summary verdict"; exit 1; }

# Same findings, policy none: the step passes and the state is warning.
rm -f "$tmp/status.json"
python3 -I testdata/notify_server.py "$port" "$tmp/status.json" &
srv=$!
sleep 0.5
( cd "$tmp" && env REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/heads/main GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=tok AUDIT="$here" PY=python3 POLICY_BLOCK_ON=none bash "$here/audit.sh" report >/dev/null 2>&1 ) || { echo "policy_test: policy none must not fail the step"; exit 1; }
wait $srv
grep -q '"state": *"warning"' "$tmp/status.json" || { echo "policy_test: state should be warning under policy none"; cat "$tmp/status.json"; exit 1; }

# plan: a repository with one image posts no per-component status (the plan's
# first field is empty), so nothing waits forever next to hatchyard/build;
# a repository with components posts one pending status per component.
plan_run() { # <pipeline.yaml text or -> <log.jsonl>
  rm -rf "$tmp/plan" && mkdir -p "$tmp/plan/src/.hatchyard" && : > "$tmp/plan/src/Dockerfile"
  mkdir -p "$tmp/plan/src/web" "$tmp/plan/src/api" && : > "$tmp/plan/src/web/Dockerfile" && : > "$tmp/plan/src/api/Dockerfile"
  [ "$1" = - ] || printf '%s\n' "$1" > "$tmp/plan/src/.hatchyard/pipeline.yaml"
  port=$(( 20000 + RANDOM % 20000 ))
  python3 -I "$here/../build/testdata/fake_server.py" "$port" "$2" &
  local fake=$!
  sleep 0.5
  ( cd "$tmp/plan" && env REPO_FULL_NAME=acme/site SHA="$sha" REF=refs/heads/main GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=tok \
      AUDIT="$here" BUILD="$here/../build" PY=python3 bash "$here/audit.sh" plan > "$tmp/plan.log" 2>&1 ) || { echo "policy_test: plan failed"; cat "$tmp/plan.log"; kill $fake; exit 1; }
  curl -fsS -o /dev/null -X POST "http://127.0.0.1:$port/__stop" 2>/dev/null || true
  wait $fake 2>/dev/null
  touch "$2"
}
plan_run - "$tmp/plan-single.jsonl"
grep -q 'hatchyard/build' "$tmp/plan-single.jsonl" && { echo "policy_test: a single-image plan posted a build status"; cat "$tmp/plan-single.jsonl"; exit 1; }
grep -q '1 build(s) follow' "$tmp/plan.log" || { echo "policy_test: single plan"; cat "$tmp/plan.log"; exit 1; }
plan_run $'components:\n  - name: web\n    context: web\n    dockerfile: web/Dockerfile\n  - name: api\n    context: api\n    dockerfile: api/Dockerfile' "$tmp/plan-multi.jsonl"
for ctx in hatchyard/build-web hatchyard/build-api; do
  grep -q "\"context\": \"$ctx\"" "$tmp/plan-multi.jsonl" || { echo "policy_test: no pending $ctx"; cat "$tmp/plan-multi.jsonl"; exit 1; }
done
grep -q 'Building 2 components' "$tmp/plan-multi.jsonl" || { echo "policy_test: no component summary"; cat "$tmp/plan-multi.jsonl"; exit 1; }
grep -q 'build-Dockerfile' "$tmp/plan-multi.jsonl" && { echo "policy_test: a Dockerfile was taken for a component"; exit 1; }

# The scripts parse.
for f in "$here"/*.sh; do bash -n "$f" || { echo "policy_test: $f does not parse"; exit 1; }; done
rm -rf "$tmp"
echo "policy_test: ok"
