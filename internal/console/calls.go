package console

import (
	"context"
	"net/http"
	"strconv"

	"github.com/hatch-work/hatchyard/internal/gateway"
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
	VulnRows []vulnRow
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

func (s *Server) scansPage(w http.ResponseWriter, r *http.Request, in *Install) {
	st := stateOf(r)
	row := rowOf(*in)
	p := page{Title: "Repositories & builds", Account: st.account, CSRF: st.session.CSRF, Install: &row}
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
		commit := sc.Commit
		if len(commit) > 12 {
			commit = commit[:12]
		}
		word, tone := scanVerdict(sc.Verdict)
		p.Scans = append(p.Scans, scanRow{Repo: shorten(sc.Repo), Commit: shorten(commit), Verdict: word, Tone: tone, Blocking: sc.Blocking,
			Received: day(sc.ReceivedAt), By: shorten(sc.KeyName), Sum: sc.Summary, Vulns: vulnCounts(sc), VulnRows: vulnRows(sc.Vulns)})
	}
	s.render(w, http.StatusOK, "scans", p)
}
