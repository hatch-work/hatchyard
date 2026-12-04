package console

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// TeamDomainToken is the team's random token for TXT proofs, made the
// first time it is asked for.
func (s *Store) TeamDomainToken(teamID int64, now time.Time) (string, error) {
	var tok string
	err := s.db.QueryRow(`SELECT token FROM domain_tokens WHERE team_id = ?`, teamID).Scan(&tok)
	if err == nil {
		return tok, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO domain_tokens (team_id, token, created_at) VALUES (?, ?, ?)`,
		teamID, "hatchyard-verify-"+hex.EncodeToString(b), ts(now)); err != nil {
		return "", err
	}
	err = s.db.QueryRow(`SELECT token FROM domain_tokens WHERE team_id = ?`, teamID).Scan(&tok)
	return tok, err
}

// DomainVerified reports whether the team proved it owns host: a proof for
// host itself, or for a base domain host is under.
func (s *Store) DomainVerified(teamID int64, host string) (bool, error) {
	rows, err := s.db.Query(`SELECT host, kind FROM verified_domains WHERE team_id = ?`, teamID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var h, kind string
		if err := rows.Scan(&h, &kind); err != nil {
			return false, err
		}
		if h == host || kind == "base" && strings.HasSuffix(host, "."+h) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// SetDomainVerified keeps the team's proof for host (kind host or base).
func (s *Store) SetDomainVerified(teamID int64, host, kind string, now time.Time) error {
	_, err := s.db.Exec(`INSERT INTO verified_domains (team_id, host, kind, verified_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (team_id, host) DO UPDATE SET kind = excluded.kind, verified_at = excluded.verified_at`, teamID, host, kind, ts(now))
	return err
}

// ForgetDomainVerified drops the team's proof for host: taking a name off
// means proving it again to add it back.
func (s *Store) ForgetDomainVerified(teamID int64, host string) error {
	_, err := s.db.Exec(`DELETE FROM verified_domains WHERE team_id = ? AND host = ?`, teamID, host)
	return err
}

// RecordDomainChange notes a domain added to or removed from an app on a
// stack.
func (s *Store) RecordDomainChange(stackID, host, action string, now time.Time) error {
	_, err := s.db.Exec(`INSERT INTO domain_changes (stack_id, host, action, at) VALUES (?, ?, ?, ?)`, stackID, host, action, ts(now))
	return err
}

// DomainChangeCounts counts, since a time, the domains added on a stack
// and the changes (adds and removes) of one host there.
func (s *Store) DomainChangeCounts(stackID, host string, since time.Time) (adds, ofHost int, err error) {
	err = s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN action = 'add' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN host = ? THEN 1 ELSE 0 END), 0)
		FROM domain_changes WHERE stack_id = ? AND at >= ?`, host, stackID, ts(since)).Scan(&adds, &ofHost)
	return adds, ofHost, err
}

// LastDomainChange is the last change of host on a stack ("" for none).
func (s *Store) LastDomainChange(stackID, host string) (string, error) {
	var action string
	err := s.db.QueryRow(`SELECT action FROM domain_changes WHERE stack_id = ? AND host = ? ORDER BY at DESC, rowid DESC LIMIT 1`, stackID, host).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return action, err
}
