package console

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The counts come from the scan summary, never from a list; an older scan
// that did not look for vulnerabilities is not known, and a new one with
// none is 0.
func TestVulnCounts(t *testing.T) {
	sum := gateway.ScanSummary{Critical: 1, High: 2, Medium: 3, Low: 4, Unknown: 1, Vulnerabilities: 11}
	got := vulnCounts(gateway.Scan{VulnerabilitiesKnown: true, Summary: sum, Vulnerabilities: make([]gateway.Vulnerability, 2)})
	want := vulnTally{Critical: 1, High: 2, Medium: 3, Low: 4, Unknown: 1, Total: 11, Known: true}
	if got != want || got.TotalText() != "11" || got.Breakdown() != "1 critical · 2 high · 3 medium · 4 low · 1 unrated" {
		t.Fatalf("counts %+v %q %q", got, got.TotalText(), got.Breakdown())
	}
	if c := vulnCounts(gateway.Scan{Summary: sum}); c.Known || c.TotalText() != "—" || c.Breakdown() != "" {
		t.Errorf("an older scan: %+v %q", c, c.TotalText())
	}
	if c := vulnCounts(gateway.Scan{VulnerabilitiesKnown: true}); !c.Known || c.TotalText() != "0" {
		t.Errorf("a scan with none: %+v %q", c, c.TotalText())
	}
	// The overview keeps the counts in its cached read.
	raw, _ := json.Marshal(snapScan{Vulns: want})
	var back snapScan
	if err := json.Unmarshal(raw, &back); err != nil || back.Vulns != want {
		t.Errorf("cached counts %+v, %v", back.Vulns, err)
	}
	raw, _ = json.Marshal(snapScan{Vulns: vulnTally{Known: true}})
	back = snapScan{}
	if err := json.Unmarshal(raw, &back); err != nil || !back.Vulns.Known || back.Vulns.TotalText() != "0" {
		t.Errorf("cached zero %+v, %v", back.Vulns, err)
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

// The scans page lists counts from each scan's summary, neutrally: "—" for
// an older scan, 0 for none, and a link to the repository's own list when
// there are some. No deploy note unless the customer's policy stopped one.
func TestScansPageCounts(t *testing.T) {
	e, a, g, id := keysSetup(t)
	now := e.clock.Now()
	g.scans = []gateway.Scan{
		{Repo: "acme/site", Commit: strings.Repeat("a", 40), Verdict: "findings", ReceivedAt: now, VulnerabilitiesKnown: true,
			Summary: gateway.ScanSummary{Critical: 1, High: 1, Low: 1, Vulnerabilities: 3}, Vulnerabilities: []gateway.Vulnerability{{ID: "CVE-2026-1111"}}},
		{Repo: "acme/old", Commit: strings.Repeat("b", 40), Verdict: "clean", ReceivedAt: now, Summary: gateway.ScanSummary{High: 2}},
		{Repo: "acme/none", Commit: strings.Repeat("c", 40), Verdict: "clean", ReceivedAt: now, VulnerabilitiesKnown: true},
		{Repo: "acme/broke", Commit: strings.Repeat("d", 40), Verdict: "error", ReceivedAt: now},
	}
	body := a.do("GET", "/installs/"+id+"/scans", nil).Body.String()
	for _, want := range []string{
		"Vulnerabilities", "You decide what to act on.",
		`data-vulns="3"`, `<a href="/installs/` + id + `/scans?repo=acme%2Fsite">3</a>`, "1 critical · 1 high · 1 low",
		`data-vulns="—"`, "2 high, 0 critical with a fix",
		`data-vulns="0">0<span class="sub">None found</span>`,
		"Scan did not finish", `<span class="pill pill-neutral">Findings</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("scans page lacks %q", want)
		}
	}
	for _, never := range []string{"CVE-2026-1111", "stopped the deploy", "pill-bad", "pill-warn", "repo=acme%2Fnone", "repo=acme%2Fold"} {
		if strings.Contains(body, never) {
			t.Errorf("scans page has %q", never)
		}
	}
	// The listing is one read, with no repository named.
	if strings.Join(g.scanQueries, ",") != "" {
		t.Errorf("scan reads %q", g.scanQueries)
	}

	// Only a scan the customer's policy used to stop a deploy says so.
	g.scans = []gateway.Scan{{Repo: "acme/site", Commit: strings.Repeat("a", 40), Verdict: "blocked", Blocking: true, ReceivedAt: now, VulnerabilitiesKnown: true}}
	body = a.do("GET", "/installs/"+id+"/scans", nil).Body.String()
	for _, want := range []string{"stopped the deploy", `<span class="pill pill-warn">Blocked</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("blocking scan lacks %q", want)
		}
	}
}

// A repository's own page reads its scan in one call and lists its
// vulnerabilities: links only to https advisories, names escaped, a note
// when the list was cut, plain words for no scan, and a bad name refused
// before any call.
func TestScansPageOneRepo(t *testing.T) {
	e, a, g, id := keysSetup(t)
	now := e.clock.Now()
	many := make([]gateway.Vulnerability, 500)
	for i := range many {
		many[i] = gateway.Vulnerability{ID: fmt.Sprintf("CVE-2026-%04d", i), Package: "libfoo", Installed: "1.0", Severity: "medium"}
	}
	g.scans = []gateway.Scan{
		{Repo: "acme/site", Commit: strings.Repeat("a", 40), Verdict: "findings", ReceivedAt: now, VulnerabilitiesKnown: true,
			Summary: gateway.ScanSummary{Critical: 1, High: 1, Low: 1, Vulnerabilities: 3}, Vulnerabilities: []gateway.Vulnerability{
				{ID: "CVE-2026-1111", Package: "openssl", Installed: "3.0.1", Fixed: "3.0.9", Severity: "critical", URL: "https://advisories.example.com/CVE-2026-1111", Target: "registry.example.com/acme/site:1"},
				{ID: "CVE-2026-2222", Package: "<b>evil</b>", Installed: "1.2", Severity: "high", URL: "javascript:alert(1)"},
				{ID: "GHSA-aaaa-bbbb-cccc", Package: "left-pad", Installed: "0.1", Severity: "low", URL: "http://advisories.example.com/GHSA-aaaa-bbbb-cccc"},
			}},
		{Repo: "acme/big", Commit: strings.Repeat("c", 40), Verdict: "findings", ReceivedAt: now, VulnerabilitiesKnown: true,
			Summary: gateway.ScanSummary{Medium: 742, Vulnerabilities: 742}, Vulnerabilities: many, VulnerabilitiesTruncated: true},
		{Repo: "acme/none", Commit: strings.Repeat("e", 40), Verdict: "clean", ReceivedAt: now, VulnerabilitiesKnown: true},
	}
	rec := a.do("GET", "/installs/"+id+"/scans?repo=acme/site", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("one repo: %d", rec.Code)
	}
	for _, want := range []string{
		"<h2>acme/site</h2>", `href="/installs/` + id + `/scans">All repositories</a>`, "<strong>3</strong> known vulnerabilities: 1 critical · 1 high · 1 low",
		`<a href="https://advisories.example.com/CVE-2026-1111" rel="noopener noreferrer" target="_blank">CVE-2026-1111</a>`,
		"<td>CVE-2026-2222</td>", "<td>GHSA-aaaa-bbbb-cccc</td>",
		"&lt;b&gt;evil&lt;/b&gt;", `<span class="sub">registry.example.com/acme/site:1</span>`,
		"<code>3.0.9</code>", "No fix yet",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("repo page lacks %q", want)
		}
	}
	for _, never := range []string{"<b>evil</b>", "javascript:", `href="http://`, "shown of"} {
		if strings.Contains(body, never) {
			t.Errorf("repo page has %q", never)
		}
	}
	if q := g.scanQueries; len(q) != 1 || q[0] != "repo=acme%2Fsite" {
		t.Errorf("scan reads %q", q)
	}

	body = a.do("GET", "/installs/"+id+"/scans?repo=acme/big", nil).Body.String()
	if !strings.Contains(body, "500 shown of 742.") || strings.Count(body, "<td>libfoo") != 500 {
		t.Errorf("cut list: note or rows missing")
	}
	if body = a.do("GET", "/installs/"+id+"/scans?repo=acme/none", nil).Body.String(); !strings.Contains(body, "None found.") {
		t.Errorf("a repo with none does not say so")
	}

	rec = a.do("GET", "/installs/"+id+"/scans?repo=acme/gone", nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "No scan for this repository yet.") {
		t.Errorf("unknown repo: %d", rec.Code)
	}

	before := len(g.scanQueries)
	for _, bad := range []string{"..%2F..%2Fapi%2Fkeys", "acme", "acme/site/x", "acme/site%26x%3D1", "-x/y"} {
		rec := a.do("GET", "/installs/"+id+"/scans?repo="+bad, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Repository names look like org/name.") {
			t.Errorf("bad repo %q: %d", bad, rec.Code)
		}
	}
	if len(g.scanQueries) != before {
		t.Errorf("a bad repository name reached the gateway: %q", g.scanQueries[before:])
	}
}

// The overview's Latest scan card shows the newest scan across the
// workspaces and repositories shown, its counts by kind from the summary,
// and a link to all scans; with no scan it is not drawn.
func TestOverviewLatestScan(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	alpha.scans = append(alpha.scans, gateway.Scan{Repo: "yard/alpha-new", Commit: strings.Repeat("9", 40), Verdict: "findings", ReceivedAt: now.Add(-time.Minute), VulnerabilitiesKnown: true,
		Summary: gateway.ScanSummary{Secrets: 1, Misconfig: 4, CodeErrors: 2, CodeWarnings: 6, Critical: 1, High: 2, Medium: 1, Low: 1, Vulnerabilities: 5}})
	bravo := stackFixture(t, gwKeyB, "b0000000000000000000000000000002", "bravo", now)
	bravo.scans = append(bravo.scans, gateway.Scan{Repo: "yard/bravo-old", Commit: strings.Repeat("8", 40), Verdict: "clean", ReceivedAt: now.Add(-30 * time.Second)})
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.80")
	a.mustSignIn("lead@example.test", "the lead's long password")
	alphaID := a.mustAddInstall("Alpha", alpha.URL(), gwKeyA)
	bravoID := a.mustAddInstall("Bravo", bravo.URL(), gwKeyB)

	// The newest is Bravo's older-style scan: no counts by severity.
	body := a.do("GET", "/workspaces", nil).Body.String()
	for _, want := range []string{
		`<h2 id="h-scan">Latest scan</h2>`, "yard/bravo-old", `<strong class="scan-total">—</strong>`, "<dt>By severity</dt>",
		`<a class="see-all" href="/installs/` + bravoID + `/scans">See all scans</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the overview lacks %q", want)
		}
	}
	// Filtered to Alpha, Alpha's newest.
	body = a.do("GET", "/workspaces?stack=Alpha", nil).Body.String()
	for _, want := range []string{
		"yard/alpha-new", `<strong class="scan-total">5</strong>`,
		"<dt>Secrets</dt><dd class=\"num\">1</dd>", "<dt>Critical</dt><dd class=\"num\">1</dd>", "<dt>High</dt><dd class=\"num\">2</dd>",
		"<dt>Medium</dt><dd class=\"num\">1</dd>", "<dt>Low</dt><dd class=\"num\">1</dd>", "<dt>Misconfig</dt><dd class=\"num\">4</dd>",
		"<dt>Code errors</dt><dd class=\"num\">2</dd>", "<dt>Code warnings</dt><dd class=\"num\">6</dd>",
		`<a class="see-all" href="/installs/` + alphaID + `/scans">See all scans</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Alpha overview lacks %q", want)
		}
	}
	// Filtered to one repository, that repository's scan.
	if body = a.do("GET", "/workspaces?repo=yard/alpha-web", nil).Body.String(); !strings.Contains(body, `<h2 id="h-scan">`) || strings.Contains(body, "yard/alpha-new on") || !strings.Contains(body, "yard/alpha-web at") {
		t.Errorf("the repository filter does not pick that repository's scan")
	}

	// No scans anywhere: no card.
	e2 := newInstallEnv(t)
	charlie := stackFixture(t, gwKeyB, "c0000000000000000000000000000003", "charlie", e2.clock.Now())
	charlie.scans = nil
	e2.addAccount("lead@example.test", "the lead's long password", false)
	b := e2.browser("192.0.2.81")
	b.mustSignIn("lead@example.test", "the lead's long password")
	b.mustAddInstall("Charlie", charlie.URL(), gwKeyB)
	if body := b.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, "Latest scan") || !strings.Contains(body, "Workspaces") {
		t.Error("the overview draws a Latest scan card with no scans")
	}
}
