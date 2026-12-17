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
#   build-args <path>
#                   the app's plain settings the Dockerfile declares with ARG, from the
#                   gateway (the changes:report grant), as base64 NAME=value lines at <path>
#                   for the kaniko step; the log names them, never a value
#   scan            trivy over the pushed image (out/image-ref.txt), to out/trivy-image.json
#   report          verdict under the policy; hatchyard/build commit status; fails when blocked
#   candidate       send the pushed, scanned image to the gateway for this commit's change;
#                   only the change puts it live (Jenkins holds no ArgoCD token); when a
#                   newer commit's change replaced this one's, the build ends cleanly
#   notify          send out/summary.json to the gateway; best effort
#   unposted-error  a build that broke before report: tell Gitea
#
# The ArgoCD application is never chosen here: the change queue puts the
# image on <org>-<repo>[-<component>] when the change goes live.
set -euo pipefail

: "${GITEA_URL:?}"
AUDIT=${AUDIT:-/opt/hatchyard-audit}
BUILD=${BUILD:-/opt/hatchyard-build}
PY=${PY:-/opt/semgrep/bin/python}
# shellcheck source=../audit/trivy.sh
. "$AUDIT/trivy.sh"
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

# build_args <path>: the app's settings this build gets as build args, the
# way the built-in builder gives them. The gateway (POST
# /api/changes/build-settings, the changes:report grant of
# HATCHYARD_SCANS_KEY, next to HATCHYARD_CANDIDATES_URL) gets the checked-out
# Dockerfile and picks the plain settings it declares with ARG; never a
# secret's value. It answers only while this commit's change is building.
# <path> gets one line per arg, base64 of NAME=value, mode 0600; the kaniko
# step decodes each line into one argument. <path> must be outside out/,
# which is archived. No value is printed, nor put in a shell line. The log
# gets the gateway's "== settings ==" lines, names only.
build_args() {
  : "${HATCHYARD_CANDIDATES_URL:?}" "${HATCHYARD_SCANS_KEY:?}" "${REPO_FULL_NAME:?}" "${SHA:?}"
  check_names
  local path=${1:?path} url dir answer code tries=0
  case "$HATCHYARD_CANDIDATES_URL" in
    */api/changes/candidates) url=${HATCHYARD_CANDIDATES_URL%/candidates}/build-settings ;;
    *) die "HATCHYARD_CANDIDATES_URL does not end in /api/changes/candidates" ;;
  esac
  case "$path" in out/*|./out/*) die "build args must not go under out/, which is archived" ;; esac
  dir=$(dirname "$path")
  mkdir -p "$dir"
  answer="$dir/settings-answer.json"
  "$PY" - "${SRC:-src}" "$(cat "$OUT/dockerfile.txt")" "$REPO_FULL_NAME" "$SHA" "${COMPONENT:-}" > "$OUT/settings-request.json" <<'PYEOF' || die "the Dockerfile could not be read for the build's settings"
import json, os, sys
src, dockerfile, repo, sha, component = sys.argv[1:6]
with open(os.path.join(src, dockerfile), "rb") as f:
    text = f.read().decode("utf-8", "replace")
print(json.dumps({"repo": repo, "commit": sha, "component": component, "dockerfile": text}))
PYEOF
  while :; do
    code=$( (umask 077; curl -sS --max-time 30 -o "$answer" -w '%{http_code}' -X POST -H "Authorization: Bearer $HATCHYARD_SCANS_KEY" \
      -H 'Content-Type: application/json' --data-binary @"$OUT/settings-request.json" "$url") ) || code=000
    # The push's change may open a moment after Jenkins starts: ask again.
    if [ "$code" = 409 ] && [ "$(refusal_reason "$answer")" = no_change_yet ] && [ "$tries" -lt 36 ]; then
      tries=$((tries + 1))
      sleep "${SETTINGS_WAIT:-5}"
      continue
    fi
    break
  done
  rm -f "$OUT/settings-request.json"
  if [ "$code" = 409 ] && [ "$(refusal_reason "$answer")" = replaced ]; then
    rm -f "$answer"
    ( umask 077; : > "$path" )
    echo "build: a newer version replaced this one; it builds without the app's settings and is not deployed"
    return 0
  fi
  if [ "$code" != 200 ]; then
    local why
    why=$(refusal_error "$answer")
    rm -f "$answer"
    die "the gateway gave no settings for this build (status $code): $why"
  fi
  ( umask 077; "$PY" - "$answer" "$path" <<'PYEOF'
import base64, json, re, sys
answer, path = sys.argv[1:3]
a = json.load(open(answer, encoding="utf-8"))
name_re = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")  # buildargs.Check's rule
lines = []
for arg in a.get("args") or []:
    name, value = arg.get("name"), arg.get("value")
    if not isinstance(name, str) or not name_re.fullmatch(name) or not isinstance(value, str) or "\0" in value:
        raise SystemExit("build: the gateway sent a build arg that is not NAME=value")
    lines.append(base64.b64encode(f"{name}={value}".encode("utf-8")).decode("ascii") + "\n")
with open(path, "w", encoding="ascii", newline="\n") as f:
    f.writelines(lines)
log = [l for l in (a.get("log") or []) if isinstance(l, str)]
if log:
    print("== settings ==")
    for l in log:
        print(l.replace("\r", " ").replace("\n", " "))
PYEOF
  ) || { rm -f "$answer" "$path"; die "the gateway's answer held no usable build args"; }
  rm -f "$answer"
  chmod 0600 "$path"
}

# refusal_reason <answer.json>: the gateway's "reason", or nothing.
refusal_reason() {
  "$PY" -c 'import json,sys
try:
    r = json.load(open(sys.argv[1])).get("reason", "")
except Exception:
    r = ""
print(r if isinstance(r, str) else "")' "$1" 2>/dev/null || true
}

# refusal_error <answer.json>: the gateway's "error" sentence, or nothing.
refusal_error() {
  "$PY" -c 'import json,sys
try:
    r = json.load(open(sys.argv[1])).get("error", "")
except Exception:
    r = ""
print(r[:300] if isinstance(r, str) else "")' "$1" 2>/dev/null || true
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
    echo "build: the image could not be scanned; it goes on anyway, as nothing blocks (scans.block_on: none)"
    return 0
  fi
  die "the image could not be scanned"
}

scan_image() {
  local ref cfg
  ref=$(cat "$OUT/image-ref.txt")
  cfg="$PWD/.scan-docker"
  registry_token pull "$cfg/config.json"
  export DOCKER_CONFIG=$cfg
  # The registry answers plain http inside the cluster; --insecure is for that.
  # Every severity: the policy decides only what blocks, never what is reported.
  trivy_locked image --image-src=remote --insecure --scanners vuln --ignorefile "$AUDIT/empty.trivyignore" --timeout 10m --exit-code 0 --quiet \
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


# candidate: the image this build pushed and scanned goes to the gateway, for
# the change of this commit (POST /api/changes/candidates, the changes:report
# grant of HATCHYARD_SCANS_KEY). Nothing here deploys: the change puts the
# image live once it is approved, pinned to this commit and the image's
# digest. Refuses unless report produced a verdict for this very image, so a
# skipped or failed report sends nothing; a blocking verdict is sent as
# blocked, which fails the change.
report_candidate() {
  : "${HATCHYARD_CANDIDATES_URL:?}" "${HATCHYARD_SCANS_KEY:?}" "${REPO_FULL_NAME:?}" "${SHA:?}"
  check_names
  [ -f "$OUT/summary.json" ] || die "candidate needs the report step first"
  "$PY" - "$OUT/summary.json" "$OUT/image-ref.txt" "$REPO_FULL_NAME" "$SHA" "${COMPONENT:-}" "${POLICY_BLOCK_ON:-none}" > "$OUT/candidate.json" <<'PYEOF' || die "the image could not be described for its change"
import json, sys
summary, ref_file, repo, sha, component, block_on = sys.argv[1:7]
s = json.load(open(summary))
ref = open(ref_file).read().strip()
name, _, digest = ref.partition("@")
if not digest.startswith("sha256:"):
    raise SystemExit("the image has no digest")
last = name.rsplit("/", 1)[-1]
if ":" in last:
    name = name[: -(len(last) - last.index(":"))]
scan = "passed"
if s.get("blocking"):
    scan = "blocked"
elif s.get("verdict") == "error" and block_on != "none":
    scan = "error"
print(json.dumps({"repo": repo, "commit": sha, "candidates": [{"component": component, "image": name, "digest": digest, "scan": scan}]}))
PYEOF
  local code
  code=$(curl -sS --max-time 30 -o "$OUT/candidate-answer.json" -w '%{http_code}' -X POST -H "Authorization: Bearer $HATCHYARD_SCANS_KEY" \
    -H 'Content-Type: application/json' --data-binary @"$OUT/candidate.json" "$HATCHYARD_CANDIDATES_URL" || echo 000)
  case "$code" in
    2*) echo "build: built and scanned; it goes live when its change does" ;;
    409)
      if [ "$(refusal_reason "$OUT/candidate-answer.json")" = replaced ]; then
        replaced
      else
        die "the gateway did not take the image for its change (status $code)"
      fi ;;
    *) die "the gateway did not take the image for its change (status $code)" ;;
  esac
}

# replaced: a newer commit's change replaced this commit's while it built.
# That is normal, not a failure: the build ends cleanly and its status says
# so. A status the report already set to failure or error stays as it is.
replaced() {
  local posted=""
  [ -f "$OUT/status-posted" ] && posted=$(cat "$OUT/status-posted")
  case "$posted" in
    failure|error) ;;
    *) status success "A newer version replaced this one; it was not deployed" ;;
  esac
  echo "build: a newer version replaced this one; it was not deployed"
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
    build-args) shift; build_args "${1:?path}"; break ;;
    scan) scan ;;
    report) report ;;
    candidate) report_candidate ;;
    notify) notify ;;
    pending) status pending "Hatchyard is building this version" ;;
    unposted-error) unposted_error ;;
    *) die "unknown step: $step" ;;
  esac
done
