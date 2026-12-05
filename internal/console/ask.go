package console

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// The Ask tab: a one-on-one chat where a person asks for data from their
// stacks and gets back an Excel sheet, slides or a short-lived analytics
// page. Server-rendered like every other page: a question is a form post;
// while an answer is being made the page reloads itself every few seconds
// (meta refresh), so no script runs in the console.

// askKeyType is the credential type that holds the team's Claude key.
const askKeyType = "anthropic.ask_key"

const (
	askQuestionMax = 4000
	askReasonMax   = 500
	askTitleMax    = 80
)

func askRoutes(s *Server) []struct {
	pattern string
	h       http.HandlerFunc
} {
	return []struct {
		pattern string
		h       http.HandlerFunc
	}{
		{"GET /ask", s.requireSession(s.askPage)},
		{"POST /ask", s.requireSession(s.askStart)},
		{"POST /ask/setup", s.requireRole(s.askSetup, RoleAdmin)},
		{"GET /ask/metrics", s.requireRole(s.askMetricsPage, RoleAdmin)},
		{"GET /ask/c/{conv}", s.requireSession(s.askConvPage)},
		{"POST /ask/c/{conv}/messages", s.requireSession(s.askFollowUp)},
		{"POST /ask/c/{conv}/feedback", s.requireSession(s.askFeedback)},
		{"GET /ask/files/{art}", s.requireSession(s.askDownload)},
		{"GET /ask/sites/{art}", s.requireSession(s.askSite)},
		{"GET /ask/sites/{art}/raw", s.requireSession(s.askSiteRaw)},
		{"POST /ask/settings", s.requireRole(s.askSettings, RoleAdmin)},
		{"GET /ask/apps", s.requireRole(s.askAppsPage, RoleAdmin)},
		{"POST /ask/apps", s.requireRole(s.askAppsSet, RoleAdmin)},
		{"POST /ask/files/{art}/keep", s.requireSession(s.askKeep)},
		{"POST /ask/files/{art}/refresh", s.requireSession(s.askRefresh)},
		{"POST /ask/goals", s.requireSession(s.askGoalCreate)},
		{"POST /ask/goals/{goal}/refresh", s.requireSession(s.askGoalRefresh)},
		{"POST /ask/goals/{goal}/delete", s.requireSession(s.askGoalDelete)},
	}
}

// --- what the pages draw ---

type askView struct {
	CSRF string
	// State is where Ask stands for the team: nokey, twokeys, setup,
	// stale, checking, checkfailed or ready. CheckDetail says why the
	// setup check failed.
	State       string
	CheckDetail string
	// Paused, when set, says Ask is paused by the team's monthly cap.
	Paused   string
	Checking bool
	// Apps and Unreached are the app tools page's; Spend and Cap the
	// metrics page's.
	Apps       []askAppView
	Unreached  []string
	Spend, Cap string
	CapDollars int64
	TeamAdmin  bool
	ReadOnly   bool // a contributor: stack summaries only
	AddKeyLink string
	Question   string
	Want       string
	Wants      []filterChoice
	Convs      []askConvRow
	Kept       []askArtRow
	Goals      []askGoalRow
	Conv       *askConvView
	Metrics    *askMetrics
}

type askConvRow struct {
	ID, Title, When, State, Tone string
}

type askConvView struct {
	ID, Title, Want string
	Turns           []askTurnRow
	Running         bool
	Cost            string
	CanAsk          bool
	Why             string // why a follow-up cannot be asked now
}

type askTurnRow struct {
	ID, Question, State, Tone, Status, Answer, Reason, When, Kind string
	Running, Ended, Retry                                         bool
	Rating                                                        int
	Artifacts                                                     []askArtRow
}

type askArtRow struct {
	ID, Name, Kind, KindWords, Size, Expiry, When string
	Kept, Deleted, Site, Mine                     bool
}

type askGoalRow struct {
	ID, Title, Metric, Comparator, Target, Last, LastAt, Tone, Verdict, Schedule, By string
	Mine, CanDelete                                                                  bool
}

func (s *Server) askState(r *http.Request) string {
	state, _ := s.askStateDetail(r)
	return state
}

func (s *Server) askStateDetail(r *http.Request) (string, string) {
	st := stateOf(r)
	cred, err := s.vault.ServiceFacts(r.Context(), st.member.TeamID, askKeyType)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return "nokey", ""
	case errors.Is(err, vault.ErrAmbiguous):
		return "twokeys", ""
	case err != nil:
		panic(err)
	}
	ag, err := s.store.AskAgent(st.member.TeamID)
	if errors.Is(err, ErrNotFound) {
		return "setup", ""
	}
	if err != nil {
		panic(err)
	}
	if ag.CredID != cred.ID || ag.CredVersion != cred.Version || ag.ConfigVersion != askConfigVersion {
		return "stale", ""
	}
	switch ag.CheckState {
	case "checking":
		return "checking", ""
	case "failed":
		return "checkfailed", ag.CheckDetail
	}
	return "ready", ""
}

// askStateWords says why Ask cannot answer yet, for a refused post.
func askStateWords(state string, admin bool) string {
	switch state {
	case "nokey":
		if admin {
			return "Your team has no Claude API key for Ask yet. Add one under Credentials as a team credential of the type Claude API key for Ask, then set Ask up."
		}
		return "Your team has no Claude API key for Ask yet. Ask a team admin to add one."
	case "twokeys":
		return "Your team has more than one Claude API key for Ask. A team admin should delete all but one under Credentials."
	case "setup":
		if admin {
			return "Ask is not set up yet. Set it up on the Ask page first."
		}
		return "Ask is not set up yet. Ask a team admin to set it up on the Ask page."
	case "stale":
		if admin {
			return "The team's Claude key or Ask itself changed. Set Ask up again on the Ask page."
		}
		return "The team's Claude key or Ask itself changed. Ask a team admin to set Ask up again on the Ask page."
	case "checking":
		return "Ask is checking its sandbox after setup. This takes a minute or two; the Ask page reloads until it is done."
	case "checkfailed":
		if admin {
			return "Ask's setup check failed, so Ask is off. The Ask page says why."
		}
		return "Ask's setup check failed, so Ask is off. A team admin can see why on the Ask page."
	}
	return ""
}

// askLimitsFor is what a new turn of the account is checked against.
func (s *Server) askLimitsFor(teamID, accountID int64) askLimits {
	capCents, err := s.store.AskCap(teamID)
	if err != nil {
		panic(err)
	}
	return askLimits{TeamID: teamID, AccountID: accountID, Now: s.now(), CapCents: capCents}
}

// askAddProblem turns a refused new turn into words, or "" for another
// error.
func askAddProblem(err error) string {
	var le askLimitError
	switch {
	case errors.As(err, &le):
		return le.msg
	case errors.Is(err, errAskBusy):
		return "Ask is still answering the last question of this conversation, or is busy. Wait a moment, then ask again."
	}
	return ""
}

func askWants(chosen string) []filterChoice {
	out := []filterChoice{}
	for _, w := range []string{"any", "xlsx", "pptx", "html"} {
		out = append(out, filterChoice{Value: w, Selected: w == chosen})
	}
	return out
}

func (s *Server) askBase(r *http.Request) (page, *askView) {
	st := stateOf(r)
	v := &askView{TeamAdmin: st.member.Role == RoleAdmin, ReadOnly: st.member.Role == RoleContributor, AddKeyLink: "/credentials/new?type=" + askKeyType, Want: "any", CSRF: st.session.CSRF}
	v.State, v.CheckDetail = s.askStateDetail(r)
	v.Wants = askWants(v.Want)
	l := s.askLimitsFor(st.member.TeamID, st.account.ID)
	if spent, err := s.store.AskTeamSpend(st.member.TeamID, monthStart(l.Now)); err != nil {
		panic(err)
	} else if spent >= l.CapCents {
		v.Paused = fmt.Sprintf("Ask is paused for your team: it spent %s of its %s monthly limit on the team's Claude key. It starts again on %s.",
			cents(spent), cents(l.CapCents), monthStart(l.Now).AddDate(0, 1, 0).Format("2 January"))
		if v.TeamAdmin {
			v.Paused += " You can raise the limit on the page How Ask is going."
		} else {
			v.Paused += " A team admin can raise the limit."
		}
	}
	if v.State == "checking" {
		v.Checking = true
	}
	return page{Title: "Ask", Account: st.account, CSRF: st.session.CSRF}, v
}

func (s *Server) askPage(w http.ResponseWriter, r *http.Request) {
	p, v := s.askBase(r)
	s.fillAskHome(r, v)
	p.Ask, p.Refresh = v, v.Checking
	s.render(w, http.StatusOK, "ask", p)
}

func (s *Server) fillAskHome(r *http.Request, v *askView) {
	st := stateOf(r)
	convs, err := s.store.AskConvs(st.member.TeamID, st.account.ID, 30)
	if err != nil {
		panic(err)
	}
	for _, c := range convs {
		row := askConvRow{ID: c.ID, Title: c.Title, When: day(c.UpdatedAt)}
		if turns, err := s.store.AskTurns(c.ID); err == nil && len(turns) > 0 {
			last := turns[len(turns)-1]
			row.State, row.Tone = askStateLabel(last.State)
		}
		v.Convs = append(v.Convs, row)
	}
	kept, err := s.store.AskKeptArtifacts(st.member.TeamID, 30)
	if err != nil {
		panic(err)
	}
	for _, a := range kept {
		v.Kept = append(v.Kept, s.askArtRowOf(a, st.account.ID))
	}
	goals, err := s.store.AskGoals(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	for _, g := range goals {
		v.Goals = append(v.Goals, s.askGoalRowOf(r, g))
	}
}

func askStateLabel(state string) (string, string) {
	switch state {
	case "running":
		return "Working", "warn"
	case "done":
		return "Answered", "ok"
	case "refused":
		return "Declined", "bad"
	case "stopped":
		return "Stopped", "bad"
	}
	return "Failed", "bad"
}

func (s *Server) askArtRowOf(a askArtifact, viewer int64) askArtRow {
	row := askArtRow{ID: a.ID, Name: a.Name, Kind: a.Kind, KindWords: askKindWords[a.Kind], Size: humanSize(a.Size), When: day(a.CreatedAt),
		Kept: a.Kept, Deleted: a.Deleted, Site: a.Kind == "html", Mine: a.AccountID == viewer}
	switch {
	case a.Deleted:
		row.Expiry = "Deleted after 7 days"
	case a.Kept:
		row.Expiry = "Kept"
	default:
		row.Expiry = "Deleted " + day(a.ExpiresAt) + " unless kept"
	}
	return row
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

func (s *Server) askGoalRowOf(r *http.Request, g askGoal) askGoalRow {
	st := stateOf(r)
	row := askGoalRow{ID: g.ID, Title: g.Title, Metric: g.Metric, Comparator: g.Comparator, Schedule: "Refreshed by hand", Tone: "neutral",
		Mine: g.AccountID == st.account.ID, CanDelete: g.AccountID == st.account.ID || st.member.Role == RoleAdmin}
	if g.Schedule == "weekly" {
		row.Schedule = "Weekly refresh asked for (refreshed by hand for now)"
	}
	if g.Target.Valid {
		row.Target = fmtNum(g.Target.Float64)
	}
	if a, err := s.store.AccountByID(g.AccountID); err == nil {
		row.By = a.Email
	}
	if g.Last.Valid {
		row.Last, row.LastAt = fmtNum(g.Last.Float64), day(g.LastAt)
		if g.Target.Valid && g.Comparator != "" {
			met := (g.Comparator == ">=" && g.Last.Float64 >= g.Target.Float64) || (g.Comparator == "<=" && g.Last.Float64 <= g.Target.Float64)
			if met {
				row.Tone, row.Verdict = "ok", "On target"
			} else {
				row.Tone, row.Verdict = "bad", "Off target"
			}
		}
	} else {
		row.Verdict = "No reading yet"
	}
	return row
}

func fmtNum(f float64) string {
	if f == float64(int64(f)) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', 2, 64)
}

// --- asking ---

// askQuestion reads and checks the question field; the error is in words.
func askQuestion(r *http.Request) (string, error) {
	q := strings.TrimSpace(strings.ReplaceAll(r.PostForm.Get("question"), "\r\n", "\n"))
	switch {
	case q == "":
		return "", errors.New("Type a question first.")
	case !utf8.ValidString(q) || strings.ContainsRune(q, 0):
		return "", errors.New("The question has characters Ask cannot read.")
	case utf8.RuneCountInString(q) > askQuestionMax:
		return "", fmt.Errorf("Keep the question under %d characters.", askQuestionMax)
	}
	return q, nil
}

// askCanAsk says, in words, why the account cannot ask now, or "".
func (s *Server) askCanAsk(r *http.Request, convID string) string {
	st := stateOf(r)
	if state := s.askState(r); state != "ready" {
		return askStateWords(state, st.member.Role == RoleAdmin)
	}
	msg, err := askLimitProblem(s.store.db, s.askLimitsFor(st.member.TeamID, st.account.ID), convID)
	if err != nil {
		panic(err)
	}
	return msg
}

func (s *Server) askStart(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	p, v := s.askBase(r)
	want := r.PostForm.Get("want")
	if _, ok := map[string]bool{"any": true, "xlsx": true, "pptx": true, "html": true}[want]; !ok {
		want = "any"
	}
	v.Want, v.Wants = want, askWants(want)
	again := func(status int, msg string) {
		v.Question = r.PostForm.Get("question")
		s.fillAskHome(r, v)
		p.Ask, p.Error = v, msg
		s.render(w, status, "ask", p)
	}
	q, err := askQuestion(r)
	if err != nil {
		again(http.StatusBadRequest, err.Error())
		return
	}
	if why := s.askCanAsk(r, ""); why != "" {
		again(http.StatusConflict, why)
		return
	}
	conv, turn, err := s.newAskConv(st.member.TeamID, st.account.ID, cutRunes(oneLine(q), askTitleMax), want, "", "ask", q)
	if msg := askAddProblem(err); msg != "" {
		again(http.StatusConflict, msg)
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_asked", "conversation "+conv.ID)
	s.startAsk(turn.ID)
	http.Redirect(w, r, "/ask/c/"+conv.ID, http.StatusSeeOther)
}

func (s *Server) newAskConv(teamID, accountID int64, title, want, goalID, kind, question string) (askConv, askTurn, error) {
	id, err := newRowID()
	if err != nil {
		return askConv{}, askTurn{}, err
	}
	tid, err := newRowID()
	if err != nil {
		return askConv{}, askTurn{}, err
	}
	now := s.now()
	conv := askConv{ID: id, TeamID: teamID, AccountID: accountID, Title: title, Want: want, GoalID: goalID, CreatedAt: now, UpdatedAt: now}
	turn, err := s.store.AddAskTurn(askTurn{ID: tid, ConvID: id, Kind: kind, Question: question, Status: "Waiting to start", StartedAt: now}, &conv, s.askLimitsFor(teamID, accountID))
	return conv, turn, err
}

// convFor loads the signed-in account's own conversation, or answers 404.
func (s *Server) convFor(w http.ResponseWriter, r *http.Request) (askConv, bool) {
	st := stateOf(r)
	c, err := s.store.AskConvOf(st.member.TeamID, st.account.ID, r.PathValue("conv"))
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Conversation not found", "There is no conversation of yours at this address. Conversations are private to the person who asked.")
		return c, false
	}
	if err != nil {
		panic(err)
	}
	return c, true
}

func (s *Server) askConvPage(w http.ResponseWriter, r *http.Request) {
	conv, ok := s.convFor(w, r)
	if !ok {
		return
	}
	s.renderConv(w, r, conv, http.StatusOK, "", "")
}

func (s *Server) renderConv(w http.ResponseWriter, r *http.Request, conv askConv, status int, errMsg, question string) {
	st := stateOf(r)
	p, v := s.askBase(r)
	p.Title = conv.Title
	turns, err := s.store.AskTurns(conv.ID)
	if err != nil {
		panic(err)
	}
	arts, err := s.store.AskArtifacts(conv.ID)
	if err != nil {
		panic(err)
	}
	ratings, err := s.store.AskFeedbackOf(conv.ID, st.account.ID)
	if err != nil {
		panic(err)
	}
	cv := &askConvView{ID: conv.ID, Title: conv.Title, Want: askWantWords[conv.Want]}
	if conv.CostCents > 0 {
		cv.Cost = fmt.Sprintf("$%d.%02d of the team's Claude key so far (cap $%d.%02d)", conv.CostCents/100, conv.CostCents%100, askBudgetCents/100, askBudgetCents%100)
	}
	for _, t := range turns {
		row := askTurnRow{ID: t.ID, Question: t.Question, Answer: t.Answer, Reason: t.Reason, Status: t.Status, When: day(t.StartedAt), Kind: t.Kind,
			Running: t.State == "running", Ended: t.State != "running", Rating: ratings[t.ID],
			Retry: t.State == "failed" || t.State == "stopped" || t.State == "refused"}
		row.State, row.Tone = askStateLabel(t.State)
		for _, a := range arts {
			if a.TurnID == t.ID {
				row.Artifacts = append(row.Artifacts, s.askArtRowOf(a, st.account.ID))
			}
		}
		if row.Running {
			cv.Running = true
		}
		cv.Turns = append(cv.Turns, row)
	}
	cv.Why = s.askCanAsk(r, conv.ID)
	if cv.Running {
		cv.Why = "Ask is still answering. This page reloads every few seconds until it is done."
	}
	cv.CanAsk = cv.Why == ""
	v.Conv, v.Question = cv, question
	p.Ask, p.Error, p.Refresh = v, errMsg, cv.Running
	s.render(w, status, "ask_conv", p)
}

func (s *Server) askFollowUp(w http.ResponseWriter, r *http.Request) {
	conv, ok := s.convFor(w, r)
	if !ok {
		return
	}
	q, err := askQuestion(r)
	if err != nil {
		s.renderConv(w, r, conv, http.StatusBadRequest, err.Error(), r.PostForm.Get("question"))
		return
	}
	s.askMore(w, r, conv, "ask", q)
}

// askMore adds a turn to a conversation and starts it.
func (s *Server) askMore(w http.ResponseWriter, r *http.Request, conv askConv, kind, q string) {
	st := stateOf(r)
	if why := s.askCanAsk(r, conv.ID); why != "" {
		s.renderConv(w, r, conv, http.StatusConflict, why, "")
		return
	}
	tid, err := newRowID()
	if err != nil {
		panic(err)
	}
	turn, err := s.store.AddAskTurn(askTurn{ID: tid, ConvID: conv.ID, Kind: kind, Question: q, Status: "Waiting to start", StartedAt: s.now()}, nil, s.askLimitsFor(conv.TeamID, st.account.ID))
	if msg := askAddProblem(err); msg != "" {
		s.renderConv(w, r, conv, http.StatusConflict, msg, q)
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_asked", "conversation "+conv.ID)
	s.startAsk(turn.ID)
	http.Redirect(w, r, "/ask/c/"+conv.ID, http.StatusSeeOther)
}

func (s *Server) askFeedback(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	conv, ok := s.convFor(w, r)
	if !ok {
		return
	}
	t, err := s.store.askTurn(r.PostForm.Get("turn"))
	if err != nil || t.ConvID != conv.ID {
		s.message(w, http.StatusNotFound, "Answer not found", "There is no such answer in this conversation. Go back and reload the page.")
		return
	}
	if t.State == "running" {
		s.renderConv(w, r, conv, http.StatusConflict, "Wait for the answer to finish before rating it.", "")
		return
	}
	rating := map[string]int{"up": 1, "down": -1}[r.PostForm.Get("rating")]
	if rating == 0 {
		s.renderConv(w, r, conv, http.StatusBadRequest, "Pick thumbs up or thumbs down.", "")
		return
	}
	reason := cutRunes(oneLine(r.PostForm.Get("reason")), askReasonMax)
	if err := s.store.PutAskFeedback(t.ID, conv.TeamID, st.account.ID, rating, reason, s.now()); err != nil {
		panic(err)
	}
	http.Redirect(w, r, "/ask/c/"+conv.ID+"#turn-"+strconv.Itoa(t.Idx), http.StatusSeeOther)
}

func (s *Server) askKeep(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	a, err := s.store.AskArtifactOfTeam(st.member.TeamID, r.PathValue("art"))
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "File not found", "There is no Ask file at this address in your team.")
		return
	}
	if err != nil {
		panic(err)
	}
	keep := r.PostForm.Get("keep") == "1"
	if err := s.store.KeepAskArtifact(st.member.TeamID, a.ID, keep, st.account.ID, s.now(), askKeepFor); errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusGone, "This file was deleted", "Ask deletes files 7 days after it makes them unless someone keeps them, so it can no longer be kept.")
		return
	} else if err != nil {
		panic(err)
	}
	kind := "keep"
	if !keep {
		kind = "unkeep"
	}
	if err := s.store.AskEvent(a.TeamID, a.ConvID, a.ID, st.account.ID, kind, s.now()); err != nil {
		panic(err)
	}
	if a.AccountID == st.account.ID {
		http.Redirect(w, r, "/ask/c/"+a.ConvID, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/ask", http.StatusSeeOther)
}

// ownArtifact loads an artifact made in one of the account's own
// conversations, or answers 404.
func (s *Server) ownArtifact(w http.ResponseWriter, r *http.Request, id string) (askArtifact, askConv, bool) {
	st := stateOf(r)
	a, err := s.store.AskArtifactOfTeam(st.member.TeamID, id)
	if err == nil && a.AccountID == st.account.ID {
		if c, err := s.store.AskConvOf(st.member.TeamID, st.account.ID, a.ConvID); err == nil {
			return a, c, true
		}
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		panic(err)
	}
	s.message(w, http.StatusNotFound, "File not found", "There is no Ask file of yours at this address. Only the person who asked can refresh it or save it as a report.")
	return a, askConv{}, false
}

func (s *Server) askRefresh(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	a, conv, ok := s.ownArtifact(w, r, r.PathValue("art"))
	if !ok {
		return
	}
	if err := s.store.AskEvent(a.TeamID, a.ConvID, a.ID, st.account.ID, "refresh", s.now()); err != nil {
		panic(err)
	}
	q := "Make " + a.Name + " again with fresh data from the tools. Keep the same layout and say what changed since the last one."
	s.askMore(w, r, conv, "refresh", q)
}

// --- goals ---

func (s *Server) askGoalCreate(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	a, conv, ok := s.ownArtifact(w, r, r.PostForm.Get("art"))
	if !ok {
		return
	}
	bad := func(msg string) { s.renderConv(w, r, conv, http.StatusBadRequest, msg, "") }
	title := cutRunes(oneLine(r.PostForm.Get("title")), askTitleMax)
	if title == "" {
		title = conv.Title
	}
	metric := cutRunes(oneLine(r.PostForm.Get("metric")), 80)
	cmp := r.PostForm.Get("comparator")
	if cmp != ">=" && cmp != "<=" {
		cmp = ""
	}
	var target sql.NullFloat64
	if t := strings.TrimSpace(r.PostForm.Get("target")); t != "" {
		f, err := strconv.ParseFloat(t, 64)
		if err != nil || f != f || f > 1e15 || f < -1e15 {
			bad("The target must be a number, such as 10.")
			return
		}
		target = sql.NullFloat64{Float64: f, Valid: true}
	}
	if (cmp != "" || target.Valid) && metric == "" {
		bad("Name the number to track (such as deploys per week) to give it a target.")
		return
	}
	if target.Valid && cmp == "" {
		cmp = ">="
	}
	schedule := "manual"
	if r.PostForm.Get("schedule") == "weekly" {
		schedule = "weekly"
	}
	turns, err := s.store.AskTurns(conv.ID)
	if err != nil || len(turns) == 0 {
		bad("This conversation has no question to save.")
		return
	}
	id, err := newRowID()
	if err != nil {
		panic(err)
	}
	g := askGoal{ID: id, TeamID: st.member.TeamID, AccountID: st.account.ID, Title: title, Question: turns[0].Question, Want: conv.Want,
		Metric: metric, Comparator: cmp, Target: target, Schedule: schedule, Source: a.ID, CreatedAt: s.now()}
	if a.Kind != "" && g.Want == "any" {
		g.Want = a.Kind
	}
	if err := s.store.CreateAskGoal(g); err != nil {
		panic(err)
	}
	if err := s.store.AskEvent(a.TeamID, a.ConvID, a.ID, st.account.ID, "goal_saved", s.now()); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_goal_saved", "goal "+g.ID)
	http.Redirect(w, r, "/ask#goals", http.StatusSeeOther)
}

func (s *Server) goalFor(w http.ResponseWriter, r *http.Request) (askGoal, bool) {
	st := stateOf(r)
	g, err := s.store.AskGoalOfTeam(st.member.TeamID, r.PathValue("goal"))
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Report not found", "There is no saved report at this address in your team.")
		return g, false
	}
	if err != nil {
		panic(err)
	}
	return g, true
}

// askGoalPrompt is the question a goal's refresh asks.
func askGoalPrompt(g askGoal) string {
	q := g.Question + "\n\nThis is a saved living report being refreshed: use fresh data from the tools and make the same deliverable again."
	if g.Metric != "" {
		q += " Compute the number \"" + g.Metric + "\" and call report_metric with exactly that name and its value."
	}
	return q
}

func (s *Server) askGoalRefresh(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	g, ok := s.goalFor(w, r)
	if !ok {
		return
	}
	if g.AccountID != st.account.ID {
		s.message(w, http.StatusForbidden, "Only its maker refreshes a report", "A refresh reads your stacks with the role of the person who saved the report and spends the team's Claude key in their name, so only they can start one.")
		return
	}
	if why := s.askCanAsk(r, ""); why != "" {
		s.message(w, http.StatusConflict, "Ask cannot refresh this now", why)
		return
	}
	conv, turn, err := s.newAskConv(g.TeamID, st.account.ID, cutRunes("Refresh: "+g.Title, askTitleMax), g.Want, g.ID, "goal", askGoalPrompt(g))
	if msg := askAddProblem(err); msg != "" {
		s.message(w, http.StatusConflict, "Ask cannot refresh this now", msg)
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_goal_refreshed", "goal "+g.ID)
	s.startAsk(turn.ID)
	http.Redirect(w, r, "/ask/c/"+conv.ID, http.StatusSeeOther)
}

func (s *Server) askGoalDelete(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	g, ok := s.goalFor(w, r)
	if !ok {
		return
	}
	if g.AccountID != st.account.ID && st.member.Role != RoleAdmin {
		s.message(w, http.StatusForbidden, "You cannot delete this report", "Only the person who saved a report, or a team admin, can delete it.")
		return
	}
	if err := s.store.DeleteAskGoal(st.member.TeamID, g.ID); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_goal_deleted", "goal "+g.ID)
	http.Redirect(w, r, "/ask#goals", http.StatusSeeOther)
}

// --- setup ---

// askSetup makes (or updates) the team's agent and environment in the
// team's own Anthropic organisation. It is the one place the console
// creates them; answering a question never does.
func (s *Server) askSetup(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	vals, cred, err := s.vault.ServiceValues(r.Context(), st.member.TeamID, askKeyType)
	if err != nil {
		state := "nokey"
		if errors.Is(err, vault.ErrAmbiguous) {
			state = "twokeys"
		}
		s.message(w, http.StatusConflict, "Ask cannot be set up yet", askStateWords(state, true))
		return
	}
	have, retire := askAgent{}, ""
	if ag, err := s.store.AskAgent(st.member.TeamID); err == nil && ag.CredID == cred.ID {
		// The same key: update the agent in place (Provision makes new
		// ones when the key now belongs to another organisation). A new
		// key may belong to another organisation, so it gets its own.
		have = ag.askAgent
		if ag.ConfigVersion < askEnvLockedVersion {
			// Made when the sandbox could reach package registries: make
			// a locked one instead, and retire the old one below.
			retire = have.EnvironmentID
			have.EnvironmentID = ""
		}
	}
	ag, err := s.ask.ai.Provision(r.Context(), vals["key"], have)
	if err != nil {
		s.message(w, http.StatusBadGateway, "Ask could not be set up", askAPIProblem(err))
		return
	}
	if retire != "" && retire != ag.EnvironmentID {
		// Conversations whose session runs in the old environment end.
		if err := s.store.CloseAskConvsOfTeam(st.member.TeamID, "Ask was set up again with a sandbox that has no network."); err != nil {
			panic(err)
		}
		if err := s.ask.ai.RetireEnvironment(r.Context(), vals["key"], retire); err != nil {
			s.log.ErrorContext(r.Context(), "Ask's old environment could not be archived", "environment", retire, "err", err)
		}
	}
	row := askAgentRow{askAgent: ag, ConfigVersion: askConfigVersion, CredID: cred.ID, CredVersion: cred.Version}
	if err := s.store.PutAskAgent(st.member.TeamID, row, st.account.ID, s.now()); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "ask_setup", fmt.Sprintf("team %d", st.member.TeamID))
	// Ask stays off until the sandbox check passes.
	s.startAskCheck(st.member.TeamID, row, vals["key"])
	http.Redirect(w, r, "/ask", http.StatusSeeOther)
}
