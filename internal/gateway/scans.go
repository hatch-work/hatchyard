package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// ScansReportGrant is what a pipeline needs to post results; it gives no tools.
const ScansReportGrant = "scans:report"

var (
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// tokenWord catches a secret-looking token inside free text so a scanner's
	// own wording can never hand a key to the AI.
	tokenWord = regexp.MustCompile(`(hy_|ghp_|github_pat_|sk_live_|sk_test_|rk_live_|sk-|xox[abps]-|eyJ[A-Za-z0-9_-]{10,}\.)[A-Za-z0-9_.\-]*`)
	verdicts  = map[string]bool{"clean": true, "findings": true, "blocked": true, "error": true}
)

// ScansBundle is the built-in bundle the gateway registers for itself:
// scans.latest and scans.list (scope read) and the grant-only scope report.
func ScansBundle(g *Gateway) Bundle {
	latestSchema := json.RawMessage(`{"type":"object","properties":{"repo":{"type":"string","description":"The repository as org/name; leave it out for every repository's newest scan, counts only"}}}`)
	listSchema := json.RawMessage(`{"type":"object","properties":{"repo":{"type":"string","description":"The repository as org/name"},"limit":{"type":"integer","description":"How many, newest first (at most 100)"}},"required":["repo"]}`)
	return Bundle{
		Name: "scans",
		Tools: []Tool{
			{Name: "scans.latest", Description: "With repo: the scan result of that repository's newest scanned commit: the worst verdict of that commit's code audit and image scans, whether the install's policy blocked the deploy (by default nothing blocks; findings are reported), the highest counts, the findings with how to fix them, the vulnerabilities (id, package, installed and fixed version, severity, advisory link, target; most severe first, at most 500; vulnerabilities_known is false for an older scan that has no list), and each scan on its own under scans. Without repo: every repository's newest scan with its counts only, no findings or vulnerability list.", InputSchema: latestSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Repo string `json:"repo"`
					}
					json.Unmarshal(args, &in)
					if in.Repo == "" {
						list, err := g.store.LatestScans(100)
						if err != nil {
							return nil, fmt.Errorf("the scans could not be read")
						}
						return json.Marshal(countsOnly(list))
					}
					sc, err := g.LatestCommitScan(context.Background(), in.Repo)
					if err != nil {
						return nil, err
					}
					return json.Marshal(sc)
				}},
			{Name: "scans.list", Description: "Recent scan results for a repository, newest first, without the findings or the vulnerability list (scans.latest has them).", InputSchema: listSchema,
				Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
					var in struct {
						Repo  string `json:"repo"`
						Limit int    `json:"limit"`
					}
					json.Unmarshal(args, &in)
					if in.Limit <= 0 || in.Limit > 100 {
						in.Limit = 20
					}
					list, err := g.ListScans(context.Background(), in.Repo, in.Limit)
					if err != nil {
						return nil, err
					}
					return json.Marshal(countsOnly(list))
				}},
		},
		Scopes:    map[string][]string{"read": {"scans.latest", "scans.list"}, "report": {}},
		GrantOnly: []string{"report"},
	}
}

// LatestScan returns the newest scan for a repository.
func (g *Gateway) LatestScan(ctx context.Context, repo string) (Scan, error) {
	if !repoPattern.MatchString(repo) {
		return Scan{}, fmt.Errorf("repo must look like org/name")
	}
	sc, err := g.store.LatestScan(repo)
	if errors.Is(err, store.ErrNotFound) {
		return Scan{}, fmt.Errorf("there is no scan for %s yet", repo)
	}
	return sc, err
}

// ScanPart is one scan of a commit inside a CommitScan: the audit of the
// code (kind audit) or the scan of one image built from it (kind image).
type ScanPart struct {
	ID        int64             `json:"id"`
	Kind      string            `json:"kind"`
	Image     string            `json:"image,omitempty"`
	Verdict   string            `json:"verdict"`
	Blocking  bool              `json:"blocking"`
	Summary   model.ScanSummary `json:"summary"`
	ReportURL string            `json:"report_url,omitempty"`
	// Vulnerabilities is this scan's own list, null when it sent none.
	Vulnerabilities          []model.Vulnerability `json:"vulnerabilities"`
	VulnerabilitiesTruncated bool                  `json:"vulnerabilities_truncated"`
	VulnerabilitiesKnown     bool                  `json:"vulnerabilities_known"`
	ReceivedAt               time.Time             `json:"received_at"`
}

// CommitScan is scans.latest's answer: the newest scan's own fields, but
// with verdict, blocking, summary and findings combined over every scan of
// the same commit, so an image scan that came last cannot hide what the
// audit of the code found. Scans lists each of them.
type CommitScan struct {
	Scan
	Scans []ScanPart `json:"scans"`
}

// verdictRank orders verdicts from best to worst.
var verdictRank = map[string]int{"clean": 0, "findings": 1, "error": 2, "blocked": 3}

// scanKind is what a scan looked at: "" for the audit of the code, else
// the image's name without its tag or digest, so a rebuild of the same
// image replaces its older scan.
func scanKind(image string) string {
	name, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name
}

// LatestCommitScan combines the scans of the newest scanned commit of a
// repository: the newest scan of each kind (the audit, each image), the
// worst verdict, blocking when any blocked, the highest of each count,
// every finding once, and every vulnerability once (by id, package and
// installed version), sorted and capped.
func (g *Gateway) LatestCommitScan(ctx context.Context, repo string) (CommitScan, error) {
	newest, err := g.LatestScan(ctx, repo)
	if err != nil {
		return CommitScan{}, err
	}
	all, err := g.store.ScansForCommit(repo, newest.Commit, 50)
	if err != nil {
		return CommitScan{}, err
	}
	out := CommitScan{Scan: newest}
	out.Findings, out.Truncated = nil, false
	seenKind, seenFinding := map[string]bool{}, map[Finding]bool{}
	var parts []Scan
	for _, sc := range all {
		kind := scanKind(sc.Image)
		if seenKind[kind] {
			continue
		}
		seenKind[kind] = true
		parts = append(parts, sc)
		part := ScanPart{ID: sc.ID, Kind: "image", Image: sc.Image, Verdict: sc.Verdict, Blocking: sc.Blocking, Summary: sc.Summary, ReportURL: sc.ReportURL,
			Vulnerabilities: sc.Vulnerabilities, VulnerabilitiesTruncated: sc.VulnerabilitiesTruncated, VulnerabilitiesKnown: sc.VulnerabilitiesKnown, ReceivedAt: sc.ReceivedAt}
		if kind == "" {
			part.Kind = "audit"
		}
		out.Scans = append(out.Scans, part)
		if verdictRank[sc.Verdict] > verdictRank[out.Verdict] {
			out.Verdict = sc.Verdict
		}
		out.Blocking = out.Blocking || sc.Blocking
		out.Summary = maxSummary(out.Summary, sc.Summary)
		out.Truncated = out.Truncated || sc.Truncated
		for _, f := range sc.Findings {
			if seenFinding[f] {
				continue
			}
			seenFinding[f] = true
			if len(out.Findings) == model.MaxFindings {
				out.Truncated = true
				break
			}
			out.Findings = append(out.Findings, f)
		}
	}
	if len(out.Scans) == 0 { // the newest scan always belongs; a defence only
		return CommitScan{Scan: newest, Scans: []ScanPart{}}, nil
	}
	out.Vulnerabilities, out.VulnerabilitiesTruncated = mergeVulns(parts)
	out.VulnerabilitiesKnown = out.Vulnerabilities != nil
	return out, nil
}

// maxSummary is the higher of each count: the audit and an image scan may
// both see the same dependency, so adding them would count it twice.
func maxSummary(a, b model.ScanSummary) model.ScanSummary {
	return model.ScanSummary{
		Secrets: max(a.Secrets, b.Secrets), CriticalFixed: max(a.CriticalFixed, b.CriticalFixed), High: max(a.High, b.High),
		Misconfig: max(a.Misconfig, b.Misconfig), CodeErrors: max(a.CodeErrors, b.CodeErrors), CodeWarnings: max(a.CodeWarnings, b.CodeWarnings),
		Critical: max(a.Critical, b.Critical), HighOnly: max(a.HighOnly, b.HighOnly), Medium: max(a.Medium, b.Medium), Low: max(a.Low, b.Low), Unknown: max(a.Unknown, b.Unknown),
		Vulnerabilities: max(a.Vulnerabilities, b.Vulnerabilities),
	}
}

// ListScans returns a repository's scans, newest first.
func (g *Gateway) ListScans(ctx context.Context, repo string, limit int) ([]Scan, error) {
	if !repoPattern.MatchString(repo) {
		return nil, fmt.Errorf("repo must look like org/name")
	}
	return g.store.ListScans(repo, limit)
}

// RecordScan validates, scrubs and stores a scan result.
func (g *Gateway) RecordScan(ctx context.Context, sc Scan) (Scan, error) {
	if !repoPattern.MatchString(sc.Repo) {
		return sc, fmt.Errorf("repo must look like org/name")
	}
	if !commitPattern.MatchString(sc.Commit) {
		return sc, fmt.Errorf("commit must be the full 40-character commit id")
	}
	if !verdicts[sc.Verdict] {
		return sc, fmt.Errorf("verdict must be one of clean, findings, blocked or error")
	}
	if len(sc.Image) > 500 || len(sc.ReportURL) > 2000 {
		return sc, fmt.Errorf("image and report_url must be short references, not documents")
	}
	if len(sc.Findings) > model.MaxFindings {
		sc.Findings = sc.Findings[:model.MaxFindings]
		sc.Truncated = true
	}
	for i := range sc.Findings {
		f := &sc.Findings[i]
		f.Title = scrubText(f.Title, 300)
		f.Location = scrubText(f.Location, 300)
		f.Fix = scrubText(f.Fix, 1000)
		f.Scanner = scrubText(f.Scanner, 40)
		f.Severity = scrubText(f.Severity, 20)
	}
	sc.Vulnerabilities, sc.VulnerabilitiesTruncated = cleanVulns(sc.Vulnerabilities, sc.VulnerabilitiesTruncated)
	s := &sc.Summary
	for _, n := range []*int{&s.Secrets, &s.CriticalFixed, &s.High, &s.Misconfig, &s.CodeErrors, &s.CodeWarnings, &s.Critical, &s.HighOnly, &s.Medium, &s.Low, &s.Unknown, &s.Vulnerabilities} {
		*n = max(*n, 0)
	}
	// Known only with a list: a sender cannot claim it without one.
	sc.VulnerabilitiesKnown = sc.Vulnerabilities != nil
	sc.ReceivedAt = time.Now()
	id, err := g.store.InsertScan(sc)
	if err != nil {
		slog.Default().ErrorContext(ctx, "a scan could not be stored", "kind", "scan", "repo", sc.Repo, "commit", sc.Commit, "install", g.installID, "err", err.Error())
		return sc, fmt.Errorf("the scan could not be stored: %v", err)
	}
	sc.ID = id
	switch sc.Verdict {
	case "error":
		// The scanner itself failed: the platform's to look at.
		slog.Default().ErrorContext(ctx, "a scan failed", "kind", "scan", "repo", sc.Repo, "commit", sc.Commit, "image", sc.Image, "install", g.installID, "err", "the scanner reported an error")
	case "blocked":
		// The code's findings stop it: its owner's to fix.
		slog.Default().WarnContext(ctx, "a scan blocked an image", "kind", "scan", "repo", sc.Repo, "commit", sc.Commit, "image", sc.Image, "install", g.installID, "findings", len(sc.Findings))
	}
	return sc, nil
}

// scrubText removes secret-looking tokens and cuts the text to max runes.
func scrubText(s string, max int) string {
	s = redactUserinfo(tokenWord.ReplaceAllString(s, "[redacted]"))
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// apiPostScan is POST /api/scans: a pipeline with the scans:report grant
// posts one result. It is audited as a call to scans.report.
func (g *Gateway) apiPostScan(w http.ResponseWriter, r *http.Request) {
	key, _ := keyFrom(r.Context())
	if !g.hasGrant(key, ScansReportGrant) {
		_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: "scans.report", Status: StatusRefused, Error: "no scans:report grant"})
		writeError(w, http.StatusForbidden, "this key may not report scans")
		return
	}
	var sc Scan
	if !readJSON(w, r, &sc) {
		return
	}
	sc.KeyName = key.Name
	start := time.Now()
	stored, err := g.RecordScan(r.Context(), sc)
	row := Call{KeyName: key.Name, Tool: "scans.report", ArgsSummary: fmt.Sprintf(`{"repo":%q,"commit":%q,"verdict":%q}`, sc.Repo, sc.Commit, sc.Verdict), DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		row.Status, row.Error = StatusHandlerError, err.Error()
		_ = g.Record(r.Context(), row)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	row.Status = StatusOK
	_ = g.Record(r.Context(), row)
	writeJSON(w, http.StatusCreated, map[string]any{"id": stored.ID, "received_at": stored.ReceivedAt})
}

// hasGrant reports whether a key carries an exact grant string.
func (g *Gateway) hasGrant(key Key, grant string) bool {
	for _, gr := range key.Grants {
		if gr == grant {
			return true
		}
	}
	return false
}

// ScanCounts is a scan without its findings and vulnerability list, as a
// list of many scans gives it: the summary's counts say how many. Its own
// fields hide the Scan's of the same JSON name.
type ScanCounts struct {
	Scan
	Vulnerabilities          *struct{} `json:"vulnerabilities,omitempty"`
	VulnerabilitiesTruncated *struct{} `json:"vulnerabilities_truncated,omitempty"`
}

// countsOnly is list without findings or vulnerability lists, never nil.
func countsOnly(list []Scan) []ScanCounts {
	out := make([]ScanCounts, 0, len(list))
	for _, sc := range list {
		sc.Findings, sc.Vulnerabilities = nil, nil
		out = append(out, ScanCounts{Scan: sc})
	}
	return out
}

// apiLatestScans is GET /api/scans/latest (operator). Without a query, the
// newest scan of each repository with its counts only (no findings, no
// vulnerability list), for the console's scans page; with ?repo=org/name,
// that repository's combined result, as scans.latest gives it, with the
// full vulnerability list.
func (g *Gateway) apiLatestScans(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("repo") {
		repo := r.URL.Query().Get("repo")
		if !repoPattern.MatchString(repo) {
			writeError(w, http.StatusBadRequest, "repo must look like org/name")
			return
		}
		sc, err := g.LatestCommitScan(r.Context(), repo)
		if err != nil {
			if _, err := g.store.LatestScan(repo); errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "there is no scan for "+repo+" yet")
				return
			}
			writeError(w, http.StatusInternalServerError, "the scans could not be read")
			return
		}
		writeJSON(w, http.StatusOK, sc)
		return
	}
	list, err := g.store.LatestScans(100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the scans could not be read")
		return
	}
	writeJSON(w, http.StatusOK, countsOnly(list))
}
