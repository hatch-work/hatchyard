package store

// The change queue's rows (gateway/changes.go): changes, their candidates
// and history, and the team's change policy. Every write goes through
// Changes, one transaction, and a state change is made only from the state
// the caller read (ErrChangeMoved otherwise).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ErrChangeMoved is an update of a change that is no longer in the state
// it was read in.
var ErrChangeMoved = errors.New("the change moved on")

// ErrChangeRefTaken is a second change with the same client and client
// reference.
var ErrChangeRefTaken = errors.New("client reference taken")

const changeColumns = `id, kind, state, state_reason, app_id, app_name, repo, commit_sha, ref, summary, risk, estimate_minutes,
	pages_json, checks_json, preview_url, pr_url, client_id, client_ref, requested_json, approval_needed, approver_set,
	decided_json, decision_note, rollback_of, superseded_by, release_json, goes_live_at, opened_at, ready_at, decided_at,
	going_live_at, live_at, ended_at, rolled_back_at, error`

// nullTime is t as stored, or NULL for the zero time.
func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return fmtTime(t)
}

func jsonOf(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// changeValues are a change's columns after id, in changeColumns' order.
func changeValues(c model.Change) []any {
	pages, checks := c.Pages, c.Checks
	if pages == nil {
		pages = []string{}
	}
	if checks == nil {
		checks = []string{}
	}
	decided := ""
	if c.DecidedBy != nil {
		decided = jsonOf(c.DecidedBy)
	}
	approval := 0
	if c.ApprovalNeeded {
		approval = 1
	}
	return []any{string(c.Kind), string(c.State), c.StateReason, c.AppID, c.AppName, c.Repo, c.Commit, c.Ref, c.Summary, string(c.Risk), c.EstimateMinutes,
		jsonOf(pages), jsonOf(checks), c.PreviewURL, c.PRURL, c.ClientID, c.ClientRef, jsonOf(c.RequestedBy), approval, c.ApproverSet,
		decided, c.DecisionNote, c.RollbackOf, c.SupersededBy, string(c.Release), nullTime(c.GoesLiveAt), fmtTime(c.OpenedAt), nullTime(c.ReadyAt), nullTime(c.DecidedAt),
		nullTime(c.GoingLiveAt), nullTime(c.LiveAt), nullTime(c.EndedAt), nullTime(c.RolledBackAt), c.Error}
}

func scanChange(row interface{ Scan(...any) error }) (model.Change, error) {
	var c model.Change
	var kind, state, risk, pages, checks, requested, decided, release, opened string
	var approval int
	var goes, ready, decidedAt, going, live, ended, rolled sql.NullString
	err := row.Scan(&c.Number, &kind, &state, &c.StateReason, &c.AppID, &c.AppName, &c.Repo, &c.Commit, &c.Ref, &c.Summary, &risk, &c.EstimateMinutes,
		&pages, &checks, &c.PreviewURL, &c.PRURL, &c.ClientID, &c.ClientRef, &requested, &approval, &c.ApproverSet,
		&decided, &c.DecisionNote, &c.RollbackOf, &c.SupersededBy, &release, &goes, &opened, &ready, &decidedAt,
		&going, &live, &ended, &rolled, &c.Error)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return c, ErrNotFound
		}
		return c, err
	}
	c.Kind, c.State, c.Risk = model.ChangeKind(kind), model.ChangeState(state), model.ChangeRisk(risk)
	c.ApprovalNeeded = approval == 1
	if err := json.Unmarshal([]byte(pages), &c.Pages); err != nil {
		return c, fmt.Errorf("change %d pages: %w", c.Number, err)
	}
	if err := json.Unmarshal([]byte(checks), &c.Checks); err != nil {
		return c, fmt.Errorf("change %d checks: %w", c.Number, err)
	}
	if err := json.Unmarshal([]byte(requested), &c.RequestedBy); err != nil {
		return c, fmt.Errorf("change %d requester: %w", c.Number, err)
	}
	if decided != "" {
		var a model.ChangeActor
		if err := json.Unmarshal([]byte(decided), &a); err != nil {
			return c, fmt.Errorf("change %d decider: %w", c.Number, err)
		}
		c.DecidedBy = &a
	}
	if release != "" {
		c.Release = json.RawMessage(release)
	}
	c.OpenedAt, _ = time.Parse(timeLayout, opened)
	c.GoesLiveAt, c.ReadyAt, c.DecidedAt = parseTime(goes), parseTime(ready), parseTime(decidedAt)
	c.GoingLiveAt, c.LiveAt, c.EndedAt, c.RolledBackAt = parseTime(going), parseTime(live), parseTime(ended), parseTime(rolled)
	c.Candidates = []model.ChangeCandidate{}
	return c, nil
}

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// changeByNumber reads a change with its candidates.
func changeByNumber(q querier, n int64) (model.Change, error) {
	c, err := scanChange(q.QueryRow(`SELECT `+changeColumns+` FROM changes WHERE id = ?`, n))
	if err != nil {
		return c, err
	}
	c.Candidates, err = changeCandidates(q, n)
	return c, err
}

func changeCandidates(q querier, n int64) ([]model.ChangeCandidate, error) {
	rows, err := q.Query(`SELECT component, build_id, image, digest, scan FROM change_candidates WHERE change_id = ? ORDER BY component`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ChangeCandidate{}
	for rows.Next() {
		var cd model.ChangeCandidate
		if err := rows.Scan(&cd.Component, &cd.BuildID, &cd.Image, &cd.Digest, &cd.Scan); err != nil {
			return nil, err
		}
		out = append(out, cd)
	}
	return out, rows.Err()
}

// Change reads change n with its candidates.
func (s *Store) Change(n int64) (model.Change, error) { return changeByNumber(s.db, n) }

// clientRefWhere picks the change one member asked for through one client
// with one client reference: two members of one client never share refs.
const clientRefWhere = `client_id = ? AND coalesce(json_extract(requested_json, '$.member'), '') = ? AND client_ref = ? AND client_ref <> ''`

// ChangeByClientRef reads the change member asked for through client with
// ref.
func (s *Store) ChangeByClientRef(client, member, ref string) (model.Change, error) {
	var n int64
	err := s.db.QueryRow(`SELECT id FROM changes WHERE `+clientRefWhere, client, member, ref).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Change{}, ErrNotFound
	}
	if err != nil {
		return model.Change{}, err
	}
	return s.Change(n)
}

// ChangeFilter picks changes to list, newest first.
type ChangeFilter struct {
	AppID string
	// Open: only changes in model.OpenChangeStates.
	Open bool
	// States, when set, are the only states listed.
	States []model.ChangeState
	// Member: only changes this account asked for; Key: this key.
	Member string
	Key    string
	// Repo and Commit: only code changes of this commit.
	Repo, Commit string
	// Since: only changes with an event after this seq.
	Since int64
	Limit int
}

// ListChanges lists changes, newest first, without candidates.
func (s *Store) ListChanges(f ChangeFilter) ([]model.Change, error) { return listChanges(s.db, f) }

// List lists changes as ListChanges does, inside the transaction.
func (t *ChangeTx) List(f ChangeFilter) ([]model.Change, error) { return listChanges(t.tx, f) }

func listChanges(db querier, f ChangeFilter) ([]model.Change, error) {
	var where []string
	var args []any
	if f.AppID != "" {
		where, args = append(where, "app_id = ?"), append(args, f.AppID)
	}
	states := f.States
	if f.Open {
		states = model.OpenChangeStates
	}
	if len(states) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(states)), ",")
		where = append(where, "state IN ("+marks+")")
		for _, st := range states {
			args = append(args, string(st))
		}
	}
	if f.Member != "" {
		where, args = append(where, "json_extract(requested_json, '$.member') = ?"), append(args, f.Member)
	}
	if f.Key != "" {
		where, args = append(where, "json_extract(requested_json, '$.key') = ?"), append(args, f.Key)
	}
	if f.Commit != "" {
		where, args = append(where, "repo = ? AND commit_sha = ?"), append(args, f.Repo, f.Commit)
	}
	if f.Since > 0 {
		where, args = append(where, "id IN (SELECT change_id FROM change_events WHERE seq > ?)"), append(args, f.Since)
	}
	q := `SELECT ` + changeColumns + ` FROM changes`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC"
	if f.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", f.Limit)
	}
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Change{}
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChangeEvents is change n's history, oldest first.
func (s *Store) ChangeEvents(n int64) ([]model.ChangeEvent, error) {
	rows, err := s.db.Query(`SELECT seq, change_id, at, what, actor_json, detail FROM change_events WHERE change_id = ? ORDER BY seq`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ChangeEvent{}
	for rows.Next() {
		var e model.ChangeEvent
		var at, what, actor string
		if err := rows.Scan(&e.Seq, &e.Change, &at, &what, &actor, &e.Detail); err != nil {
			return nil, err
		}
		e.At, _ = time.Parse(timeLayout, at)
		e.What = model.ChangeEventWhat(what)
		if actor != "" {
			var a model.ChangeActor
			if err := json.Unmarshal([]byte(actor), &a); err != nil {
				return nil, fmt.Errorf("change %d event %d actor: %w", n, e.Seq, err)
			}
			e.Actor = &a
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ChangeSeq is the newest event's seq, 0 for none.
func (s *Store) ChangeSeq() (int64, error) {
	var n sql.NullInt64
	err := s.db.QueryRow(`SELECT max(seq) FROM change_events`).Scan(&n)
	return n.Int64, err
}

// ChangeTx is one transaction over the change queue (Store.Changes).
type ChangeTx struct{ tx *sql.Tx }

// Changes runs fn in one transaction: it commits when fn returns nil.
func (s *Store) Changes(fn func(*ChangeTx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&ChangeTx{tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// Get reads change n inside the transaction.
func (t *ChangeTx) Get(n int64) (model.Change, error) { return changeByNumber(t.tx, n) }

// Insert adds c and sets its Number; ErrChangeRefTaken when its client
// already asked with its client reference.
func (t *ChangeTx) Insert(c *model.Change) error {
	if c.ClientRef != "" {
		var n int
		if err := t.tx.QueryRow(`SELECT count(*) FROM changes WHERE `+clientRefWhere, c.ClientID, c.RequestedBy.Member, c.ClientRef).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrChangeRefTaken
		}
	}
	cols := strings.TrimPrefix(changeColumns, "id, ")
	marks := strings.TrimSuffix(strings.Repeat("?,", len(changeValues(*c))), ",")
	res, err := t.tx.Exec(`INSERT INTO changes (`+cols+`) VALUES (`+marks+`)`, changeValues(*c)...)
	if err != nil {
		return fmt.Errorf("insert change: %w", err)
	}
	c.Number, err = res.LastInsertId()
	return err
}

// Update writes c whole, if it is still in state from; ErrChangeMoved if
// not.
func (t *ChangeTx) Update(c model.Change, from model.ChangeState) error {
	cols := strings.Split(strings.TrimPrefix(changeColumns, "id, "), ",")
	for i := range cols {
		cols[i] = strings.TrimSpace(cols[i]) + " = ?"
	}
	args := append(changeValues(c), c.Number, string(from))
	res, err := t.tx.Exec(`UPDATE changes SET `+strings.Join(cols, ", ")+` WHERE id = ? AND state = ?`, args...)
	if err != nil {
		return fmt.Errorf("update change %d: %w", c.Number, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrChangeMoved
	}
	return nil
}

// Event adds a line to change n's history.
func (t *ChangeTx) Event(e model.ChangeEvent) error {
	actor := ""
	if e.Actor != nil {
		actor = jsonOf(e.Actor)
	}
	_, err := t.tx.Exec(`INSERT INTO change_events (change_id, at, what, actor_json, detail) VALUES (?, ?, ?, ?, ?)`,
		e.Change, fmtTime(e.At), string(e.What), actor, e.Detail)
	return err
}

// PutCandidates sets change n's candidates, replacing any for the same
// components.
func (t *ChangeTx) PutCandidates(n int64, cands []model.ChangeCandidate) error {
	for _, c := range cands {
		if _, err := t.tx.Exec(`INSERT INTO change_candidates (change_id, component, build_id, image, digest, scan) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (change_id, component) DO UPDATE SET build_id = excluded.build_id, image = excluded.image, digest = excluded.digest, scan = excluded.scan`,
			n, c.Component, c.BuildID, c.Image, c.Digest, c.Scan); err != nil {
			return err
		}
	}
	return nil
}

// PutReleases records what a change put live, one row per component.
func (s *Store) PutReleases(recs []model.ReleaseRecord) error {
	return s.Changes(func(t *ChangeTx) error {
		for _, r := range recs {
			if _, err := t.tx.Exec(`INSERT INTO releases (app_id, component, change_id, argo_app, commit_sha, image, digest, sync_pending, at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT (app_id, component, change_id) DO UPDATE SET argo_app = excluded.argo_app, commit_sha = excluded.commit_sha, image = excluded.image,
				digest = excluded.digest, sync_pending = excluded.sync_pending, at = excluded.at`,
				r.AppID, r.Component, r.Change, r.ArgoApp, r.Commit, r.Image, r.Digest, boolInt(r.SyncPending), fmtTime(r.At)); err != nil {
				return err
			}
		}
		return nil
	})
}

// Releases are what change put live for app, by component.
func (s *Store) Releases(app string, change int64) ([]model.ReleaseRecord, error) {
	return s.releases(`WHERE app_id = ? AND change_id = ? ORDER BY component`, app, change)
}

// LastReleases are the newest release of each ArgoCD application.
func (s *Store) LastReleases() ([]model.ReleaseRecord, error) {
	return s.releases(`WHERE rowid IN (SELECT rowid FROM releases r WHERE r.argo_app <> '' AND r.at = (SELECT MAX(at) FROM releases x WHERE x.argo_app = r.argo_app)) ORDER BY argo_app`)
}

// HasRelease reports whether app, or ArgoCD application argoApp, was ever
// put live by a change.
func (s *Store) HasRelease(app, argoApp string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM releases WHERE app_id = ? OR (argo_app <> '' AND argo_app = ?)`, app, argoApp).Scan(&n)
	return n > 0, err
}

// HeldValueChangeState is the state of the change holding held value ref:
// a call on route whose release replays {"held": ref}. found is false
// when none does.
func (s *Store) HeldValueChangeState(route, ref string) (state model.ChangeState, found bool, err error) {
	var st string
	err = s.db.QueryRow(`SELECT state FROM changes WHERE release_json LIKE ? AND release_json LIKE ? ORDER BY id DESC LIMIT 1`,
		`%"route":"`+route+`"%`, `%"held":"`+ref+`"%`).Scan(&st)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return model.ChangeState(st), err == nil, err
}

// SecretAges are bundle's secrets by name, with when each was written.
func (s *Store) SecretAges(bundle string) (map[string]time.Time, error) {
	rows, err := s.db.Query(`SELECT name, updated_at FROM secrets WHERE bundle = ?`, bundle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var n, at string
		if err := rows.Scan(&n, &at); err != nil {
			return nil, err
		}
		out[n], _ = time.Parse(timeLayout, at)
	}
	return out, rows.Err()
}

// PutStarterCommit records commit of repo as console template install
// install's starter code (install is the start of its id).
func (s *Store) PutStarterCommit(repo, commit, install string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO starter_commits (repo, commit_sha, install, at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		strings.ToLower(repo), commit, install, fmtTime(at))
	return err
}

// StarterCommitOf is the install whose starter code commit of repo is,
// "" for none.
func (s *Store) StarterCommitOf(repo, commit string) (string, error) {
	var install string
	err := s.db.QueryRow(`SELECT install FROM starter_commits WHERE repo = ? AND commit_sha = ?`, strings.ToLower(repo), commit).Scan(&install)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return install, err
}

// SyncPendingReleases are the releases whose sync did not start.
func (s *Store) SyncPendingReleases() ([]model.ReleaseRecord, error) {
	return s.releases(`WHERE sync_pending = 1 ORDER BY at`)
}

// SetSyncStarted marks the sync of a release started.
func (s *Store) SetSyncStarted(app, component string, change int64) error {
	_, err := s.db.Exec(`UPDATE releases SET sync_pending = 0 WHERE app_id = ? AND component = ? AND change_id = ?`, app, component, change)
	return err
}

func (s *Store) releases(where string, args ...any) ([]model.ReleaseRecord, error) {
	rows, err := s.db.Query(`SELECT app_id, component, change_id, argo_app, commit_sha, image, digest, sync_pending, at FROM releases `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ReleaseRecord
	for rows.Next() {
		var r model.ReleaseRecord
		var at string
		var pending int
		if err := rows.Scan(&r.AppID, &r.Component, &r.Change, &r.ArgoApp, &r.Commit, &r.Image, &r.Digest, &pending, &at); err != nil {
			return nil, err
		}
		r.SyncPending = pending == 1
		r.At, _ = time.Parse(timeLayout, at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutBaselineApp records how the first start's pinning went for one
// ArgoCD application.
func (s *Store) PutBaselineApp(b model.BaselineOutcome) error {
	_, err := s.db.Exec(`INSERT INTO baseline_apps (argo_app, repo, outcome, reason, change_id, head, at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (argo_app) DO UPDATE SET repo = excluded.repo, outcome = excluded.outcome, reason = excluded.reason,
		change_id = excluded.change_id, head = excluded.head, at = excluded.at`,
		b.App, b.Repo, b.Outcome, b.Reason, b.Change, b.Head, fmtTime(b.At))
	return err
}

// BaselineApps is how the first start's pinning went, per application.
func (s *Store) BaselineApps() ([]model.BaselineOutcome, error) {
	rows, err := s.db.Query(`SELECT argo_app, repo, outcome, reason, change_id, head, at FROM baseline_apps ORDER BY argo_app`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.BaselineOutcome
	for rows.Next() {
		var b model.BaselineOutcome
		var at string
		if err := rows.Scan(&b.App, &b.Repo, &b.Outcome, &b.Reason, &b.Change, &b.Head, &at); err != nil {
			return nil, err
		}
		b.At, _ = time.Parse(timeLayout, at)
		out = append(out, b)
	}
	return out, rows.Err()
}

// ChangePolicy is the change policy as the console last sent it: ok is
// false when it never has.
func (s *Store) ChangePolicy() (policyJSON string, ok bool, err error) {
	err = s.db.QueryRow(`SELECT policy_json FROM change_policy WHERE one = 1`).Scan(&policyJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return policyJSON, err == nil, err
}

// PutChangePolicy replaces the change policy.
func (s *Store) PutChangePolicy(version int, contentHash, policyJSON string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO change_policy (one, version, content_hash, policy_json, updated_at) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT (one) DO UPDATE SET version = excluded.version, content_hash = excluded.content_hash, policy_json = excluded.policy_json, updated_at = excluded.updated_at`,
		version, contentHash, policyJSON, fmtTime(at))
	return err
}
