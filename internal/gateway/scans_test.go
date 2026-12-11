package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func scanBody(commit, verdict string, blocking bool) map[string]any {
	return map[string]any{
		"repo": "acme/site", "commit": commit, "verdict": verdict, "blocking": blocking,
		"image":      "gitea.example/acme/site@sha256:0000000000000000000000000000000000000000000000000000000000000000",
		"summary":    map[string]int{"secrets": 1, "critical_fixed": 0, "high": 2, "misconfig": 0, "code_errors": 0, "code_warnings": 3},
		"report_url": "https://jenkins.example/job/audit/12/",
		"findings":   []map[string]string{{"scanner": "gitleaks", "severity": "critical", "title": "Generic API key", "location": "config/app.env:3", "fix": "Remove the key and rotate it; token value was sk_live_redacted"}},
	}
}

func scansHarness(t *testing.T) (apiHarness, string, string) {
	t.Helper()
	h := newAPIHarness(t)
	ctx := context.Background()
	if err := h.g.RegisterBundle(ctx, ScansBundle(h.g)); err != nil {
		t.Fatal(err)
	}
	reporter, _, err := h.g.CreateKey(ctx, "jenkins", []string{"scans:report"})
	if err != nil {
		t.Fatal(err)
	}
	reader, _, err := h.g.CreateKey(ctx, "claude", []string{"scans:read"})
	if err != nil {
		t.Fatal(err)
	}
	return h, reporter, reader
}

func TestScansPostNeedsTheReportGrantAndValidates(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	code, m, _ := h.do(t, h.operator, "POST", "/api/scans", scanBody(strings.Repeat("a", 40), "findings", false))
	if code != http.StatusForbidden || m["error"] != "this key may not report scans" {
		t.Fatalf("operator posting a scan: %d %v", code, m)
	}
	code, _, _ = h.do(t, reader, "POST", "/api/scans", scanBody(strings.Repeat("a", 40), "findings", false))
	if code != http.StatusForbidden {
		t.Fatalf("reader posting a scan: %d", code)
	}
	code, _, _ = h.do(t, reporter, "POST", "/api/scans", scanBody(strings.Repeat("a", 40), "findings", false))
	if code != http.StatusCreated {
		t.Fatalf("reporter posting a scan: %d", code)
	}
	bad := scanBody("short", "findings", false)
	code, m, _ = h.do(t, reporter, "POST", "/api/scans", bad)
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "commit") {
		t.Fatalf("bad commit: %d %v", code, m)
	}
	bad = scanBody(strings.Repeat("b", 40), "maybe", false)
	code, m, _ = h.do(t, reporter, "POST", "/api/scans", bad)
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "verdict") {
		t.Fatalf("bad verdict: %d %v", code, m)
	}
	bad = scanBody(strings.Repeat("b", 40), "clean", false)
	bad["repo"] = "no-slash"
	code, m, _ = h.do(t, reporter, "POST", "/api/scans", bad)
	if code != http.StatusBadRequest || !strings.Contains(m["error"].(string), "repo") {
		t.Fatalf("bad repo: %d %v", code, m)
	}
	many := scanBody(strings.Repeat("c", 40), "findings", true)
	var findings []map[string]string
	for i := 0; i < 250; i++ {
		findings = append(findings, map[string]string{"scanner": "semgrep", "severity": "warning", "title": "x"})
	}
	many["findings"] = findings
	code, _, _ = h.do(t, reporter, "POST", "/api/scans", many)
	if code != http.StatusCreated {
		t.Fatalf("many findings: %d", code)
	}
	latest, err := h.g.LatestScan(context.Background(), "acme/site")
	if err != nil || len(latest.Findings) != 200 || !latest.Truncated {
		t.Fatalf("truncation: %+v %v", latest, err)
	}
}

func TestScansLatestWinsAndListOrders(t *testing.T) {
	h, reporter, _ := scansHarness(t)
	ctx := context.Background()
	for i, v := range []string{"clean", "findings", "blocked"} {
		code, _, _ := h.do(t, reporter, "POST", "/api/scans", scanBody(strings.Repeat(string(rune('a'+i)), 40), v, v == "blocked"))
		if code != http.StatusCreated {
			t.Fatalf("post %d: %d", i, code)
		}
		time.Sleep(5 * time.Millisecond)
	}
	latest, err := h.g.LatestScan(ctx, "acme/site")
	if err != nil || latest.Verdict != "blocked" || !latest.Blocking || latest.KeyName != "jenkins" {
		t.Fatalf("latest = %+v %v", latest, err)
	}
	list, err := h.g.ListScans(ctx, "acme/site", 2)
	if err != nil || len(list) != 2 || list[0].Verdict != "blocked" || list[1].Verdict != "findings" {
		t.Fatalf("list = %+v %v", list, err)
	}
	if _, err := h.g.LatestScan(ctx, "acme/other"); err == nil || !strings.Contains(err.Error(), "no scan") {
		t.Fatalf("missing repo error = %v", err)
	}
}

func TestScansToolsFollowTheirScopes(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	ctx := context.Background()
	h.do(t, reporter, "POST", "/api/scans", scanBody(strings.Repeat("d", 40), "findings", false))

	cs, err := mcpSession(t, h.srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, _ := cs.ListTools(ctx, nil)
	if got := toolNames(list); got != "scans.latest,scans.list" {
		t.Fatalf("reader sees %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "scans.latest", Arguments: map[string]any{"repo": "acme/site"}})
	if err != nil || res.IsError {
		t.Fatalf("latest: %+v %v", res, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil || out["verdict"] != "findings" || out["repo"] != "acme/site" {
		t.Fatalf("latest text = %s", text)
	}
	if strings.Contains(text, "sk_live_") {
		t.Fatalf("a secret-looking value reached the AI: %s", text)
	}
	res, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "scans.latest", Arguments: map[string]any{"repo": "acme/none"}})
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "no scan") {
		t.Fatalf("missing repo via tool: %+v", res)
	}
	res, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "scans.list", Arguments: map[string]any{"repo": "acme/site", "limit": 500}})
	if res.IsError {
		t.Fatalf("list: %+v", res)
	}

	// The reporter key has no read grant: it sees no tools.
	rs, err := mcpSession(t, h.srv.URL, reporter)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	list, _ = rs.ListTools(ctx, nil)
	if len(list.Tools) != 0 {
		t.Fatalf("reporter sees %v", toolNames(list))
	}
}

func TestScansLatestPerRepoIsOperatorOnly(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	post := func(repo, commit, verdict string) {
		b := scanBody(commit, verdict, false)
		b["repo"] = repo
		if code, _, _ := h.do(t, reporter, "POST", "/api/scans", b); code != http.StatusCreated {
			t.Fatalf("post: %d", code)
		}
		time.Sleep(5 * time.Millisecond)
	}
	post("acme/site", strings.Repeat("a", 40), "clean")
	post("acme/api", strings.Repeat("b", 40), "findings")
	post("acme/site", strings.Repeat("c", 40), "blocked")

	code, _, raw := h.do(t, h.operator, "GET", "/api/scans/latest", nil)
	if code != http.StatusOK {
		t.Fatalf("operator: %d", code)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0]["repo"] != "acme/site" || list[0]["verdict"] != "blocked" || list[1]["repo"] != "acme/api" {
		t.Fatalf("latest per repo = %s", raw)
	}
	if strings.Contains(raw, "Generic API key") {
		t.Fatal("findings are in the latest list")
	}
	for name, key := range map[string]string{"reader": reader, "reporter": reporter} {
		if code, _, _ := h.do(t, key, "GET", "/api/scans/latest", nil); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, code)
		}
	}
}

// The audit of a commit's code and the scan of its image arrive one after
// the other; scans.latest gives the worse of the two, not the newest alone,
// and lists both. An older commit's scan stays out.
func TestScansLatestCombinesTheCommitsAuditAndImageScans(t *testing.T) {
	h, reporter, reader := scansHarness(t)
	ctx := context.Background()
	old := scanBody(strings.Repeat("0", 40), "blocked", true)
	commit := strings.Repeat("e", 40)
	audit := scanBody(commit, "findings", false)
	delete(audit, "image")
	audit["summary"] = map[string]int{"code_warnings": 1}
	audit["findings"] = []map[string]string{{"scanner": "semgrep", "severity": "warning", "title": "Unsafe HTML", "location": "web/app.js:9"}}
	img := scanBody(commit, "clean", false)
	img["summary"] = map[string]int{"high": 2}
	img["findings"] = []map[string]string{}
	rebuilt := scanBody(commit, "clean", false)
	rebuilt["image"] = "gitea.example/acme/site@sha256:" + strings.Repeat("1", 64)
	rebuilt["summary"] = map[string]int{}
	rebuilt["findings"] = []map[string]string{}
	for i, b := range []map[string]any{old, audit, img, rebuilt} {
		if code, _, _ := h.do(t, reporter, "POST", "/api/scans", b); code != http.StatusCreated {
			t.Fatalf("post %d: %d", i, code)
		}
		time.Sleep(5 * time.Millisecond)
	}

	cs, err := mcpSession(t, h.srv.URL, reader)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "scans.latest", Arguments: map[string]any{"repo": "acme/site"}})
	if err != nil || res.IsError {
		t.Fatalf("latest: %+v %v", res, err)
	}
	var out struct {
		Commit   string         `json:"commit"`
		Image    string         `json:"image"`
		Verdict  string         `json:"verdict"`
		Blocking bool           `json:"blocking"`
		Summary  map[string]int `json:"summary"`
		Findings []Finding      `json:"findings"`
		Scans    []ScanPart     `json:"scans"`
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out.Commit != commit || out.Verdict != "findings" || out.Blocking {
		t.Fatalf("combined verdict: %s", text)
	}
	if out.Summary["code_warnings"] != 1 || out.Summary["high"] != 0 {
		// The rebuilt image's clean scan replaces the first image scan.
		t.Fatalf("combined summary: %s", text)
	}
	if len(out.Findings) != 1 || out.Findings[0].Title != "Unsafe HTML" {
		t.Fatalf("combined findings: %s", text)
	}
	if len(out.Scans) != 2 || out.Scans[0].Kind != "image" || out.Scans[1].Kind != "audit" || out.Scans[0].Image != rebuilt["image"] || out.Image != rebuilt["image"] {
		t.Fatalf("scans: %s", text)
	}
}
