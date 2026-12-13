#!/bin/bash
# Hatchyard build of one commit, one step per argument. The build itself runs
# in a kaniko pod (see Jenkinsfile and kaniko-pod.yaml); this script does the
# parts around it, with the same rules as audit.sh: static tools only, tokens
# only where they are needed, never in the output.
#
#   image-ref       print the image reference to build: <registry>/<org>/<repo>[-<component>]:<sha>
#   resolve         DOCKERFILE and CONTEXT (parameters, else .hatchyard/pipeline.yaml of the
#                   checkout in src/): validated, written to out/dockerfile.txt and out/context.txt
#   registry-token <pull|push,pull> <path>
#                   a registry token for this build's own image only, from the gateway
#                   (the registry:push grant), as a docker config at <path>
#   scan            trivy over the pushed image (out/image-ref.txt), to out/trivy-image.json
#   report          verdict under the policy; hatchyard/build commit status; fails when blocked
#   pull-secret     give the application's namespace the registry pull credential (Secret hatchyard-registry)
#   deploy          set the image on the repository's ArgoCD application and sync it (refuses a
#                   blocked image, an application that is not this repository's, a superseded build)
#   notify          send out/summary.json to the gateway; best effort
#   unposted-error  a build that broke before report: tell Gitea
#
# The ArgoCD application is never chosen by the repository: it is always
# <org>-<repo>[-<component>] and must carry the annotation hatchyard.dev/source-repo
# naming exactly this org/repo (set when it was created).
set -euo pipefail

: "${GITEA_URL:?}"
AUDIT=${AUDIT:-/opt/hatchyard-audit}
BUILD=${BUILD:-/opt/hatchyard-build}
PY=${PY:-/opt/semgrep/bin/python}
OUT=out
mkdir -p "$OUT"

die() { echo "build: $*" >&2; exit 2; }

pipeline() { "$PY" "$BUILD/pipeline.py" "$@"; }

check_names() {
  : "${REPO_FULL_NAME:?}"
  if [ -n "${COMPONENT:-}" ]; then
    [[ $COMPONENT =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#COMPONENT} -le 30 ]] || die "COMPONENT is not a component name"
  fi
  # APP is not a setting any more: the application is derived from the repository.
  if [ -n "${APP:-}" ] && [ "$APP" != "$(app_name)" ]; then
    die "this repository deploys to application $(app_name), not $APP"
  fi
}

app_name() { pipeline appname "$REPO_FULL_NAME" "${COMPONENT:-}"; }

image_ref() {
  : "${REGISTRY:?}" "${SHA:?}"
  check_names
  local repo
  repo=$(pipeline image "$REPO_FULL_NAME" "${COMPONENT:-}") || die "not an image name: $REPO_FULL_NAME"
  echo "$REGISTRY/$repo:$SHA"
}

# resolve: relative paths only, no .., both must exist in the checkout the
# Jenkinsfile fetched into src/. What was not passed comes from the repository's
# .hatchyard/pipeline.yaml; the kaniko step reads only the two files written here.
resolve() {
  local picked
  picked=$(pipeline resolve "${SRC:-src}" "${DOCKERFILE:-}" "${CONTEXT:-}") || die "the build's Dockerfile or context is not usable"
  printf '%s' "${picked%%$'\t'*}" > "$OUT/dockerfile.txt"
  printf '%s' "${picked#*$'\t'}" > "$OUT/context.txt"
  echo "build: dockerfile $(cat "$OUT/dockerfile.txt"), context $(cat "$OUT/context.txt")"
}

# registry_token <actions> <path>: the gateway mints a token for this build's
# image repository only (push and pull, or pull), valid for the build's
# deadline. The pipeline's gateway key holds registry:push and can ask for
# nothing else; the repository comes from the webhook's org/repo, never from
# the repository's files. The docker config goes to <path>, mode 0600.
registry_token() {
  : "${HATCHYARD_REGISTRY_TOKEN_URL:?}" "${HATCHYARD_SCANS_KEY:?}" "${REGISTRY:?}"
  check_names
  local actions=${1:?actions} path=${2:?path} repo
  repo=$(pipeline image "$REPO_FULL_NAME" "${COMPONENT:-}") || die "not an image name: $REPO_FULL_NAME"
  "$PY" -c 'import json,sys; print(json.dumps({"repository": sys.argv[1], "actions": sys.argv[2].split(","), "ttl_seconds": 2700, "subject": "ci"}))' \
    "$repo" "$actions" > "$OUT/token-request.json"
  curl -fsS --max-time 30 -o "$OUT/token-answer.json" -X POST -H "Authorization: Bearer $HATCHYARD_SCANS_KEY" -H 'Content-Type: application/json' \
    --data-binary @"$OUT/token-request.json" "$HATCHYARD_REGISTRY_TOKEN_URL" || { rm -f "$OUT/token-answer.json"; die "the gateway would not give a registry token for $repo"; }
  mkdir -p "$(dirname "$path")"
  ( umask 077; "$PY" -c 'import json,sys; t=json.load(open(sys.argv[1]))["token"]; print(json.dumps({"auths": {sys.argv[2]: {"registrytoken": t}}}))' \
      "$OUT/token-answer.json" "$REGISTRY" > "$path" ) || { rm -f "$OUT/token-answer.json" "$path"; die "the gateway's answer held no registry token"; }
  rm -f "$OUT/token-answer.json" "$OUT/token-request.json"
  chmod 0600 "$path"
  echo "build: registry token for $repo ($actions) written"
}

# post_status <context> <state> <description>
post_status() {
  : "${GITEA_TOKEN:?}" "${REPO_FULL_NAME:?}" "${SHA:?}"
  "$PY" -c 'import json,sys; print(json.dumps({"state": sys.argv[2], "context": sys.argv[1], "description": sys.argv[3][:250], "target_url": sys.argv[4]}))' \
    "$1" "$2" "$3" "${BUILD_URL:-}" > "$OUT/status.json"
  curl -fsS -o /dev/null -X POST -H "Authorization: token $GITEA_TOKEN" -H 'Content-Type: application/json' \
    --data-binary @"$OUT/status.json" "$GITEA_URL/api/v1/repos/$REPO_FULL_NAME/statuses/$SHA"
}

# status <state> <description>: hatchyard/build (one image) or
# hatchyard/build-<component>; with components, hatchyard/build is the summary
# of all of them, so a protection rule on hatchyard/build still works.
status() {
  post_status "hatchyard/build${COMPONENT:+-$COMPONENT}" "$1" "$2"
  echo "$1" > "$OUT/status-posted"
  echo "build: status $1: $2"
  [ -z "${COMPONENT:-}" ] || summary_status || true
}

summary_status() {
  curl -fsS "$GITEA_URL/api/v1/repos/$REPO_FULL_NAME/commits/$SHA/statuses?limit=50" -H "Authorization: token $GITEA_TOKEN" > "$OUT/statuses.json" || return 1
  local line
  line=$("$PY" -c '
import json, sys
latest = {}
for s in json.load(open(sys.argv[1])):  # newest first
    c = s.get("context", "")
    if c.startswith("hatchyard/build-") and c not in latest:
        latest[c] = s.get("status") or s.get("state")
states = list(latest.values())
bad = [c for c, s in latest.items() if s in ("failure", "error")]
if bad: print("failure\t" + ", ".join(sorted(bad)).replace("hatchyard/build-", "") + " did not build")
elif any(s == "pending" for s in states): print("pending\t%d of %d components built" % (sum(s in ("success", "warning") for s in states), len(states)))
else: print("success\tall %d components built" % len(states))
' "$OUT/statuses.json") || return 1
  post_status hatchyard/build "${line%%$'\t'*}" "${line#*$'\t'}"
}

# scan: under block_on none a scan that cannot run does not stop the build:
# out/trivy-image.json is left out, report records the verdict error, and the
# image still deploys. Under critical or high it stops the build, as before.
scan() {
  if ( scan_image ); then
    return 0
  fi
  if [ "${POLICY_BLOCK_ON:-none}" = none ]; then
    rm -f "$OUT/trivy-image.json"
    echo "build: the image could not be scanned; it deploys anyway, as nothing blocks (scans.block_on: none)"
    return 0
  fi
  die "the image could not be scanned"
}

scan_image() {
  local ref cfg
  ref=$(cat "$OUT/image-ref.txt")
  cfg="$PWD/.scan-docker"
  registry_token pull "$cfg/config.json"
  export TRIVY_CACHE_DIR=/var/jenkins_home/trivy-cache DOCKER_CONFIG=$cfg
  # The registry answers plain http inside the cluster; --insecure is for that.
  # Every severity: the policy decides only what blocks, never what is reported.
  trivy image --image-src=remote --insecure --scanners vuln --ignorefile "$AUDIT/empty.trivyignore" --timeout 10m --exit-code 0 --quiet \
    --format json --output "$OUT/trivy-image.json" "$ref" || { rm -rf "$cfg"; die "the image could not be scanned"; }
  rm -rf "$cfg"
  trivy convert --quiet --format table --output "$OUT/trivy-image.txt" "$OUT/trivy-image.json"
  cat "$OUT/trivy-image.txt"
}

# report: the verdict under POLICY_BLOCK_ON for the image. The step fails
# when the policy blocks, which keeps the pipeline from reaching deploy.
report() {
  local state desc ref=""
  [ -f "$OUT/image-ref.txt" ] && ref=$(cat "$OUT/image-ref.txt")
  SUMMARIZE_MODE=image IMAGE_REF="$ref" "$PY" "$AUDIT/summarize.py" "$OUT" > "$OUT/status.txt"
  cat "$OUT/report.md"
  state=$(cut -f1 "$OUT/status.txt")
  desc=$(cut -f2- "$OUT/status.txt")
  status "$state" "$desc"
  [ "$state" = success ] || [ "$state" = warning ]
}


# app_check: ArgoCD's answer about this repository's application, checked: it
# is named <org>-<repo>[-<component>], it carries hatchyard.dev/source-repo
# naming exactly this org/repo, it is not one of the stack's own, and it deploys
# into a namespace a build may write to. Sets APP_NAME, APP_NS and APP_DEPLOYED.
app_check() {
  : "${ARGOCD_URL:?}" "${ARGOCD_TOKEN:?}" "${REPO_FULL_NAME:?}"
  check_names
  APP_NAME=$(app_name)
  curl -fsS -o "$OUT/app.json" -H "Authorization: Bearer $ARGOCD_TOKEN" "$ARGOCD_URL/api/v1/applications/$APP_NAME" \
    || die "could not read application $APP_NAME from ArgoCD; create it for $REPO_FULL_NAME (annotation hatchyard.dev/source-repo: $REPO_FULL_NAME) with that name"
  local picked
  picked=$(pipeline check-app "$OUT/app.json" "$REPO_FULL_NAME" "$APP_NAME") || die "application $APP_NAME is not this repository's to deploy to"
  APP_NS=${picked%%$'\t'*}
  APP_DEPLOYED=${picked#*$'\t'}
}

# superseded: a build started by a push does not deploy over a newer commit.
# Two checks, and SUPERSEDED says which one held:
#  - the branch the push went to (REF) has moved on: its head is no longer this
#    commit, so the head's own build deploys. This is what keeps two builds that
#    run side by side (a first push and the next one a minute later) from
#    finishing in the wrong order: neither has deployed yet when both check.
#  - the application remembers the commit it runs (hatchyard.dev/deployed-sha);
#    when that commit is a descendant of this one, this build is the older one.
# A head or comparison that cannot be read does not stop the deploy.
# Builds started by hand (AUTO not true) always deploy, so a person can roll back.
superseded() {
  SUPERSEDED=""
  [ "${AUTO:-}" = true ] && [ -n "${GITEA_TOKEN:-}" ] || return 1
  local head
  head=$(branch_head) || head=""
  if [[ $head =~ ^[0-9a-f]{40}$ ]] && [ "$head" != "$SHA" ]; then
    SUPERSEDED="branch ${REF#refs/heads/} has moved on to ${head:0:8}, whose build deploys instead"
    return 0
  fi
  [ -n "${APP_DEPLOYED:-}" ] && [ "$APP_DEPLOYED" != "$SHA" ] && [[ $APP_DEPLOYED =~ ^[0-9a-f]{40}$ ]] || return 1
  local mine ahead
  # commits of the deployed one that this one does not have, and the reverse
  ahead=$(compare_count "$SHA" "$APP_DEPLOYED") || return 1
  mine=$(compare_count "$APP_DEPLOYED" "$SHA") || return 1
  [ "$ahead" -gt 0 ] && [ "$mine" -eq 0 ] || return 1
  SUPERSEDED="application $APP_NAME already runs a newer commit (${APP_DEPLOYED:0:8})"
}

# branch_head: the commit at the head of REF's branch now, from Gitea.
branch_head() {
  [[ ${REF:-} == refs/heads/?* ]] || return 1
  curl -fsS -H "Authorization: token $GITEA_TOKEN" "$GITEA_URL/api/v1/repos/$REPO_FULL_NAME/branches/${REF#refs/heads/}" 2>/dev/null \
    | "$PY" -c 'import json,sys; print((json.load(sys.stdin).get("commit") or {}).get("id", ""))' 2>/dev/null
}

# compare_count <base> <head>: how many commits head has that base does not.
compare_count() {
  curl -fsS -H "Authorization: token $GITEA_TOKEN" "$GITEA_URL/api/v1/repos/$REPO_FULL_NAME/compare/$1...$2" 2>/dev/null \
    | "$PY" -c 'import json,sys; print(int(json.load(sys.stdin).get("total_commits", -1)))' 2>/dev/null | grep -E '^[0-9]+$'
}

# deploy: ArgoCD gets the image by digest on the application's kustomize
# source and is told to sync. Refuses unless report produced a non-blocking
# verdict for this very image, so a skipped or failed report cannot deploy.
deploy() {
  local ref verdict blocking
  [ -f "$OUT/summary.json" ] || die "deploy needs the report step first"
  verdict=$("$PY" -c 'import json,sys; s=json.load(open(sys.argv[1])); print(s["verdict"], "yes" if s.get("blocking") else "no")' "$OUT/summary.json")
  blocking=${verdict##* }
  verdict=${verdict%% *}
  # A scan that could not finish (verdict error) stops the deploy unless the
  # policy is none: then nothing blocks.
  if [ "$blocking" = yes ] || { [ "$verdict" = error ] && [ "${POLICY_BLOCK_ON:-none}" != none ]; }; then
    echo "build: not deployed: the scan verdict is $verdict"
    exit 3
  fi
  app_check
  local app=$APP_NAME
  if superseded; then
    echo "build: not deployed: $SUPERSEDED"
    return 0
  fi
  ref=$(cat "$OUT/image-ref.txt")
  # Name and tag: drop the digest, then a :tag only when it comes after the last / (a registry host may have a :port).
  local name=${ref%%@*}
  [[ ${name##*/} != *:* ]] || name=${name%:*}
  # Merge-patch the kustomize image override, keeping the application's other
  # overrides: "<name>=<ref>" replaces only the entry for the same name. An
  # application that is not a kustomize or plain-manifest source is refused.
  "$PY" - "$name" "$ref" "$SHA" "$OUT/app.json" > "$OUT/argocd-patch.json" <<'PYEOF' || die "application $app cannot take an image override"
import json, sys
name, ref, sha, path = sys.argv[1:5]
src = json.load(open(path)).get("spec", {}).get("source", {})
if src.get("helm") or src.get("chart"):
    raise SystemExit("a Helm source takes no kustomize image")
images = [i for i in (src.get("kustomize") or {}).get("images", []) if i.split("=", 1)[0] != name]
images.append(f"{name}={ref}")
# The commit deployed; a rollback's note of the commit to restore goes
# (hatchyard.dev/rolled-back-from), as this one is now what the spec deploys.
patch = {"metadata": {"annotations": {"hatchyard.dev/deployed-sha": sha, "hatchyard.dev/rolled-back-from": None}}, "spec": {"source": {"kustomize": {"images": images}}}}
print(json.dumps({"patch": json.dumps(patch), "patchType": "merge"}))
PYEOF
  curl -fsS -o /dev/null -X PATCH -H "Authorization: Bearer $ARGOCD_TOKEN" -H 'Content-Type: application/json' \
    --data-binary @"$OUT/argocd-patch.json" "$ARGOCD_URL/api/v1/applications/$app" || die "ArgoCD did not accept the image for application $app"
  # Applications with automated sync often start on the patch itself; ArgoCD
  # then answers the explicit sync with 400 "another operation is already in
  # progress", which is the outcome wanted, not a failure.
  local code
  code=$(curl -sS -o "$OUT/argocd-sync.json" -w '%{http_code}' -X POST -H "Authorization: Bearer $ARGOCD_TOKEN" -H 'Content-Type: application/json'     --data '{"prune":false}' "$ARGOCD_URL/api/v1/applications/$app/sync" || echo 000)
  case "$code" in
    2*) echo "build: application $app is being updated to the new image" ;;
    400) grep -q "already in progress" "$OUT/argocd-sync.json" || die "ArgoCD did not start the sync of application $app (status 400)"
         echo "build: application $app is already syncing to the new image" ;;
    *) die "ArgoCD did not start the sync of application $app (status $code)" ;;
  esac
}

# pull-secret: the namespace of this repository's application (read from
# ArgoCD, after the application is checked to be this repository's) gets the
# registry pull credential as the Secret hatchyard-registry, and its default
# service account pulls with it. Nothing else is written, and nowhere else. The
# credential can only get pull tokens. On a k3s node the mirror pulls anyway;
# the Secret is for runtimes that pull by the registry's name.
pull_secret() {
  : "${REGISTRY:?}" "${REGISTRY_PULL_USER:?}" "${REGISTRY_PULL_TOKEN:?}"
  app_check
  local sa=${K8S_SA_DIR:-/var/run/secrets/kubernetes.io/serviceaccount} api=${K8S_API:-https://kubernetes.default.svc}
  local ns=$APP_NS token code i
  token=$(cat "$sa/token")
  local ca=()
  [ -f "$sa/ca.crt" ] && ca=(--cacert "$sa/ca.crt")
  kube() { # method path body-file content-type -> status code
    curl -sS -o "$OUT/kube-answer.json" -w '%{http_code}' "${ca[@]}" -X "$1" -H "Authorization: Bearer $token"       -H "Content-Type: $4" --data-binary @"$3" "$api$2" || echo 000
  }
  "$PY" -c 'import json,sys; print(json.dumps({"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": sys.argv[1]}}))' "$ns" > "$OUT/namespace.json"
  code=$(kube POST /api/v1/namespaces "$OUT/namespace.json" application/json)
  case "$code" in 200|201|409) ;; *) die "could not create the namespace $ns (status $code)" ;; esac
  "$PY" - "$ns" "$REGISTRY" "$REGISTRY_PULL_USER" "$REGISTRY_PULL_TOKEN" > "$OUT/pull-secret.json" <<'PYEOF'
import base64, json, sys
ns, registry, user, token = sys.argv[1:5]
config = json.dumps({"auths": {registry: {"auth": base64.b64encode(f"{user}:{token}".encode()).decode()}}})
print(json.dumps({"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "hatchyard-registry", "namespace": ns},
                  "type": "kubernetes.io/dockerconfigjson", "data": {".dockerconfigjson": base64.b64encode(config.encode()).decode()}}))
PYEOF
  code=$(kube PATCH "/api/v1/namespaces/$ns/secrets/hatchyard-registry?fieldManager=hatchyard-build&force=true" "$OUT/pull-secret.json" application/apply-patch+yaml)
  rm -f "$OUT/pull-secret.json"
  case "$code" in 200|201) ;; *) die "could not write the registry credential into $ns (status $code)" ;; esac
  # The default service account appears a moment after its namespace.
  "$PY" -c 'import json; print(json.dumps({"imagePullSecrets": [{"name": "hatchyard-registry"}]}))' > "$OUT/sa-patch.json"
  for i in 1 2 3 4 5 6 7 8 9 10; do
    code=$(kube PATCH "/api/v1/namespaces/$ns/serviceaccounts/default" "$OUT/sa-patch.json" application/strategic-merge-patch+json)
    [ "$code" = 200 ] && break
    sleep 2
  done
  [ "$code" = 200 ] || die "could not point the default service account of $ns at the credential (status $code)"
  echo "build: namespace $ns can pull from $REGISTRY"
}

notify() {
  bash "$AUDIT/audit.sh" notify
}

unposted_error() {
  if [ ! -f "$OUT/status-posted" ] || [ "$(cat "$OUT/status-posted")" = pending ]; then
    status error "Hatchyard could not finish building this version; the build will be looked at"
  fi
}

for step in "$@"; do
  echo "### $step"
  case "$step" in
    image-ref) image_ref ;;
    resolve) resolve ;;
    registry-token) shift; registry_token "${1:?actions}" "${2:?path}"; break ;;
    scan) scan ;;
    report) report ;;
    pull-secret) pull_secret ;;
    deploy) deploy ;;
    notify) notify ;;
    pending) status pending "Hatchyard is building this version" ;;
    unposted-error) unposted_error ;;
    *) die "unknown step: $step" ;;
  esac
done
