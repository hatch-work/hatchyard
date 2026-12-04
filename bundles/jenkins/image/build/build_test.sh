#!/usr/bin/env bash
# Self-test of build.sh against fakes: a python server stands in for Gitea
# (commit statuses), ArgoCD (patch and sync) and the gateway (scan results).
# Covers: the image reference; a clean image is handed to ArgoCD; a blocked
# image is not, and the status says so; a missing scan is an error.
set -u
cd "$(dirname "$0")"
here=$(pwd)
audit="$here/../audit"
sha=$(printf 'a%.0s' {1..40})
tmp=$(mktemp -d)
mkdir -p "$tmp/out"
base=(REPO_FULL_NAME=Acme/Site SHA="$sha" REF=refs/heads/main APP=site REGISTRY=gitea.example AUDIT="$audit" BUILD="$here" PY=python3 BUILD_URL=https://ci/job/build/3/)

# image-ref: lower-case repository, tag is the commit.
ref=$(cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example bash "$here/build.sh" image-ref | tail -1)
[ "$ref" = "gitea.example/acme/site:$sha" ] || { echo "build_test: image-ref = $ref"; exit 1; }

# docker-config: the registry credential, nothing else.
( cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example GITEA_USER=ci GITEA_TOKEN=tok bash "$here/build.sh" docker-config "$tmp/config.json" ) || { echo "build_test: docker-config failed"; exit 1; }
grep -q '"gitea.example"' "$tmp/config.json" || { echo "build_test: registry missing in config"; cat "$tmp/config.json"; exit 1; }
python3 -c 'import json,sys,base64; c=json.load(open(sys.argv[1])); a=c["auths"]["gitea.example"]["auth"]; assert base64.b64decode(a)==b"ci:tok", a' "$tmp/config.json" || { echo "build_test: auth not user:token"; exit 1; }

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
grep -q '"path": "/api/v1/applications/site"' "$tmp/clean.jsonl" || { echo "build_test: no argocd patch"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"path": "/api/v1/applications/site/sync"' "$tmp/clean.jsonl" || { echo "build_test: no argocd sync"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"auth": "Bearer at-secret-2"' "$tmp/clean.jsonl" || { echo "build_test: argocd token not sent"; exit 1; }
grep -q 'sha256:000' "$tmp/clean.jsonl" || { echo "build_test: image digest not in the patch"; exit 1; }
grep -q '"path": "/api/scans"' "$tmp/clean.jsonl" || { echo "build_test: no scan posted"; exit 1; }
grep -q '"verdict": "clean"' "$tmp/clean.jsonl" || { echo "build_test: verdict"; exit 1; }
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

# Policy none with the same image: deploys, state warning.
start_fake "$tmp/none.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-2 POLICY_BLOCK_ON=none \
    bash "$here/build.sh" report deploy > "$tmp/none.log" 2>&1 ) || { echo "build_test: policy none must deploy"; cat "$tmp/none.log"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "warning"' "$tmp/none.jsonl" || { echo "build_test: policy none state"; exit 1; }
grep -q '/applications/site/sync' "$tmp/none.jsonl" || { echo "build_test: policy none sync"; exit 1; }

# No scan output: error, no deploy.
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted"
start_fake "$tmp/err.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 POLICY_BLOCK_ON=critical bash "$here/build.sh" report > /dev/null 2>&1 ) && { echo "build_test: a missing scan must fail"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "error"' "$tmp/err.jsonl" || { echo "build_test: missing scan state"; cat "$tmp/err.jsonl"; exit 1; }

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
# registry credential as gitea-registry and its default service account uses
# it. The Kubernetes API is the fake too; the token never reaches the output.
mkdir -p "$tmp/sa" && printf 'k8s-sa-token' > "$tmp/sa/token" && printf 'jenkins' > "$tmp/sa/namespace"
start_fake "$tmp/pull.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" ARGOCD_URL="http://127.0.0.1:$port" ARGOCD_TOKEN=at-secret-3     K8S_API="http://127.0.0.1:$port" K8S_SA_DIR="$tmp/sa" REGISTRY_PULL_USER=hatchyard-deploy REGISTRY_PULL_TOKEN=pull-secret-9     bash "$here/build.sh" pull-secret > "$tmp/pull.log" 2>&1 ) || { echo "build_test: pull-secret failed"; cat "$tmp/pull.log"; stop_fake; exit 1; }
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
sec = next(r for r in k8s if r["path"].split("?")[0] == "/api/v1/namespaces/site/secrets/gitea-registry")
assert sec["method"] == "PATCH", sec
sb = body(sec)
assert sb["type"] == "kubernetes.io/dockerconfigjson", sb
cfg = json.loads(base64.b64decode(sb["data"][".dockerconfigjson"]))
assert base64.b64decode(cfg["auths"]["gitea.example"]["auth"]) == b"hatchyard-deploy:pull-secret-9", cfg
sa = next(r for r in k8s if r["path"].split("?")[0] == "/api/v1/namespaces/site/serviceaccounts/default")
assert sa["method"] == "PATCH" and {"name": "gitea-registry"} in body(sa)["imagePullSecrets"], sa
print("build_test: pull-secret requests ok")
PYEOF

for f in "$here"/*.sh; do bash -n "$f" || { echo "build_test: $f does not parse"; exit 1; }; done
python3 -c 'import yaml' 2>/dev/null && python3 -c 'import yaml,sys; yaml.safe_load(open(sys.argv[1]))' "$here/kaniko-pod.yaml" || true
rm -rf "$tmp"
echo "build_test: ok"
