package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// latestText is scans.latest's answer for acme/site, as the AI reads it.
func latestText(t *testing.T, h apiHarness, reader string) string {
	t.Helper()
	cs, err := mcpSession(t, h.srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "scans.latest", Arguments: map[string]any{"repo": "acme/site"}})
	if err != nil || res.IsError {
		t.Fatalf("latest: %+v %v", res, err)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func postScan(t *testing.T, h apiHarness, key string, body map[string]any) {
	t.Helper()
	if code, m, _ := h.do(t, key, "POST", "/api/scans", body); code != http.StatusCreated {
		t.Fatalf("post: %d %v", code, m)
	}
	time.Sleep(5 * time.Millisecond)
}

// What a pipeline posts is checked and capped before it is kept, and comes
// back from scans.latest and the console's list in the agreed shape.
func TestScanVulnerabilitiesRoundTrip(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	body := scanBody(strings.Repeat("a", 40), "findings", false)
	body["summary"] = map[string]int{"high": 1, "critical": 1, "critical_fixed": 1, "medium": 1, "low": 1, "unknown": 1, "vulnerabilities": 5}
	body["vulnerabilities"] = []map[string]any{
		{"id": "CVE-2026-0004", "package": "musl", "installed": "1.2.5-r0", "fixed": "", "severity": "Medium", "url": "https://example.test/advice", "target": "acme/site (alpine 3.20.3)"},
		{"id": "CVE-2026-0001", "package": "libcrypto3", "installed": "3.3.2-r0", "fixed": "3.3.2-r1", "severity": "CRITICAL", "url": "https://avd.aquasec.com/nvd/cve-2026-0001", "target": "acme/site (alpine 3.20.3)"},
		{"id": "CVE-2026-0003", "package": "busybox", "installed": "1.36.1-r29", "fixed": "1.36.1-r30", "severity": "high", "url": "http://avd.aquasec.com/nvd/cve-2026-0003", "target": "acme/site (alpine 3.20.3)"},
		{"id": "GHSA-xxxx-yyyy-zzzz", "package": "example-lib", "installed": "1.0.0", "fixed": "1.0.1", "severity": "low", "url": "https://github.com/advisories/GHSA-xxxx-yyyy-zzzz", "target": "app/package-lock.json"},
		{"id": "GHSA-aaaa-bbbb-cccc", "package": "other\n-lib", "installed": strings.Repeat("9", 300), "fixed": "", "severity": "SEVERE", "url": "https://github.com/acme/site/issues/1", "target": "token sk_live_abcdefghijkl"},
	}
	body["vulnerabilities_truncated"] = false
	postScan(t, h, reporter, body)

	text := latestText(t, h, reader)
	var out struct {
		Summary                  map[string]int    `json:"summary"`
		Vulnerabilities          []json.RawMessage `json:"vulnerabilities"`
		VulnerabilitiesTruncated *bool             `json:"vulnerabilities_truncated"`
		Scans                    []struct {
			Vulnerabilities []Vulnerability `json:"vulnerabilities"`
		} `json:"scans"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"id":"CVE-2026-0001","package":"libcrypto3","installed":"3.3.2-r0","fixed":"3.3.2-r1","severity":"critical","url":"https://avd.aquasec.com/nvd/cve-2026-0001","target":"acme/site (alpine 3.20.3)"}`,
		`{"id":"CVE-2026-0003","package":"busybox","installed":"1.36.1-r29","fixed":"1.36.1-r30","severity":"high","url":"","target":"acme/site (alpine 3.20.3)"}`,
		`{"id":"CVE-2026-0004","package":"musl","installed":"1.2.5-r0","fixed":"","severity":"medium","url":"","target":"acme/site (alpine 3.20.3)"}`,
		`{"id":"GHSA-xxxx-yyyy-zzzz","package":"example-lib","installed":"1.0.0","fixed":"1.0.1","severity":"low","url":"https://github.com/advisories/GHSA-xxxx-yyyy-zzzz","target":"app/package-lock.json"}`,
		`{"id":"GHSA-aaaa-bbbb-cccc","package":"other-lib","installed":"` + strings.Repeat("9", 200) + `","fixed":"","severity":"unknown","url":"","target":"token [redacted]"}`,
	}
	if len(out.Vulnerabilities) != len(want) || out.VulnerabilitiesTruncated == nil || *out.VulnerabilitiesTruncated {
		t.Fatalf("scans.latest: %s", text)
	}
	for i, w := range want {
		if string(out.Vulnerabilities[i]) != w {
			t.Errorf("vulnerability %d:\n got %s\nwant %s", i, out.Vulnerabilities[i], w)
		}
	}
	if out.Summary["medium"] != 1 || out.Summary["low"] != 1 || out.Summary["unknown"] != 1 || out.Summary["critical"] != 1 || out.Summary["vulnerabilities"] != 5 {
		t.Errorf("summary %v", out.Summary)
	}
	if len(out.Scans) != 1 || len(out.Scans[0].Vulnerabilities) != 5 {
		t.Errorf("the image scan's own list: %s", text)
	}

	if !strings.Contains(text, `"vulnerabilities_known":true`) {
		t.Errorf("not marked known: %s", text)
	}

	// The console's one repository: the combined result with the list.
	code, _, raw := h.do(t, h.operator, "GET", "/api/scans/latest?repo=acme/site", nil)
	if code != http.StatusOK || !strings.Contains(raw, want[0]) || !strings.Contains(raw, `"vulnerabilities_truncated":false`) || !strings.Contains(raw, `"scans":[`) {
		t.Fatalf("console repo: %d %s", code, raw)
	}
	// The console's list of every repository: counts only.
	code, _, raw = h.do(t, h.operator, "GET", "/api/scans/latest", nil)
	if code != http.StatusOK || strings.Contains(raw, `"vulnerabilities":[`) || strings.Contains(raw, "vulnerabilities_truncated") || strings.Contains(raw, "CVE-2026") ||
		!strings.Contains(raw, `"medium":1`) || !strings.Contains(raw, `"vulnerabilities":5`) || !strings.Contains(raw, `"vulnerabilities_known":true`) {
		t.Fatalf("console list: %d %s", code, raw)
	}
	// scans.latest without a repo is the same list.
	cs, err := mcpSession(t, h.srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "scans.latest", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("latest of every repo: %+v %v", res, err)
	}
	all := res.Content[0].(*mcp.TextContent).Text
	if !strings.HasPrefix(all, "[") || strings.Contains(all, "CVE-2026") || strings.Contains(all, "vulnerabilities_truncated") || !strings.Contains(all, `"vulnerabilities":5`) {
		t.Fatalf("latest of every repo: %s", all)
	}
	// scans.list leaves it out, as it does the findings.
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "scans.list", Arguments: map[string]any{"repo": "acme/site"}})
	if err != nil || res.IsError || strings.Contains(res.Content[0].(*mcp.TextContent).Text, "CVE-2026") {
		t.Fatalf("scans.list: %+v %v", res, err)
	}
}

// GET /api/scans/latest?repo= checks the name, answers 404 for a
// repository with no scan, and is the operator's only.
func TestScansLatestForOneRepo(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	postScan(t, h, reporter, scanBody(strings.Repeat("a", 40), "clean", false))
	for q, want := range map[string]int{"acme/site": 200, "acme/none": 404, "no-slash": 400, "acme/site/x": 400, "": 400, "../etc": 400} {
		if code, _, raw := h.do(t, h.operator, "GET", "/api/scans/latest?repo="+q, nil); code != want {
			t.Errorf("%q: %d %s, want %d", q, code, raw, want)
		}
	}
	for _, key := range []string{reader, reporter} {
		if code, _, _ := h.do(t, key, "GET", "/api/scans/latest?repo=acme/site", nil); code != http.StatusForbidden {
			t.Errorf("a non-operator key: %d", code)
		}
	}
}

// At most 500 are kept: the most severe, and truncated says so.
func TestScanVulnerabilitiesCapped(t *testing.T) {
	h, reporter, _ := scansHarness(t)
	var vulns []map[string]any
	for i := 0; i < 600; i++ {
		sev := "low"
		if i%100 == 0 {
			sev = "critical"
		}
		vulns = append(vulns, map[string]any{"id": fmt.Sprintf("CVE-2026-%04d", i), "package": "p", "installed": "1", "severity": sev,
			"url": "https://nvd.nist.gov/vuln/detail/CVE-2026-" + strings.Repeat("1", 600)})
	}
	body := scanBody(strings.Repeat("b", 40), "findings", false)
	body["vulnerabilities"] = vulns
	postScan(t, h, reporter, body)
	sc, err := h.g.LatestScan(context.Background(), "acme/site")
	if err != nil {
		t.Fatal(err)
	}
	if len(sc.Vulnerabilities) != 500 || !sc.VulnerabilitiesTruncated {
		t.Fatalf("%d kept, truncated %v", len(sc.Vulnerabilities), sc.VulnerabilitiesTruncated)
	}
	for i := 0; i < 6; i++ {
		if v := sc.Vulnerabilities[i]; v.Severity != "critical" || v.ID != fmt.Sprintf("CVE-2026-%04d", i*100) {
			t.Fatalf("not most severe first: %d %+v", i, v)
		}
	}
	if sc.Vulnerabilities[6].Severity != "low" || sc.Vulnerabilities[0].URL != "" {
		t.Fatalf("order or URL cap: %+v %+v", sc.Vulnerabilities[6], sc.Vulnerabilities[0])
	}
	// A sender that cut its own list says so, and that is kept.
	body = scanBody(strings.Repeat("c", 40), "findings", false)
	body["vulnerabilities"] = vulns[:3]
	body["vulnerabilities_truncated"] = true
	postScan(t, h, reporter, body)
	if sc, _ := h.g.LatestScan(context.Background(), "acme/site"); len(sc.Vulnerabilities) != 3 || !sc.VulnerabilitiesTruncated {
		t.Fatalf("sender's cut: %d %v", len(sc.Vulnerabilities), sc.VulnerabilitiesTruncated)
	}
}

// Only the listed fields are kept: whatever else an entry carries (the
// text a secret scanner matched, say) is dropped, never stored.
func TestScanVulnerabilitiesKeepNoOtherFields(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	body := scanBody(strings.Repeat("d", 40), "findings", false)
	body["vulnerabilities"] = []map[string]any{{"id": "CVE-2026-0001", "package": "p", "installed": "1", "severity": "high",
		"match": "EXAMPLE_TOKEN=made-up-secret-text", "secret": "made-up-secret-text"}}
	postScan(t, h, reporter, body)
	text := latestText(t, h, reader)
	if strings.Contains(text, "made-up-secret-text") || strings.Contains(text, "match") {
		t.Fatalf("a field outside the shape was kept: %s", text)
	}
}

func TestAdvisoryURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://avd.aquasec.com/nvd/cve-2026-0001":              "https://avd.aquasec.com/nvd/cve-2026-0001",
		"https://nvd.nist.gov/vuln/detail/CVE-2026-0001":         "https://nvd.nist.gov/vuln/detail/CVE-2026-0001",
		"https://github.com/advisories/GHSA-xxxx-yyyy-zzzz":      "https://github.com/advisories/GHSA-xxxx-yyyy-zzzz",
		"https://security-tracker.debian.org/tracker/CVE-2026-1": "https://security-tracker.debian.org/tracker/CVE-2026-1",
		"https://ubuntu.com/security/CVE-2026-0001":              "https://ubuntu.com/security/CVE-2026-0001",
		"https://access.redhat.com/security/cve/CVE-2026-0001":   "https://access.redhat.com/security/cve/CVE-2026-0001",
		"https://osv.dev/vulnerability/GHSA-xxxx-yyyy-zzzz":      "https://osv.dev/vulnerability/GHSA-xxxx-yyyy-zzzz",
		"http://nvd.nist.gov/vuln/detail/CVE-2026-0001":          "",
		"https://github.com/acme/site/issues/1":                  "",
		"https://evil.example.test/nvd.nist.gov":                 "",
		"https://nvd.nist.gov.example.test/x":                    "",
		"https://user:pw@nvd.nist.gov/x":                         "",
		"https://nvd.nist.gov:8443/x":                            "",
		"javascript:alert(1)":                                    "",
		"":                                                       "",
	} {
		if got := advisoryURL(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// scans.latest combines the vulnerabilities of the commit's code audit and
// image scans, each once (by id, package and installed version), most
// severe first. A scan that found none sends an empty list, and that reads
// back as [], while a scan stored without one (every scan before lists
// were kept) reads back as null.
func TestScanVulnerabilitiesCombinedAndOldRows(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	commit := strings.Repeat("e", 40)

	// An old row: no list. Claiming to know without a list does not count.
	old := scanBody(commit, "findings", false)
	delete(old, "image")
	old["vulnerabilities_known"] = true
	postScan(t, h, reporter, old)
	text := latestText(t, h, reader)
	if !strings.Contains(text, `"vulnerabilities":null`) || strings.Contains(text, `"vulnerabilities":[`) || strings.Contains(text, `"vulnerabilities_known":true`) {
		t.Fatalf("old row: %s", text)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/scans/latest?repo=acme/site", nil); code != http.StatusOK || !strings.Contains(raw, `"vulnerabilities":null`) {
		t.Fatalf("old row, console: %d %s", code, raw)
	}

	// A clean image scan: an empty list, and the combined result is [].
	clean := scanBody(commit, "clean", false)
	clean["vulnerabilities"] = []map[string]any{}
	postScan(t, h, reporter, clean)
	var out struct {
		Vulnerabilities []Vulnerability `json:"vulnerabilities"`
		Scans           []struct {
			Kind            string          `json:"kind"`
			Vulnerabilities []Vulnerability `json:"vulnerabilities"`
		} `json:"scans"`
	}
	text = latestText(t, h, reader)
	json.Unmarshal([]byte(text), &out)
	if out.Vulnerabilities == nil || len(out.Vulnerabilities) != 0 || !strings.HasPrefix(text, "{") || !strings.Contains(text, `"vulnerabilities":[],"vulnerabilities_truncated":false`) {
		t.Fatalf("clean image: %s", text)
	}
	if len(out.Scans) != 2 || out.Scans[0].Vulnerabilities == nil || out.Scans[1].Vulnerabilities != nil {
		t.Fatalf("parts: %s", text)
	}

	// The audit's trivy fs scan and a new image scan, sharing one finding.
	audit := scanBody(commit, "findings", false)
	delete(audit, "image")
	audit["vulnerabilities"] = []map[string]any{
		{"id": "CVE-2026-0010", "package": "lodash", "installed": "4.17.0", "fixed": "4.17.21", "severity": "high", "target": "package-lock.json"},
		{"id": "CVE-2026-0011", "package": "minimist", "installed": "1.2.0", "severity": "low", "target": "package-lock.json"},
	}
	img := scanBody(commit, "findings", false)
	img["vulnerabilities"] = []map[string]any{
		{"id": "CVE-2026-0010", "package": "lodash", "installed": "4.17.0", "fixed": "4.17.21", "severity": "high", "target": "app/node_modules/lodash/package.json"},
		{"id": "CVE-2026-0001", "package": "libcrypto3", "installed": "3.3.2-r0", "severity": "critical", "target": "acme/site (alpine 3.20.3)"},
	}
	postScan(t, h, reporter, audit)
	postScan(t, h, reporter, img)
	out.Vulnerabilities = nil
	text = latestText(t, h, reader)
	json.Unmarshal([]byte(text), &out)
	var ids []string
	for _, v := range out.Vulnerabilities {
		ids = append(ids, v.ID)
	}
	if strings.Join(ids, ",") != "CVE-2026-0001,CVE-2026-0010,CVE-2026-0011" {
		t.Fatalf("combined: %s", text)
	}
}
