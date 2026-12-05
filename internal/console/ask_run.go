package console

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// How an answer is made. A turn is a row in ask_turns; a worker drives it
// to its end by reading the session's events. The first read of a turn
// lists the whole session (so a worker started after a restart carries on
// where the last one stopped, answering any tool call still waiting);
// later reads ask only for events processed since the newest one seen.
//
//   - Workers start when a question is posted and on every tick for turns
//     still running without one (AdvanceAsk).
//   - At most askWorkers run at once across all teams; one per turn. A
//     person has at most askPerAccount and a team askPerTeam answers being
//     made at once (checked when the question is added).
//   - Each tool call checks again that the asker is in the team, with the
//     role they have now. A turn stops when their access ends.
//   - A turn ends after the turn timeout whatever happens. A turn that
//     ends any way but done answers every tool call still waiting with an
//     error and interrupts the agent, so the session takes the next
//     question.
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
	// askIdlePolls is how many reads in a row an idle session that waits
	// for a tool result, with none left to send, gets before the turn ends.
	askIdlePolls = 10
)

// askRuntime is the server's Ask state: the Claude client and the workers.
type askRuntime struct {
	ai          askAI
	poll        time.Duration
	turnTimeout time.Duration
	mu          sync.Mutex
	busy        map[string]bool // turn ids with a worker
	sem         chan struct{}
	wg          sync.WaitGroup
}

func newAskRuntime(ai askAI) *askRuntime {
	return &askRuntime{ai: ai, poll: time.Second, turnTimeout: askTurnTimeout, busy: map[string]bool{}, sem: make(chan struct{}, askWorkers)}
}

// goAsk runs f as one of Ask's background jobs, once per name.
func (s *Server) goAsk(name string, f func()) {
	rt := s.ask
	rt.mu.Lock()
	if rt.busy[name] {
		rt.mu.Unlock()
		return
	}
	rt.busy[name] = true
	rt.wg.Add(1)
	rt.mu.Unlock()
	go func() {
		defer func() {
			rt.mu.Lock()
			delete(rt.busy, name)
			rt.mu.Unlock()
			rt.wg.Done()
		}()
		f()
	}()
}

// startAsk starts a worker for a running turn unless one runs.
func (s *Server) startAsk(turnID string) {
	s.goAsk(turnID, func() {
		defer func() {
			if v := recover(); v != nil {
				fmt.Fprintln(s.log, "hatchyard console: an Ask answer failed unexpectedly")
				s.endAsk(turnID, "failed", "", "Something went wrong on our side while making this answer. Ask again.", nil)
			}
		}()
		s.runAsk(turnID)
	})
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

// waitAsk waits for every worker and setup check to end. Only tests use it.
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

// askKeyFor opens the team's Claude key and checks Ask's setup matches it
// and passed its check. The error is in plain words for the page.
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
	if ag.CheckState != "ok" {
		return "", askAgentRow{}, errors.New("Ask's setup check has not passed, so Ask is off. A team admin can see why on the Ask page.")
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

// askTimeoutWords is why a turn that ran out of time ended.
const askTimeoutWords = "This answer took too long, so it was stopped. Ask again, perhaps for less at once."

func (s *Server) runAsk(turnID string) {
	turn, err := s.store.askTurn(turnID)
	if err != nil || turn.State != "running" {
		return
	}
	conv, err := s.store.askConvByID(turn.ConvID)
	if err != nil {
		return
	}
	deadline := turn.StartedAt.Add(s.ask.turnTimeout)
	if !s.now().Before(deadline) {
		s.endAsk(turnID, "failed", "", askTimeoutWords, nil)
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
			// Not seen live yet: whether the send response echoes the event
			// with its id (spec §9).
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
	out := s.followAsk(ctx, key, conv, turn)
	var notes []string
	if out.state == "done" {
		s.setAskStatus(askCaller{TurnID: turnID}, "Collecting the files")
		notes = s.collectAskFiles(ctx, key, conv, turn)
	} else {
		s.unstickAsk(key, conv, out)
	}
	if out.closed != "" {
		if err := s.store.CloseAskConv(conv.ID, out.closed); err != nil {
			fmt.Fprintf(s.log, "hatchyard console: an Ask conversation could not be closed: %v\n", err)
		}
	}
	usage := s.askUsage(ctx, key, conv)
	answer := out.answer
	if len(notes) > 0 {
		answer = strings.TrimSpace(answer + "\n\n" + strings.Join(notes, "\n"))
	}
	s.endAsk(turnID, out.state, askRedactLong(answer), out.reason, usage)
}

// unstickAsk leaves a session that a turn gave up on ready for the next
// question: every tool call still waiting gets an error result, then the
// agent is interrupted. Without it the session stays waiting and refuses
// the next message. It runs on its own short deadline, since the turn's may
// be spent.
func (s *Server) unstickAsk(key string, conv askConv, out askOutcome) {
	if out.ended {
		return // the session ended or already went idle for good
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ai := s.ask.ai
	for _, id := range out.pending {
		if err := ai.SendToolResult(ctx, key, conv.SessionID, id, "This answer was stopped: "+out.reason, true); err != nil {
			fmt.Fprintf(s.log, "hatchyard console: a stopped Ask tool call could not be answered: %s\n", askAPIProblem(err))
		}
	}
	if err := ai.SendInterrupt(ctx, key, conv.SessionID); err != nil {
		fmt.Fprintf(s.log, "hatchyard console: a stopped Ask answer could not be interrupted: %s\n", askAPIProblem(err))
	}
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
	"html": "a short report page (one self-contained .html file, no scripts)",
}

// askOutcome is how followAsk saw a turn end.
type askOutcome struct {
	state, answer, reason string
	// pending are tool calls still waiting for a result.
	pending []string
	// ended is true when the session went idle for good or ended, so
	// there is nothing to unstick.
	ended bool
	// closed, when set, says why the conversation takes no more questions.
	closed string
}

// askEvents keeps a turn's view of the session: every event read so far,
// in order, and where to read from next.
type askEvents struct {
	list  []maEvent
	seen  map[string]bool
	since time.Time
}

// read adds the session's new events. The first read takes all of them.
func (s *Server) readAskEvents(ctx context.Context, key, sessionID string, ev *askEvents) error {
	got, err := s.ask.ai.Events(ctx, key, sessionID, ev.since)
	if err != nil {
		return err
	}
	if ev.seen == nil {
		ev.seen = map[string]bool{}
	}
	for _, e := range got {
		if e.ID == "" || ev.seen[e.ID] {
			continue
		}
		ev.seen[e.ID] = true
		ev.list = append(ev.list, e)
		if t, err := time.Parse(time.RFC3339Nano, e.ProcessedAt); err == nil && t.After(ev.since) {
			ev.since = t
		}
	}
	return nil
}

// followAsk reads the session until the turn ends, running the tools the
// agent calls.
func (s *Server) followAsk(ctx context.Context, key string, conv askConv, turn askTurn) askOutcome {
	ai := s.ask.ai
	answered := map[string]bool{}
	var ev askEvents
	failures, idleWaits := 0, 0
	var lastPending []string
	timeout := func(answer string) askOutcome {
		return askOutcome{state: "failed", answer: answer, reason: askTimeoutWords, pending: lastPending}
	}
	for {
		if ctx.Err() != nil {
			return timeout("")
		}
		if err := s.readAskEvents(ctx, key, conv.SessionID, &ev); err != nil {
			if ctx.Err() != nil {
				return timeout("")
			}
			failures++
			if failures >= 5 {
				return askOutcome{state: "failed", reason: askAPIProblem(err), pending: lastPending}
			}
			s.askSleep(ctx)
			continue
		}
		failures = 0
		start := -1
		for i, e := range ev.list {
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
		var uses []maEvent
		lastIdle, lastUser := -1, start
		var idle maEvent
		var lastErr string
		terminated := false
		for i := start + 1; i < len(ev.list); i++ {
			e := ev.list[i]
			switch e.Type {
			case "agent.message":
				for _, c := range e.Content {
					if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
						texts = append(texts, c.Text)
					}
				}
			case "agent.custom_tool_use":
				uses = append(uses, e)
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
		answer := strings.Join(texts, "\n\n")
		var todo []maEvent
		lastPending = lastPending[:0]
		for _, p := range uses {
			if !answered[p.ID] {
				todo = append(todo, p)
				lastPending = append(lastPending, p.ID)
			}
		}
		if terminated {
			return askOutcome{state: "failed", answer: answer, reason: "Claude ended this conversation.", ended: true, closed: "Claude ended this conversation."}
		}
		if len(todo) > 0 {
			idleWaits = 0
			for _, p := range todo {
				res, stop := s.askRunOne(ctx, conv, turn, p)
				if stop != "" {
					return askOutcome{state: "stopped", answer: answer, reason: stop, pending: lastPending}
				}
				if err := ai.SendToolResult(ctx, key, conv.SessionID, p.ID, res.Text, res.IsError); err != nil {
					if ctx.Err() != nil {
						return timeout(answer)
					}
					return askOutcome{state: "failed", answer: answer, reason: askAPIProblem(err), pending: lastPending}
				}
				answered[p.ID] = true
				lastPending = lastPending[1:]
			}
			continue // read again at once: the agent goes on
		}
		if lastIdle > lastUser {
			// Every idle but requires_action ends the turn: the four
			// documented reasons, and any other as "the AI stopped".
			switch r := idle.StopReason.Type; r {
			case "requires_action":
				// Nothing left to answer, yet still waiting: give it a few
				// reads, then end rather than spin.
				idleWaits++
				if idleWaits >= askIdlePolls {
					return askOutcome{state: "failed", answer: answer, reason: "The AI stopped (it waited for something Ask could not give). Ask again to retry."}
				}
			case "end_turn":
				return askOutcome{state: "done", answer: answer, ended: true}
			case "budget_reached":
				why := fmt.Sprintf("This conversation reached its spending cap of %s on the team's key.", cents(askBudgetCents))
				return askOutcome{state: "failed", answer: answer, reason: why + " Start a new conversation to go on.", ended: true, closed: why}
			case "retries_exhausted":
				why := "The AI stopped after several failed tries (retries_exhausted)."
				if lastErr != "" {
					why += " It said: " + shorten(askRedactText(lastErr))
				}
				return askOutcome{state: "failed", answer: answer, reason: why + " Ask again to retry.", ended: true}
			case "refusal":
				// Not documented for Managed Agents; kept in case the API
				// reports it (the metric is labelled so).
				r := "Claude declined to answer this question."
				if c := idle.StopDetails.Category; c != "" {
					r += " (category: " + shorten(c) + ")"
				}
				return askOutcome{state: "refused", answer: answer, reason: r, ended: true}
			default:
				name := shorten(r)
				if name == "" {
					name = "no reason given"
				}
				return askOutcome{state: "failed", answer: answer, reason: "The AI stopped (" + name + "). Ask again to retry.", ended: true}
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

// --- the setup check ---

// askCheckTimeout bounds the setup check session.
const askCheckTimeout = 5 * time.Minute

// askCheckLibs are the libraries Ask needs in the sandbox, by import name,
// with the name a person knows them by.
var askCheckLibs = map[string]string{"openpyxl": "openpyxl", "pptx": "python-pptx", "matplotlib": "matplotlib"}

// startAskCheck runs the setup check for the team's new agent in the
// background: one session that imports the libraries Ask needs, with the
// network off. Ask stays off until it passes; it never opens the network
// to make it pass.
func (s *Server) startAskCheck(teamID int64, ag askAgentRow, key string) {
	s.goAsk(fmt.Sprintf("check-%d", teamID), func() {
		state, detail := "failed", "The setup check failed unexpectedly. Set Ask up again."
		defer func() {
			recover()
			if err := s.store.SetAskCheck(teamID, ag.AgentID, state, detail); err != nil {
				fmt.Fprintf(s.log, "hatchyard console: the Ask setup check could not be saved: %v\n", err)
			}
		}()
		state, detail = s.runAskCheck(ag.askAgent, key)
	})
}

func (s *Server) runAskCheck(ag askAgent, key string) (state, detail string) {
	ctx, cancel := context.WithTimeout(context.Background(), askCheckTimeout)
	defer cancel()
	ai := s.ask.ai
	fail := func(why string) (string, string) { return "failed", why }
	sid, err := ai.NewSession(ctx, key, ag, "Hatchyard Ask: setup check")
	if err != nil {
		return fail("The setup check could not start: " + askAPIProblem(err))
	}
	eid, err := ai.SendMessage(ctx, key, sid, askCheckPrompt)
	if err != nil || eid == "" {
		return fail("The setup check could not start: " + askAPIProblem(err))
	}
	var ev askEvents
	for done := false; !done; {
		if ctx.Err() != nil {
			ai.SendInterrupt(context.Background(), key, sid)
			return fail("The setup check did not finish within 5 minutes. Set Ask up again to retry.")
		}
		if err := s.readAskEvents(ctx, key, sid, &ev); err != nil {
			s.askSleep(ctx)
			continue
		}
		for _, e := range ev.list {
			switch {
			case e.Type == "agent.custom_tool_use":
				// The check needs no data; refuse any call.
				ai.SendToolResult(ctx, key, sid, e.ID, "This is a setup check: no tools.", true)
			case e.Type == "session.status_terminated":
				return fail("Claude ended the setup check session. Set Ask up again to retry.")
			case e.Type == "session.status_idle" && e.StopReason.Type != "requires_action":
				done = true
			}
		}
		if !done {
			s.askSleep(ctx)
		}
	}
	files, err := ai.OutputFiles(ctx, key, sid)
	for try := 0; err == nil && len(files) == 0 && try < 3; try++ {
		s.askSleep(ctx)
		files, err = ai.OutputFiles(ctx, key, sid)
	}
	if err != nil {
		return fail("The setup check's result could not be read: " + askAPIProblem(err))
	}
	for _, f := range files {
		if f.Name != "ask_check.json" {
			continue
		}
		body, err := ai.Download(ctx, key, f.ID, 4096)
		if err != nil {
			return fail("The setup check's result could not be read.")
		}
		var got map[string]bool
		if json.Unmarshal(body, &got) != nil {
			return fail("The setup check's result could not be read.")
		}
		var missing []string
		for mod, name := range askCheckLibs {
			if !got[mod] {
				missing = append(missing, name)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			return fail("Ask's sandbox has no network and lacks " + strings.Join(missing, ", ") + ", which Ask needs to make files. Ask stays off: it does not open the network to install them. A custom sandbox image is the way to add them.")
		}
		return "ok", ""
	}
	return fail("The setup check did not report its result. Set Ask up again to retry.")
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
		if used+int64(len(body)) > askTeamBytes {
			// The declared size was wrong; the real one counts.
			notes = append(notes, "(Ask did not keep "+name+": your team's Ask files already take 500 MB. Let some expire or stop keeping old ones.)")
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
