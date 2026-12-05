// Package store is the gateway's SQLite persistence: keys, bundles, tools,
// scopes, secrets (ciphertext only) and the audit log. One file, pure Go driver.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// ErrNameTaken is an active key with that name already existing.
var ErrNameTaken = errors.New("name taken")

// Store is an open database.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and applies migrations.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SchemaVersion returns the number of migrations applied.
func (s *Store) SchemaVersion() (int, error) {
	var v int
	err := s.db.QueryRow(`SELECT version FROM schema_version`).Scan(&v)
	return v, err
}

func (s *Store) migrate() error {
	var exists int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='schema_version'`).Scan(&exists); err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	version := 0
	if exists == 1 {
		v, err := s.SchemaVersion()
		if err != nil {
			return fmt.Errorf("read schema version: %w", err)
		}
		version = v
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`UPDATE schema_version SET version = ?`, i+1); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

const timeLayout = time.RFC3339Nano

func now() string { return time.Now().UTC().Format(timeLayout) }

func parseTime(s sql.NullString) time.Time {
	if !s.Valid || s.String == "" {
		return time.Time{}
	}
	t, err := time.Parse(timeLayout, s.String)
	if err != nil {
		return time.Time{}
	}
	return t
}

// --- keys ---

// InsertKey stores a key by its hash. Names are unique.
func (s *Store) InsertKey(name, hash string, grants []string) (model.Key, error) {
	if grants == nil {
		grants = []string{}
	}
	g, _ := json.Marshal(grants)
	created := now()
	var active int
	if err := s.db.QueryRow(`SELECT count(*) FROM keys WHERE name = ? AND revoked = 0`, name).Scan(&active); err != nil {
		return model.Key{}, err
	}
	if active > 0 {
		return model.Key{}, ErrNameTaken
	}
	res, err := s.db.Exec(`INSERT INTO keys (name, hash, grants, created_at) VALUES (?, ?, ?, ?)`, name, hash, string(g), created)
	if err != nil {
		return model.Key{}, fmt.Errorf("insert key %q: %w", name, err)
	}
	id, _ := res.LastInsertId()
	t, _ := time.Parse(timeLayout, created)
	return model.Key{ID: id, Name: name, Grants: grants, CreatedAt: t}, nil
}

func scanKey(row interface{ Scan(...any) error }) (model.Key, error) {
	var k model.Key
	var grants, created string
	var lastUsed, expires sql.NullString
	var revoked int
	if err := row.Scan(&k.ID, &k.Name, &grants, &created, &lastUsed, &revoked, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return k, ErrNotFound
		}
		return k, err
	}
	if err := json.Unmarshal([]byte(grants), &k.Grants); err != nil {
		return k, fmt.Errorf("key %q grants: %w", k.Name, err)
	}
	k.CreatedAt, _ = time.Parse(timeLayout, created)
	k.LastUsedAt = parseTime(lastUsed)
	k.Revoked = revoked == 1
	k.ExpiresAt = parseTime(expires)
	return k, nil
}

const keyColumns = `id, name, grants, created_at, last_used_at, revoked, expires_at`

// KeyByHash finds a key by the hash of its plain value, revoked or not.
func (s *Store) KeyByHash(hash string) (model.Key, error) {
	return scanKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM keys WHERE hash = ?`, hash))
}

// ListKeys returns every key, oldest first.
func (s *Store) ListKeys() ([]model.Key, error) {
	rows, err := s.db.Query(`SELECT ` + keyColumns + ` FROM keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// HasOperatorKey reports whether any non-revoked key carries the operator grant.
func (s *Store) HasOperatorKey() (bool, error) {
	keys, err := s.ListKeys()
	if err != nil {
		return false, err
	}
	for _, k := range keys {
		if k.Revoked {
			continue
		}
		for _, g := range k.Grants {
			if g == "operator" {
				return true, nil
			}
		}
	}
	return false, nil
}

// SetKeyExpiry makes an active key expire at t.
func (s *Store) SetKeyExpiry(name string, t time.Time) error {
	res, err := s.db.Exec(`UPDATE keys SET expires_at = ? WHERE name = ? AND revoked = 0`, t.UTC().Format(timeLayout), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeKey marks a key revoked. The row stays so the audit log can name it.
func (s *Store) RevokeKey(name string) error {
	res, err := s.db.Exec(`UPDATE keys SET revoked = 1 WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchKey records that the key was just used.
func (s *Store) TouchKey(id int64) error {
	_, err := s.db.Exec(`UPDATE keys SET last_used_at = ? WHERE id = ?`, now(), id)
	return err
}

// --- bundles ---

// PutBundle stores a bundle, replacing its tools and scopes atomically.
func (s *Store) PutBundle(b model.Bundle) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	grantOnly := b.GrantOnly
	if grantOnly == nil {
		grantOnly = []string{}
	}
	grantOnlyJSON, err := json.Marshal(grantOnly)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO bundles (name, revision, registered_at, grant_only_json) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET revision = excluded.revision, registered_at = excluded.registered_at, grant_only_json = excluded.grant_only_json`,
		b.Name, b.Revision, now(), string(grantOnlyJSON)); err != nil {
		return fmt.Errorf("bundle %q: %w", b.Name, err)
	}
	if _, err := tx.Exec(`DELETE FROM tools WHERE bundle = ?`, b.Name); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM scopes WHERE bundle = ?`, b.Name); err != nil {
		return err
	}
	for _, t := range b.Tools {
		var upstream any
		if len(t.Upstream) > 0 {
			upstream = string(t.Upstream)
		}
		schema := string(t.InputSchema)
		if schema == "" {
			schema = `{"type":"object"}`
		}
		if _, err := tx.Exec(`INSERT INTO tools (bundle, name, description, input_schema, upstream) VALUES (?, ?, ?, ?, ?)`,
			b.Name, t.Name, t.Description, schema, upstream); err != nil {
			return fmt.Errorf("tool %q: %w", t.Name, err)
		}
	}
	for scope, tools := range b.Scopes {
		for _, tool := range tools {
			if _, err := tx.Exec(`INSERT INTO scopes (bundle, scope, tool) VALUES (?, ?, ?)`, b.Name, scope, tool); err != nil {
				return fmt.Errorf("scope %q: %w", scope, err)
			}
		}
	}
	return tx.Commit()
}

// DeleteBundle removes a bundle with its tools and scopes.
func (s *Store) DeleteBundle(name string) error {
	res, err := s.db.Exec(`DELETE FROM bundles WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListBundles returns every bundle with its tools (ordered by name) and scopes.
func (s *Store) ListBundles() ([]model.Bundle, error) {
	rows, err := s.db.Query(`SELECT name, revision, grant_only_json FROM bundles ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []model.Bundle
	for rows.Next() {
		var b model.Bundle
		var grantOnly string
		if err := rows.Scan(&b.Name, &b.Revision, &grantOnly); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal([]byte(grantOnly), &b.GrantOnly); err != nil {
			rows.Close()
			return nil, fmt.Errorf("bundle %q: grant-only scopes: %w", b.Name, err)
		}
		if len(b.GrantOnly) == 0 {
			b.GrantOnly = nil
		}
		b.Scopes = map[string][]string{}
		for _, sc := range b.GrantOnly {
			b.Scopes[sc] = []string{}
		}
		out = append(out, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		b := &out[i]
		trows, err := s.db.Query(`SELECT name, description, input_schema, upstream FROM tools WHERE bundle = ? ORDER BY name`, b.Name)
		if err != nil {
			return nil, err
		}
		for trows.Next() {
			var t model.Tool
			var schema string
			var upstream sql.NullString
			if err := trows.Scan(&t.Name, &t.Description, &schema, &upstream); err != nil {
				trows.Close()
				return nil, err
			}
			t.InputSchema = json.RawMessage(schema)
			if upstream.Valid {
				t.Upstream = json.RawMessage(upstream.String)
			}
			b.Tools = append(b.Tools, t)
		}
		trows.Close()
		srows, err := s.db.Query(`SELECT scope, tool FROM scopes WHERE bundle = ? ORDER BY scope, tool`, b.Name)
		if err != nil {
			return nil, err
		}
		for srows.Next() {
			var scope, tool string
			if err := srows.Scan(&scope, &tool); err != nil {
				srows.Close()
				return nil, err
			}
			b.Scopes[scope] = append(b.Scopes[scope], tool)
		}
		srows.Close()
	}
	return out, nil
}

// --- secrets (ciphertext only; the gateway package encrypts) ---

// PutSecret stores or replaces a secret's ciphertext.
func (s *Store) PutSecret(bundle, name string, ciphertext []byte) error {
	_, err := s.db.Exec(`INSERT INTO secrets (bundle, name, ciphertext, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(bundle, name) DO UPDATE SET ciphertext = excluded.ciphertext, updated_at = excluded.updated_at`,
		bundle, name, ciphertext, now())
	return err
}

// GetSecret returns a secret's ciphertext.
func (s *Store) GetSecret(bundle, name string) ([]byte, error) {
	var ct []byte
	err := s.db.QueryRow(`SELECT ciphertext FROM secrets WHERE bundle = ? AND name = ?`, bundle, name).Scan(&ct)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return ct, err
}

// DeleteSecret removes a secret. Deleting a missing secret is not an error.
func (s *Store) DeleteSecret(bundle, name string) error {
	_, err := s.db.Exec(`DELETE FROM secrets WHERE bundle = ? AND name = ?`, bundle, name)
	return err
}

// --- audit log ---

// InsertCall appends one audit row.
func (s *Store) InsertCall(c model.Call) error {
	_, err := s.InsertCallID(c)
	return err
}

// InsertCallID appends one audit row and returns its id, for a row that is
// written before a call runs and finished afterwards.
func (s *Store) InsertCallID(c model.Call) (int64, error) {
	at := c.At
	if at.IsZero() {
		at = time.Now()
	}
	res, err := s.db.Exec(`INSERT INTO calls (at, key_name, tool, args_summary, status, error, duration_ms) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		at.UTC().Format(timeLayout), c.KeyName, c.Tool, c.ArgsSummary, string(c.Status), c.Error, c.DurationMS)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateCall fills in the outcome of a row written by InsertCallID.
func (s *Store) UpdateCall(id int64, status model.Status, errText string, durationMS int64) error {
	_, err := s.db.Exec(`UPDATE calls SET status = ?, error = ?, duration_ms = ? WHERE id = ?`, string(status), errText, durationMS, id)
	return err
}

// ListCalls returns audit rows matching the filter, newest first.
func (s *Store) ListCalls(f model.CallFilter) ([]model.Call, error) {
	q := `SELECT id, at, key_name, tool, args_summary, status, error, duration_ms FROM calls WHERE 1=1`
	var args []any
	if f.KeyName != "" {
		q += ` AND key_name = ?`
		args = append(args, f.KeyName)
	}
	if !f.Since.IsZero() {
		q += ` AND at >= ?`
		args = append(args, f.Since.UTC().Format(timeLayout))
	}
	q += ` ORDER BY at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Call
	for rows.Next() {
		var c model.Call
		var at, status string
		if err := rows.Scan(&c.ID, &at, &c.KeyName, &c.Tool, &c.ArgsSummary, &status, &c.Error, &c.DurationMS); err != nil {
			return nil, err
		}
		c.At, _ = time.Parse(timeLayout, at)
		c.Status = model.Status(status)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeleteCallsBefore prunes audit rows older than t and returns how many went.
func (s *Store) DeleteCallsBefore(t time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM calls WHERE at < ?`, t.UTC().Format(timeLayout))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- scans ---

// InsertScan appends a scan result.
func (s *Store) InsertScan(sc model.Scan) (int64, error) {
	summary, _ := json.Marshal(sc.Summary)
	findings, _ := json.Marshal(sc.Findings)
	if sc.Findings == nil {
		findings = []byte("[]")
	}
	at := sc.ReceivedAt
	if at.IsZero() {
		at = time.Now()
	}
	blocking, truncated := 0, 0
	if sc.Blocking {
		blocking = 1
	}
	if sc.Truncated {
		truncated = 1
	}
	res, err := s.db.Exec(`INSERT INTO scans (repo, commit_sha, image, verdict, blocking, summary, report_url, findings, truncated, received_at, key_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sc.Repo, sc.Commit, sc.Image, sc.Verdict, blocking, string(summary), sc.ReportURL, string(findings), truncated, at.UTC().Format(timeLayout), sc.KeyName)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const scanColumns = `id, repo, commit_sha, image, verdict, blocking, summary, report_url, findings, truncated, received_at, key_name`

func scanScan(row interface{ Scan(...any) error }) (model.Scan, error) {
	var sc model.Scan
	var blocking, truncated int
	var summary, findings, at string
	if err := row.Scan(&sc.ID, &sc.Repo, &sc.Commit, &sc.Image, &sc.Verdict, &blocking, &summary, &sc.ReportURL, &findings, &truncated, &at, &sc.KeyName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sc, ErrNotFound
		}
		return sc, err
	}
	sc.Blocking, sc.Truncated = blocking == 1, truncated == 1
	json.Unmarshal([]byte(summary), &sc.Summary)
	json.Unmarshal([]byte(findings), &sc.Findings)
	sc.ReceivedAt, _ = time.Parse(timeLayout, at)
	return sc, nil
}

// LatestScan returns the newest scan for a repository.
func (s *Store) LatestScan(repo string) (model.Scan, error) {
	return scanScan(s.db.QueryRow(`SELECT `+scanColumns+` FROM scans WHERE repo = ? ORDER BY received_at DESC, id DESC LIMIT 1`, repo))
}

// ListScans returns a repository's scans, newest first.
func (s *Store) ListScans(repo string, limit int) ([]model.Scan, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT `+scanColumns+` FROM scans WHERE repo = ? ORDER BY received_at DESC, id DESC LIMIT ?`, repo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Scan
	for rows.Next() {
		sc, err := scanScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// LatestScans returns the newest scan of each repository, newest first, at
// most limit of them.
func (s *Store) LatestScans(limit int) ([]model.Scan, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+scanColumns+` FROM scans s WHERE s.id = (SELECT id FROM scans WHERE repo = s.repo ORDER BY received_at DESC, id DESC LIMIT 1) ORDER BY received_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Scan
	for rows.Next() {
		sc, err := scanScan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}
