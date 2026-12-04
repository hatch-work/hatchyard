#!/bin/bash
# Hatchyard build of one commit, one step per argument. The build itself runs
# in a kaniko pod (see Jenkinsfile and kaniko-pod.yaml); this script does the
# parts around it, with the same rules as audit.sh: static tools only, tokens
# only where they are needed, never in the output.
#
#   image-ref       print the image reference to build: <registry>/<org>/<repo>[-<component>]:<sha>
#   resolve         DOCKERFILE and CONTEXT (parameters, else .hatchyard/pipeline.yaml of the
#                   checkout in src/): validated, written to out/dockerfile.txt and out/context.txt
#   docker-config   write the registry credential for kaniko to the given path
#   scan            trivy over the pushed image (out/image-ref.txt), to out/trivy-image.json
#   report          verdict under the policy; hatchyard/build commit status; fails when blocked
#   pull-secret     give the application's namespace the registry credential (Secret gitea-registry)
#   deploy          set the image on the ArgoCD application and sync it (refuses a blocked image)
#   notify          send out/summary.json to the gateway; best effort
#   unposted-error  a build that broke before report: tell Gitea
set -euo pipefail

: "${GITEA_URL:?}"
AUDIT=${AUDIT:-/opt/hatchyard-audit}
BUILD=${BUILD:-/opt/hatchyard-build}
PY=${PY:-/opt/semgrep/bin/python}
OUT=out
mkdir -p "$OUT"

die() { echo "build: $*" >&2; exit 2; }

image_ref() {
  : "${REGISTRY:?}" "${REPO_FULL_NAME:?}" "${SHA:?}"
  local lower
  lower=$(printf '%s' "$REPO_FULL_NAME" | tr '[:upper:]' '[:lower:]')
  # One image per component when a repository builds several.
  if [ -n "${COMPONENT:-}" ]; then
    [[ $COMPONENT =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#COMPONENT} -le 30 ]] || die "COMPONENT is not a component name"
    lower="$lower-$COMPONENT"
  fi
  [ -z "${APP:-}" ] || { [[ $APP =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ && ${#APP} -le 63 ]] || die "APP is not an ArgoCD application name"; }
  echo "$REGISTRY/$lower:$SHA"
}

# resolve: relative paths only, no .., both must exist in the checkout the
# Jenkinsfile fetched into src/. What was not passed comes from the repository's
# .hatchyard/pipeline.yaml; the kaniko step reads only the two files written here.
resolve() {
  local picked
  picked=$("$PY" "$BUILD/pipeline.py" resolve "${SRC:-src}" "${DOCKERFILE:-Dockerfile}" "${CONTEXT:-.}") || die "the build's Dockerfile or context is not usable"
  printf '%s' "${picked%%$'\t'*}" > "$OUT/dockerfile.txt"
  printf '%s' "${picked#*$'\t'}" > "$OUT/context.txt"
  echo "build: dockerfile $(cat "$OUT/dockerfile.txt"), context $(cat "$OUT/context.txt")"
}

# docker-config <path>: kaniko reads /kaniko/.docker/config.json; the Gitea
# credential also opens Gitea's registry.
docker_config() {
  : "${REGISTRY:?}" "${GITEA_USER:?}" "${GITEA_TOKEN:?}"
  local path=${1:?path}
  mkdir -p "$(dirname "$path")"
  "$PY" -c 'import base64,json,sys; print(json.dumps({"auths": {sys.argv[1]: {"auth": base64.b64encode((sys.argv[2] + ":" + sys.argv[3]).encode()).decode()}}}))' \
    "$REGISTRY" "$GITEA_USER" "$GITEA_TOKEN" > "$path"
  chmod 0600 "$path"
  echo "build: registry credential written"
}

# status <state> <description>: the hatchyard/build commit status on Gitea.
status() {
  : "${GITEA_TOKEN:?}" "${REPO_FULL_NAME:?}" "${SHA:?}"
  "$PY" -c 'import json,sys; print(json.dumps({"state": sys.argv[1], "context": sys.argv[4], "description": sys.argv[2][:250], "target_url": sys.argv[3]}))' \
    "$1" "$2" "${BUILD_URL:-}" "hatchyard/build${COMPONENT:+-$COMPONENT}" > "$OUT/status.json"
  curl -fsS -o /dev/null -X POST -H "Authorization: token $GITEA_TOKEN" -H 'Content-Type: application/json' \
    --data-binary @"$OUT/status.json" "$GITEA_URL/api/v1/repos/$REPO_FULL_NAME/statuses/$SHA"
  echo "$1" > "$OUT/status-posted"
  echo "build: status $1: $2"
}

scan() {
  : "${GITEA_USER:?}" "${GITEA_TOKEN:?}"
  local ref
  ref=$(cat "$OUT/image-ref.txt")
  export TRIVY_CACHE_DIR=/var/jenkins_home/trivy-cache TRIVY_USERNAME=$GITEA_USER TRIVY_PASSWORD=$GITEA_TOKEN
  trivy image --scanners vuln --severity HIGH,CRITICAL --ignorefile "$AUDIT/empty.trivyignore" --timeout 10m --exit-code 0 --quiet \
    --format json --output "$OUT/trivy-image.json" "$ref"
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

# deploy: ArgoCD gets the image by digest on the application's kustomize
# source and is told to sync. Refuses unless report produced a non-blocking
# verdict for this very image, so a skipped or failed report cannot deploy.
deploy() {
  : "${ARGOCD_URL:?}" "${ARGOCD_TOKEN:?}" "${REPO_FULL_NAME:?}"
  local app=${APP:-${REPO_FULL_NAME##*/}} ref verdict blocking
  [ -f "$OUT/summary.json" ] || die "deploy needs the report step first"
  verdict=$("$PY" -c 'import json,sys; s=json.load(open(sys.argv[1])); print(s["verdict"], "yes" if s.get("blocking") else "no")' "$OUT/summary.json")
  blocking=${verdict##* }
  verdict=${verdict%% *}
  if [ "$blocking" = yes ] || [ "$verdict" = error ]; then
    echo "build: not deployed: the scan verdict is $verdict"
    exit 3
  fi
  ref=$(cat "$OUT/image-ref.txt")
  local name=${ref%%:*}; name=${name%%@*}
  # Merge-patch the kustomize image override: "<name>=<ref>" replaces any entry for the same name.
  "$PY" - "$name" "$ref" > "$OUT/argocd-patch.json" <<'PYEOF'
import json, sys
name, ref = sys.argv[1], sys.argv[2]
patch = {"spec": {"source": {"kustomize": {"images": [f"{name}={ref}"]}}}}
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

# pull-secret: the application's namespace (read from ArgoCD) gets the
# registry credential as the Secret gitea-registry, and its default service
# account pulls with it. Namespace, that one Secret and that one service
# account are all this touches; the cluster's admission policy for the
# pipeline's account (clusterAccess app-pull-secrets) holds it to exactly that.
pull_secret() {
  : "${ARGOCD_URL:?}" "${ARGOCD_TOKEN:?}" "${REGISTRY:?}" "${REGISTRY_PULL_USER:?}" "${REGISTRY_PULL_TOKEN:?}" "${REPO_FULL_NAME:?}"
  local app=${APP:-${REPO_FULL_NAME##*/}} sa=${K8S_SA_DIR:-/var/run/secrets/kubernetes.io/serviceaccount} api=${K8S_API:-https://kubernetes.default.svc}
  local ns token code i
  ns=$(curl -fsS -H "Authorization: Bearer $ARGOCD_TOKEN" "$ARGOCD_URL/api/v1/applications/$app"     | "$PY" -c 'import json,sys; print(json.load(sys.stdin)["spec"].get("destination", {}).get("namespace", ""))') || die "could not read application $app from ArgoCD"
  [ -n "$ns" ] || die "application $app names no destination namespace"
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
print(json.dumps({"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "gitea-registry", "namespace": ns},
                  "type": "kubernetes.io/dockerconfigjson", "data": {".dockerconfigjson": base64.b64encode(config.encode()).decode()}}))
PYEOF
  code=$(kube PATCH "/api/v1/namespaces/$ns/secrets/gitea-registry?fieldManager=hatchyard-build&force=true" "$OUT/pull-secret.json" application/apply-patch+yaml)
  rm -f "$OUT/pull-secret.json"
  case "$code" in 200|201) ;; *) die "could not write the registry credential into $ns (status $code)" ;; esac
  # The default service account appears a moment after its namespace.
  "$PY" -c 'import json; print(json.dumps({"imagePullSecrets": [{"name": "gitea-registry"}]}))' > "$OUT/sa-patch.json"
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
    docker-config) shift; docker_config "${1:?path}"; break ;;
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
