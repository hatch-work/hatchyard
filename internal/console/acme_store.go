package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// acmeMigration is migration 58 (acme.go). acme_credentials is each
// ordered server's ACME credential: a random username and the SHA-256 of
// its password, one per order, replaced when the server asks again.
// acme_challenges are the DNS-01 TXT records the endpoint made, by stored
// record id and domain, so cleanup and the sweep delete only those.
const acmeMigration = `
CREATE TABLE acme_credentials (
  order_id    TEXT PRIMARY KEY,
  username    TEXT NOT NULL UNIQUE,
  secret_hash TEXT NOT NULL,
  created_at  TEXT NOT NULL
);
CREATE TABLE acme_challenges (
  record_id  INTEGER PRIMARY KEY,
  order_id   TEXT NOT NULL,
  domain     TEXT NOT NULL,
  name       TEXT NOT NULL,
  value      TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (domain, name, value)
);
CREATE INDEX acme_challenges_created ON acme_challenges(created_at);
`

// acmeInstallMigration is migration 68 (acme.go): credentials and
// challenge records belong to the calling server's install row, not to an
// order, so a server added by hand (with sign-in on) can have one too. No
// server took a credential before this, so the old table goes as it is.
// acme_linked_slugs are the workspace addresses servers added by hand
// claimed when they took their credential: no order (claimSlug) and no
// other install may take one while it is claimed.
const acmeInstallMigration = `
DROP TABLE acme_credentials;
CREATE TABLE acme_credentials (
  install_row TEXT PRIMARY KEY,
  username    TEXT NOT NULL UNIQUE,
  secret_hash TEXT NOT NULL,
  created_at  TEXT NOT NULL
);
ALTER TABLE acme_challenges RENAME COLUMN order_id TO install_row;
CREATE TABLE acme_linked_slugs (
  slug        TEXT PRIMARY KEY,
  install_row TEXT NOT NULL,
  claimed_at  INTEGER NOT NULL
);
CREATE INDEX acme_linked_slugs_row ON acme_linked_slugs(install_row);
`

// sqlExec is a database or a transaction.
type sqlExec interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// forgetACME deletes, on ex, the ACME credential of a removed install row
// and the workspace address it claimed.
func forgetACME(ex sqlExec, row string) error {
	if _, err := ex.Exec(`DELETE FROM acme_credentials WHERE install_row = ?`, row); err != nil {
		return err
	}
	_, err := ex.Exec(`DELETE FROM acme_linked_slugs WHERE install_row = ?`, row)
	return err
}

// claimLinkedSlug claims slug for the server added by hand at install row
// row, and drops any other address that row claimed before (its gateway
// moved). It reports false when an order holds or held slug, or another
// install claimed it first.
func (s *Store) claimLinkedSlug(slug, row string, at time.Time) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM workspace_slugs WHERE slug = ?`, slug).Scan(&n); err != nil || n > 0 {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM acme_linked_slugs WHERE install_row = ? AND slug != ?`, row, slug); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO acme_linked_slugs (slug, install_row, claimed_at) VALUES (?, ?, ?) ON CONFLICT(slug) DO NOTHING`, slug, row, at.Unix()); err != nil {
		return false, err
	}
	var holder string
	if err := tx.QueryRow(`SELECT install_row FROM acme_linked_slugs WHERE slug = ?`, slug).Scan(&holder); err != nil {
		return false, err
	}
	if holder != row {
		return false, nil
	}
	return true, tx.Commit()
}

// linkedSlugHolder is the install row that claimed slug, or "".
func (s *Store) linkedSlugHolder(slug string) (string, error) {
	var row string
	err := s.db.QueryRow(`SELECT install_row FROM acme_linked_slugs WHERE slug = ?`, slug).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return row, err
}

// orderSlug is order id's workspace address, "" for none.
func (s *Store) orderSlug(id string) (string, error) {
	var slug string
	err := s.db.QueryRow(`SELECT slug FROM orders WHERE id = ?`, id).Scan(&slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return slug, err
}

// acmeChallenge is one stored challenge record, made for the server of
// install row InstallRow. Name is relative to Domain, as DigitalOcean
// takes it: _acme-challenge.<slug>.
type acmeChallenge struct {
	RecordID   int64
	InstallRow string
	Domain     string
	Name       string
	Value      string
}

// putACMECredential makes username and secretHash the credential of the
// server of install row row, replacing any it had.
func (s *Store) putACMECredential(row, username, secretHash string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO acme_credentials (install_row, username, secret_hash, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(install_row) DO UPDATE SET username = excluded.username, secret_hash = excluded.secret_hash, created_at = excluded.created_at`,
		row, username, secretHash, ts(at))
	return err
}

// acmeCredential is the install row and secret hash of username, or
// ErrNotFound. The credential of a server that was removed, or whose
// sign-in is off (signInLive: a deleted order, or a server added by hand
// with sign-in turned off), is never found.
func (s *Store) acmeCredential(username string) (row, secretHash string, err error) {
	err = s.db.QueryRow(`SELECT c.install_row, c.secret_hash FROM acme_credentials c JOIN installs i ON i.id = c.install_row
		WHERE c.username = ? AND `+signInLive, username, orderDeleted).Scan(&row, &secretHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return row, secretHash, err
}

// acmeSlugClaimed says whether any order holds slug, or held it and the
// address is still kept from reuse (workspace_slugs).
func (s *Store) acmeSlugClaimed(slug string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM workspace_slugs WHERE slug = ?`, slug).Scan(&n)
	return n > 0, err
}

// acmeOrderOfInstall is the live order whose server is install row row, or
// ErrNotFound for a server that was not ordered.
func (s *Store) acmeOrderOfInstall(row string) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT id FROM orders WHERE install_row = ? AND state != ? ORDER BY created_at DESC LIMIT 1`, row, orderDeleted).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// acmeMachineOrders are the orders whose workspaces are on the same
// machine as order orderID. Today one order is one server, so it is that
// order alone; shared servers widen it here and nowhere else.
func (s *Store) acmeMachineOrders(orderID string) ([]string, error) {
	return []string{orderID}, nil
}

// acmeSlugOwner is which of orders holds slug now (claimed, not released,
// the order not deleted), or "" when none does.
func (s *Store) acmeSlugOwner(slug string, orders []string) (string, error) {
	if len(orders) == 0 {
		return "", nil
	}
	args := []any{slug, orderDeleted}
	for _, o := range orders {
		args = append(args, o)
	}
	var id string
	err := s.db.QueryRow(`SELECT ws.order_id FROM workspace_slugs ws JOIN orders o ON o.id = ws.order_id
		WHERE ws.slug = ? AND ws.released_at IS NULL AND o.state != ? AND o.slug = ws.slug
		AND ws.order_id IN (?`+strings.Repeat(", ?", len(orders)-1)+`)`, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// acmeChallengesNamed are the stored records of name in domain.
func (s *Store) acmeChallengesNamed(domain, name string) ([]acmeChallenge, error) {
	return s.acmeChallengesWhere(`domain = ? AND name = ?`, domain, name)
}

// staleACMEChallenges are the stored records made before before.
func (s *Store) staleACMEChallenges(before time.Time) ([]acmeChallenge, error) {
	return s.acmeChallengesWhere(`created_at < ?`, before.Unix())
}

func (s *Store) acmeChallengesWhere(where string, args ...any) ([]acmeChallenge, error) {
	rows, err := s.db.Query(`SELECT record_id, install_row, domain, name, value FROM acme_challenges WHERE `+where+` ORDER BY created_at, record_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []acmeChallenge
	for rows.Next() {
		var c acmeChallenge
		if err := rows.Scan(&c.RecordID, &c.InstallRow, &c.Domain, &c.Name, &c.Value); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// addACMEChallenge stores a record the endpoint just made.
func (s *Store) addACMEChallenge(c acmeChallenge, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO acme_challenges (record_id, install_row, domain, name, value, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		c.RecordID, c.InstallRow, c.Domain, c.Name, c.Value, at.Unix())
	return err
}

// removeACMEChallenge forgets a record once it is deleted.
func (s *Store) removeACMEChallenge(recordID int64) error {
	_, err := s.db.Exec(`DELETE FROM acme_challenges WHERE record_id = ?`, recordID)
	return err
}
