package console

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func TestVulnCounts(t *testing.T) {
	sc := gateway.Scan{Vulns: []gateway.Vuln{{Severity: "critical"}, {Severity: "HIGH"}, {Severity: "high"}, {Severity: "low"}, {Severity: "odd"}}}
	got := vulnCounts(sc)
	want := vulnTally{Critical: 1, High: 2, Low: 1, Unknown: 1, Total: 5, Exact: true, Known: true}
	if got != want || got.TotalText() != "5" || got.Breakdown() != "1 critical · 2 high · 1 low · 1 unrated" {
		t.Fatalf("counts %+v %q %q", got, got.TotalText(), got.Breakdown())
	}
	if c := vulnCounts(gateway.Scan{}); c.Known || c.TotalText() != "—" {
		t.Errorf("a scan with no list: %+v %q", c, c.TotalText())
	}
	if c := vulnCounts(gateway.Scan{Vulns: []gateway.Vuln{}}); !c.Known || c.TotalText() != "0" {
		t.Errorf("an empty list: %+v %q", c, c.TotalText())
	}
	if c := vulnCounts(gateway.Scan{Vulns: make([]gateway.Vuln, 500), VulnsTruncated: true}); c.Exact || c.TotalText() != "500+" {
		t.Errorf("a cut list: %+v %q", c, c.TotalText())
	}
}

func TestAdvisoryURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://advisories.example.com/CVE-2026-1234": "https://advisories.example.com/CVE-2026-1234",
		"http://advisories.example.com/CVE-2026-1234":  "",
		"javascript:alert(1)":                          "",
		"https://user:pw@advisories.example.com/x":     "",
		"https:///no-host":                             "",
		"https:opaque":                                 "",
		"":                                             "",
	} {
		if got := advisoryURL(raw); got != want {
			t.Errorf("advisoryURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

// The scans page shows each repository's vulnerabilities, neutrally: a
// count that opens the list, links only to https advisories, "—" for an
// older scan, "+" for a cut list, and no deploy note unless the customer's
// policy stopped one.
func TestScansPageVulnerabilities(t *testing.T) {
	e, a, g, id := keysSetup(t)
	now := e.clock.Now()
	many := make([]gateway.Vuln, 500)
	for i := range many {
		many[i] = gateway.Vuln{ID: fmt.Sprintf("CVE-2026-%04d", i), Package: "libfoo", Installed: "1.0", Severity: "medium"}
	}
	g.scans = []gateway.Scan{
		{Repo: "acme/site", Commit: strings.Repeat("a", 40), Verdict: "findings", ReceivedAt: now, Vulns: []gateway.Vuln{
			{ID: "CVE-2026-1111", Package: "openssl", Installed: "3.0.1", Fixed: "3.0.9", Severity: "critical", URL: "https://advisories.example.com/CVE-2026-1111", Target: "registry.example.com/acme/site:1"},
			{ID: "CVE-2026-2222", Package: "<b>evil</b>", Installed: "1.2", Severity: "high", URL: "javascript:alert(1)"},
			{ID: "GHSA-aaaa-bbbb-cccc", Package: "left-pad", Installed: "0.1", Severity: "low", URL: "http://advisories.example.com/GHSA-aaaa-bbbb-cccc"},
		}},
		{Repo: "acme/old", Commit: strings.Repeat("b", 40), Verdict: "clean", ReceivedAt: now},
		{Repo: "acme/big", Commit: strings.Repeat("c", 40), Verdict: "findings", ReceivedAt: now, Vulns: many, VulnsTruncated: true},
		{Repo: "acme/broke", Commit: strings.Repeat("d", 40), Verdict: "error", ReceivedAt: now},
	}
	body := a.do("GET", "/installs/"+id+"/scans", nil).Body.String()
	for _, want := range []string{
		"Vulnerabilities", "You decide what to act on.",
		`data-vulns="3"`, "1 critical · 1 high · 1 low", `<details class="vuln-list">`,
		`<a href="https://advisories.example.com/CVE-2026-1111" rel="noopener noreferrer" target="_blank">CVE-2026-1111</a>`,
		"<td>CVE-2026-2222</td>", "<td>GHSA-aaaa-bbbb-cccc</td>",
		"&lt;b&gt;evil&lt;/b&gt;", `<span class="sub">registry.example.com/acme/site:1</span>`,
		"<code>3.0.9</code>", "No fix yet",
		`data-vulns="—"`, `data-vulns="500&#43;"`, "<strong>500&#43;</strong>", "these are the first 500",
		"Scan did not finish", `<span class="pill pill-neutral">Findings</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scans page lacks %q", want)
		}
	}
	for _, never := range []string{"<b>evil</b>", "javascript:", `href="http://`, "stopped the deploy", "pill-bad", "pill-warn"} {
		if strings.Contains(body, never) {
			t.Errorf("scans page has %q", never)
		}
	}

	// Only a scan the customer's policy used to stop a deploy says so.
	g.scans = []gateway.Scan{{Repo: "acme/site", Commit: strings.Repeat("a", 40), Verdict: "blocked", Blocking: true, ReceivedAt: now, Vulns: []gateway.Vuln{}}}
	body = a.do("GET", "/installs/"+id+"/scans", nil).Body.String()
	for _, want := range []string{"stopped the deploy", `<span class="pill pill-warn">Blocked</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("blocking scan lacks %q", want)
		}
	}
}

// The overview's Latest scan card shows the newest scan across the
// workspaces, its vulnerabilities by kind, and a link to all scans; with no
// scan it is not drawn.
func TestOverviewLatestScan(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	alpha.scans = append(alpha.scans, gateway.Scan{Repo: "yard/alpha-new", Commit: strings.Repeat("9", 40), Verdict: "findings", ReceivedAt: now.Add(-time.Minute),
		Summary: gateway.ScanSummary{Secrets: 1, Misconfig: 4, CodeErrors: 2, CodeWarnings: 6},
		Vulns:   []gateway.Vuln{{ID: "CVE-2026-1", Severity: "critical"}, {ID: "CVE-2026-2", Severity: "high"}, {ID: "CVE-2026-3", Severity: "high"}, {ID: "CVE-2026-4", Severity: "medium"}, {ID: "CVE-2026-5", Severity: "low"}}})
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.80")
	a.mustSignIn("lead@example.test", "the lead's long password")
	alphaID := a.mustAddInstall("Alpha", alpha.URL(), gwKeyA)

	body := a.do("GET", "/workspaces", nil).Body.String()
	for _, want := range []string{
		`<h2 id="h-scan">Latest scan</h2>`, "yard/alpha-new", `<strong class="scan-total">5</strong>`,
		"<dt>Secrets</dt><dd class=\"num\">1</dd>", "<dt>Critical</dt><dd class=\"num\">1</dd>", "<dt>High</dt><dd class=\"num\">2</dd>",
		"<dt>Medium</dt><dd class=\"num\">1</dd>", "<dt>Low</dt><dd class=\"num\">1</dd>", "<dt>Misconfig</dt><dd class=\"num\">4</dd>",
		"<dt>Code errors</dt><dd class=\"num\">2</dd>", "<dt>Code warnings</dt><dd class=\"num\">6</dd>",
		`<a class="see-all" href="/installs/` + alphaID + `/scans">See all scans</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the overview lacks %q", want)
		}
	}

	// No scans anywhere: no card.
	e2 := newInstallEnv(t)
	bravo := stackFixture(t, gwKeyB, "b0000000000000000000000000000002", "bravo", e2.clock.Now())
	bravo.scans = nil
	e2.addAccount("lead@example.test", "the lead's long password", false)
	b := e2.browser("192.0.2.81")
	b.mustSignIn("lead@example.test", "the lead's long password")
	b.mustAddInstall("Bravo", bravo.URL(), gwKeyB)
	if body := b.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, "Latest scan") || !strings.Contains(body, "Workspaces") {
		t.Error("the overview draws a Latest scan card with no scans")
	}
}
