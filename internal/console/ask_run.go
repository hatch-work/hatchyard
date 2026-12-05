package console

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// How an answer is made. A turn is a row in ask_turns; a worker drives it
// to its end by reading the session's events (not a stream: the list is
// complete every time, so a worker started after a restart carries on from
// where the last one stopped, answering any tool call still waiting).
//
//   - Workers start when a question is posted and on every tick for turns
//     still running without one (AdvanceAsk).
//   - At most askWorkers run at once across all teams; one per turn.
//   - Each tool call checks again that the asker is in the team, with the
//     role they have now. A turn stops when their access ends.
//   - A turn ends after askTurnTimeout whatever happens.
const (
	askWorkers     = 8
	askTurnTimeout = 15 * time.Minute
	// askKeepFor is how long an artifact is kept unless someone keeps it.
	askKeepFor = 7 * 24 * time.Hour
	// askTeamBytes caps what a team's artifacts may take.
	askTeamBytes = 500 << 20
	// askDailyTurns caps one person's questions a day.
	askDailyTurns = 50
	// askAnswerMax caps a stored answer, in characters.
	askAnswerMax = 20000
)

// askRuntime is the server's Ask state: the Claude client and the workers.
type askRuntime struct {
	ai   askAI
	poll time.Duration
	mu   sync.Mutex
	busy map[string]bool // turn ids with a worker
	sem  chan struct{}
	wg   sync.WaitGroup
}

func newAskRuntime(ai askAI) *askRuntime {
	return &askRuntime{ai: ai, poll: time.Second, busy: map[string]bool{}, sem: make(chan struct{}, askWorkers)}
}

// startAsk starts a worker for a running turn unless one runs.
func (s *Server) startAsk(turnID string) {
	rt := s.ask
	rt.mu.Lock()
	if rt.busy[turnID] {
		rt.mu.Unlock()
		return
	}
	rt.busy[turnID] = true
	rt.wg.Add(1)
	rt.mu.Unlock()
	go func() {
		defer func() {
			rt.mu.Lock()
			delete(rt.busy, turnID)
			rt.mu.Unlock()
			rt.wg.Done()
		}()
		defer func() {
			if v := recover(); v != nil {
				fmt.Fprintln(s.log, "hatchyard console: an Ask answer failed unexpectedly")
				s.endAsk(turnID, "failed", "", "Something went wrong on our side while making this answer. Ask again.", nil)
			}
		}()
		s.runAsk(turnID)
	}()
}

// AdvanceAsk starts workers for running turns that have none (after a
// restart) and deletes artifacts past their expiry. The console runs it
// every tick.
func (s *Server) AdvanceAsk(ctx context.Context) {
	if n, err := s.store.ExpireAskArtifacts(s.now()); err != nil {
		fmt.Fprintf(s.log, "hatchyard console: expired Ask files could not be deleted: %v\n", err)
	} else if n > 0 {
		fmt.Fprintf(s.log, "hatchyard console: deleted %d Ask files past their 7 days.\n", n)
	}
	turns, err := s.store.RunningAskTurns()
	if err != nil {
		fmt.Fprintf(s.log, "hatchyard console: running Ask answers could not be read: %v\n", err)
		return
	}
	for _, t := range turns {
		if ctx.Err() != nil {
			return
		}
		s.startAsk(t.ID)
	}
}

// waitAsk waits for every worker to end. Only tests use it.
func (s *Server) waitAsk() { s.ask.wg.Wait() }

// endAsk records how a turn ended, with the session's usage when known.
func (s *Server) endAsk(turnID, state, answer, reason string, usage *askTurnUsage) {
	var cost, tokens int64
	var active float64
	if usage != nil {
		cost, tokens, active = usage.cost, usage.tokens, usage.active
	}
	if err := s.store.EndAskTurn(turnID, state, cutRunes(answer, askAnswerMax), reason, cost, tokens, active, s.now()); err != nil {
		fmt.Fprintf(s.log, "hatchyard console: an Ask answer could not be saved: %v\n", err)
	}
}

type askTurnUsage struct {
	cost, tokens int64
	active       float64
}

// askKeyFor opens the team's Claude key and checks Ask's setup matches it.
// The error is in plain words for the page.
func (s *Server) askKeyFor(ctx context.Context, teamID int64) (string, askAgentRow, error) {
	vals, cred, err := s.vault.ServiceValues(ctx, teamID, askKeyType)
	switch {
	case errors.Is(err, vault.ErrNotFound):
		return "", askAgentRow{}, errors.New("The team has no Claude API key for Ask any more. A team admin can add one under Credentials.")
	case errors.Is(err, vault.ErrAmbiguous):
		return "", askAgentRow{}, errors.New("The team has more than one Claude API key for Ask. A team admin should delete all but one under Credentials.")
	case err != nil:
		return "", askAgentRow{}, errors.New("The team's Claude API key could not be opened.")
	}
	ag, err := s.store.AskAgent(teamID)
	if err != nil {
		return "", askAgentRow{}, errors.New("Ask is not set up for this team yet. A team admin can set it up on the Ask page.")
	}
	if ag.CredID != cred.ID || ag.CredVersion != cred.Version || ag.ConfigVersion != askConfigVersion {
		return "", askAgentRow{}, errors.New("The team's Claude key or Ask itself changed since Ask was set up. A team admin should set Ask up again on the Ask page.")
	}
	return vals["key"], ag, nil
}

// askMemberNow is the asker's membership now, or an error in words when
// their access has ended.
func (s *Server) askMemberNow(conv askConv) (Membership, error) {
	m, err := s.store.TeamMember(conv.TeamID, conv.AccountID)
	if err != nil || m.Expired(s.now()) {
		return Membership{}, errors.New("The person who asked is no longer in this team, so the answer was stopped.")
	}
	if a, err := s.store.AccountByID(conv.AccountID); err != nil || a.Disabled {
		return Membership{}, errors.New("The account that asked is turned off, so the answer was stopped.")
	}
	return m, nil
}

func (s *Server) runAsk(turnID string) {
	turn, err := s.store.askTurn(turnID)
	if err != nil || turn.State != "running" {
		return
	}
	conv, err := s.store.askConvByID(turn.ConvID)
	if err != nil {
		return
	}
	deadline := turn.StartedAt.Add(askTurnTimeout)
	if !s.now().Before(deadline) {
		s.endAsk(turnID, "failed", "", "This answer took longer than 15 minutes, so it was stopped. Ask again, perhaps for less at once.", nil)
		return
	}
	// The deadline is on the console's clock; the context's own timer
	// follows the real one.
	ctx, cancel := context.WithTimeout(context.Background(), deadline.Sub(s.now()))
	defer cancel()

	// A slot among the workers.
	select {
	case s.ask.sem <- struct{}{}:
	case <-ctx.Done():
		s.endAsk(turnID, "failed", "", "Ask was too busy to start this answer in time. Ask again in a moment.", nil)
		return
	}
	defer func() { <-s.ask.sem }()

	if _, err := s.askMemberNow(conv); err != nil {
		s.endAsk(turnID, "stopped", "", err.Error(), nil)
		return
	}
	key, ag, err := s.askKeyFor(ctx, conv.TeamID)
	if err != nil {
		s.endAsk(turnID, "failed", "", err.Error(), nil)
		return
	}
	ai := s.ask.ai
	if conv.SessionID == "" {
		s.setAskStatus(askCaller{TurnID: turnID}, "Starting")
		sid, err := ai.NewSession(ctx, key, ag.askAgent, "Hatchyard Ask: "+cutRunes(conv.Title, 80))
		if err != nil {
			s.endAsk(turnID, "failed", "", askAPIProblem(err), nil)
			return
		}
		if err := s.store.SetAskSession(conv.ID, sid, s.now()); err != nil {
			s.endAsk(turnID, "failed", "", "The conversation could not be saved.", nil)
			return
		}
		conv.SessionID = sid
	}
	if turn.UserEventID == "" {
		s.setAskStatus(askCaller{TurnID: turnID}, "Sending your question")
		eid, err := ai.SendMessage(ctx, key, conv.SessionID, s.askPrompt(conv, turn))
		if err != nil {
			s.endAsk(turnID, "failed", "", askAPIProblem(err), nil)
			return
		}
		if eid == "" {
			s.endAsk(turnID, "failed", "", "Claude took the question but did not say how to follow it. Ask again.", nil)
			return
		}
		turn.UserEventID = eid
		if err := s.store.SetAskTurnEvent(turnID, eid); err != nil {
			s.endAsk(turnID, "failed", "", "The conversation could not be saved.", nil)
			return
		}
	}
	s.setAskStatus(askCaller{TurnID: turnID}, "Thinking")
	state, answer, reason := s.followAsk(ctx, key, conv, turn)
	var notes []string
	if state == "done" {
		s.setAskStatus(askCaller{TurnID: turnID}, "Collecting the files")
		notes = s.collectAskFiles(ctx, key, conv, turn)
	}
	usage := s.askUsage(ctx, key, conv)
	if len(notes) > 0 {
		answer = strings.TrimSpace(answer + "\n\n" + strings.Join(notes, "\n"))
	}
	s.endAsk(turnID, state, askRedactLong(answer), reason, usage)
}

// askPrompt is the message sent for a turn: the question and the kind of
// file wanted.
func (s *Server) askPrompt(conv askConv, t askTurn) string {
	q := t.Question
	if w := askWantWords[conv.Want]; w != "" && t.Idx == 0 {
		q += "\n\n(Deliverable wanted: " + w + ".)"
	}
	return q
}

var askWantWords = map[string]string{
	"xlsx": "an Excel sheet (.xlsx)",
	"pptx": "a slide deck (.pptx)",
	"html": "a short-lived analytics website (one self-contained .html file)",
}

// followAsk reads the session until the turn ends, running the tools the
// agent calls. It returns the end state, the answer text and, for a turn
// that did not end well, why.
func (s *Server) followAsk(ctx context.Context, key string, conv askConv, turn askTurn) (state, answer, reason string) {
	ai := s.ask.ai
	answered := map[string]bool{}
	failures := 0
	for {
		if ctx.Err() != nil {
			return "failed", "", "This answer took longer than 15 minutes, so it was stopped. Ask again, perhaps for less at once."
		}
		events, err := ai.Events(ctx, key, conv.SessionID)
		if err != nil {
			failures++
			if failures >= 5 {
				return "failed", "", askAPIProblem(err)
			}
			s.askSleep(ctx)
			continue
		}
		failures = 0
		start := -1
		for i, e := range events {
			if e.ID == turn.UserEventID {
				start = i
				break
			}
		}
		if start < 0 {
			s.askSleep(ctx)
			continue
		}
		var texts []string
		var pending []maEvent
		lastIdle, lastUser := -1, start
		var idle maEvent
		var lastErr string
		terminated := false
		for i := start + 1; i < len(events); i++ {
			e := events[i]
			switch e.Type {
			case "agent.message":
				for _, c := range e.Content {
					if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
						texts = append(texts, c.Text)
					}
				}
			case "agent.custom_tool_use":
				pending = append(pending, e)
			case "user.custom_tool_result":
				answered[e.CustomToolUseID] = true
				lastUser = i
			case "user.message", "user.interrupt":
				lastUser = i
			case "session.status_idle":
				lastIdle, idle = i, e
			case "session.error":
				lastErr = e.Error.Message
			case "session.status_terminated":
				terminated = true
			}
		}
		answer = strings.Join(texts, "\n\n")
		var todo []maEvent
		for _, p := range pending {
			if !answered[p.ID] {
				todo = append(todo, p)
			}
		}
		if len(todo) > 0 {
			for _, p := range todo {
				res, stop := s.askRunOne(ctx, conv, turn, p)
				if stop != "" {
					return "stopped", answer, stop
				}
				if err := ai.SendToolResult(ctx, key, conv.SessionID, p.ID, res.Text, res.IsError); err != nil {
					return "failed", answer, askAPIProblem(err)
				}
				answered[p.ID] = true
			}
			continue // read again at once: the agent goes on
		}
		if terminated {
			return "failed", answer, "Claude ended this conversation. Start a new one."
		}
		if lastIdle > lastUser {
			switch idle.StopReason.Type {
			case "end_turn":
				return "done", answer, ""
			case "refusal":
				r := "Claude declined to answer this question."
				if c := idle.StopDetails.Category; c != "" {
					r += " (category: " + shorten(c) + ")"
				}
				return "refused", answer, r
			case "budget_reached":
				return "failed", answer, fmt.Sprintf("This conversation reached its spending cap of $%d.%02d on the team's key. Start a new conversation to go on.", askBudgetCents/100, askBudgetCents%100)
			case "retries_exhausted":
				r := "Claude gave up after several failed tries."
				if lastErr != "" {
					r += " It said: " + shorten(askRedactText(lastErr))
				}
				return "failed", answer, r
			}
		}
		s.askSleep(ctx)
	}
}

func (s *Server) askSleep(ctx context.Context) {
	t := time.NewTimer(s.ask.poll)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// askRunOne runs one tool call for the turn, with the asker's role as of
// now. A non-empty stop ends the turn.
func (s *Server) askRunOne(ctx context.Context, conv askConv, turn askTurn, e maEvent) (askToolResult, string) {
	m, err := s.askMemberNow(conv)
	if err != nil {
		return askToolResult{}, err.Error()
	}
	cur, err := s.store.askTurn(turn.ID)
	if err != nil || cur.State != "running" {
		return askToolResult{}, "This answer was stopped."
	}
	var res askToolResult
	if cur.ToolCalls >= askToolsPerTurn {
		res = toolErr(fmt.Sprintf("Ask's limit of %d data reads for one answer is reached. Answer with what you have and say what is missing.", askToolsPerTurn))
	} else {
		c := askCaller{TeamID: conv.TeamID, AccountID: conv.AccountID, Role: m.Role, ConvID: conv.ID, GoalID: conv.GoalID, TurnID: turn.ID}
		res = s.runAskTool(ctx, c, e.Name, e.Input)
	}
	if err := s.store.CountAskTool(turn.ID, res.IsError); err != nil {
		fmt.Fprintf(s.log, "hatchyard console: an Ask tool call could not be counted: %v\n", err)
	}
	s.setAskStatus(askCaller{TurnID: turn.ID}, "Thinking")
	return res, ""
}

// askUsage reads the session's totals, stores them on the conversation and
// returns this turn's share.
func (s *Server) askUsage(ctx context.Context, key string, conv askConv) *askTurnUsage {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	u, err := s.ask.ai.Usage(uctx, key, conv.SessionID)
	if err != nil {
		return nil
	}
	if err := s.store.PutAskUsage(conv.ID, u, s.now()); err != nil {
		return nil
	}
	return &askTurnUsage{
		cost:   max(0, u.Cents()-conv.CostCents),
		tokens: max(0, u.InputTokens+u.OutputTokens-conv.Tokens),
		active: max(0, u.ActiveSeconds-conv.Active),
	}
}

// collectAskFiles takes the files the session wrote that are new, checks
// each and keeps the ones that pass. It returns notes, in words, about the
// files it did not keep.
func (s *Server) collectAskFiles(ctx context.Context, key string, conv askConv, turn askTurn) []string {
	ai := s.ask.ai
	var files []askFile
	var err error
	// Files appear a moment after the session goes idle.
	for try := 0; try < 3; try++ {
		files, err = ai.OutputFiles(ctx, key, conv.SessionID)
		if err != nil || len(files) > 0 {
			break
		}
		s.askSleep(ctx)
	}
	if err != nil {
		return []string{"(Ask could not fetch the files Claude made: " + askAPIProblem(err) + ")"}
	}
	var notes []string
	for _, f := range files {
		seen, err := s.store.AskFileSeen(conv.ID, f.ID)
		if err != nil || seen {
			continue
		}
		name := safeFileName(f.Name)
		// refuse says why a file was not kept, once: the file is marked so
		// later turns do not say it again.
		refuse := func(note string) {
			notes = append(notes, note)
			if err := s.store.AskEvent(conv.TeamID, conv.ID, f.ID, conv.AccountID, "file_refused", s.now()); err != nil {
				fmt.Fprintf(s.log, "hatchyard console: an Ask event could not be saved: %v\n", err)
			}
		}
		kind := askKindOf(name)
		if kind == "" {
			refuse("(Ask did not keep " + name + ": it keeps Excel sheets, slide decks and web pages only.)")
			continue
		}
		if f.Size > askFileMax {
			refuse("(Ask did not keep " + name + ": it is over 20 MB.)")
			continue
		}
		used, err := s.store.AskTeamBytes(conv.TeamID)
		if err != nil || used+f.Size > askTeamBytes {
			// Not marked: it may fit once older files expire.
			notes = append(notes, "(Ask did not keep "+name+": your team's Ask files already take 500 MB. Let some expire or stop keeping old ones.)")
			continue
		}
		body, err := ai.Download(ctx, key, f.ID, askFileMax)
		if err != nil {
			notes = append(notes, "(Ask could not download "+name+".)")
			continue
		}
		if err := checkAskFile(kind, body); err != nil {
			refuse("(Ask did not keep " + name + ": " + err.Error() + ")")
			continue
		}
		id, err := newRowID()
		if err != nil {
			continue
		}
		sum := sha256.Sum256(body)
		now := s.now()
		a := askArtifact{ID: id, TeamID: conv.TeamID, ConvID: conv.ID, TurnID: turn.ID, AccountID: conv.AccountID, Kind: kind, Name: name,
			Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), FileID: f.ID, CreatedAt: now, ExpiresAt: now.Add(askKeepFor)}
		if err := s.store.PutAskArtifact(a, body); err != nil {
			notes = append(notes, "(Ask could not save "+name+".)")
		}
	}
	return notes
}

// safeFileName is a file's base name with only plain characters, for
// showing and for Content-Disposition.
func safeFileName(name string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	out := strings.TrimLeft(b.String(), ".")
	if out == "" {
		out = "file"
	}
	return cutRunes(out, 100)
}

func askKindOf(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".xlsx":
		return "xlsx"
	case ".pptx":
		return "pptx"
	case ".html", ".htm":
		return "html"
	}
	return ""
}

// askRedactLong hides secrets and addresses in an answer, like a tool
// result, without the per-string cut.
func askRedactLong(s string) string { return redactText(s, askAnswerMax) }
