#!/usr/bin/env bash
# Self-test of build.sh against fakes: a python server stands in for Gitea
# (commit statuses), ArgoCD (patch and sync) and the gateway (scan results).
# Covers: the image reference; a clean image is handed to ArgoCD; a blocked
# image is not, and the status says so; a missing scan is an error; the
# scan result carries the vulnerability list ([] when clean).
set -u
cd "$(dirname "$0")"
here=$(pwd)
audit="$here/../audit"
sha=$(printf 'a%.0s' {1..40})
tmp=$(mktemp -d)
mkdir -p "$tmp/out"
base=(REPO_FULL_NAME=Acme/Site SHA="$sha" REF=refs/heads/main REGISTRY=gitea.example AUDIT="$audit" BUILD="$here" PY=python3 BUILD_URL=https://ci/job/build/3/)

# image-ref: lower-case repository, tag is the commit.
ref=$(cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example bash "$here/build.sh" image-ref | tail -1)
[ "$ref" = "gitea.example/acme/site:$sha" ] || { echo "build_test: image-ref = $ref"; exit 1; }

start_fake() { # records every request into $1 as JSON lines
  port=$(( 20000 + RANDOM % 20000 ))
  python3 -I "$here/testdata/fake_server.py" "$port" "$1" &
  fake=$!
  sleep 0.5
}
stop_fake() { curl -fsS -o /dev/null -X POST "http://127.0.0.1:$port/__stop" 2>/dev/null || true; wait $fake 2>/dev/null; }

# A clean image: report says success, deploy patches and syncs the app, notify posts.
cp testdata/trivy-image-clean.json "$tmp/out/trivy-image.json"
echo "gitea.example/acme/site@sha256:$(printf '0%.0s' {1..64})" > "$tmp/out/image-ref.txt"
start_fake "$tmp/clean.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-2 \
    HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_k-secret-3 POLICY_BLOCK_ON=critical \
    bash "$here/build.sh" report deploy notify > "$tmp/clean.log" 2>&1 ) || { echo "build_test: clean run failed"; cat "$tmp/clean.log"; stop_fake; exit 1; }
stop_fake
grep -q '"path": "/api/v1/repos/Acme/Site/statuses/' "$tmp/clean.jsonl" || { echo "build_test: no commit status"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"context": "hatchyard/build"' "$tmp/clean.jsonl" || { echo "build_test: status context"; exit 1; }
grep -q '"state": "success"' "$tmp/clean.jsonl" || { echo "build_test: state"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"path": "/api/v1/applications/acme-site"' "$tmp/clean.jsonl" || { echo "build_test: no argocd patch"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"path": "/api/v1/applications/acme-site/sync"' "$tmp/clean.jsonl" || { echo "build_test: no argocd sync"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"auth": "Bearer at-secret-2"' "$tmp/clean.jsonl" || { echo "build_test: argocd token not sent"; exit 1; }
grep -q 'sha256:000' "$tmp/clean.jsonl" || { echo "build_test: image digest not in the patch"; exit 1; }
grep -q '"path": "/api/scans"' "$tmp/clean.jsonl" || { echo "build_test: no scan posted"; exit 1; }
grep -q '"verdict": "clean"' "$tmp/clean.jsonl" || { echo "build_test: verdict"; exit 1; }
grep -q '"vulnerabilities": \[\], "vulnerabilities_truncated": false' "$tmp/clean.jsonl" || { echo "build_test: a clean scan must post an empty vulnerability list"; cat "$tmp/clean.jsonl"; exit 1; }
grep -qE 'gt-secret-1|at-secret-2|hy_k-secret-3' "$tmp/clean.log" && { echo "build_test: a token leaked into the log"; cat "$tmp/clean.log"; exit 1; }

# A blocked image: report fails the step, deploy refuses to run, status says not deployed.
cp testdata/trivy-image-critical.json "$tmp/out/trivy-image.json"
rm -f "$tmp/out/status-posted"
start_fake "$tmp/blocked.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-2 POLICY_BLOCK_ON=critical \
    bash "$here/build.sh" report > "$tmp/blocked.log" 2>&1 ) && { echo "build_test: a blocked report must fail the step"; stop_fake; exit 1; }
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-2 bash "$here/build.sh" deploy >> "$tmp/blocked.log" 2>&1 ) && { echo "build_test: deploy must refuse a blocked image"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "failure"' "$tmp/blocked.jsonl" || { echo "build_test: blocked state"; cat "$tmp/blocked.jsonl"; exit 1; }
grep -q 'Not deployed' "$tmp/blocked.jsonl" || { echo "build_test: blocked words"; cat "$tmp/blocked.jsonl"; exit 1; }
grep -q '/applications/' "$tmp/blocked.jsonl" && { echo "build_test: argocd was called for a blocked image"; exit 1; }

# Policy none with the same image: deploys, state warning, and the scan
# result carries the vulnerability list, most severe first.
start_fake "$tmp/none.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-2 POLICY_BLOCK_ON=none \
    HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_k-secret-3 \
    bash "$here/build.sh" report deploy notify > "$tmp/none.log" 2>&1 ) || { echo "build_test: policy none must deploy"; cat "$tmp/none.log"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "warning"' "$tmp/none.jsonl" || { echo "build_test: policy none state"; exit 1; }
grep -q '/applications/acme-site/sync' "$tmp/none.jsonl" || { echo "build_test: policy none sync"; exit 1; }
grep -q '"vulnerabilities": \[{"id": "CVE-2026-00001", "package": "openssl", "installed": "3.3.0-r0", "fixed": "3.3.1-r0", "severity": "critical", "url": "", "target": "gitea.example/acme/site (alpine 3.20)"}, {"id": "CVE-2026-00002"' "$tmp/none.jsonl" \
  || { echo "build_test: the scan result lacks the vulnerability list"; cat "$tmp/none.jsonl"; exit 1; }

# No scan output: error, no deploy.
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted"
start_fake "$tmp/err.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 POLICY_BLOCK_ON=critical bash "$here/build.sh" report > /dev/null 2>&1 ) && { echo "build_test: a missing scan must fail"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "error"' "$tmp/err.jsonl" || { echo "build_test: missing scan state"; cat "$tmp/err.jsonl"; exit 1; }

# A scanner that cannot run. Under none nothing blocks: the scan step goes
# on, report records verdict error with a warning, and the image deploys.
# Under critical the scan step stops the build.
mkdir -p "$tmp/fakebin"
printf '#!/bin/sh\necho "trivy: cannot reach the registry" >&2\nexit 1\n' > "$tmp/fakebin/trivy"
chmod +x "$tmp/fakebin/trivy"
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted" "$tmp/out/summary.json"
start_fake "$tmp/scanfail.jsonl"
( cd "$tmp" && env "${base[@]}" PATH="$tmp/fakebin:$PATH" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-2 POLICY_BLOCK_ON=none \
    HATCHYARD_REGISTRY_TOKEN_URL="http://127.0.0.1:$port/api/registry/build-tokens" HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_k-secret-3 \
    bash "$here/build.sh" scan report deploy notify > "$tmp/scanfail.log" 2>&1 ) || { echo "build_test: under none a failed scan must not stop the deploy"; cat "$tmp/scanfail.log"; stop_fake; exit 1; }
stop_fake
grep -q 'deploys anyway' "$tmp/scanfail.log" || { echo "build_test: the failed scan is not said"; cat "$tmp/scanfail.log"; exit 1; }
grep -q '"state": "warning"' "$tmp/scanfail.jsonl" || { echo "build_test: failed scan under none state"; cat "$tmp/scanfail.jsonl"; exit 1; }
grep -q '/applications/acme-site/sync' "$tmp/scanfail.jsonl" || { echo "build_test: failed scan under none must deploy"; exit 1; }
grep -q '"verdict": "error"' "$tmp/scanfail.jsonl" || { echo "build_test: failed scan under none must post verdict error"; exit 1; }
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted" "$tmp/out/summary.json"
start_fake "$tmp/scanfail2.jsonl"
( cd "$tmp" && env "${base[@]}" PATH="$tmp/fakebin:$PATH" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 POLICY_BLOCK_ON=critical \
    HATCHYARD_REGISTRY_TOKEN_URL="http://127.0.0.1:$port/api/registry/build-tokens" HATCHYARD_SCANS_KEY=hy_k-secret-3 \
    bash "$here/build.sh" scan > "$tmp/scanfail2.log" 2>&1 ) && { echo "build_test: under critical a failed scan must stop the build"; stop_fake; exit 1; }
stop_fake
# A report whose scan could not run refuses to deploy under critical.
echo '{"verdict": "error", "blocking": false}' > "$tmp/out/summary.json"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:1" ARGOCD_URL="http://127.0.0.1:1" ARGOCD_TOKEN=at POLICY_BLOCK_ON=critical bash "$here/build.sh" deploy > /dev/null 2>&1 ) \
  && { echo "build_test: deploy must refuse verdict error under critical"; exit 1; }

# Automated sync already running: ArgoCD answers the explicit sync with 400
# "another operation is already in progress"; that is success, not failure.
cp testdata/trivy-image-clean.json "$tmp/out/trivy-image.json"
export FAKE_SYNC_BUSY=1
start_fake "$tmp/busy.jsonl"
unset FAKE_SYNC_BUSY
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-4 POLICY_BLOCK_ON=critical     bash "$here/build.sh" report deploy > "$tmp/busy.log" 2>&1 ) || { echo "build_test: a sync already in progress must not fail the deploy"; cat "$tmp/busy.log"; stop_fake; exit 1; }
stop_fake
grep -q "already" "$tmp/busy.log" || { echo "build_test: the busy sync was not explained"; cat "$tmp/busy.log"; exit 1; }

# pull-secret: the app's namespace (from the ArgoCD application) gets the
# registry credential as hatchyard-registry and its default service account uses
# it. The Kubernetes API is the fake too; the token never reaches the output.
mkdir -p "$tmp/sa" && printf 'k8s-sa-token' > "$tmp/sa/token" && printf 'jenkins' > "$tmp/sa/namespace"
start_fake "$tmp/pull.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-3     K8S_API="http://127.0.0.1:$port" K8S_SA_DIR="$tmp/sa" REGISTRY_PULL_USER=pull REGISTRY_PULL_TOKEN=pull-secret-9     bash "$here/build.sh" pull-secret > "$tmp/pull.log" 2>&1 ) || { echo "build_test: pull-secret failed"; cat "$tmp/pull.log"; stop_fake; exit 1; }
stop_fake
grep -q 'pull-secret-9' "$tmp/pull.log" && { echo "build_test: the pull token leaked into the output"; exit 1; }
python3 - "$tmp/pull.jsonl" <<'PYEOF' || exit 1
import base64, json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
def body(r):
    return json.loads(r["body"]) if isinstance(r["body"], str) else r["body"]
k8s = [r for r in reqs if r["auth"] == "Bearer k8s-sa-token"]
paths = [(r["method"], r["path"].split("?")[0]) for r in k8s]
assert ("POST", "/api/v1/namespaces") in paths, paths
ns = next(r for r in k8s if r["path"].split("?")[0] == "/api/v1/namespaces")
assert body(ns)["metadata"]["name"] == "site", ns["body"]
sec = next(r for r in k8s if r["path"].split("?")[0] == "/api/v1/namespaces/site/secrets/hatchyard-registry")
assert sec["method"] == "PATCH", sec
sb = body(sec)
assert sb["type"] == "kubernetes.io/dockerconfigjson", sb
cfg = json.loads(base64.b64decode(sb["data"][".dockerconfigjson"]))
assert base64.b64decode(cfg["auths"]["gitea.example"]["auth"]) == b"pull:pull-secret-9", cfg
sa = next(r for r in k8s if r["path"].split("?")[0] == "/api/v1/namespaces/site/serviceaccounts/default")
assert sa["method"] == "PATCH" and {"name": "hatchyard-registry"} in body(sa)["imagePullSecrets"], sa
print("build_test: pull-secret requests ok")
PYEOF

# resolve: DOCKERFILE and CONTEXT are relative, without .., and exist in the checkout.
chk="$tmp/chk"
mkdir -p "$chk/src/web" "$chk/src/.hatchyard" "$chk/src/api"
: > "$chk/src/Dockerfile"; : > "$chk/src/web/Dockerfile.prod"; : > "$chk/src/api/Dockerfile"
resolve() { # <dockerfile> <context> -> stdout; status of build.sh
  ( cd "$chk" && rm -rf out && env "${base[@]}" GITEA_URL=https://gitea.example DOCKERFILE="$1" CONTEXT="$2" bash "$here/build.sh" resolve >/dev/null 2>"$chk/err.txt" && cat out/dockerfile.txt && printf '|' && cat out/context.txt )
}
rm -f "$chk/src/.hatchyard/pipeline.yaml"
[ "$(resolve "" "")" = "Dockerfile|." ] || { echo "build_test: resolve defaults"; exit 1; }
[ "$(resolve web/Dockerfile.prod web)" = "web/Dockerfile.prod|web" ] || { echo "build_test: resolve explicit"; exit 1; }
for bad in "/etc/passwd ." "../Dockerfile ." "Dockerfile .." "web/../Dockerfile ." "Dockerfile /" "nope/Dockerfile ." "Dockerfile nodir" "Dockerfile web/Dockerfile.prod" "web ." 'a;b .'; do
  set -- $bad
  resolve "$1" "$2" >/dev/null && { echo "build_test: resolve accepted '$bad'"; exit 1; }
done
# Not passed: pipeline.yaml fills in; passed wins.
printf 'dockerfile: web/Dockerfile.prod\ncontext: web  # the web part\n' > "$chk/src/.hatchyard/pipeline.yaml"
[ "$(resolve "" "")" = "web/Dockerfile.prod|web" ] || { echo "build_test: resolve from pipeline.yaml"; exit 1; }
[ "$(resolve api/Dockerfile api)" = "api/Dockerfile|api" ] || { echo "build_test: passed values must win"; exit 1; }
[ "$(resolve Dockerfile .)" = "Dockerfile|." ] || { echo "build_test: an explicit default spelling must win over the file"; exit 1; }
printf 'dockerfile: web/Dockerfile.prod\nbogus: 1\n' > "$chk/src/.hatchyard/pipeline.yaml"
resolve "" "" >/dev/null && { echo "build_test: unknown key accepted by resolve"; exit 1; }
grep -q "unknown key 'bogus'" "$chk/err.txt" || { echo "build_test: unknown key not named"; cat "$chk/err.txt"; exit 1; }

# image-ref per component, and the component's own commit status context.
ref=$(cd "$tmp" && env "${base[@]}" COMPONENT=web GITEA_URL=https://gitea.example bash "$here/build.sh" image-ref | tail -1)
[ "$ref" = "gitea.example/acme/site--c-web:$sha" ] || { echo "build_test: component image-ref = $ref"; exit 1; }
( cd "$tmp" && env "${base[@]}" COMPONENT='Bad;x' GITEA_URL=https://gitea.example bash "$here/build.sh" image-ref >/dev/null 2>&1 ) && { echo "build_test: bad COMPONENT accepted"; exit 1; }
( cd "$tmp" && env "${base[@]}" APP='other-app' GITEA_URL=https://gitea.example bash "$here/build.sh" image-ref >/dev/null 2>&1 ) && { echo "build_test: an APP that is not the repository's was accepted"; exit 1; }
( cd "$tmp" && env "${base[@]}" APP='acme-site' GITEA_URL=https://gitea.example bash "$here/build.sh" image-ref >/dev/null 2>&1 ) || { echo "build_test: the repository's own APP name was refused"; exit 1; }
start_fake "$tmp/comp.jsonl"
( cd "$tmp" && env "${base[@]}" COMPONENT=web GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt bash "$here/build.sh" pending >/dev/null 2>&1 ) || { echo "build_test: component pending failed"; stop_fake; exit 1; }
stop_fake
grep -q '"context": "hatchyard/build-web"' "$tmp/comp.jsonl" || { echo "build_test: component status context"; cat "$tmp/comp.jsonl"; exit 1; }

# pipeline.yaml for the audit's plan: which builds follow, strict parsing.
plan() { # <yaml text or ->; prints plan lines, status = pipeline.py's
  if [ "$1" = - ]; then rm -f "$chk/src/.hatchyard/pipeline.yaml"; else printf '%s\n' "$1" > "$chk/src/.hatchyard/pipeline.yaml"; fi
  python3 "$here/pipeline.py" plan "$chk/src" acme/Site >"$chk/plan.txt" 2>"$chk/err.txt" || return 1; sed 's/'$'\r'$'$//' "$chk/plan.txt" #""
}
tab=$(printf '\t')
[ "$(plan -)" = "${tab}Dockerfile${tab}." ] || { echo "build_test: plan without a file"; exit 1; }
[ -z "$(plan 'on_push: audit-only')" ] || { echo "build_test: audit-only must plan nothing"; exit 1; }
plan 'on_push: sometimes' >/dev/null && { echo "build_test: bad on_push accepted"; exit 1; }
[ "$(plan $'dockerfile: web/Dockerfile.prod\ncontext: web')" = "${tab}web/Dockerfile.prod${tab}web" ] || { echo "build_test: plan single"; exit 1; }
multi=$'components:\n  - name: web\n    dockerfile: web/Dockerfile.prod\n    context: web\n  - name: api\n    dockerfile: api/Dockerfile\n    context: api'
want=$(printf 'web	web/Dockerfile.prod	web
api	api/Dockerfile	api')
[ "$(plan "$multi")" = "$want" ] || { echo "build_test: plan components"; plan "$multi"; exit 1; }
[ "$(plan $'components:\n  - name: web\n    context: web\n    dockerfile: web/Dockerfile.prod')" = "${tab}web/Dockerfile.prod${tab}web" ] || { echo "build_test: single component"; exit 1; }
for bad in \
  $'components:\n  - name: web\n    colour: red' \
  $'components:\n  - name: web\n    app: gitea' \
  $'components:\n  - name: web\n  - name: web' \
  $'components:\n  - name: Web!' \
  $'components:\n  - name: web\n    dockerfile: ../x' \
  $'components:\n  - name: web\n    dockerfile: nope/Dockerfile' \
  $'dockerfile: Dockerfile\ncomponents:\n  - name: web' \
  $'components: [a, b]' \
  $'context: &anchor web' \
  $'dockerfile: Dockerfile\ndockerfile: x' \
  $'\tdockerfile: Dockerfile' ; do
  plan "$bad" >/dev/null && { echo "build_test: pipeline.yaml accepted: $bad"; exit 1; }
done
printf 'components:\n  - name: web\n  - name: api\n' > "$chk/src/.hatchyard/pipeline.yaml"
python3 "$here/pipeline.py" plan "$chk/src" yard/site >/dev/null 2>&1 || { echo "build_test: a normal repository's components were refused"; exit 1; }
python3 "$here/pipeline.py" plan "$chk/src" argocd/x >/dev/null 2>"$chk/err.txt" && { echo "build_test: components of a repository that maps onto a platform name were accepted"; exit 1; }
grep -q "stack keeps for itself" "$chk/err.txt" || { echo "build_test: platform refusal not explained"; cat "$chk/err.txt"; exit 1; }
six='components:'; for n in a b c d e f; do six="$six"$'\n'"  - name: $n"; done
plan "$six" >/dev/null && { echo "build_test: six components accepted"; exit 1; }
grep -q "at most 5" "$chk/err.txt" || { echo "build_test: component limit not explained"; cat "$chk/err.txt"; exit 1; }

# audit.sh plan: default branches only, honouring the opt-out.
planstep() { # <ref> <yaml or -> -> plan.tsv line count, status of audit.sh
  if [ "$2" = - ]; then rm -f "$chk/src/.hatchyard/pipeline.yaml"; else printf '%s\n' "$2" > "$chk/src/.hatchyard/pipeline.yaml"; fi
  ( cd "$chk" && rm -rf out && env "${base[@]}" REF="$1" GITEA_URL=https://gitea.example SRC=src bash "$audit/audit.sh" plan >/dev/null 2>&1 ) && wc -l < "$chk/out/plan.tsv" | tr -d ' '
}
[ "$(planstep refs/heads/main -)" = 1 ] || { echo "build_test: main must build"; exit 1; }
[ "$(planstep refs/heads/master -)" = 1 ] || { echo "build_test: master must build"; exit 1; }
[ "$(planstep refs/heads/feature/x -)" = 0 ] || { echo "build_test: a feature branch must not build"; exit 1; }
[ "$(planstep refs/heads/main 'on_push: audit-only')" = 0 ] || { echo "build_test: opt-out must not build"; exit 1; }
[ "$(planstep refs/heads/main "$multi")" = 2 ] || { echo "build_test: two components, two builds"; exit 1; }
planstep refs/heads/main 'oops: 1' >/dev/null && { echo "build_test: a bad pipeline.yaml must fail the plan"; exit 1; }
rm -f "$chk/src/.hatchyard/pipeline.yaml"
( cd "$chk" && rm -rf out && env "${base[@]}" REF=refs/heads/trunk AUTO_BUILD_BRANCHES=trunk GITEA_URL=https://gitea.example SRC=src bash "$audit/audit.sh" plan >/dev/null 2>&1 ) && [ "$(wc -l < "$chk/out/plan.tsv" | tr -d ' ')" = 1 ] || { echo "build_test: AUTO_BUILD_BRANCHES not honoured"; exit 1; }

# registry-token: the gateway's token for this build's own image goes into a
# docker config at the given path; the key and the token are never printed.
start_fake "$tmp/regtok.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example HATCHYARD_REGISTRY_TOKEN_URL="http://127.0.0.1:$port/api/registry/build-tokens" HATCHYARD_SCANS_KEY=hy_k-secret-7 \
    COMPONENT=web bash "$here/build.sh" registry-token push,pull "$tmp/.reg/config.json" > "$tmp/regtok.log" 2>&1 ) || { echo "build_test: registry-token failed"; cat "$tmp/regtok.log"; stop_fake; exit 1; }
stop_fake
python3 - "$tmp/regtok.jsonl" "$tmp/.reg/config.json" <<'PYEOF' || exit 1
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
r = next(r for r in reqs if r["path"] == "/api/registry/build-tokens")
assert r["auth"] == "Bearer hy_k-secret-7", r
b = r["body"] if isinstance(r["body"], dict) else json.loads(r["body"])
assert b["repository"] == "acme/site--c-web" and b["actions"] == ["push", "pull"] and b["ttl_seconds"] <= 3600, b
cfg = json.load(open(sys.argv[2]))
assert cfg == {"auths": {"gitea.example": {"registrytoken": "reg-tok-1"}}}, cfg
print("build_test: registry-token request and config ok")
PYEOF
grep -qE 'hy_k-secret-7|reg-tok-1' "$tmp/regtok.log" && { echo "build_test: a token leaked into the log"; exit 1; }
( cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example HATCHYARD_REGISTRY_TOKEN_URL=http://127.0.0.1:1/x HATCHYARD_SCANS_KEY=k bash "$here/build.sh" registry-token push,pull "$tmp/.reg2/config.json" >/dev/null 2>&1 ) && { echo "build_test: registry-token must fail when the gateway is unreachable"; exit 1; }
[ ! -e "$tmp/.reg2/config.json" ] || { echo "build_test: a config was left behind"; exit 1; }

# The deploy target is not the repository's choice: the application is named
# <org>-<repo>[-<component>], and must be marked with exactly this org/repo.
deploy_with() { # <env...> -> status of deploy; log in $tmp/dep.log, requests in $tmp/dep.jsonl
  cp testdata/trivy-image-clean.json "$tmp/out/trivy-image.json"
  echo "${deploy_ref:-gitea.example/acme/site@sha256:$(printf '0%.0s' {1..64})}" > "$tmp/out/image-ref.txt"
  rm -f "$tmp/dep.jsonl" "$tmp/out/status-posted"
  local a
  for a in "$@"; do case $a in FAKE_*) export "$a" ;; esac; done
  start_fake "$tmp/dep.jsonl"
  for a in "$@"; do case $a in FAKE_*) unset "${a%%=*}" ;; esac; done
  ( cd "$tmp" && env "${base[@]}" "$@" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at POLICY_BLOCK_ON=critical \
      bash "$here/build.sh" report deploy > "$tmp/dep.log" 2>&1 )
  local rc=$?
  stop_fake
  return $rc
}
deploy_with FAKE_NONE=1 || { echo "build_test: the repository's own application must deploy"; cat "$tmp/dep.log"; exit 1; }
python3 - "$tmp/dep.jsonl" <<'PYEOF' || exit 1
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
p = next(r for r in reqs if r["method"] == "PATCH" and r["path"] == "/api/v1/applications/acme-site")
body = p["body"] if isinstance(p["body"], dict) else json.loads(p["body"])
patch = json.loads(body["patch"])
imgs = patch["spec"]["source"]["kustomize"]["images"]
assert "old=gitea.example/acme/site:old" in imgs, ("other overrides must stay", imgs)
assert any(i.startswith("gitea.example/acme/site=gitea.example/acme/site@sha256:") for i in imgs), imgs
assert patch["metadata"]["annotations"]["hatchyard.dev/deployed-sha"] == "a" * 40, patch
assert "hatchyard.dev/rolled-back-from" in patch["metadata"]["annotations"] and patch["metadata"]["annotations"]["hatchyard.dev/rolled-back-from"] is None, patch
print("build_test: deploy patch keeps other overrides and records the commit")
PYEOF
# A platform application, an unmarked one, another repository's: all refused, nothing patched.
for bad in "FAKE_ANNOTATION=Other/Repo" "FAKE_ANNOTATION=" "FAKE_NS=kube-system" "FAKE_NS=argocd" "APP=gitea"; do
  deploy_with "$bad" && { echo "build_test: deploy accepted $bad"; cat "$tmp/dep.log"; exit 1; }
  grep -q '"method": "PATCH"' "$tmp/dep.jsonl" && { echo "build_test: argocd was patched despite $bad"; exit 1; }
  grep -q '/sync' "$tmp/dep.jsonl" && { echo "build_test: argocd was synced despite $bad"; exit 1; }
done
grep -q 'deploys to application acme-site, not gitea' "$tmp/dep.log" || { echo "build_test: the refusal does not say why"; cat "$tmp/dep.log"; exit 1; }
# A repository called gitea still gets <org>-gitea, never the platform's gitea.
[ "$(python3 "$here/pipeline.py" appname yard/gitea | tr -d '\r')" = "yard-gitea" ] || { echo "build_test: appname"; exit 1; }
[ "$(python3 "$here/pipeline.py" appname Acme/My_Repo.x web | tr -d '\r')" = "acme-my--u-repo--d-x-web" ] || { echo "build_test: appname with _ and ."; exit 1; }
long=$(python3 "$here/pipeline.py" appname Acme/$(printf 'r%.0s' {1..70}) | tr -d '\r')
[ ${#long} -le 63 ] && [ "$long" = "$(python3 "$here/pipeline.py" appname Acme/$(printf 'r%.0s' {1..70}) | tr -d '\r')" ] || { echo "build_test: long appname"; exit 1; }
# pull-secret refuses an application that is not this repository's, before writing anything.
mkdir -p "$tmp/sa"
export FAKE_ANNOTATION=Other/Repo
start_fake "$tmp/pullbad.jsonl"
unset FAKE_ANNOTATION
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at \
    K8S_API="http://127.0.0.1:$port" K8S_SA_DIR="$tmp/sa" REGISTRY_PULL_USER=pull REGISTRY_PULL_TOKEN=p bash "$here/build.sh" pull-secret >/dev/null 2>&1 ) && { echo "build_test: pull-secret wrote for another repository's application"; stop_fake; exit 1; }
stop_fake
grep -q 'k8s-sa-token' "$tmp/pullbad.jsonl" && { echo "build_test: the cluster was written to"; exit 1; }

# A newer build supersedes an older one: a push-started build does not deploy
# over an application already running a descendant commit; a manual one does.
newer=$(printf 'b%.0s' {1..40})
deploy_with FAKE_DEPLOYED_SHA="$newer" FAKE_NEWER=1 AUTO=true || { echo "build_test: the superseded build failed instead of skipping"; cat "$tmp/dep.log"; exit 1; }
grep -q 'newer commit' "$tmp/dep.log" || { echo "build_test: the skip was not explained"; cat "$tmp/dep.log"; exit 1; }
grep -q '"method": "PATCH"' "$tmp/dep.jsonl" && { echo "build_test: a superseded build patched the app"; exit 1; }
deploy_with FAKE_DEPLOYED_SHA="$newer" FAKE_NEWER=1 || { echo "build_test: a manual build must deploy over a newer commit"; exit 1; }
grep -q '"method": "PATCH"' "$tmp/dep.jsonl" || { echo "build_test: the manual build did not patch"; exit 1; }
deploy_with FAKE_DEPLOYED_SHA="$newer" AUTO=true || { echo "build_test: diverged history must deploy"; exit 1; }
grep -q '"method": "PATCH"' "$tmp/dep.jsonl" || { echo "build_test: a diverged commit was skipped"; exit 1; }

# Two pushes build side by side and neither has deployed yet: the older one
# sees its branch has moved on and leaves the deploy to the head's build.
deploy_with FAKE_HEAD="$newer" AUTO=true || { echo "build_test: a build behind its branch failed instead of skipping"; cat "$tmp/dep.log"; exit 1; }
grep -q 'has moved on to bbbbbbbb' "$tmp/dep.log" || { echo "build_test: the branch skip was not explained"; cat "$tmp/dep.log"; exit 1; }
grep -q '"method": "PATCH"' "$tmp/dep.jsonl" && { echo "build_test: a build behind its branch patched the app"; exit 1; }
grep -q '/branches/main' "$tmp/dep.jsonl" || { echo "build_test: the branch head was not read"; exit 1; }
deploy_with FAKE_HEAD="$sha" AUTO=true || { echo "build_test: the head's build must deploy"; exit 1; }
grep -q '"method": "PATCH"' "$tmp/dep.jsonl" || { echo "build_test: the head's build did not patch"; exit 1; }
deploy_with FAKE_HEAD="$newer" || { echo "build_test: a manual build must deploy behind its branch"; exit 1; }
grep -q '"method": "PATCH"' "$tmp/dep.jsonl" || { echo "build_test: the manual build behind its branch did not patch"; exit 1; }

# Components: the summary hatchyard/build follows the component statuses.
start_fake "$tmp/summary.jsonl"
for st in "web pending" "api pending"; do set -- $st
  ( cd "$tmp" && env "${base[@]}" COMPONENT="$1" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt bash "$here/build.sh" pending >/dev/null 2>&1 ) || true; done
stop_fake
python3 - "$tmp/summary.jsonl" <<'PYEOF' || exit 1
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
posts = [r["body"] if isinstance(r["body"], dict) else json.loads(r["body"]) for r in reqs if r["method"] == "POST" and "/statuses/" in r["path"]]
summary = [p for p in posts if p["context"] == "hatchyard/build"]
assert summary and summary[-1]["state"] == "pending", posts
assert {"hatchyard/build-web", "hatchyard/build-api"} <= {p["context"] for p in posts}, posts
print("build_test: component statuses and the summary ok")
PYEOF

# A bad pipeline.yaml is a red hatchyard/build with the reason (audit.sh plan).
printf 'bogus: 1\n' > "$chk/src/.hatchyard/pipeline.yaml"
start_fake "$tmp/badplan.jsonl"
( cd "$chk" && rm -rf out && env "${base[@]}" REF=refs/heads/main GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt SRC=src bash "$audit/audit.sh" plan >/dev/null 2>&1 ) && { echo "build_test: a bad pipeline.yaml must fail the plan"; stop_fake; exit 1; }
stop_fake
grep -q '"context": "hatchyard/build"' "$tmp/badplan.jsonl" && grep -q '"state": "error"' "$tmp/badplan.jsonl" && grep -q "unknown key" "$tmp/badplan.jsonl" || { echo "build_test: no red build status with the reason"; cat "$tmp/badplan.jsonl"; exit 1; }
[ ! -e "$chk/out/status-posted" ] || { echo "build_test: the plan's status touched the audit's bookkeeping"; exit 1; }
# N2: the name mapping is one to one. a_b, a.b and a-b (orgs or repos) stay three
# different images and applications; names holding "--" are refused; a component's
# image can never be another repository's, existing or not.
imgs=""; apps=""
for org in a_b a.b a-b A_B; do
  imgs="$imgs $(python3 "$here/pipeline.py" image "$org/site" | tr -d '\r')"
  apps="$apps $(python3 "$here/pipeline.py" appname "$org/site" | tr -d '\r')"
done
[ "$(echo $imgs | tr ' ' '\n' | sort | uniq | wc -l | tr -d ' ')" = 3 ] || { echo "build_test: image names collide: $imgs"; exit 1; }   # A_B is a_b
[ "$(echo $apps | tr ' ' '\n' | sort | uniq | wc -l | tr -d ' ')" = 3 ] || { echo "build_test: app names collide: $apps"; exit 1; }
[ "$(python3 "$here/pipeline.py" image a_b/x | tr -d '\r')" != "$(python3 "$here/pipeline.py" image a-b/x | tr -d '\r')" ] || { echo "build_test: a_b == a-b"; exit 1; }
for bad in a--u-b/site acme/si--te "-a/site" "a_/site"; do
  python3 "$here/pipeline.py" image "$bad" >/dev/null 2>&1 && { echo "build_test: image name accepted for $bad"; exit 1; }
  python3 "$here/pipeline.py" appname "$bad" >/dev/null 2>&1 && { echo "build_test: app name accepted for $bad"; exit 1; }
done
# repository site + component web, and a repository literally called site-web or site--c-web.
[ "$(python3 "$here/pipeline.py" image acme/site web | tr -d '\r')" = "acme/site--c-web" ] || { echo "build_test: component image"; exit 1; }
[ "$(python3 "$here/pipeline.py" image acme/site-web | tr -d '\r')" = "acme/site-web" ] || { echo "build_test: repo site-web image"; exit 1; }
python3 "$here/pipeline.py" image acme/site--c-web >/dev/null 2>&1 && { echo "build_test: a repository that imitates a component image was accepted"; exit 1; }
# A repository name that cannot be mapped fails the plan visibly.
printf 'on_push: build+scan+deploy\n' > "$chk/src/.hatchyard/pipeline.yaml"
start_fake "$tmp/dashes.jsonl"
( cd "$chk" && rm -rf out && env "${base[@]}" REPO_FULL_NAME=acme/si--te REF=refs/heads/main GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt SRC=src bash "$audit/audit.sh" plan >/dev/null 2>&1 ) && { echo "build_test: a repository holding -- must fail the plan"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "error"' "$tmp/dashes.jsonl" || { echo "build_test: no red status for a name that cannot be mapped"; exit 1; }

# N1: deploy splits name and tag at the last colon after the last slash, never the
# first colon: the registry host may have a :port.
for r in "reg.example:5000/acme/site@sha256:$(printf '0%.0s' {1..64})" "reg.example:5000/acme/site:$sha" "reg.example:5000/acme/site:$sha@sha256:$(printf '1%.0s' {1..64})" "gitea.example/acme/site@sha256:$(printf '2%.0s' {1..64})"; do
  deploy_ref="$r"
  deploy_with FAKE_NONE=1 || { echo "build_test: deploy failed for ref $r"; cat "$tmp/dep.log"; exit 1; }
  python3 - "$tmp/dep.jsonl" "$r" <<'PYEOF' || exit 1
import json, sys
ref = sys.argv[2]
want = ref.split("@")[0]
if want.rsplit("/", 1)[-1].count(":"):
    want = want.rsplit(":", 1)[0]
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
p = next(r for r in reqs if r["method"] == "PATCH" and r["path"] == "/api/v1/applications/acme-site")
body = p["body"] if isinstance(p["body"], dict) else json.loads(p["body"])
imgs = json.loads(body["patch"])["spec"]["source"]["kustomize"]["images"]
assert f"{want}={ref}" in imgs, (want, imgs)
print("build_test: deploy override name ok for", ref[:40])
PYEOF
done
deploy_ref=""
rm -f "$chk/src/.hatchyard/pipeline.yaml"

for f in "$here"/*.sh; do bash -n "$f" || { echo "build_test: $f does not parse"; exit 1; }; done
python3 -c 'import yaml' 2>/dev/null && python3 -c 'import yaml,sys; yaml.safe_load(open(sys.argv[1]))' "$here/kaniko-pod.yaml" || true
rm -rf "$tmp"
echo "build_test: ok"
