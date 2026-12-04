#!/bin/bash
# Hatchyard audit of one commit, one step per argument:
#
#   validate   the webhook's three values look like a repo, a branch and a commit
#   pending    tell Gitea the check is running
#   fetch      a fresh, shallow checkout of that commit; the repo's own scanner
#              settings are removed so a repo can't tell the scanners to look away
#   secrets    gitleaks over the files
#   deps       trivy: known vulnerabilities in lockfiles, Dockerfile checks
#   code       semgrep with the vendored community rules (report only)
#   report     summarize under the install's policy, post the hatchyard/audit
#              commit status, fail the step when the policy blocks
#   notify     send out/summary.json to the gateway (HATCHYARD_SCANS_URL); best effort
#
# Static only: nothing from the checkout is executed, imported, built or
# installed. The scanners read files. GITEA_TOKEN is only set for the steps
# that talk to Gitea (pending, report, unposted-error) and fetch.
set -euo pipefail

: "${GITEA_URL:?}"
AUDIT=${AUDIT:-/opt/hatchyard-audit}
PY=${PY:-/opt/semgrep/bin/python}
RULES=/opt/semgrep-rules
SRC=src
OUT=out
mkdir -p "$OUT"

die() { echo "audit: $*" >&2; exit 2; }

validate() {
  : "${REPO_FULL_NAME:?}" "${SHA:?}" "${REF:?}"
  local name='[A-Za-z0-9][A-Za-z0-9_.-]*' org skip
  [[ $REPO_FULL_NAME =~ ^$name/$name$ ]] || die "not a repository name: $REPO_FULL_NAME"
  org=${REPO_FULL_NAME%%/*}
  # AUDIT_SKIP_ORGS: comma-separated organisations this install does not audit
  # (its own infrastructure repositories, for example).
  IFS=, read -ra skip <<< "${AUDIT_SKIP_ORGS:-}"
  for s in "${skip[@]}"; do
    [[ -n $s && $org == "$s" ]] && die "repositories of $org are not audited on this install"
  done
  [[ $SHA =~ ^[0-9a-f]{40}$ && $SHA != 0000000000000000000000000000000000000000 ]] || die "not a commit: $SHA"
  [[ $REF =~ ^refs/heads/[^[:space:]]+$ ]] || die "not a branch: $REF"
  echo "audit: $REPO_FULL_NAME $REF $SHA"
}

# status <state> <description>: the hatchyard/audit commit status on Gitea.
status() {
  : "${GITEA_TOKEN:?}"
  "$PY" -c 'import json,sys; print(json.dumps({"state": sys.argv[1], "context": "hatchyard/audit", "description": sys.argv[2][:250], "target_url": sys.argv[3]}))' \
    "$1" "$2" "${BUILD_URL:-}" > "$OUT/status.json"
  curl -fsS -o /dev/null -X POST -H "Authorization: token $GITEA_TOKEN" -H 'Content-Type: application/json' \
    --data-binary @"$OUT/status.json" "$GITEA_URL/api/v1/repos/$REPO_FULL_NAME/statuses/$SHA"
  echo "$1" > "$OUT/status-posted"
  echo "audit: status $1: $2"
}

pending() { status pending "Hatchyard is checking this version"; }

fetch() {
  : "${GITEA_USER:?}" "${GITEA_TOKEN:?}"
  rm -rf "$SRC"
  git init -q "$SRC"
  # The token goes through a credential helper, never the URL or the process
  # list. No hooks, no symlinks, no submodules, https only.
  local helper='!f() { printf "username=%s\npassword=%s\n" "$GITEA_USER" "$GITEA_TOKEN"; }; f'
  g() {
    git -C "$SRC" -c core.hooksPath=/nonexistent -c core.symlinks=false -c core.fsmonitor=false \
      -c protocol.allow=never -c protocol.https.allow=always -c credential.helper="$helper" "$@"
  }
  g remote add origin "$GITEA_URL/$REPO_FULL_NAME.git"
  g fetch -q --no-tags --no-recurse-submodules --depth 50 origin "$REF" || true
  if ! g cat-file -e "$SHA^{commit}" 2>/dev/null; then
    g fetch -q --no-tags --no-recurse-submodules origin "$REF" || true
  fi
  g cat-file -e "$SHA^{commit}" 2>/dev/null || die "commit $SHA is no longer on $REF"
  g checkout -q --no-recurse-submodules "$SHA"
  rm -rf "$SRC/.git"
  # A repo's own scanner settings are not honoured.
  find "$SRC" \( -name .gitleaks.toml -o -name .gitleaksignore -o -name .semgrepignore \
    -o -name .trivyignore -o -name .trivyignore.yaml \) -type f -print -delete
  echo "audit: $(find "$SRC" -type f | wc -l) files, $(du -sh "$SRC" | cut -f1)"
}

secrets() {
  gitleaks dir "$SRC" --no-banner --redact --exit-code 0 --max-target-megabytes 20 \
    --config "$AUDIT/gitleaks.toml" --report-format json --report-path "$OUT/gitleaks.json"
}

deps() {
  export TRIVY_CACHE_DIR=/var/jenkins_home/trivy-cache
  trivy fs --scanners vuln,misconfig --severity HIGH,CRITICAL --ignorefile "$AUDIT/empty.trivyignore" \
    --skip-dirs node_modules --timeout 10m --exit-code 0 --quiet \
    --format json --output "$OUT/trivy.json" "$SRC"
  trivy convert --quiet --format table --output "$OUT/trivy.txt" "$OUT/trivy.json"
  cat "$OUT/trivy.txt"
}

code() {
  # Report only: the findings go in the report, not the gate.
  semgrep scan --metrics=off --disable-version-check --quiet --json --output "$OUT/semgrep.json" \
    --config "$RULES/go" --config "$RULES/javascript" --config "$RULES/typescript" \
    --config "$RULES/html" --config "$RULES/dockerfile" --config "$RULES/generic" \
    --severity ERROR --severity WARNING --timeout 30 --timeout-threshold 3 --max-memory 1500 \
    --max-target-bytes 1000000 --exclude node_modules --exclude '*.min.js' --exclude '*.min.css' \
    "$SRC" || echo "audit: semgrep exited $? (findings or an error; see out/semgrep.json)"
}

# report: the verdict under POLICY_BLOCK_ON (critical | high | none). The step
# fails only when the policy blocks, which stops the pipeline before any
# deploy; the findings are posted to Gitea and the gateway either way.
report() {
  local state desc
  "$PY" "$AUDIT/summarize.py" "$OUT" > "$OUT/status.txt"
  cat "$OUT/report.md"
  state=$(cut -f1 "$OUT/status.txt")
  desc=$(cut -f2- "$OUT/status.txt")
  status "$state" "$desc"
  [ "$state" = success ] || [ "$state" = warning ]
}

# plan: which builds follow this audit, one tab-separated line each in
# out/plan.tsv (component, dockerfile, context, app). Empty unless the branch is
# a default branch (AUTO_BUILD_BRANCHES, default main,master) and the repository
# has not opted out with on_push: audit-only in .hatchyard/pipeline.yaml. A
# pipeline.yaml that cannot be read is an error, so a typo is not silently ignored.
plan() {
  local branch=${REF#refs/heads/} b list found=no
  : > "$OUT/plan.tsv"
  IFS=, read -ra list <<< "${AUTO_BUILD_BRANCHES:-main,master}"
  for b in "${list[@]}"; do [[ -n $b && $b == "$branch" ]] && found=yes; done
  if [ "$found" = no ]; then echo "audit: $branch is not a default branch; no build follows"; return 0; fi
  "$PY" "${BUILD:-/opt/hatchyard-build}/pipeline.py" plan "$SRC" "$REPO_FULL_NAME" > "$OUT/plan.tsv" || die "the repository's .hatchyard/pipeline.yaml is not usable; fix it and push again"
  if [ -s "$OUT/plan.tsv" ]; then echo "audit: $(wc -l < "$OUT/plan.tsv") build(s) follow"; else echo "audit: on_push is audit-only; no build follows"; fi
}

# notify: the scan result goes to the gateway, which keeps it for the AI
# (scans.latest). Best effort: the Gitea status is the fallback record, so
# nothing here fails the build, and the key never reaches the output.
notify() {
  if [ -z "${HATCHYARD_SCANS_URL:-}" ]; then echo "audit: HATCHYARD_SCANS_URL not set; findings stay in Gitea only"; return 0; fi
  [ -f "$OUT/summary.json" ] || { echo "audit: no summary.json to send"; return 0; }
  if curl -fsS -o /dev/null --max-time 20 -X POST -H "Authorization: Bearer ${HATCHYARD_SCANS_KEY:-}" -H 'Content-Type: application/json' \
       --data-binary @"$OUT/summary.json" "$HATCHYARD_SCANS_URL" 2>/dev/null; then
    echo "audit: findings sent to the gateway"
  else
    echo "audit: could not reach the gateway to send the findings; the Gitea status stands"
  fi
}

# unposted-error: a build that broke before report; Gitea must not keep
# the commit pending forever.
unposted_error() {
  if [ ! -f "$OUT/status-posted" ] || [ "$(cat "$OUT/status-posted")" = pending ]; then
    status error "Hatchyard could not finish checking this version; the check will be looked at"
  fi
}

for step in "$@"; do
  echo "### $step"
  case "$step" in
    validate) validate ;;
    pending) pending ;;
    fetch) fetch ;;
    secrets) secrets ;;
    deps) deps ;;
    code) code ;;
    report) report ;;
    plan) plan ;;
    notify) notify ;;
    unposted-error) unposted_error ;;
    *) die "unknown step: $step" ;;
  esac
done
