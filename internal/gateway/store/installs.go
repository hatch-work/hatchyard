package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ErrOpenRequest is a second open (held, pending or running) request for a
// bundle or an app.
var ErrOpenRequest = errors.New("an open request exists for this building block")

// InstallID returns the install's id, storing newID first if there is none
// yet. Once stored, the id never changes.
func (s *Store) InstallID(newID string) (string, error) {
	if _, err := s.db.Exec(`INSERT INTO install (one, id) VALUES (1, ?) ON CONFLICT(one) DO NOTHING`, newID); err != nil {
		return "", err
	}
	var id string
	err := s.db.QueryRow(`SELECT id FROM install WHERE one = 1`).Scan(&id)
	return id, err
}

const installColumns = `id, nonce, action, bundle, set_json, purge, requested_by, key_name, state, progress, message, heartbeats, created_at, updated_at, lease_until_ns, finished_at, started_at, heartbeat_at, kind, app_id, recipe, payload_json, trace_id, recipe_sha256, request_id, blocks_json, change_id`

func scanInstall(row interface{ Scan(...any) error }) (model.InstallRequest, error) {
	var r model.InstallRequest
	var set, created, updated, payload, blocks string
	var purge int
	var lease sql.NullInt64
	var finished, started, beat sql.NullString
	if err := row.Scan(&r.ID, &r.Nonce, &r.Action, &r.Bundle, &set, &purge, &r.RequestedBy, &r.KeyName, &r.State,
		&r.Progress, &r.Message, &r.Heartbeats, &created, &updated, &lease, &finished, &started, &beat,
		&r.Kind, &r.App, &r.Recipe, &payload, &r.TraceID, &r.RecipeSHA256, &r.RequestID, &blocks, &r.ChangeID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, ErrNotFound
		}
		return r, err
	}
	r.Set = map[string]string{}
	if err := json.Unmarshal([]byte(set), &r.Set); err != nil {
		return r, fmt.Errorf("request %s set: %w", r.ID, err)
	}
	if payload != "" {
		r.Template = &model.TemplateWork{}
		if err := json.Unmarshal([]byte(payload), r.Template); err != nil {
			return r, fmt.Errorf("request %s template work: %w", r.ID, err)
		}
	}
	if blocks != "" {
		if err := json.Unmarshal([]byte(blocks), &r.Blocks); err != nil {
			return r, fmt.Errorf("request %s building blocks: %w", r.ID, err)
		}
	}
	r.Purge = purge == 1
	r.CreatedAt, _ = time.Parse(timeLayout, created)
	r.UpdatedAt, _ = time.Parse(timeLayout, updated)
	if lease.Valid {
		r.LeaseUntil = time.Unix(0, lease.Int64).UTC()
	}
	r.FinishedAt = parseTime(finished)
	r.StartedAt = parseTime(started)
	r.HeartbeatAt = parseTime(beat)
	return r, nil
}

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func leaseValue(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixNano()
}

func finishedValue(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return fmtTime(t)
}

// InsertInstallRequest queues a request. A second open request for the same
// bundle is ErrOpenRequest, checked by a unique index so two racing inserts
// cannot both win.
func (s *Store) InsertInstallRequest(r model.InstallRequest) error {
	set := r.Set
	if set == nil {
		set = map[string]string{}
	}
	sj, _ := json.Marshal(set)
	purge := 0
	if r.Purge {
		purge = 1
	}
	kind, target := r.Kind, r.Bundle
	if kind == "" {
		kind = "bundle"
	}
	if kind == "recipe" || kind == "template" {
		target = "app:" + r.App
	}
	payload := ""
	if r.Template != nil {
		b, err := json.Marshal(r.Template)
		if err != nil {
			return err
		}
		payload = string(b)
	}
	// A template removal waits for the gateway to remove the install's
	// ArgoCD applications before an agent is handed it (ArgoClearing).
	clear, progress := 0, r.Progress
	if kind == "template" && r.Action == "remove" {
		clear, progress = 1, model.InstallArgoClearing
	}
	_, err := s.db.Exec(`INSERT INTO install_requests (id, nonce, action, bundle, set_json, purge, requested_by, key_name, state, created_at, updated_at, kind, app_id, recipe, target, payload_json, trace_id, recipe_sha256, request_id, change_id, argo_clear, progress)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Nonce, r.Action, r.Bundle, string(sj), purge, r.RequestedBy, r.KeyName, r.State, fmtTime(r.CreatedAt), fmtTime(r.CreatedAt),
		kind, r.App, r.Recipe, target, payload, r.TraceID, r.RecipeSHA256, r.RequestID, r.ChangeID, clear, progress)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: install_requests.target") {
		return ErrOpenRequest
	}
	return err
}

// NextInstallRequest runs in one transaction: running requests whose lease
// ended before now go back to pending (returned as expired), then the oldest
// pending request becomes running with the given lease and is returned.
// ErrNotFound means nothing was pending. Two callers never get the same row.
func (s *Store) NextInstallRequest(now, leaseUntil time.Time) (model.InstallRequest, []model.InstallRequest, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.InstallRequest{}, nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`UPDATE install_requests SET state = 'pending', lease_until_ns = NULL, updated_at = ?
		WHERE state = 'running' AND lease_until_ns < ? RETURNING `+installColumns, fmtTime(now), now.UnixNano())
	if err != nil {
		return model.InstallRequest{}, nil, err
	}
	var expired []model.InstallRequest
	for rows.Next() {
		r, err := scanInstall(rows)
		if err != nil {
			rows.Close()
			return model.InstallRequest{}, nil, err
		}
		expired = append(expired, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return model.InstallRequest{}, nil, err
	}
	next, err := scanInstall(tx.QueryRow(`UPDATE install_requests SET state = 'running', lease_until_ns = ?, heartbeats = 0, updated_at = ?, started_at = ?, heartbeat_at = NULL
		WHERE seq = (SELECT seq FROM install_requests WHERE state = 'pending' AND argo_clear = 0 ORDER BY seq LIMIT 1)
		RETURNING `+installColumns, leaseUntil.UnixNano(), fmtTime(now), fmtTime(now)))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return model.InstallRequest{}, nil, err
	}
	if cerr := tx.Commit(); cerr != nil {
		return model.InstallRequest{}, nil, cerr
	}
	return next, expired, err
}

// UpdateInstallRequest reads a request, lets change decide and edit it, and
// writes it back, all in one transaction. An error from change is returned
// unchanged and nothing is written.
func (s *Store) UpdateInstallRequest(id string, change func(*model.InstallRequest) error) (model.InstallRequest, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return model.InstallRequest{}, err
	}
	defer tx.Rollback()
	r, err := scanInstall(tx.QueryRow(`SELECT `+installColumns+` FROM install_requests WHERE id = ?`, id))
	if err != nil {
		return r, err
	}
	if err := change(&r); err != nil {
		return r, err
	}
	blocks := ""
	if len(r.Blocks) > 0 {
		b, err := json.Marshal(r.Blocks)
		if err != nil {
			return r, err
		}
		blocks = string(b)
	}
	if _, err := tx.Exec(`UPDATE install_requests SET state = ?, progress = ?, message = ?, heartbeats = ?, updated_at = ?, lease_until_ns = ?, finished_at = ?, heartbeat_at = ?, blocks_json = ? WHERE id = ?`,
		r.State, r.Progress, r.Message, r.Heartbeats, fmtTime(r.UpdatedAt), leaseValue(r.LeaseUntil), finishedValue(r.FinishedAt), finishedValue(r.HeartbeatAt), blocks, r.ID); err != nil {
		return r, err
	}
	return r, tx.Commit()
}

// ActiveRequests says what the agent has to do or is doing: the apps with
// a recipe or template request pending or running, and whether a backup
// request is. An app is not put to sleep under either (gateway/sleep.go).
func (s *Store) ActiveRequests() (apps map[string]bool, backup bool, err error) {
	rows, err := s.db.Query(`SELECT kind, app_id FROM install_requests WHERE state IN ('pending', 'running')`)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	apps = map[string]bool{}
	for rows.Next() {
		var kind, app string
		if err := rows.Scan(&kind, &app); err != nil {
			return nil, false, err
		}
		switch {
		case kind == "backup":
			backup = true
		case app != "":
			apps[app] = true
		}
	}
	return apps, backup, rows.Err()
}

// OpenInstallRequests returns the requests waiting or running, oldest
// first.
func (s *Store) OpenInstallRequests() ([]model.InstallRequest, error) {
	rows, err := s.db.Query(`SELECT ` + installColumns + ` FROM install_requests WHERE state IN ('pending', 'running') ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.InstallRequest
	for rows.Next() {
		r, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListInstallRequests returns the newest requests first.
func (s *Store) ListInstallRequests(limit int) ([]model.InstallRequest, error) {
	rows, err := s.db.Query(`SELECT `+installColumns+` FROM install_requests ORDER BY seq DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.InstallRequest
	for rows.Next() {
		r, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Hold is the workspace hold: "" when none, or its reason (unpaid,
// ended). It is "" until InstallID has made the install's row.
func (s *Store) Hold() (string, error) {
	var hold string
	err := s.db.QueryRow(`SELECT hold FROM install WHERE one = 1`).Scan(&hold)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hold, err
}

// SetHold saves the workspace hold ("" clears it). The install's row must
// exist (InstallID).
func (s *Store) SetHold(hold string) error {
	res, err := s.db.Exec(`UPDATE install SET hold = ? WHERE one = 1`, hold)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("the install has no id yet")
	}
	return nil
}

// TrustedIssuer is the issuer policy for console-issued access tokens, as
// the JSON the gateway saved, or "" for none. It is "" until InstallID has
// made the install's row.
func (s *Store) TrustedIssuer() (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT trusted_issuer FROM install WHERE one = 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// ConsoleLink is the console link, as the JSON the gateway saved, or ""
// for none. It is "" until InstallID has made the install's row.
func (s *Store) ConsoleLink() (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT console_link FROM install WHERE one = 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetConsoleLink saves the console link ("" clears it). The install's row
// must exist (InstallID).
func (s *Store) SetConsoleLink(v string) error {
	res, err := s.db.Exec(`UPDATE install SET console_link = ? WHERE one = 1`, v)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("the install has no id yet")
	}
	return nil
}

// ReleaseHeldRequest hands request id, held for change, to the installer:
// held becomes pending. ok is false when it is not held for that change
// any more (released already, or ended).
//
// A held request is outside the open index, so it blocks nothing while it
// waits. If another request for the same app is waiting or running when it
// is released, the held one ends (superseded is true) with a plain reason,
// and the newer one carries on.
func (s *Store) ReleaseHeldRequest(id string, change int64, at time.Time) (ok, busy bool, err error) {
	res, err := s.db.Exec(`UPDATE install_requests SET state = 'pending', updated_at = ? WHERE id = ? AND change_id = ? AND state = ?`,
		fmtTime(at), id, change, model.InstallHeld)
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: install_requests.target") {
		// Another request for the app waits or runs: this one stays
		// held, to be handed on once that one has finished.
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, false, nil
}

// ArgoClearing are the accepted template removals (pending) whose
// install's ArgoCD applications the gateway has not removed yet, oldest
// first.
func (s *Store) ArgoClearing() ([]model.InstallRequest, error) {
	rows, err := s.db.Query(`SELECT ` + installColumns + ` FROM install_requests WHERE state = 'pending' AND argo_clear = 1 ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.InstallRequest
	for rows.Next() {
		r, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ArgoCleared hands pending request id on to the agents: its install's
// ArgoCD applications are gone. ok is false when it is not waiting so.
func (s *Store) ArgoCleared(id string, at time.Time) (ok bool, err error) {
	res, err := s.db.Exec(`UPDATE install_requests SET argo_clear = 0, progress = '', updated_at = ? WHERE id = ? AND state = 'pending' AND argo_clear = 1`, fmtTime(at), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// FailClearing ends a pending request still waiting for its ArgoCD
// applications to go: failed, with why. Nothing of it was carried out.
func (s *Store) FailClearing(id, why string, at time.Time) (ok bool, err error) {
	res, err := s.db.Exec(`UPDATE install_requests SET state = 'failed', message = ?, updated_at = ?, finished_at = ? WHERE id = ? AND state = 'pending' AND argo_clear = 1`,
		why, fmtTime(at), fmtTime(at), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetHeldChange names the change held request id waits for.
func (s *Store) SetHeldChange(id string, change int64) error {
	_, err := s.db.Exec(`UPDATE install_requests SET change_id = ? WHERE id = ? AND state = ?`, change, id, model.InstallHeld)
	return err
}

// HeldRequests are the requests waiting for their change, oldest first.
func (s *Store) HeldRequests() ([]model.InstallRequest, error) {
	rows, err := s.db.Query(`SELECT `+installColumns+` FROM install_requests WHERE state = ? ORDER BY seq`, model.InstallHeld)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.InstallRequest
	for rows.Next() {
		r, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EndHeldRequest ends a held request that will never go live: failed,
// with why. ok is false when it is not held any more.
func (s *Store) EndHeldRequest(id, why string, at time.Time) (ok bool, err error) {
	res, err := s.db.Exec(`UPDATE install_requests SET state = 'failed', message = ?, updated_at = ?, finished_at = ? WHERE id = ? AND state = ?`,
		why, fmtTime(at), fmtTime(at), id, model.InstallHeld)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// BaselineAt is when the change queue's first start pinned what ran, or
// the zero time when it has not yet.
func (s *Store) BaselineAt() (time.Time, error) {
	var v string
	err := s.db.QueryRow(`SELECT baseline_at FROM install WHERE one = 1`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || err == nil && v == "" {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	t, _ := time.Parse(timeLayout, v)
	return t, nil
}

// SetBaselineAt records when the first start pinned what ran. The
// install's row must exist (InstallID).
func (s *Store) SetBaselineAt(at time.Time) error {
	res, err := s.db.Exec(`UPDATE install SET baseline_at = ? WHERE one = 1`, fmtTime(at))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("the install has no id yet")
	}
	return nil
}

// SetTrustedIssuer saves the issuer policy ("" clears it). The install's
// row must exist (InstallID).
func (s *Store) SetTrustedIssuer(v string) error {
	res, err := s.db.Exec(`UPDATE install SET trusted_issuer = ? WHERE one = 1`, v)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("the install has no id yet")
	}
	return nil
}
