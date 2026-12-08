package console

import (
	"errors"
	"time"

	"github.com/hatch-work/hatchyard/internal/catalog"
)

// ErrNoWorkspace means the account has no workspace with an install yet, so
// it may not like an entry.
var ErrNoWorkspace = errors.New("the account has no workspace with an install")

// MarketCounts are one entry's totals. They carry no account or team.
type MarketCounts struct{ Likes, Week, Total int }

// SetLike likes or unlikes an entry for the account. Liking twice is one
// like. Liking needs a workspace: the account must belong to a team that
// has an install. Unliking is always allowed.
func (s *Store) SetLike(accountID int64, kind, name string, on bool, now time.Time) error {
	if !on {
		_, err := s.db.Exec(`DELETE FROM market_likes WHERE account_id = ? AND kind = ? AND name = ?`, accountID, kind, name)
		return err
	}
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM memberships m JOIN installs i ON i.team_id = m.team_id WHERE m.account_id = ?`, accountID).Scan(&n)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNoWorkspace
	}
	_, err = s.db.Exec(`INSERT OR IGNORE INTO market_likes (account_id, kind, name, created_at) VALUES (?, ?, ?, ?)`, accountID, kind, name, ts(now))
	return err
}

// Liked reports whether the account likes the entry.
func (s *Store) Liked(accountID int64, kind, name string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM market_likes WHERE account_id = ? AND kind = ? AND name = ?`, accountID, kind, name).Scan(&n)
	return n > 0, err
}

// CountInstall records that the team installed the entry, once.
func (s *Store) CountInstall(teamID int64, kind, name string, now time.Time) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO market_installs (team_id, kind, name, counted_at) VALUES (?, ?, ?, ?)`, teamID, kind, name, ts(now))
	return err
}

// MarketCounts is every entry's totals at now, keyed by entryKey. Week
// counts installs counted in the last seven days. Only totals leave.
func (s *Store) MarketCounts(now time.Time) (map[string]MarketCounts, error) {
	out := map[string]MarketCounts{}
	rows, err := s.db.Query(`SELECT kind, name, count(*) FROM market_likes GROUP BY kind, name`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kind, name string
		var n int
		if err := rows.Scan(&kind, &name, &n); err != nil {
			rows.Close()
			return nil, err
		}
		k := entryKey(catalog.Kind(kind), name)
		c := out[k]
		c.Likes = n
		out[k] = c
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The stored times have one fixed width, so text order is time order;
	// the cutoff is worked out here and passed in.
	rows, err = s.db.Query(`SELECT kind, name, count(*), COALESCE(SUM(counted_at >= ?), 0) FROM market_installs GROUP BY kind, name`, ts(now.AddDate(0, 0, -7)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, name string
		var total, week int
		if err := rows.Scan(&kind, &name, &total, &week); err != nil {
			return nil, err
		}
		k := entryKey(catalog.Kind(kind), name)
		c := out[k]
		c.Total, c.Week = total, week
		out[k] = c
	}
	return out, rows.Err()
}
