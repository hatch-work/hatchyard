package console

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// askSchema is the migration that adds Ask. Conversations belong to the
// person who asked; artifacts are kept 7 days unless someone keeps them;
// the events, feedback and readings tables are how Ask's success is
// measured (spec §6). No table holds a key or a gateway answer: tool
// results go to Claude and are not stored here.
const askSchema = `
-- Ask's agent and environment for each team, made once by a team admin in
-- the team's own Anthropic organisation with the team's Claude key. The
-- key's credential id and version are kept: a new key needs a new setup.
CREATE TABLE ask_agents (
  team_id        INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  agent_id       TEXT NOT NULL,
  agent_version  INTEGER NOT NULL,
  environment_id TEXT NOT NULL,
  config_version INTEGER NOT NULL,
  cred_id        TEXT NOT NULL,
  cred_version   INTEGER NOT NULL,
  -- The setup check: checking, ok or failed (check_detail says why). Ask
  -- answers only once it is ok.
  check_state    TEXT NOT NULL DEFAULT 'checking' CHECK (check_state IN ('checking', 'ok', 'failed')),
  check_detail   TEXT NOT NULL DEFAULT '',
  created_by     INTEGER,
  created_at     TEXT NOT NULL,
  updated_at     TEXT NOT NULL
);

-- One conversation is one Managed Agents session.
CREATE TABLE ask_conversations (
  id              TEXT PRIMARY KEY,         -- 32 hex
  team_id         INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id      INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  title           TEXT NOT NULL,
  want            TEXT NOT NULL DEFAULT 'any' CHECK (want IN ('any', 'xlsx', 'pptx', 'html')),
  session_id      TEXT NOT NULL DEFAULT '',
  goal_id         TEXT NOT NULL DEFAULT '', -- set for a goal's refresh
  input_tokens    INTEGER NOT NULL DEFAULT 0,
  output_tokens   INTEGER NOT NULL DEFAULT 0,
  cache_tokens    INTEGER NOT NULL DEFAULT 0,
  cost_cents      INTEGER NOT NULL DEFAULT 0,
  active_seconds  REAL NOT NULL DEFAULT 0,
  -- closed says why no more questions can go to this conversation (its
  -- session reached its budget or was ended), or ''.
  closed          TEXT NOT NULL DEFAULT '',
  created_at      TEXT NOT NULL,
  updated_at      TEXT NOT NULL
);
CREATE INDEX ask_conversations_account ON ask_conversations(account_id, updated_at);
CREATE INDEX ask_conversations_team ON ask_conversations(team_id, created_at);

-- One question and its answer.
CREATE TABLE ask_turns (
  id              TEXT PRIMARY KEY,
  conversation_id TEXT NOT NULL REFERENCES ask_conversations(id) ON DELETE CASCADE,
  idx             INTEGER NOT NULL,
  kind            TEXT NOT NULL DEFAULT 'ask' CHECK (kind IN ('ask', 'refresh', 'goal')),
  question        TEXT NOT NULL,
  state           TEXT NOT NULL CHECK (state IN ('running', 'done', 'failed', 'refused', 'stopped')),
  status          TEXT NOT NULL DEFAULT '',  -- what it is doing now, in words
  answer          TEXT NOT NULL DEFAULT '',
  reason          TEXT NOT NULL DEFAULT '',  -- why it failed, in words; the refusal category
  user_event_id   TEXT NOT NULL DEFAULT '',
  tool_calls      INTEGER NOT NULL DEFAULT 0,
  tool_errors     INTEGER NOT NULL DEFAULT 0,
  cost_cents      INTEGER NOT NULL DEFAULT 0,
  tokens          INTEGER NOT NULL DEFAULT 0,
  active_seconds  REAL NOT NULL DEFAULT 0,
  started_at      TEXT NOT NULL,
  ended_at        TEXT NOT NULL DEFAULT '',
  UNIQUE (conversation_id, idx)
);
CREATE INDEX ask_turns_state ON ask_turns(state);

-- Files Ask made. body is NULL once deleted; expires_at is '' while kept.
CREATE TABLE ask_artifacts (
  id              TEXT PRIMARY KEY,          -- 32 hex: the private link
  team_id         INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  conversation_id TEXT NOT NULL REFERENCES ask_conversations(id) ON DELETE CASCADE,
  turn_id         TEXT NOT NULL,
  account_id      INTEGER NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('xlsx', 'pptx', 'html')),
  name            TEXT NOT NULL,
  size            INTEGER NOT NULL,
  sha256          TEXT NOT NULL,
  file_id         TEXT NOT NULL,
  body            BLOB,
  kept            INTEGER NOT NULL DEFAULT 0,
  kept_by         INTEGER,
  created_at      TEXT NOT NULL,
  expires_at      TEXT NOT NULL,
  deleted_at      TEXT NOT NULL DEFAULT '',
  UNIQUE (conversation_id, file_id)
);
CREATE INDEX ask_artifacts_expiry ON ask_artifacts(expires_at) WHERE body IS NOT NULL;

-- What people did with answers: opened, downloaded, kept, opened by
-- someone else (shared), refreshed, saved as a goal.
CREATE TABLE ask_events (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  team_id         INTEGER NOT NULL,
  conversation_id TEXT NOT NULL,
  artifact_id     TEXT NOT NULL DEFAULT '',
  account_id      INTEGER NOT NULL,
  kind            TEXT NOT NULL,
  at              TEXT NOT NULL
);
CREATE INDEX ask_events_team ON ask_events(team_id, at);

-- A thumbs up or down on one answer, with an optional reason.
CREATE TABLE ask_feedback (
  turn_id    TEXT NOT NULL REFERENCES ask_turns(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL,
  team_id    INTEGER NOT NULL,
  rating     INTEGER NOT NULL CHECK (rating IN (-1, 1)),
  reason     TEXT NOT NULL DEFAULT '',
  at         TEXT NOT NULL,
  PRIMARY KEY (turn_id, account_id)
);

-- Living reports: a question saved to run again, with one number and its
-- target. schedule is stored for the scheduled refresh to come; phase 1
-- refreshes by hand.
CREATE TABLE ask_goals (
  id          TEXT PRIMARY KEY,
  team_id     INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  account_id  INTEGER NOT NULL,
  title       TEXT NOT NULL,
  question    TEXT NOT NULL,
  want        TEXT NOT NULL,
  metric      TEXT NOT NULL DEFAULT '',
  comparator  TEXT NOT NULL DEFAULT '' CHECK (comparator IN ('', '>=', '<=')),
  target      REAL,
  schedule    TEXT NOT NULL DEFAULT 'manual' CHECK (schedule IN ('manual', 'weekly')),
  source      TEXT NOT NULL DEFAULT '',     -- the artifact it was saved from
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);

-- Numbers the agent reported with report_metric.
CREATE TABLE ask_readings (
  conversation_id TEXT NOT NULL REFERENCES ask_conversations(id) ON DELETE CASCADE,
  goal_id         TEXT NOT NULL DEFAULT '',
  name            TEXT NOT NULL,
  value           REAL NOT NULL,
  unit            TEXT NOT NULL DEFAULT '',
  at              TEXT NOT NULL
);
CREATE INDEX ask_readings_goal ON ask_readings(goal_id, at);

-- A team's Ask settings: the monthly spend cap on its Claude key, in
-- US cents at list price.
CREATE TABLE ask_settings (
  team_id           INTEGER PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
  monthly_cap_cents INTEGER NOT NULL,
  updated_by        INTEGER,
  updated_at        TEXT NOT NULL
);

-- App tools (bundles other than Git hosting, builds and deploys) a team
-- admin let Ask read on one stack. Off unless listed.
CREATE TABLE ask_bundles (
  install_id  TEXT NOT NULL REFERENCES installs(id) ON DELETE CASCADE,
  bundle      TEXT NOT NULL,
  enabled_by  INTEGER,
  enabled_at  TEXT NOT NULL,
  PRIMARY KEY (install_id, bundle)
);
`

// --- agents ---

type askAgentRow struct {
	askAgent
	ConfigVersion int
	CredID        string
	CredVersion   int
	CheckState    string
	CheckDetail   string
	UpdatedAt     time.Time
}

func (s *Store) AskAgent(teamID int64) (askAgentRow, error) {
	var a askAgentRow
	var upd string
	err := s.db.QueryRow(`SELECT agent_id, agent_version, environment_id, config_version, cred_id, cred_version, check_state, check_detail, updated_at FROM ask_agents WHERE team_id = ?`, teamID).
		Scan(&a.AgentID, &a.AgentVersion, &a.EnvironmentID, &a.ConfigVersion, &a.CredID, &a.CredVersion, &a.CheckState, &a.CheckDetail, &upd)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	a.UpdatedAt = parseTS(upd)
	return a, err
}

// PutAskAgent stores the team's agent, its setup check starting again.
func (s *Store) PutAskAgent(teamID int64, a askAgentRow, by int64, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ask_agents (team_id, agent_id, agent_version, environment_id, config_version, cred_id, cred_version, check_state, check_detail, created_by, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'checking', '', ?, ?, ?)
		ON CONFLICT (team_id) DO UPDATE SET agent_id = excluded.agent_id, agent_version = excluded.agent_version, environment_id = excluded.environment_id,
		config_version = excluded.config_version, cred_id = excluded.cred_id, cred_version = excluded.cred_version, check_state = 'checking', check_detail = '', updated_at = excluded.updated_at`,
		teamID, a.AgentID, a.AgentVersion, a.EnvironmentID, a.ConfigVersion, a.CredID, a.CredVersion, by, ts(at), ts(at))
	return err
}

// SetAskCheck records the setup check's result, for the agent it ran on.
func (s *Store) SetAskCheck(teamID int64, agentID, state, detail string) error {
	_, err := s.db.Exec(`UPDATE ask_agents SET check_state = ?, check_detail = ? WHERE team_id = ? AND agent_id = ?`, state, detail, teamID, agentID)
	return err
}

// --- settings and app tools ---

// askDefaultCapCents is a team's monthly spend cap until an admin sets one.
const askDefaultCapCents = 5000

func (s *Store) AskCap(teamID int64) (int64, error) {
	var c int64
	err := s.db.QueryRow(`SELECT monthly_cap_cents FROM ask_settings WHERE team_id = ?`, teamID).Scan(&c)
	if errors.Is(err, sql.ErrNoRows) {
		return askDefaultCapCents, nil
	}
	return c, err
}

func (s *Store) SetAskCap(teamID, cents, by int64, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ask_settings (team_id, monthly_cap_cents, updated_by, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (team_id) DO UPDATE SET monthly_cap_cents = excluded.monthly_cap_cents, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		teamID, cents, by, ts(at))
	return err
}

// AskTeamSpend is what the team's answers cost since since, in cents.
func (s *Store) AskTeamSpend(teamID int64, since time.Time) (int64, error) {
	return askSpend(s.db, teamID, since)
}

// askSpend is what the team spent since a time, with every running turn
// counted at askBudgetCents (a session's budget) until it ends and its real
// cost is recorded: answers under way cannot push the team past its cap.
func askSpend(q querier, teamID int64, since time.Time) (int64, error) {
	var n sql.NullInt64
	err := q.QueryRow(`SELECT sum(CASE WHEN t.state = 'running' THEN max(t.cost_cents, ?) ELSE t.cost_cents END) FROM ask_turns t JOIN ask_conversations c ON c.id = t.conversation_id WHERE c.team_id = ? AND (t.started_at >= ? OR t.state = 'running')`, askBudgetCents, teamID, ts(since)).Scan(&n)
	return n.Int64, err
}

// AskBundles is the app tools Ask may read on one stack.
func (s *Store) AskBundles(installID string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT bundle FROM ask_bundles WHERE install_id = ?`, installID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out[b] = true
	}
	return out, rows.Err()
}

func (s *Store) SetAskBundle(installID, bundle string, on bool, by int64, at time.Time) error {
	if !on {
		_, err := s.db.Exec(`DELETE FROM ask_bundles WHERE install_id = ? AND bundle = ?`, installID, bundle)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO ask_bundles (install_id, bundle, enabled_by, enabled_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, installID, bundle, by, ts(at))
	return err
}

type querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// --- conversations and turns ---

type askConv struct {
	ID        string
	TeamID    int64
	AccountID int64
	Title     string
	Want      string
	SessionID string
	GoalID    string
	CostCents int64
	Tokens    int64
	Active    float64
	Closed    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

const askConvCols = `id, team_id, account_id, title, want, session_id, goal_id, cost_cents, input_tokens + output_tokens, active_seconds, closed, created_at, updated_at`

func scanConv(sc interface{ Scan(...any) error }) (askConv, error) {
	var c askConv
	var created, updated string
	err := sc.Scan(&c.ID, &c.TeamID, &c.AccountID, &c.Title, &c.Want, &c.SessionID, &c.GoalID, &c.CostCents, &c.Tokens, &c.Active, &c.Closed, &created, &updated)
	c.CreatedAt, c.UpdatedAt = parseTS(created), parseTS(updated)
	return c, err
}

func (s *Store) CreateAskConv(c askConv) error {
	_, err := s.db.Exec(`INSERT INTO ask_conversations (id, team_id, account_id, title, want, goal_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.TeamID, c.AccountID, c.Title, c.Want, c.GoalID, ts(c.CreatedAt), ts(c.CreatedAt))
	return err
}

// AskConvOf loads a conversation of the account (only its own) in the
// team it is in now: someone who left a team no longer reads its answers.
func (s *Store) AskConvOf(teamID, accountID int64, id string) (askConv, error) {
	c, err := scanConv(s.db.QueryRow(`SELECT `+askConvCols+` FROM ask_conversations WHERE id = ? AND account_id = ? AND team_id = ?`, id, accountID, teamID))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// askConvByID loads a conversation by id alone, for the worker.
func (s *Store) askConvByID(id string) (askConv, error) {
	c, err := scanConv(s.db.QueryRow(`SELECT `+askConvCols+` FROM ask_conversations WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

func (s *Store) AskConvs(teamID, accountID int64, limit int) ([]askConv, error) {
	rows, err := s.db.Query(`SELECT `+askConvCols+` FROM ask_conversations WHERE account_id = ? AND team_id = ? AND goal_id = '' ORDER BY updated_at DESC LIMIT ?`, accountID, teamID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []askConv
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CloseAskConv records why a conversation takes no more questions.
func (s *Store) CloseAskConv(convID, why string) error {
	_, err := s.db.Exec(`UPDATE ask_conversations SET closed = ? WHERE id = ? AND closed = ''`, why, convID)
	return err
}

// CloseAskConvsOfTeam closes every open conversation of a team that has a
// session.
func (s *Store) CloseAskConvsOfTeam(teamID int64, why string) error {
	_, err := s.db.Exec(`UPDATE ask_conversations SET closed = ? WHERE team_id = ? AND session_id != '' AND closed = ''`, why, teamID)
	return err
}

func (s *Store) SetAskSession(convID, sessionID string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE ask_conversations SET session_id = ?, updated_at = ? WHERE id = ? AND session_id = ''`, sessionID, ts(at), convID)
	return err
}

// PutAskUsage stores a session's running totals on its conversation.
func (s *Store) PutAskUsage(convID string, u askUsage, at time.Time) error {
	_, err := s.db.Exec(`UPDATE ask_conversations SET input_tokens = ?, output_tokens = ?, cache_tokens = ?, cost_cents = ?, active_seconds = ?, updated_at = ? WHERE id = ?`,
		u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.Cents(), u.ActiveSeconds, ts(at), convID)
	return err
}

type askTurn struct {
	ID          string
	ConvID      string
	Idx         int
	Kind        string
	Question    string
	State       string
	Status      string
	Answer      string
	Reason      string
	UserEventID string
	ToolCalls   int
	ToolErrors  int
	CostCents   int64
	Tokens      int64
	Active      float64
	StartedAt   time.Time
	EndedAt     time.Time
}

const askTurnCols = `id, conversation_id, idx, kind, question, state, status, answer, reason, user_event_id, tool_calls, tool_errors, cost_cents, tokens, active_seconds, started_at, ended_at`

func scanTurn(sc interface{ Scan(...any) error }) (askTurn, error) {
	var t askTurn
	var started, ended string
	err := sc.Scan(&t.ID, &t.ConvID, &t.Idx, &t.Kind, &t.Question, &t.State, &t.Status, &t.Answer, &t.Reason, &t.UserEventID, &t.ToolCalls, &t.ToolErrors, &t.CostCents, &t.Tokens, &t.Active, &started, &ended)
	t.StartedAt = parseTS(started)
	if ended != "" {
		t.EndedAt = parseTS(ended)
	}
	return t, err
}

// askLimits are what a new turn is checked against, inside the same
// transaction that adds it (so two posts at once cannot both slip under).
type askLimits struct {
	TeamID, AccountID int64
	Now               time.Time
	CapCents          int64
}

// Ask's limits on answers at once and per conversation.
const (
	askPerAccount = 2
	askPerTeam    = 4
	askConvTurns  = 30
	askConvTokens = 200000
)

// askLimitError is a limit a new turn hit, in words for the page.
type askLimitError struct{ msg string }

func (e askLimitError) Error() string { return e.msg }

// monthStart is the first instant of t's month, UTC.
func monthStart(t time.Time) time.Time {
	y, m, _ := t.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}

// askLimitProblem says, in words, which limit a new turn would break, or
// "". convID is "" for a new conversation.
func askLimitProblem(q querier, l askLimits, convID string) (string, error) {
	count := func(query string, args ...any) (int64, error) {
		var n int64
		err := q.QueryRow(query, args...).Scan(&n)
		return n, err
	}
	n, err := count(`SELECT count(*) FROM ask_turns t JOIN ask_conversations c ON c.id = t.conversation_id WHERE c.account_id = ? AND t.state = 'running'`, l.AccountID)
	if err != nil {
		return "", err
	}
	if n >= askPerAccount {
		return fmt.Sprintf("You already have %d answers being made, Ask's limit per person. Wait for one to finish.", askPerAccount), nil
	}
	if n, err = count(`SELECT count(*) FROM ask_turns t JOIN ask_conversations c ON c.id = t.conversation_id WHERE c.team_id = ? AND t.state = 'running'`, l.TeamID); err != nil {
		return "", err
	}
	if n >= askPerTeam {
		return fmt.Sprintf("Your team already has %d answers being made at once, Ask's limit per team. Try again in a minute.", askPerTeam), nil
	}
	if n, err = count(`SELECT count(*) FROM ask_turns t JOIN ask_conversations c ON c.id = t.conversation_id WHERE c.account_id = ? AND t.started_at >= ?`, l.AccountID, ts(l.Now.Add(-24*time.Hour))); err != nil {
		return "", err
	}
	if n >= askDailyTurns {
		return fmt.Sprintf("You asked %d questions in the last 24 hours, which is Ask's limit per person. It lifts as those questions age.", askDailyTurns), nil
	}
	start := monthStart(l.Now)
	spent, err := askSpend(q, l.TeamID, start)
	if err != nil {
		return "", err
	}
	if spent >= l.CapCents {
		return fmt.Sprintf("Ask is paused for your team: it spent %s of its %s monthly limit on the team's Claude key. A team admin can raise the limit on the page How Ask is going; otherwise Ask starts again on %s.",
			cents(spent), cents(l.CapCents), start.AddDate(0, 1, 0).Format("2 January")), nil
	}
	if convID == "" {
		return "", nil
	}
	var turns, tokens int64
	var closed string
	if err := q.QueryRow(`SELECT (SELECT count(*) FROM ask_turns WHERE conversation_id = c.id), c.input_tokens + c.output_tokens, c.closed FROM ask_conversations c WHERE c.id = ?`, convID).Scan(&turns, &tokens, &closed); err != nil {
		return "", err
	}
	switch {
	case closed != "":
		return closed + " Start a new conversation to go on.", nil
	case turns >= askConvTurns:
		return fmt.Sprintf("This conversation has %d questions, Ask's limit for one conversation. Start a new one to go on.", askConvTurns), nil
	case tokens >= askConvTokens:
		return "This conversation is so long that Claude rereads a lot on every question. Start a new one to go on.", nil
	}
	return "", nil
}

// AddAskTurn adds a running turn as the next one of its conversation,
// making the conversation first when conv is given. It refuses with
// errAskBusy while a turn of the conversation runs or the database is
// busy, and with an askLimitError when a limit is reached.
func (s *Store) AddAskTurn(t askTurn, conv *askConv, l askLimits) (askTurn, error) {
	t, err := s.addAskTurn(t, conv, l)
	if err != nil && (strings.Contains(err.Error(), "SQLITE_BUSY") || strings.Contains(err.Error(), "database is locked")) {
		return t, errAskBusy
	}
	return t, err
}

func (s *Store) addAskTurn(t askTurn, conv *askConv, l askLimits) (askTurn, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return t, err
	}
	defer tx.Rollback()
	convID := t.ConvID
	if conv != nil {
		convID = ""
	}
	if msg, err := askLimitProblem(tx, l, convID); err != nil {
		return t, err
	} else if msg != "" {
		return t, askLimitError{msg}
	}
	if conv != nil {
		if _, err := tx.Exec(`INSERT INTO ask_conversations (id, team_id, account_id, title, want, goal_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			conv.ID, conv.TeamID, conv.AccountID, conv.Title, conv.Want, conv.GoalID, ts(conv.CreatedAt), ts(conv.CreatedAt)); err != nil {
			return t, err
		}
	}
	var running, n int
	if err := tx.QueryRow(`SELECT count(*) FROM ask_turns WHERE conversation_id = ? AND state = 'running'`, t.ConvID).Scan(&running); err != nil {
		return t, err
	}
	if running > 0 {
		return t, errAskBusy
	}
	if err := tx.QueryRow(`SELECT count(*) FROM ask_turns WHERE conversation_id = ?`, t.ConvID).Scan(&n); err != nil {
		return t, err
	}
	t.Idx, t.State = n, "running"
	if _, err := tx.Exec(`INSERT INTO ask_turns (id, conversation_id, idx, kind, question, state, status, started_at) VALUES (?, ?, ?, ?, ?, 'running', ?, ?)`,
		t.ID, t.ConvID, t.Idx, t.Kind, t.Question, t.Status, ts(t.StartedAt)); err != nil {
		return t, err
	}
	if _, err := tx.Exec(`UPDATE ask_conversations SET updated_at = ? WHERE id = ?`, ts(t.StartedAt), t.ConvID); err != nil {
		return t, err
	}
	return t, tx.Commit()
}

var errAskBusy = errors.New("an answer is still being made")

func (s *Store) AskTurns(convID string) ([]askTurn, error) {
	rows, err := s.db.Query(`SELECT `+askTurnCols+` FROM ask_turns WHERE conversation_id = ? ORDER BY idx`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []askTurn
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) askTurn(id string) (askTurn, error) {
	t, err := scanTurn(s.db.QueryRow(`SELECT `+askTurnCols+` FROM ask_turns WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// RunningAskTurns lists every turn still being answered.
func (s *Store) RunningAskTurns() ([]askTurn, error) {
	rows, err := s.db.Query(`SELECT ` + askTurnCols + ` FROM ask_turns WHERE state = 'running' ORDER BY started_at LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []askTurn
	for rows.Next() {
		t, err := scanTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) SetAskTurnStatus(id, status string) error {
	_, err := s.db.Exec(`UPDATE ask_turns SET status = ? WHERE id = ? AND state = 'running'`, status, id)
	return err
}

func (s *Store) SetAskTurnEvent(id, eventID string) error {
	_, err := s.db.Exec(`UPDATE ask_turns SET user_event_id = ? WHERE id = ?`, eventID, id)
	return err
}

func (s *Store) CountAskTool(id string, failed bool) error {
	q := `UPDATE ask_turns SET tool_calls = tool_calls + 1 WHERE id = ?`
	if failed {
		q = `UPDATE ask_turns SET tool_calls = tool_calls + 1, tool_errors = tool_errors + 1 WHERE id = ?`
	}
	_, err := s.db.Exec(q, id)
	return err
}

// EndAskTurn records how a running turn ended. A turn already ended stays.
func (s *Store) EndAskTurn(id, state, answer, reason string, cost, tokens int64, active float64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE ask_turns SET state = ?, answer = ?, reason = ?, status = '', cost_cents = ?, tokens = ?, active_seconds = ?, ended_at = ? WHERE id = ? AND state = 'running'`,
		state, answer, reason, cost, tokens, active, ts(at), id)
	return err
}

// --- artifacts ---

type askArtifact struct {
	ID        string
	TeamID    int64
	ConvID    string
	TurnID    string
	AccountID int64
	Kind      string
	Name      string
	Size      int64
	SHA256    string
	FileID    string
	Kept      bool
	CreatedAt time.Time
	ExpiresAt time.Time // zero while kept
	Deleted   bool
}

const askArtCols = `id, team_id, conversation_id, turn_id, account_id, kind, name, size, sha256, file_id, kept, created_at, expires_at, body IS NULL`

func scanArt(sc interface{ Scan(...any) error }) (askArtifact, error) {
	var a askArtifact
	var created, expires string
	err := sc.Scan(&a.ID, &a.TeamID, &a.ConvID, &a.TurnID, &a.AccountID, &a.Kind, &a.Name, &a.Size, &a.SHA256, &a.FileID, &a.Kept, &created, &expires, &a.Deleted)
	a.CreatedAt = parseTS(created)
	if expires != "" {
		a.ExpiresAt = parseTS(expires)
	}
	return a, err
}

// AskFileSeen reports whether a session file was already taken, or turned
// down (a file_refused event, whose artifact_id is the session file's id).
func (s *Store) AskFileSeen(convID, fileID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT (SELECT count(*) FROM ask_artifacts WHERE conversation_id = ? AND file_id = ?)
		+ (SELECT count(*) FROM ask_events WHERE conversation_id = ? AND kind = 'file_refused' AND artifact_id = ?)`, convID, fileID, convID, fileID).Scan(&n)
	return n > 0, err
}

// AskTeamBytes is how much the team's artifacts take now.
func (s *Store) AskTeamBytes(teamID int64) (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRow(`SELECT sum(size) FROM ask_artifacts WHERE team_id = ? AND body IS NOT NULL`, teamID).Scan(&n)
	return n.Int64, err
}

func (s *Store) PutAskArtifact(a askArtifact, body []byte) error {
	_, err := s.db.Exec(`INSERT INTO ask_artifacts (id, team_id, conversation_id, turn_id, account_id, kind, name, size, sha256, file_id, body, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.TeamID, a.ConvID, a.TurnID, a.AccountID, a.Kind, a.Name, a.Size, a.SHA256, a.FileID, body, ts(a.CreatedAt), ts(a.ExpiresAt))
	return err
}

// AskArtifactOfTeam loads an artifact of the team, without its body.
func (s *Store) AskArtifactOfTeam(teamID int64, id string) (askArtifact, error) {
	a, err := scanArt(s.db.QueryRow(`SELECT `+askArtCols+` FROM ask_artifacts WHERE id = ? AND team_id = ?`, id, teamID))
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (s *Store) AskArtifactBody(teamID int64, id string) ([]byte, error) {
	var body []byte
	err := s.db.QueryRow(`SELECT body FROM ask_artifacts WHERE id = ? AND team_id = ? AND body IS NOT NULL`, id, teamID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return body, err
}

func (s *Store) AskArtifacts(convID string) ([]askArtifact, error) {
	return s.askArts(`SELECT `+askArtCols+` FROM ask_artifacts WHERE conversation_id = ? ORDER BY created_at, name`, convID)
}

// AskKeptArtifacts lists the team's kept artifacts, newest first.
func (s *Store) AskKeptArtifacts(teamID int64, limit int) ([]askArtifact, error) {
	return s.askArts(`SELECT `+askArtCols+` FROM ask_artifacts WHERE team_id = ? AND kept = 1 AND body IS NOT NULL ORDER BY created_at DESC LIMIT ?`, teamID, limit)
}

func (s *Store) askArts(q string, args ...any) ([]askArtifact, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []askArtifact
	for rows.Next() {
		a, err := scanArt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// KeepAskArtifact keeps an artifact (no expiry) or lets it expire again
// keepFor from now.
func (s *Store) KeepAskArtifact(teamID int64, id string, keep bool, by int64, now time.Time, keepFor time.Duration) error {
	var res sql.Result
	var err error
	if keep {
		res, err = s.db.Exec(`UPDATE ask_artifacts SET kept = 1, kept_by = ?, expires_at = '' WHERE id = ? AND team_id = ? AND body IS NOT NULL`, by, id, teamID)
	} else {
		res, err = s.db.Exec(`UPDATE ask_artifacts SET kept = 0, kept_by = NULL, expires_at = ? WHERE id = ? AND team_id = ? AND body IS NOT NULL`, ts(now.Add(keepFor)), id, teamID)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ExpireAskArtifacts deletes the bodies of artifacts past their expiry and
// returns how many.
func (s *Store) ExpireAskArtifacts(now time.Time) (int64, error) {
	res, err := s.db.Exec(`UPDATE ask_artifacts SET body = NULL, deleted_at = ? WHERE body IS NOT NULL AND kept = 0 AND expires_at <> '' AND expires_at <= ?`, ts(now), ts(now))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- events, feedback, readings ---

func (s *Store) AskEvent(teamID int64, convID, artID string, accountID int64, kind string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ask_events (team_id, conversation_id, artifact_id, account_id, kind, at) VALUES (?, ?, ?, ?, ?, ?)`,
		teamID, convID, artID, accountID, kind, ts(at))
	return err
}

func (s *Store) PutAskFeedback(turnID string, teamID, accountID int64, rating int, reason string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ask_feedback (turn_id, account_id, team_id, rating, reason, at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (turn_id, account_id) DO UPDATE SET rating = excluded.rating, reason = excluded.reason, at = excluded.at`,
		turnID, accountID, teamID, rating, reason, ts(at))
	return err
}

// AskFeedbackOf is the account's ratings in a conversation, by turn.
func (s *Store) AskFeedbackOf(convID string, accountID int64) (map[string]int, error) {
	rows, err := s.db.Query(`SELECT f.turn_id, f.rating FROM ask_feedback f JOIN ask_turns t ON t.id = f.turn_id WHERE t.conversation_id = ? AND f.account_id = ?`, convID, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var r int
		if err := rows.Scan(&id, &r); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

func (s *Store) PutAskReading(convID, goalID, name string, value float64, unit string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO ask_readings (conversation_id, goal_id, name, value, unit, at) VALUES (?, ?, ?, ?, ?, ?)`, convID, goalID, name, value, unit, ts(at))
	return err
}

// --- goals ---

type askGoal struct {
	ID         string
	TeamID     int64
	AccountID  int64
	Title      string
	Question   string
	Want       string
	Metric     string
	Comparator string
	Target     sql.NullFloat64
	Schedule   string
	Source     string
	CreatedAt  time.Time
	// The newest reading, when there is one.
	Last   sql.NullFloat64
	LastAt time.Time
}

func (s *Store) CreateAskGoal(g askGoal) error {
	_, err := s.db.Exec(`INSERT INTO ask_goals (id, team_id, account_id, title, question, want, metric, comparator, target, schedule, source, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.TeamID, g.AccountID, g.Title, g.Question, g.Want, g.Metric, g.Comparator, g.Target, g.Schedule, g.Source, ts(g.CreatedAt), ts(g.CreatedAt))
	return err
}

const askGoalSelect = `SELECT g.id, g.team_id, g.account_id, g.title, g.question, g.want, g.metric, g.comparator, g.target, g.schedule, g.source, g.created_at,
	(SELECT r.value FROM ask_readings r WHERE r.goal_id = g.id AND r.name = g.metric ORDER BY r.at DESC LIMIT 1),
	COALESCE((SELECT r.at FROM ask_readings r WHERE r.goal_id = g.id AND r.name = g.metric ORDER BY r.at DESC LIMIT 1), '')
	FROM ask_goals g`

func scanGoal(sc interface{ Scan(...any) error }) (askGoal, error) {
	var g askGoal
	var created, lastAt string
	err := sc.Scan(&g.ID, &g.TeamID, &g.AccountID, &g.Title, &g.Question, &g.Want, &g.Metric, &g.Comparator, &g.Target, &g.Schedule, &g.Source, &created, &g.Last, &lastAt)
	g.CreatedAt = parseTS(created)
	if lastAt != "" {
		g.LastAt = parseTS(lastAt)
	}
	return g, err
}

func (s *Store) AskGoals(teamID int64) ([]askGoal, error) {
	rows, err := s.db.Query(askGoalSelect+` WHERE g.team_id = ? ORDER BY g.created_at DESC LIMIT 100`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []askGoal
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) AskGoalOfTeam(teamID int64, id string) (askGoal, error) {
	g, err := scanGoal(s.db.QueryRow(askGoalSelect+` WHERE g.id = ? AND g.team_id = ?`, id, teamID))
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

func (s *Store) DeleteAskGoal(teamID int64, id string) error {
	_, err := s.db.Exec(`DELETE FROM ask_goals WHERE id = ? AND team_id = ?`, id, teamID)
	return err
}

// AskGoalRuns lists a goal's refresh conversations, newest first.
func (s *Store) AskGoalRuns(goalID string, limit int) ([]askConv, error) {
	rows, err := s.db.Query(`SELECT `+askConvCols+` FROM ask_conversations WHERE goal_id = ? ORDER BY created_at DESC LIMIT ?`, goalID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []askConv
	for rows.Next() {
		c, err := scanConv(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// askTurnsToday counts the account's turns since since: the daily limit.
func (s *Store) askTurnsSince(accountID int64, since time.Time) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM ask_turns t JOIN ask_conversations c ON c.id = t.conversation_id WHERE c.account_id = ? AND t.started_at >= ?`,
		accountID, ts(since)).Scan(&n)
	return n, err
}

// oneLine collapses whitespace, for titles.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
