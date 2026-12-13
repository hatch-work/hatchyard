"""Tests for summarize.py: the verdict under each policy and the summary.json
the gateway's POST /api/scans accepts.

Run: python3 -I summarize_test.py
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))


def run(out, env=None):
    e = {"REPO_FULL_NAME": "acme/site", "SHA": "a" * 40, "BUILD_URL": "https://ci/job/audit/7/", "POLICY_BLOCK_ON": "critical", **(env or {})}
    p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "summarize.py"), out], env={**os.environ, **e}, capture_output=True, text=True)
    if p.returncode != 0:
        raise AssertionError(p.stderr)
    with open(os.path.join(out, "summary.json"), encoding="utf-8") as f:
        return json.load(f), p.stdout.strip()


class SummaryTest(unittest.TestCase):
    def setUp(self):
        self.out = tempfile.mkdtemp()
        for n in ("gitleaks.json", "trivy.json"):
            shutil.copy(os.path.join(HERE, "testdata", "summary", n), self.out)

    def tearDown(self):
        shutil.rmtree(self.out, ignore_errors=True)

    def test_scan_body_shape(self):
        s, status = run(self.out)
        self.assertEqual(s["repo"], "acme/site")
        self.assertEqual(s["commit"], "a" * 40)
        self.assertEqual(s["report_url"], "https://ci/job/audit/7/")
        self.assertEqual(s["verdict"], "blocked")
        self.assertTrue(s["blocking"])
        self.assertEqual(s["summary"]["secrets"], 2)
        self.assertEqual(s["summary"]["critical_fixed"], 1)
        self.assertIn("high", s["summary"])
        self.assertIn("code_warnings", s["summary"])
        first = s["findings"][0]
        self.assertEqual(first["scanner"], "gitleaks")
        self.assertEqual(first["severity"], "critical")
        self.assertEqual(first["location"], "api/cmd/server/config.go:14")
        self.assertIn("generic-api-key", first["title"])
        self.assertTrue(first["fix"])
        pkg = [f for f in s["findings"] if f["scanner"] == "trivy"][0]
        self.assertIn("github.com/jackc/pgx/v5", pkg["title"])
        self.assertIn("5.9.0", pkg["fix"])
        # The status line for Gitea: state and words.
        state, desc = status.split("\t", 1)
        self.assertEqual(state, "failure")
        self.assertIn("Not deployed", desc)
        # The secret value never leaves gitleaks: neither raw field is copied.
        self.assertNotIn('"Secret"', json.dumps(s))
        self.assertNotIn('"Match"', json.dumps(s))
        self.assertNotIn("AKIA", json.dumps(s))

    def test_policy_none_never_blocks(self):
        s, status = run(self.out, {"POLICY_BLOCK_ON": "none"})
        self.assertEqual(s["verdict"], "findings")
        self.assertFalse(s["blocking"])
        self.assertEqual(status.split("\t")[0], "warning")
        self.assertIn("can go live", status)

    def test_policy_high_blocks_on_high_too(self):
        with open(os.path.join(self.out, "gitleaks.json"), "w", encoding="utf-8") as f:
            json.dump([], f)
        with open(os.path.join(self.out, "trivy.json"), "w", encoding="utf-8") as f:
            json.dump({"Results": [{"Target": "go.mod", "Vulnerabilities": [{"PkgName": "x", "InstalledVersion": "1", "FixedVersion": "", "VulnerabilityID": "CVE-1", "Severity": "HIGH"}]}]}, f)
        s, _ = run(self.out, {"POLICY_BLOCK_ON": "critical"})
        self.assertEqual(s["verdict"], "findings")
        s, _ = run(self.out, {"POLICY_BLOCK_ON": "high"})
        self.assertEqual(s["verdict"], "blocked")
        self.assertTrue(s["blocking"])
        self.assertIn("no fix yet", json.dumps(s["findings"]))

    def test_clean(self):
        for n in ("gitleaks.json", "trivy.json"):
            with open(os.path.join(self.out, n), "w", encoding="utf-8") as f:
                f.write("[]" if n == "gitleaks.json" else "{}")
        s, status = run(self.out)
        self.assertEqual(s["verdict"], "clean")
        self.assertEqual(s["findings"], [])
        self.assertEqual(status.split("\t")[0], "success")

    def test_scanner_missing_is_error(self):
        os.remove(os.path.join(self.out, "trivy.json"))
        for policy in ("critical", "high"):
            s, status = run(self.out, {"POLICY_BLOCK_ON": policy})
            self.assertEqual(s["verdict"], "error")
            self.assertEqual(status.split("\t")[0], "error")

    def test_scanner_missing_under_none_goes_live(self):
        os.remove(os.path.join(self.out, "trivy.json"))
        s, status = run(self.out, {"POLICY_BLOCK_ON": "none"})
        self.assertEqual(s["verdict"], "error")
        self.assertFalse(s["blocking"])
        state, desc = status.split("\t", 1)
        self.assertEqual(state, "warning")
        self.assertIn("could not finish", desc)
        self.assertIn("goes live", desc)

    def test_caps(self):
        with open(os.path.join(self.out, "gitleaks.json"), "w", encoding="utf-8") as f:
            json.dump([{"File": "src/x.go", "StartLine": i, "RuleID": "r"} for i in range(300)], f)
        s, _ = run(self.out)
        self.assertEqual(s["summary"]["secrets"], 300)
        self.assertLessEqual(len(s["findings"]), 200)

    def test_bad_policy_value_is_an_error(self):
        p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "summarize.py"), self.out], env={**os.environ, "POLICY_BLOCK_ON": "maybe", "REPO_FULL_NAME": "a/b", "SHA": "a" * 40}, capture_output=True, text=True)
        self.assertNotEqual(p.returncode, 0)
        self.assertIn("POLICY_BLOCK_ON", p.stderr)

    def test_image_scan_mode(self):
        with open(os.path.join(self.out, "trivy-image.json"), "w", encoding="utf-8") as f:
            json.dump({"Results": [{"Target": "img", "Vulnerabilities": [{"PkgName": "openssl", "InstalledVersion": "1", "FixedVersion": "2", "VulnerabilityID": "CVE-2", "Severity": "CRITICAL"}]}]}, f)
        s, status = run(self.out, {"IMAGE_REF": "gitea.example/acme/site@sha256:" + "0" * 64, "SUMMARIZE_MODE": "image"})
        self.assertEqual(s["image"], "gitea.example/acme/site@sha256:" + "0" * 64)
        self.assertEqual(s["verdict"], "blocked")
        self.assertEqual(s["summary"]["critical_fixed"], 1)
        self.assertEqual(s["summary"]["secrets"], 0)
        self.assertEqual(status.split("\t")[0], "failure")

    def test_default_policy_is_none(self):
        e = {k: v for k, v in os.environ.items() if k != "POLICY_BLOCK_ON"}
        e.update({"REPO_FULL_NAME": "acme/site", "SHA": "a" * 40})
        p = subprocess.run([sys.executable, "-I", os.path.join(HERE, "summarize.py"), self.out], env=e, capture_output=True, text=True)
        self.assertEqual(p.returncode, 0, p.stderr)
        with open(os.path.join(self.out, "summary.json"), encoding="utf-8") as f:
            s = json.load(f)
        self.assertEqual(s["verdict"], "findings")
        self.assertFalse(s["blocking"])

    def write_trivy(self, results, name="trivy.json"):
        with open(os.path.join(self.out, name), "w", encoding="utf-8") as f:
            json.dump({"Results": results}, f)

    def test_vulnerability_list(self):
        self.write_trivy([
            {"Target": "img (alpine 3.20)", "Vulnerabilities": [
                {"VulnerabilityID": "CVE-2026-0004", "PkgName": "musl", "InstalledVersion": "1.2.5", "Severity": "MEDIUM", "PrimaryURL": "http://insecure.example.test/x"},
                {"VulnerabilityID": "CVE-2026-0001", "PkgName": "libcrypto3", "InstalledVersion": "3.3.2-r0", "FixedVersion": "3.3.2-r1", "Severity": "CRITICAL",
                 "PrimaryURL": "https://avd.aquasec.com/nvd/cve-2026-0001", "Description": "long text not kept"},
                {"VulnerabilityID": "CVE-2026-0005", "PkgName": "zlib", "InstalledVersion": "1" * 300, "Severity": "LOW"},
                {"VulnerabilityID": "CVE-2026-0006", "PkgName": "x", "InstalledVersion": "1", "Severity": "WEIRD"},
            ]},
        ], name="trivy-image.json")
        s, _ = run(self.out, {"SUMMARIZE_MODE": "image", "POLICY_BLOCK_ON": "none"})
        v = s["vulnerabilities"]
        self.assertEqual([x["id"] for x in v], ["CVE-2026-0001", "CVE-2026-0004", "CVE-2026-0005", "CVE-2026-0006"])
        self.assertEqual(v[0], {"id": "CVE-2026-0001", "package": "libcrypto3", "installed": "3.3.2-r0", "fixed": "3.3.2-r1", "severity": "critical",
                                "url": "https://avd.aquasec.com/nvd/cve-2026-0001", "target": "img (alpine 3.20)"})
        self.assertEqual(v[1]["url"], "")
        self.assertEqual(v[1]["fixed"], "")
        self.assertEqual(len(v[2]["installed"]), 200)
        self.assertEqual(v[3]["severity"], "unknown")
        self.assertFalse(s["vulnerabilities_truncated"])
        self.assertEqual({k: s["summary"][k] for k in ("critical", "critical_fixed", "high", "medium", "low", "unknown", "vulnerabilities")},
                         {"critical": 1, "critical_fixed": 1, "high": 0, "medium": 1, "low": 1, "unknown": 1, "vulnerabilities": 4})

    def test_high_does_not_count_critical_without_a_fix(self):
        self.write_trivy([{"Target": "go.mod", "Vulnerabilities": [
            {"VulnerabilityID": "CVE-1", "PkgName": "a", "InstalledVersion": "1", "Severity": "CRITICAL"},
            {"VulnerabilityID": "CVE-2", "PkgName": "b", "InstalledVersion": "1", "FixedVersion": "2", "Severity": "CRITICAL"},
            {"VulnerabilityID": "CVE-3", "PkgName": "c", "InstalledVersion": "1", "Severity": "HIGH"}]}])
        s, _ = run(self.out, {"POLICY_BLOCK_ON": "none"})
        self.assertEqual((s["summary"]["critical"], s["summary"]["critical_fixed"], s["summary"]["high"], s["summary"]["vulnerabilities"]), (2, 1, 1, 3))

    def test_medium_and_low_leave_the_verdict_alone(self):
        with open(os.path.join(self.out, "gitleaks.json"), "w", encoding="utf-8") as f:
            json.dump([], f)
        self.write_trivy([{"Target": "go.mod", "Vulnerabilities": [{"VulnerabilityID": "CVE-1", "PkgName": "x", "InstalledVersion": "1", "Severity": "MEDIUM"}],
                           "Misconfigurations": [{"ID": "DS-0001", "Severity": "LOW", "Status": "FAIL", "Title": "low check"}]}])
        s, status = run(self.out, {"POLICY_BLOCK_ON": "high"})
        self.assertEqual(s["verdict"], "clean")
        self.assertEqual(s["summary"]["misconfig"], 0)
        self.assertEqual(s["summary"]["medium"], 1)
        self.assertEqual(len(s["vulnerabilities"]), 1)
        self.assertEqual(status.split("\t")[0], "success")

    def test_vulnerability_cap(self):
        self.write_trivy([{"Target": "go.mod", "Vulnerabilities": [
            {"VulnerabilityID": "CVE-2026-%04d" % i, "PkgName": "p", "InstalledVersion": "1", "Severity": "CRITICAL" if i % 100 == 0 else "LOW"} for i in range(600)]}])
        s, _ = run(self.out, {"POLICY_BLOCK_ON": "none"})
        self.assertEqual(len(s["vulnerabilities"]), 500)
        self.assertTrue(s["vulnerabilities_truncated"])
        self.assertEqual([x["severity"] for x in s["vulnerabilities"][:7]], ["critical"] * 6 + ["low"])
        self.assertEqual(s["summary"]["vulnerabilities"], 600)

    def test_secrets_are_never_listed(self):
        s, _ = run(self.out)
        text = json.dumps(s["vulnerabilities"])
        self.assertNotIn("gitleaks", text)
        self.assertNotIn("config.go", text)
        self.assertEqual(s["summary"]["secrets"], 2)

    def test_no_list_when_the_scanner_did_not_run(self):
        os.remove(os.path.join(self.out, "trivy.json"))
        s, _ = run(self.out)
        self.assertNotIn("vulnerabilities", s)


if __name__ == "__main__":
    unittest.main()
