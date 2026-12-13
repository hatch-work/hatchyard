package console

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// shownCalls is how many of the newest calls the calls page reads and draws.
const shownCalls = 200

type callRow struct {
	At       string
	Key      string
	Tool     string
	Status   string
	Duration string
	Args     string
	Error    string
}

type scanRow struct {
	Repo     string
	Commit   string
	Verdict  string // in words
	Tone     string // of the verdict's pill
	Blocking bool
	Received string
	By       string
	Sum      gateway.ScanSummary
	Vulns    vulnTally
	// Link opens the repository's list of vulnerabilities, when it has any.
	Link string
}

// scanDetail is one repository's scan on its own page: the counts, and its
// vulnerabilities as the gateway listed them (at most 500).
type scanDetail struct {
	Repo     string
	Back     string // the scans page
	NotFound bool   // no scan for this repository yet
	Row      scanRow
	Vulns    []vulnRow
	// Cut: the gateway cut the list; Shown of Total are drawn.
	Cut          bool
	Shown, Total int
}

func (s *Server) callsPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Activity", Account: st.account, CSRF: st.session.CSRF, Install: &row}
	p.Changes = s.workspaceChanges(r, in, nil, wsChangesAll)
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "calls", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	calls, err := c.Calls(ctx, gateway.CallFilter{Limit: shownCalls})
	if err != nil {
		p.Reach = s.reachNoteOf(r, in, err)
		s.render(w, http.StatusOK, "calls", p)
		return
	}
	p.CallsRead = true
	for _, k := range calls[:min(len(calls), shownCalls)] {
		p.Calls = append(p.Calls, callRow{At: day(k.At), Key: shorten(k.KeyName), Tool: shorten(k.Tool), Status: shorten(string(k.Status)),
			Duration: strconv.FormatInt(k.DurationMS, 10) + " ms", Args: shorten(k.ArgsSummary), Error: shorten(k.Error)})
	}
	s.render(w, http.StatusOK, "calls", p)
}

// shownScans is how many repositories the scans page draws.
const shownScans = 100

// scansPage is the latest scan of each repository, with counts only; with
// ?repo=org/name it is that repository's scan and its vulnerabilities, in
// one call to the gateway.
func (s *Server) scansPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Repositories & builds", Account: st.account, CSRF: st.session.CSRF, Install: &row}
	repo, oneRepo := r.URL.Query()["repo"]
	if oneRepo {
		name := ""
		if len(repo) == 1 {
			name = repo[0]
		}
		if len(name) > 200 || !scanRepoPattern.MatchString(name) {
			p.Error = "That is not a repository name. Repository names look like org/name."
			s.render(w, http.StatusBadRequest, "scans", p)
			return
		}
		s.repoScanPage(w, r, in, p, name)
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "scans", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	scans, err := c.LatestScans(ctx)
	if err != nil {
		p.Reach = s.reachNoteOf(r, in, err)
		s.render(w, http.StatusOK, "scans", p)
		return
	}
	p.ScansRead = true
	for _, sc := range scans[:min(len(scans), shownScans)] {
		sr := scanRowOf(sc)
		if sr.Vulns.Total > 0 && scanRepoPattern.MatchString(sc.Repo) {
			sr.Link = "/installs/" + in.ID + "/scans?" + url.Values{"repo": {sc.Repo}}.Encode()
		}
		p.Scans = append(p.Scans, sr)
	}
	s.render(w, http.StatusOK, "scans", p)
}

func (s *Server) repoScanPage(w http.ResponseWriter, r *http.Request, in *Install, p page, repo string) {
	d := &scanDetail{Repo: repo, Back: "/installs/" + in.ID + "/scans"}
	p.ScanDetail = d
	c, ok := s.installClient(in)
	if !ok {
		p.Reach = s.keyUnreadableNote(r, in)
		s.render(w, http.StatusOK, "scans", p)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	sc, err := c.LatestRepoScan(ctx, repo)
	if client.StatusCode(err) == http.StatusNotFound {
		d.NotFound = true
		s.render(w, http.StatusNotFound, "scans", p)
		return
	}
	if err != nil {
		p.Reach = s.reachNoteOf(r, in, err)
		s.render(w, http.StatusOK, "scans", p)
		return
	}
	p.ScansRead = true
	d.Row = scanRowOf(sc.Scan)
	list := sc.Vulnerabilities[:min(len(sc.Vulnerabilities), gatewayMaxVulns)]
	d.Vulns = vulnRows(list)
	d.Shown, d.Total = len(list), max(d.Row.Vulns.Total, len(list))
	d.Cut = sc.VulnerabilitiesTruncated || d.Shown < d.Total
	s.render(w, http.StatusOK, "scans", p)
}

// gatewayMaxVulns is the most vulnerabilities the gateway lists for one
// repository; the page draws no more than that whatever it is sent.
const gatewayMaxVulns = 500

func scanRowOf(sc gateway.Scan) scanRow {
	commit := sc.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	word, tone := scanVerdict(sc.Verdict)
	return scanRow{Repo: shorten(sc.Repo), Commit: shorten(commit), Verdict: word, Tone: tone, Blocking: sc.Blocking,
		Received: day(sc.ReceivedAt), By: shorten(sc.KeyName), Sum: sc.Summary, Vulns: vulnCounts(sc)}
}
