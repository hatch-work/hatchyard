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
        s, status = run(self.out)
        self.assertEqual(s["verdict"], "error")
        self.assertEqual(status.split("\t")[0], "error")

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


if __name__ == "__main__":
    unittest.main()
