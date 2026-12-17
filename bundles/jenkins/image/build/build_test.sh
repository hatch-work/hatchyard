#!/usr/bin/env bash
# Self-test of build.sh against fakes: a python server stands in for Gitea
# (commit statuses) and the gateway (scan results and the images for a change).
# Covers: the image reference; a clean image goes to its change as passed; a
# blocked image goes as blocked, and the status says so; a missing scan is an error; the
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

# A clean image: report says success, candidate sends it to its change, notify posts.
cp testdata/trivy-image-clean.json "$tmp/out/trivy-image.json"
echo "gitea.example/acme/site@sha256:$(printf '0%.0s' {1..64})" > "$tmp/out/image-ref.txt"
start_fake "$tmp/clean.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" \
    HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_k-secret-3 POLICY_BLOCK_ON=critical \
    bash "$here/build.sh" report candidate notify > "$tmp/clean.log" 2>&1 ) || { echo "build_test: clean run failed"; cat "$tmp/clean.log"; stop_fake; exit 1; }
stop_fake
grep -q '"path": "/api/v1/repos/Acme/Site/statuses/' "$tmp/clean.jsonl" || { echo "build_test: no commit status"; cat "$tmp/clean.jsonl"; exit 1; }
grep -q '"context": "hatchyard/build"' "$tmp/clean.jsonl" || { echo "build_test: status context"; exit 1; }
grep -q '"state": "success"' "$tmp/clean.jsonl" || { echo "build_test: state"; cat "$tmp/clean.jsonl"; exit 1; }
python3 - "$tmp/clean.jsonl" <<'PYEOF' || exit 1
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
c = next(r for r in reqs if r["method"] == "POST" and r["path"] == "/api/changes/candidates")
assert c["auth"] == "Bearer hy_k-secret-3", c
b = c["body"] if isinstance(c["body"], dict) else json.loads(c["body"])
assert b == {"repo": "Acme/Site", "commit": "a" * 40, "candidates": [{"component": "", "image": "gitea.example/acme/site", "digest": "sha256:" + "0" * 64, "scan": "passed"}]}, b
assert not any("/applications/" in r["path"] for r in reqs), "nothing may reach ArgoCD"
print("build_test: the candidate goes to its change")
PYEOF
grep -q '"path": "/api/scans"' "$tmp/clean.jsonl" || { echo "build_test: no scan posted"; exit 1; }
grep -q '"verdict": "clean"' "$tmp/clean.jsonl" || { echo "build_test: verdict"; exit 1; }
grep -q '"vulnerabilities": \[\], "vulnerabilities_truncated": false' "$tmp/clean.jsonl" || { echo "build_test: a clean scan must post an empty vulnerability list"; cat "$tmp/clean.jsonl"; exit 1; }
grep -qE 'gt-secret-1|at-secret-2|hy_k-secret-3' "$tmp/clean.log" && { echo "build_test: a token leaked into the log"; cat "$tmp/clean.log"; exit 1; }

# A blocked image: report fails the step, the candidate goes as blocked (which
# fails its change), status says not deployed.
cp testdata/trivy-image-critical.json "$tmp/out/trivy-image.json"
rm -f "$tmp/out/status-posted"
start_fake "$tmp/blocked.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 POLICY_BLOCK_ON=critical \
    bash "$here/build.sh" report > "$tmp/blocked.log" 2>&1 ) && { echo "build_test: a blocked report must fail the step"; stop_fake; exit 1; }
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" HATCHYARD_SCANS_KEY=k POLICY_BLOCK_ON=critical bash "$here/build.sh" candidate >> "$tmp/blocked.log" 2>&1 ) || { echo "build_test: a blocked image must still go to its change"; cat "$tmp/blocked.log"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "failure"' "$tmp/blocked.jsonl" || { echo "build_test: blocked state"; cat "$tmp/blocked.jsonl"; exit 1; }
grep -q 'Not deployed' "$tmp/blocked.jsonl" || { echo "build_test: blocked words"; cat "$tmp/blocked.jsonl"; exit 1; }
grep -q '"scan": "blocked"' "$tmp/blocked.jsonl" || { echo "build_test: the candidate must say blocked"; cat "$tmp/blocked.jsonl"; exit 1; }

# Policy none with the same image: passes, state warning, and the scan
# result carries the vulnerability list, most severe first.
start_fake "$tmp/none.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" POLICY_BLOCK_ON=none \
    HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_k-secret-3 \
    bash "$here/build.sh" report candidate notify > "$tmp/none.log" 2>&1 ) || { echo "build_test: policy none must pass"; cat "$tmp/none.log"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "warning"' "$tmp/none.jsonl" || { echo "build_test: policy none state"; exit 1; }
grep -q '"scan": "passed"' "$tmp/none.jsonl" || { echo "build_test: policy none candidate"; exit 1; }
grep -q '"vulnerabilities": \[{"id": "CVE-2026-00001", "package": "openssl", "installed": "3.3.0-r0", "fixed": "3.3.1-r0", "severity": "critical", "url": "", "target": "gitea.example/acme/site (alpine 3.20)"}, {"id": "CVE-2026-00002"' "$tmp/none.jsonl" \
  || { echo "build_test: the scan result lacks the vulnerability list"; cat "$tmp/none.jsonl"; exit 1; }

# No scan output: error, no deploy.
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted"
start_fake "$tmp/err.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 POLICY_BLOCK_ON=critical bash "$here/build.sh" report > /dev/null 2>&1 ) && { echo "build_test: a missing scan must fail"; stop_fake; exit 1; }
stop_fake
grep -q '"state": "error"' "$tmp/err.jsonl" || { echo "build_test: missing scan state"; cat "$tmp/err.jsonl"; exit 1; }

# A scanner that cannot run. Under none nothing blocks: the scan step goes
# on, report records verdict error with a warning, and the image goes on.
# Under critical the scan step stops the build.
mkdir -p "$tmp/fakebin"
printf '#!/bin/sh\necho "trivy: cannot reach the registry" >&2\nexit 1\n' > "$tmp/fakebin/trivy"
chmod +x "$tmp/fakebin/trivy"
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted" "$tmp/out/summary.json"
start_fake "$tmp/scanfail.jsonl"
( cd "$tmp" && env "${base[@]}" PATH="$tmp/fakebin:$PATH" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" POLICY_BLOCK_ON=none \
    HATCHYARD_REGISTRY_TOKEN_URL="http://127.0.0.1:$port/api/registry/build-tokens" HATCHYARD_SCANS_URL="http://127.0.0.1:$port/api/scans" HATCHYARD_SCANS_KEY=hy_k-secret-3 \
    bash "$here/build.sh" scan report candidate notify > "$tmp/scanfail.log" 2>&1 ) || { echo "build_test: under none a failed scan must not stop the build"; cat "$tmp/scanfail.log"; stop_fake; exit 1; }
stop_fake
grep -q 'goes on anyway' "$tmp/scanfail.log" || { echo "build_test: the failed scan is not said"; cat "$tmp/scanfail.log"; exit 1; }
grep -q '"state": "warning"' "$tmp/scanfail.jsonl" || { echo "build_test: failed scan under none state"; cat "$tmp/scanfail.jsonl"; exit 1; }
grep -q '"scan": "passed"' "$tmp/scanfail.jsonl" || { echo "build_test: failed scan under none must go on"; exit 1; }
grep -q '"verdict": "error"' "$tmp/scanfail.jsonl" || { echo "build_test: failed scan under none must post verdict error"; exit 1; }
rm -f "$tmp/out/trivy-image.json" "$tmp/out/status-posted" "$tmp/out/summary.json"
start_fake "$tmp/scanfail2.jsonl"
( cd "$tmp" && env "${base[@]}" PATH="$tmp/fakebin:$PATH" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 POLICY_BLOCK_ON=critical \
    HATCHYARD_REGISTRY_TOKEN_URL="http://127.0.0.1:$port/api/registry/build-tokens" HATCHYARD_SCANS_KEY=hy_k-secret-3 \
    bash "$here/build.sh" scan > "$tmp/scanfail2.log" 2>&1 ) && { echo "build_test: under critical a failed scan must stop the build"; stop_fake; exit 1; }
stop_fake
# A report whose scan could not run goes to its change as error under critical.
echo '{"verdict": "error", "blocking": false}' > "$tmp/out/summary.json"
start_fake "$tmp/verr.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" HATCHYARD_SCANS_KEY=k POLICY_BLOCK_ON=critical bash "$here/build.sh" candidate > /dev/null 2>&1 ) \
  || { echo "build_test: candidate failed for verdict error"; stop_fake; exit 1; }
stop_fake
grep -q '"scan": "error"' "$tmp/verr.jsonl" || { echo "build_test: verdict error under critical must go as error"; cat "$tmp/verr.jsonl"; exit 1; }
# A commit whose change a newer one replaced: the gateway answers 409 with
# reason replaced. That is a normal end: the step passes and the build's
# status says a newer version replaced this one, never an error.
echo '{"verdict": "clean", "blocking": false}' > "$tmp/out/summary.json"
echo success > "$tmp/out/status-posted"
FAKE_CANDIDATE_409=replaced start_fake "$tmp/replaced.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" HATCHYARD_SCANS_KEY=k POLICY_BLOCK_ON=critical \
    bash "$here/build.sh" candidate unposted-error > "$tmp/replaced.log" 2>&1 ) \
  || { echo "build_test: a replaced build must end cleanly"; cat "$tmp/replaced.log"; stop_fake; exit 1; }
stop_fake
grep -q 'A newer version replaced this one' "$tmp/replaced.jsonl" || { echo "build_test: the replaced status is not said"; cat "$tmp/replaced.jsonl"; exit 1; }
grep -q '"state": "success"' "$tmp/replaced.jsonl" || { echo "build_test: replaced state"; cat "$tmp/replaced.jsonl"; exit 1; }
grep -q '"state": "error"' "$tmp/replaced.jsonl" && { echo "build_test: a replaced build posted an error"; cat "$tmp/replaced.jsonl"; exit 1; }
# Other 409s (no change waits yet) still fail the step.
FAKE_CANDIDATE_409=waiting start_fake "$tmp/waiting.jsonl"
( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" GITEA_TOKEN=gt-secret-1 HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" HATCHYARD_SCANS_KEY=k POLICY_BLOCK_ON=critical \
    bash "$here/build.sh" candidate > "$tmp/waiting.log" 2>&1 ) \
  && { echo "build_test: a 409 without reason replaced must fail the step"; cat "$tmp/waiting.log"; stop_fake; exit 1; }
stop_fake
grep -q 'A newer version replaced this one' "$tmp/waiting.jsonl" && { echo "build_test: a waiting 409 said replaced"; exit 1; }
# A gateway that does not take the candidate fails the step.
( cd "$tmp" && env "${base[@]}" GITEA_URL=http://127.0.0.1:1 HATCHYARD_CANDIDATES_URL=http://127.0.0.1:1/x HATCHYARD_SCANS_KEY=k bash "$here/build.sh" candidate > /dev/null 2>&1 ) \
  && { echo "build_test: candidate must fail when the gateway is unreachable"; exit 1; }

# build-args: the checked-out Dockerfile goes to the gateway with the key; the
# answer's args land at the path as base64 lines, mode 0600, never under out/;
# the log has the gateway's lines and no value; the Jenkinsfile's kaniko loop
# turns each line back into exactly one argument, quotes, $, backticks and
# newlines kept.
mkdir -p "$tmp/src"
printf 'FROM alpine\nARG API_URL EMPTY\n' > "$tmp/src/Dockerfile"
printf 'Dockerfile' > "$tmp/out/dockerfile.txt"
bargs() { # <fake mode> <log>; runs build-args into $tmp/.bargs/args.txt
  rm -rf "$tmp/.bargs"
  FAKE_SETTINGS=$1 start_fake "$tmp/bargs-$1.jsonl"
  ( cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" HATCHYARD_SCANS_KEY=hy_k-secret-3 SETTINGS_WAIT=0 \
      bash "$here/build.sh" build-args .bargs/args.txt > "$2" 2>&1 )
  local rc=$?
  stop_fake
  return $rc
}
bargs plain "$tmp/bargs.log" || { echo "build_test: build-args failed"; cat "$tmp/bargs.log"; exit 1; }
for want in '== settings ==' 'The build gets these settings as build args: API_URL, EMPTY.' "STRIPE_KEY is a secret, so the build doesn't get it; your app reads it when it runs."; do
  grep -qxF "$want" "$tmp/bargs.log" || { echo "build_test: build-args log lacks: $want"; cat "$tmp/bargs.log"; exit 1; }
done
grep -qE 'api\.example|line two|rm -rf|hy_k-secret-3' "$tmp/bargs.log" && { echo "build_test: a value or the key is in the build-args log"; cat "$tmp/bargs.log"; exit 1; }
[ "$(stat -c %a "$tmp/.bargs/args.txt" 2>/dev/null || echo 600)" = 600 ] || { echo "build_test: args file mode"; exit 1; }
[ ! -e "$tmp/.bargs/settings-answer.json" ] && [ ! -e "$tmp/out/settings-request.json" ] || { echo "build_test: build-args left its request or answer behind"; exit 1; }
grep -rqE 'api\.example|line two' "$tmp/out" && { echo "build_test: a value reached out/, which is archived"; exit 1; }
python3 - "$tmp/bargs-plain.jsonl" <<'PYEOF' || exit 1
import json, sys
r = next(json.loads(l) for l in open(sys.argv[1]) if l.strip())
assert r["path"] == "/api/changes/build-settings" and r["auth"] == "Bearer hy_k-secret-3", r
assert r["body"] == {"repo": "Acme/Site", "commit": "a" * 40, "component": "", "dockerfile": "FROM alpine\nARG API_URL EMPTY\n"}, r["body"]
PYEOF
# The kaniko step's loop, taken from the Jenkinsfile itself (Groovy's \$ back to $).
python3 - "$here/Jenkinsfile" > "$tmp/loop.sh" <<'PYEOF' || { echo "build_test: no kaniko loop in the Jenkinsfile"; exit 1; }
import sys
lines = open(sys.argv[1]).read().splitlines()
start = next(i for i, l in enumerate(lines) if l.strip() == "set --")
end = next(i for i, l in enumerate(lines) if l.strip() == "done < .bargs/args.txt")
print("\n".join(l.strip().replace("\\$", "$") for l in lines[start:end + 1]))
print('for a in "$@"; do printf "%s\\0" "$a"; done')
PYEOF
( cd "$tmp" && sh "$tmp/loop.sh" > "$tmp/loop.out" ) || { echo "build_test: the kaniko loop failed"; exit 1; }
python3 - "$tmp/loop.out" <<'PYEOF' || exit 1
import sys
got = open(sys.argv[1], "rb").read().split(b"\0")[:-1]
want = [b"--build-arg=API_URL=https://api.example.com/v1?a=1&b=2 $HOME `id` \"q\" 'x'; rm -rf /\nline two\n", b"--build-arg=EMPTY="]
assert got == want, got
print("build_test: each build arg reaches kaniko as one argument")
PYEOF
bargs wait_once "$tmp/bargs-wait.log" || { echo "build_test: build-args must ask again while no change waits"; cat "$tmp/bargs-wait.log"; exit 1; }
[ "$(grep -c build-settings "$tmp/bargs-wait_once.jsonl")" = 2 ] || { echo "build_test: build-args did not ask again"; exit 1; }
bargs replaced "$tmp/bargs-repl.log" || { echo "build_test: a replaced build must go on without settings"; cat "$tmp/bargs-repl.log"; exit 1; }
[ -f "$tmp/.bargs/args.txt" ] && [ ! -s "$tmp/.bargs/args.txt" ] || { echo "build_test: a replaced build must get an empty args file"; exit 1; }
bargs badname "$tmp/bargs-bad.log" && { echo "build_test: a bad arg name was taken"; exit 1; }
[ ! -e "$tmp/.bargs/args.txt" ] || { echo "build_test: a bad answer left an args file"; exit 1; }
( cd "$tmp" && env "${base[@]}" GITEA_URL=https://gitea.example HATCHYARD_CANDIDATES_URL=http://127.0.0.1:1/api/changes/candidates HATCHYARD_SCANS_KEY=k \
    bash "$here/build.sh" build-args out/args.txt > /dev/null 2>&1 ) && { echo "build_test: build args under out/ were taken"; exit 1; }
rm -rf "$tmp/src" "$tmp/.bargs" "$tmp/out/dockerfile.txt"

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

# Application names: a repository called gitea still gets <org>-gitea, never the platform's gitea.
[ "$(python3 "$here/pipeline.py" appname yard/gitea | tr -d '\r')" = "yard-gitea" ] || { echo "build_test: appname"; exit 1; }
[ "$(python3 "$here/pipeline.py" appname Acme/My_Repo.x web | tr -d '\r')" = "acme-my--u-repo--d-x-web" ] || { echo "build_test: appname with _ and ."; exit 1; }
long=$(python3 "$here/pipeline.py" appname Acme/$(printf 'r%.0s' {1..70}) | tr -d '\r')
[ ${#long} -le 63 ] && [ "$long" = "$(python3 "$here/pipeline.py" appname Acme/$(printf 'r%.0s' {1..70}) | tr -d '\r')" ] || { echo "build_test: long appname"; exit 1; }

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

# N1: candidate splits name and tag at the last colon after the last slash, never
# the first colon: the registry host may have a :port. An image without a digest is refused.
echo '{"verdict": "clean", "blocking": false}' > "$tmp/out/summary.json"
for r in "reg.example:5000/acme/site@sha256:$(printf '0%.0s' {1..64})" "reg.example:5000/acme/site:$sha@sha256:$(printf '1%.0s' {1..64})" "gitea.example/acme/site@sha256:$(printf '2%.0s' {1..64})"; do
  echo "$r" > "$tmp/out/image-ref.txt"
  rm -f "$tmp/cand.jsonl"
  start_fake "$tmp/cand.jsonl"
  ( cd "$tmp" && env "${base[@]}" GITEA_URL="http://127.0.0.1:$port" HATCHYARD_CANDIDATES_URL="http://127.0.0.1:$port/api/changes/candidates" HATCHYARD_SCANS_KEY=k \
      bash "$here/build.sh" candidate > "$tmp/cand.log" 2>&1 ) || { echo "build_test: candidate failed for ref $r"; cat "$tmp/cand.log"; stop_fake; exit 1; }
  stop_fake
  python3 - "$tmp/cand.jsonl" "$r" <<'PYEOF' || exit 1
import json, sys
ref = sys.argv[2]
want, _, digest = ref.partition("@")
if want.rsplit("/", 1)[-1].count(":"):
    want = want.rsplit(":", 1)[0]
reqs = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
c = next(r for r in reqs if r["path"] == "/api/changes/candidates")
b = c["body"] if isinstance(c["body"], dict) else json.loads(c["body"])
assert b["candidates"][0]["image"] == want and b["candidates"][0]["digest"] == digest, (want, b)
print("build_test: candidate image name ok for", ref[:40])
PYEOF
done
echo "reg.example:5000/acme/site:$sha" > "$tmp/out/image-ref.txt"
( cd "$tmp" && env "${base[@]}" GITEA_URL=http://127.0.0.1:1 HATCHYARD_CANDIDATES_URL=http://127.0.0.1:1/x HATCHYARD_SCANS_KEY=k bash "$here/build.sh" candidate > /dev/null 2>&1 ) \
  && { echo "build_test: an image without a digest must be refused"; exit 1; }
rm -f "$chk/src/.hatchyard/pipeline.yaml"

for f in "$here"/*.sh; do bash -n "$f" || { echo "build_test: $f does not parse"; exit 1; }; done
python3 -c 'import yaml' 2>/dev/null && python3 -c 'import yaml,sys; yaml.safe_load(open(sys.argv[1]))' "$here/kaniko-pod.yaml" || true
rm -rf "$tmp"
echo "build_test: ok"
