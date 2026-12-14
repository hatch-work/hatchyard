package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// overviewKey is an install's stored read-only key for the overview.
type overviewKey struct {
	Name    string
	Grants  []string
	Sealed  []byte
	Created time.Time
}

// OverviewKey loads the overview key of an install.
func (s *Store) OverviewKey(installID string) (overviewKey, error) {
	var k overviewKey
	var grants, created string
	err := s.db.QueryRow(`SELECT name, grants, sealed_key, created_at FROM overview_keys WHERE install_id = ?`, installID).Scan(&k.Name, &grants, &k.Sealed, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return overviewKey{}, ErrNotFound
	}
	k.Created = parseTS(created)
	if grants != "" {
		k.Grants = strings.Split(grants, ",")
	}
	return k, err
}

// PutOverviewKey stores (or replaces) the overview key of an install.
func (s *Store) PutOverviewKey(installID string, k overviewKey, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO overview_keys (install_id, name, grants, sealed_key, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (install_id) DO UPDATE SET name = excluded.name, grants = excluded.grants, sealed_key = excluded.sealed_key, created_at = excluded.created_at`,
		installID, k.Name, strings.Join(k.Grants, ","), k.Sealed, ts(at))
	return err
}

// DeleteOverview forgets the overview key and cache of an install.
func (s *Store) DeleteOverview(installID string) error {
	if _, err := s.db.Exec(`DELETE FROM overview_keys WHERE install_id = ?`, installID); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM overview_cache WHERE install_id = ?`, installID)
	return err
}

// overviewRevoke is an overview key still to revoke on its gateway.
type overviewRevoke struct {
	KeyName  string
	URL      string
	PinIP    string
	SealedOp []byte
	Expires  time.Time
}

// QueueOverviewRevoke records a key to revoke; a key already queued stays.
func (s *Store) QueueOverviewRevoke(r overviewRevoke) error {
	_, err := s.db.Exec(`INSERT INTO overview_revokes (key_name, url, pin_ip, sealed_op, expires_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT (key_name) DO NOTHING`,
		r.KeyName, r.URL, r.PinIP, r.SealedOp, ts(r.Expires))
	return err
}

// OverviewRevokes lists keys still to revoke, the least recently tried first.
func (s *Store) OverviewRevokes(limit int) ([]overviewRevoke, error) {
	rows, err := s.db.Query(`SELECT key_name, url, pin_ip, sealed_op, expires_at FROM overview_revokes ORDER BY tried_at, key_name LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []overviewRevoke
	for rows.Next() {
		var r overviewRevoke
		var exp string
		if err := rows.Scan(&r.KeyName, &r.URL, &r.PinIP, &r.SealedOp, &exp); err != nil {
			return nil, err
		}
		r.Expires = parseTS(exp)
		out = append(out, r)
	}
	return out, rows.Err()
}

// DoneOverviewRevoke drops a key that is gone from its gateway.
func (s *Store) DoneOverviewRevoke(name string) error {
	_, err := s.db.Exec(`DELETE FROM overview_revokes WHERE key_name = ?`, name)
	return err
}

// TriedOverviewRevoke notes a failed try.
func (s *Store) TriedOverviewRevoke(name string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE overview_revokes SET tried_at = ? WHERE key_name = ?`, ts(at), name)
	return err
}

// overviewCached is what the overview last read from an install.
type overviewCached struct {
	TriedAt time.Time
	ReadAt  time.Time // zero: never read
	Body    string
	Problem string
}

// OverviewCache loads the cached read of an install.
func (s *Store) OverviewCache(installID string) (overviewCached, error) {
	var c overviewCached
	var tried string
	var read sql.NullString
	err := s.db.QueryRow(`SELECT tried_at, read_at, body, problem FROM overview_cache WHERE install_id = ?`, installID).Scan(&tried, &read, &c.Body, &c.Problem)
	if errors.Is(err, sql.ErrNoRows) {
		return overviewCached{}, ErrNotFound
	}
	if err != nil {
		return overviewCached{}, err
	}
	c.TriedAt = parseTS(tried)
	if read.Valid {
		c.ReadAt = parseTS(read.String)
	}
	return c, nil
}

// PutOverviewRead stores a good read.
func (s *Store) PutOverviewRead(installID, body string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO overview_cache (install_id, tried_at, read_at, body, problem) VALUES (?, ?, ?, ?, '')
		ON CONFLICT (install_id) DO UPDATE SET tried_at = excluded.tried_at, read_at = excluded.read_at, body = excluded.body, problem = ''`,
		installID, ts(at), ts(at), body)
	return err
}

// PutOverviewApps replaces the apps of a stored read with apps (JSON),
// leaving the rest of it and when it was read as they are. It reports
// whether they changed; a stack never read is left alone.
func (s *Store) PutOverviewApps(installID, apps string) (bool, error) {
	res, err := s.db.Exec(`UPDATE overview_cache SET body = json_set(body, '$.apps', json(?))
		WHERE install_id = ? AND body <> '' AND json_valid(body) AND coalesce(json(json_extract(body, '$.apps')), 'null') <> json(?)`,
		apps, installID, apps)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// overviewTried is when each install's read was last tried.
func (s *Store) overviewTried() (map[string]time.Time, error) {
	rows, err := s.db.Query(`SELECT install_id, tried_at FROM overview_cache`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var id, at string
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = parseTS(at)
	}
	return out, rows.Err()
}

// PutOverviewProblem records a failed try and keeps the last good read.
func (s *Store) PutOverviewProblem(installID, problem string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO overview_cache (install_id, tried_at, problem) VALUES (?, ?, ?)
		ON CONFLICT (install_id) DO UPDATE SET tried_at = excluded.tried_at, problem = excluded.problem`,
		installID, ts(at), problem)
	return err
}

// auditRow is one row of the console's own audit log.
type auditRow struct {
	At        time.Time
	AccountID int64
	Action    string
	Detail    string
}

// AuditOf lists the newest rows of the given actions by the given accounts.
func (s *Store) AuditOf(accountIDs []int64, actions []string, limit int) ([]auditRow, error) {
	return s.auditOf(accountIDs, actions, "", limit)
}

// AuditOfStack is AuditOf for one workspace: only rows whose detail starts
// "stack <stackID> ", picked in the query so other workspaces' rows never
// crowd this one's out of the limit.
func (s *Store) AuditOfStack(accountIDs []int64, actions []string, stackID string, limit int) ([]auditRow, error) {
	if stackID == "" {
		return nil, nil
	}
	return s.auditOf(accountIDs, actions, stackID, limit)
}

func (s *Store) auditOf(accountIDs []int64, actions []string, stackID string, limit int) ([]auditRow, error) {
	if len(accountIDs) == 0 || len(actions) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(accountIDs)+len(actions)+1)
	for _, id := range accountIDs {
		args = append(args, id)
	}
	for _, a := range actions {
		args = append(args, a)
	}
	q := `SELECT at, account_id, action, detail FROM audit WHERE account_id IN (?` + strings.Repeat(", ?", len(accountIDs)-1) +
		`) AND action IN (?` + strings.Repeat(", ?", len(actions)-1) + `)`
	if stackID != "" {
		// substr, not LIKE, so nothing in the id is read as a pattern.
		prefix := "stack " + stackID + " "
		q += ` AND substr(detail, 1, ?) = ?`
		args = append(args, len(prefix), prefix)
	}
	args = append(args, limit)
	q += ` ORDER BY id DESC LIMIT ?`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var at string
		if err := rows.Scan(&at, &r.AccountID, &r.Action, &r.Detail); err != nil {
			return nil, err
		}
		r.At = parseTS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}
