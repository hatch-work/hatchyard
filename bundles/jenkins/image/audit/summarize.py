"""Hatchyard audit: turn the scanners' JSON into one verdict and the scan result
the gateway stores.

Reads out/gitleaks.json, out/trivy.json and out/semgrep.json (or, with
SUMMARIZE_MODE=image, out/trivy-image.json for the built image), writes
out/summary.json in the shape of the gateway's POST /api/scans and
out/report.md for people, and prints "<state>\t<description>" for the Gitea
commit status.

Only the install's policy decides what blocks (POLICY_BLOCK_ON):
  critical  a secret in the code, or a CRITICAL vulnerability (default)
  high      the above, or a HIGH vulnerability
  none      nothing blocks; findings are reported
Secrets always count as critical. Fixability is shown, never decisive.
"""
import json
import os
import sys

out = sys.argv[1]
mode = os.environ.get("SUMMARIZE_MODE", "source")
policy = os.environ.get("POLICY_BLOCK_ON", "critical").strip().lower()
if policy not in ("critical", "high", "none"):
    print(f"summarize: POLICY_BLOCK_ON must be critical, high or none, not {policy!r}", file=sys.stderr)
    sys.exit(2)

MAX_FINDINGS = 200


def load(name, default):
    path = os.path.join(out, name)
    if not os.path.exists(path) or os.path.getsize(path) == 0:
        return default
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def rel(path):
    path = path.replace("\\", "/")
    for prefix in ("src/", "./src/"):
        if path.startswith(prefix):
            return path[len(prefix):]
    return path


def plural(n, one, many=None):
    return f"{n} {one if n == 1 else (many or one + 's')}"


if mode == "image":
    secrets = []
    trivy = load("trivy-image.json", {}) or {}
    semgrep = {}
    scanners_ran = os.path.exists(os.path.join(out, "trivy-image.json"))
    semgrep_ran = False
else:
    secrets = load("gitleaks.json", []) or []
    trivy = load("trivy.json", {}) or {}
    semgrep = load("semgrep.json", {}) or {}
    scanners_ran = all(os.path.exists(os.path.join(out, n)) for n in ("gitleaks.json", "trivy.json"))
    semgrep_ran = os.path.exists(os.path.join(out, "semgrep.json")) and os.path.getsize(os.path.join(out, "semgrep.json")) > 0

critical, high, other, misconfig = [], [], [], []
for result in trivy.get("Results", []) or []:
    target = result.get("Target", "")
    for v in result.get("Vulnerabilities", []) or []:
        row = (target, v.get("PkgName", ""), v.get("InstalledVersion", ""), v.get("FixedVersion", ""), v.get("VulnerabilityID", ""), v.get("Severity", ""))
        sev = v.get("Severity", "")
        if sev == "CRITICAL":
            critical.append(row)
        elif sev == "HIGH":
            high.append(row)
        else:
            other.append(row)
    for m in result.get("Misconfigurations", []) or []:
        if m.get("Status", "FAIL") == "FAIL":
            misconfig.append((target, m.get("ID", ""), m.get("Severity", ""), m.get("Title", "")))

code_findings = semgrep.get("results", []) or []
errors = [r for r in code_findings if (r.get("extra", {}).get("severity") or "").upper() == "ERROR"]
warnings = [r for r in code_findings if (r.get("extra", {}).get("severity") or "").upper() == "WARNING"]
critical_fixed = [r for r in critical if r[3]]

# What blocks under this policy.
blocking_reasons = []
if policy in ("critical", "high"):
    if secrets:
        blocking_reasons.append(plural(len(secrets), "secret") + " in the code")
    if critical:
        blocking_reasons.append(plural(len(critical), "critical vulnerability", "critical vulnerabilities"))
if policy == "high" and high:
    blocking_reasons.append(plural(len(high), "high vulnerability", "high vulnerabilities"))
blocking = bool(blocking_reasons)
has_findings = bool(secrets or critical or high or misconfig or errors or warnings)

if not scanners_ran:
    verdict, state, desc = "error", "error", "Hatchyard could not finish checking this version"
elif blocking:
    verdict, state = "blocked", "failure"
    desc = "Not deployed: " + " and ".join(blocking_reasons) + ". Fix them and push again"
elif has_findings:
    verdict, state = "findings", "warning"
    bits = []
    if secrets:
        bits.append(plural(len(secrets), "secret"))
    if critical or high:
        bits.append(plural(len(critical) + len(high), "vulnerability", "vulnerabilities"))
    if misconfig:
        bits.append(plural(len(misconfig), "config check"))
    if errors or warnings:
        bits.append(plural(len(errors) + len(warnings), "code finding"))
    desc = "This version can go live; found " + ", ".join(bits) + " to review"
else:
    verdict, state, desc = "clean", "success", "No secrets, no known vulnerabilities"

# Findings in words a person can act on. Never the secret value: gitleaks
# runs with --redact and neither Match nor Secret is copied.
findings = []
for s in secrets:
    findings.append({"scanner": "gitleaks", "severity": "critical", "title": f"Secret in the code ({s.get('RuleID', '')})",
                     "location": f"{rel(s.get('File', ''))}:{s.get('StartLine') or 0}",
                     "fix": "Remove the value from the code, rotate it where it was issued, and read it from a secret or an environment variable instead"})
for sev_name, rows in (("critical", critical), ("high", high)):
    for t, pkg, inst, fixed, vid, sev in rows:
        findings.append({"scanner": "trivy", "severity": sev_name, "title": f"{pkg} {inst}: {vid}", "location": t,
                         "fix": f"Update {pkg} to {fixed}" if fixed else "There is no fix yet; watch the advisory or replace the package"})
for t, mid, sev, title in misconfig:
    findings.append({"scanner": "trivy", "severity": (sev or "medium").lower(), "title": f"{mid}: {title}", "location": t, "fix": "See the Dockerfile and config checks in the report"})
for r in errors + warnings:
    msg = (r.get("extra", {}).get("message") or "").strip().split("\n")[0][:160]
    findings.append({"scanner": "semgrep", "severity": (r.get("extra", {}).get("severity") or "warning").lower(),
                     "title": f"{r.get('check_id', '')}: {msg}", "location": f"{rel(r.get('path', ''))}:{r.get('start', {}).get('line', '?')}", "fix": ""})

summary = {
    "repo": os.environ.get("REPO_FULL_NAME", ""),
    "commit": os.environ.get("SHA", ""),
    "verdict": verdict,
    "blocking": blocking,
    "summary": {"secrets": len(secrets), "critical_fixed": len(critical_fixed), "high": len(high) + (len(critical) - len(critical_fixed)),
                "misconfig": len(misconfig), "code_errors": len(errors), "code_warnings": len(warnings)},
    "report_url": os.environ.get("BUILD_URL", ""),
    "findings": findings[:MAX_FINDINGS],
}
if os.environ.get("IMAGE_REF"):
    summary["image"] = os.environ["IMAGE_REF"]
with open(os.path.join(out, "summary.json"), "w", encoding="utf-8") as f:
    json.dump(summary, f, indent=2)

lines = [f"# Hatchyard audit: {desc}", "", f"Policy: block on {policy}. Scanners ran: {'yes' if scanners_ran else 'no'}" + ("" if mode == "image" or semgrep_ran else "; semgrep did not run"), ""]
lines.append(f"## Secrets ({len(secrets)})")
for s in secrets[:50]:
    lines.append(f"- {rel(s.get('File', ''))}:{s.get('StartLine', '?')}: {s.get('RuleID', '')} ({s.get('Description', '')})")
lines += ["", f"## Critical vulnerabilities ({len(critical)})"]
for t, pkg, inst, fixed, vid, sev in critical[:100]:
    lines.append(f"- {t}: {pkg} {inst} ({vid}{', fix ' + fixed if fixed else ', no fix yet'})")
lines += ["", f"## High vulnerabilities ({len(high)})"]
for t, pkg, inst, fixed, vid, sev in high[:100]:
    lines.append(f"- {t}: {pkg} {inst} ({vid}{', fix ' + fixed if fixed else ', no fix yet'})")
lines += ["", f"## Dockerfile and config checks ({len(misconfig)})"]
for t, mid, sev, title in misconfig[:50]:
    lines.append(f"- {t}: {mid} ({sev}) {title}")
lines += ["", f"## Code findings, report only ({len(errors)} error, {len(warnings)} warning)"]
for r in (errors + warnings)[:200]:
    msg = (r.get("extra", {}).get("message") or "").strip().split("\n")[0][:160]
    lines.append(f"- {rel(r.get('path', ''))}:{r.get('start', {}).get('line', '?')}: {r.get('check_id', '')}: {msg}")
with open(os.path.join(out, "report.md"), "w", encoding="utf-8") as f:
    f.write("\n".join(lines) + "\n")

print(f"{state}\t{desc}")
