package console

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// How Ask's success is measured (spec §6). There is no right answer to
// check a question against, so Ask watches what people do with what it
// made: how long until the first file, how many corrections before they
// were satisfied, whether they opened, downloaded, kept, shared or
// refreshed it, their thumbs, and what failed and what it cost. A team
// admin sees it here for the last askWeeks weeks.

const askWeeks = 8

type askMetrics struct {
	Since                   string
	Weeks                   []askWeek
	Askers, Convs, Turns    int
	Artifacts, Kept, Shared int
	Opened, Downloaded      int
	Refreshes, GoalsSaved   int
	Up, Down                int
	Satisfaction            string
	FirstFile               string // median time to the first file
	Corrections             string // average follow-ups after the first file, before satisfied
	Failed, Refused         int
	ToolErrors, ToolCalls   int
	Cost                    string
	Top                     []askTopRow
	Failures                []askFailRow
	Downvotes               []askFailRow
}

type askWeek struct {
	Label                                                  string
	Askers, Convs, Turns, Artifacts, Kept, Up, Down, Fails int
	Cost                                                   string
}

type askTopRow struct {
	Question         string
	Count, Up, Down  int
	Files, Refreshed int
}

type askFailRow struct {
	When, Who, Question, Reason string
}

func cents(c int64) string { return fmt.Sprintf("$%d.%02d", c/100, c%100) }

func weekStart(t time.Time) time.Time {
	t = t.UTC()
	d := (int(t.Weekday()) + 6) % 7 // Monday is 0
	y, m, dd := t.AddDate(0, 0, -d).Date()
	return time.Date(y, m, dd, 0, 0, 0, 0, time.UTC)
}

func (s *Server) askMetricsPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	p, v := s.askBase(r)
	p.Title = "Ask: how it is going"
	m, err := s.askMetricsOf(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	v.Metrics = m
	capCents, err := s.store.AskCap(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	spent, err := s.store.AskTeamSpend(st.member.TeamID, monthStart(s.now()))
	if err != nil {
		panic(err)
	}
	v.Spend, v.Cap, v.CapDollars = cents(spent), cents(capCents), capCents/100
	p.Ask = v
	s.render(w, http.StatusOK, "ask_metrics", p)
}

func (s *Server) askMetricsOf(teamID int64) (*askMetrics, error) {
	now := s.now()
	first := weekStart(now).AddDate(0, 0, -7*(askWeeks-1))
	m := &askMetrics{Since: first.Format("2 January 2006")}
	weeks := make([]askWeek, askWeeks)
	weekCost := make([]int64, askWeeks)
	weekAskers := make([]map[int64]bool, askWeeks)
	for i := range weeks {
		weeks[i].Label = "Week of " + first.AddDate(0, 0, 7*i).Format("2 Jan")
		weekAskers[i] = map[int64]bool{}
	}
	wk := func(t time.Time) int {
		i := int(weekStart(t).Sub(first).Hours() / (24 * 7))
		if i < 0 || i >= askWeeks {
			return -1
		}
		return i
	}
	emails := map[int64]string{}
	who := func(id int64) string {
		if e, ok := emails[id]; ok {
			return e
		}
		e := "someone who left"
		if a, err := s.store.AccountByID(id); err == nil {
			e = a.Email
		}
		emails[id] = e
		return e
	}

	type convInfo struct {
		created    time.Time
		account    int64
		firstQ     string
		firstFile  time.Time
		fileTurn   int
		satisfied  time.Time
		turnStarts map[int]time.Time
		turnKinds  map[int]string
		files      int
		refreshed  int
		up, down   int
	}
	convs := map[string]*convInfo{}
	turnConv := map[string]string{}
	turnIdx := map[string]int{}

	rows, err := s.store.db.Query(`SELECT c.id, c.account_id, c.created_at, t.id, t.idx, t.kind, t.state, t.reason, t.question, t.started_at, t.cost_cents, t.tool_calls, t.tool_errors
		FROM ask_turns t JOIN ask_conversations c ON c.id = t.conversation_id WHERE c.team_id = ? AND c.created_at >= ? ORDER BY t.started_at`, teamID, ts(first))
	if err != nil {
		return nil, err
	}
	askers := map[int64]bool{}
	var totalCost int64
	for rows.Next() {
		var cid, created, tid, kind, state, reason, q, started string
		var acct, cost int64
		var idx, calls, errs int
		if err := rows.Scan(&cid, &acct, &created, &tid, &idx, &kind, &state, &reason, &q, &started, &cost, &calls, &errs); err != nil {
			rows.Close()
			return nil, err
		}
		ci := convs[cid]
		if ci == nil {
			ci = &convInfo{created: parseTS(created), account: acct, fileTurn: -1, turnStarts: map[int]time.Time{}, turnKinds: map[int]string{}}
			convs[cid] = ci
		}
		turnConv[tid], turnIdx[tid] = cid, idx
		at := parseTS(started)
		ci.turnStarts[idx], ci.turnKinds[idx] = at, kind
		if idx == 0 {
			ci.firstQ = q
		}
		m.Turns++
		m.ToolCalls += calls
		m.ToolErrors += errs
		totalCost += cost
		askers[acct] = true
		if i := wk(at); i >= 0 {
			weeks[i].Turns++
			weekCost[i] += cost
			weekAskers[i][acct] = true
			if idx == 0 {
				weeks[i].Convs++
			}
			if state == "failed" || state == "refused" || state == "stopped" {
				weeks[i].Fails++
			}
		}
		switch state {
		case "failed", "stopped":
			m.Failed++
			m.Failures = append(m.Failures, askFailRow{When: day(at), Who: who(acct), Question: cutRunes(oneLine(q), 120), Reason: reason})
		case "refused":
			m.Refused++
			m.Failures = append(m.Failures, askFailRow{When: day(at), Who: who(acct), Question: cutRunes(oneLine(q), 120), Reason: reason})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	m.Askers, m.Convs = len(askers), len(convs)
	m.Cost = cents(totalCost)
	for i := range weeks {
		weeks[i].Askers = len(weekAskers[i])
		weeks[i].Cost = cents(weekCost[i])
	}

	// Files.
	rows, err = s.store.db.Query(`SELECT conversation_id, turn_id, created_at, kept FROM ask_artifacts WHERE team_id = ? AND created_at >= ? ORDER BY created_at`, teamID, ts(first))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cid, tid, created string
		var kept bool
		if err := rows.Scan(&cid, &tid, &created, &kept); err != nil {
			rows.Close()
			return nil, err
		}
		at := parseTS(created)
		m.Artifacts++
		if kept {
			m.Kept++
		}
		if i := wk(at); i >= 0 {
			weeks[i].Artifacts++
			if kept {
				weeks[i].Kept++
			}
		}
		if ci := convs[cid]; ci != nil {
			ci.files++
			if ci.firstFile.IsZero() {
				ci.firstFile = at
				if idx, ok := turnIdx[tid]; ok {
					ci.fileTurn = idx
				}
			}
		}
	}
	rows.Close()

	// What people did with them.
	rows, err = s.store.db.Query(`SELECT conversation_id, kind, at FROM ask_events WHERE team_id = ? AND at >= ? ORDER BY at`, teamID, ts(first))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var cid, kind, at string
		if err := rows.Scan(&cid, &kind, &at); err != nil {
			rows.Close()
			return nil, err
		}
		t := parseTS(at)
		ci := convs[cid]
		switch kind {
		case "open":
			m.Opened++
		case "download":
			m.Downloaded++
		case "shared_open", "shared_download":
			m.Shared++
		case "refresh":
			m.Refreshes++
			if ci != nil {
				ci.refreshed++
			}
		case "goal_saved":
			m.GoalsSaved++
		}
		// Satisfied: they used it, kept it or saved it as a report.
		if ci != nil && ci.satisfied.IsZero() && (kind == "open" || kind == "download" || kind == "keep" || kind == "goal_saved") {
			ci.satisfied = t
		}
	}
	rows.Close()

	// Thumbs.
	rows, err = s.store.db.Query(`SELECT f.turn_id, f.rating, f.reason, f.at, t.question FROM ask_feedback f JOIN ask_turns t ON t.id = f.turn_id WHERE f.team_id = ? AND f.at >= ? ORDER BY f.at DESC`, teamID, ts(first))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var tid, reason, at, q string
		var rating int
		if err := rows.Scan(&tid, &rating, &reason, &at, &q); err != nil {
			rows.Close()
			return nil, err
		}
		t := parseTS(at)
		i := wk(t)
		ci := convs[turnConv[tid]]
		if rating > 0 {
			m.Up++
			if i >= 0 {
				weeks[i].Up++
			}
			if ci != nil {
				ci.up++
				if ci.satisfied.IsZero() || t.Before(ci.satisfied) {
					ci.satisfied = t
				}
			}
		} else {
			m.Down++
			if i >= 0 {
				weeks[i].Down++
			}
			if ci != nil {
				ci.down++
			}
			if len(m.Downvotes) < 20 {
				m.Downvotes = append(m.Downvotes, askFailRow{When: day(t), Question: cutRunes(oneLine(q), 120), Reason: reason})
			}
		}
	}
	rows.Close()

	if m.Up+m.Down > 0 {
		m.Satisfaction = fmt.Sprintf("%d%%", m.Up*100/(m.Up+m.Down))
	}
	var firsts []time.Duration
	corrections, withFile := 0, 0
	top := map[string]*askTopRow{}
	for _, ci := range convs {
		if !ci.firstFile.IsZero() {
			firsts = append(firsts, ci.firstFile.Sub(ci.created))
			withFile++
			// Follow-up questions after the first file, before the person
			// was satisfied (or all of them, when they never were).
			for idx, at := range ci.turnStarts {
				if idx > ci.fileTurn && ci.fileTurn >= 0 && ci.turnKinds[idx] == "ask" && (ci.satisfied.IsZero() || at.Before(ci.satisfied)) {
					corrections++
				}
			}
		}
		k := strings.ToLower(oneLine(ci.firstQ))
		if k == "" {
			continue
		}
		row := top[k]
		if row == nil {
			row = &askTopRow{Question: cutRunes(oneLine(ci.firstQ), 120)}
			top[k] = row
		}
		row.Count++
		row.Up += ci.up
		row.Down += ci.down
		row.Files += ci.files
		row.Refreshed += ci.refreshed
	}
	if len(firsts) > 0 {
		sort.Slice(firsts, func(i, j int) bool { return firsts[i] < firsts[j] })
		m.FirstFile = firsts[len(firsts)/2].Round(time.Second).String()
		m.Corrections = fmt.Sprintf("%.1f", float64(corrections)/float64(withFile))
	}
	for _, row := range top {
		m.Top = append(m.Top, *row)
	}
	sort.Slice(m.Top, func(i, j int) bool {
		if m.Top[i].Count != m.Top[j].Count {
			return m.Top[i].Count > m.Top[j].Count
		}
		return m.Top[i].Question < m.Top[j].Question
	})
	if len(m.Top) > 10 {
		m.Top = m.Top[:10]
	}
	sort.SliceStable(m.Failures, func(i, j int) bool { return m.Failures[i].When > m.Failures[j].When })
	if len(m.Failures) > 20 {
		m.Failures = m.Failures[:20]
	}
	for i := len(weeks) - 1; i >= 0; i-- {
		m.Weeks = append(m.Weeks, weeks[i])
	}
	return m, nil
}
