package vault

import (
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// SchemaV1 is the vault's tables. The console applies it as part of one of
// its migrations, so this text is frozen: change the schema with a new
// migration, never by editing it.
//
// sealed_fields is a JSON object of field name to the sealed value
// (base64), each sealed with team/credential/version/field as additional
// data. owner_account_id NULL is a team credential.
const SchemaV1 = `
CREATE TABLE credentials (
  id               TEXT PRIMARY KEY,       -- 32 random hex characters
  team_id          INTEGER NOT NULL,
  owner_account_id INTEGER,
  type             TEXT NOT NULL,
  label            TEXT NOT NULL,
  version          INTEGER NOT NULL DEFAULT 1,
  sealed_fields    BLOB NOT NULL,
  created_by       INTEGER,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  last_used_at     TEXT,
  orphaned_at      TEXT                    -- the owner left the team: kept sealed, never resolved
);
CREATE INDEX credentials_team ON credentials(team_id, type);

-- Which apps use a credential. A personal credential's binding starts as
-- 'requested' when someone other than its owner asks, and becomes 'active'
-- only when the owner approves.
CREATE TABLE credential_bindings (
  credential_id TEXT NOT NULL REFERENCES credentials(id) ON DELETE CASCADE,
  app_ref       TEXT NOT NULL,
  state         TEXT NOT NULL CHECK (state IN ('requested', 'active')),
  requested_by  INTEGER,
  created_at    TEXT NOT NULL,
  PRIMARY KEY (credential_id, app_ref)
);
`

// SchemaV2 records who made each binding active. Like SchemaV1, the console
// applies it in one of its migrations and the text is frozen.
const SchemaV2 = `
ALTER TABLE credential_bindings ADD COLUMN bound_by INTEGER;  -- the binder, or the owner who approved
UPDATE credential_bindings SET bound_by = requested_by WHERE state = 'active';
`

// timeLayout matches the console's: fixed width UTC, compares as text.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

func ts(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTS(s string) time.Time {
	t, _ := time.Parse(timeLayout, s)
	return t
}

func nullTS(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

const credColumns = `id, team_id, owner_account_id, type, label, version, sealed_fields, created_by, created_at, updated_at, last_used_at, orphaned_at`

type rowScanner interface{ Scan(...any) error }

func scanCred(row rowScanner) (*Credential, error) {
	var c Credential
	var owner, by sql.NullInt64
	var created, updated string
	var used, orphaned sql.NullString
	if err := row.Scan(&c.ID, &c.TeamID, &owner, &c.Type, &c.Label, &c.Version, &c.sealed, &by, &created, &updated, &used, &orphaned); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	c.Owner, c.CreatedBy = owner.Int64, by.Int64
	c.CreatedAt, c.UpdatedAt = parseTS(created), parseTS(updated)
	if used.Valid {
		c.LastUsedAt = parseTS(used.String)
	}
	if orphaned.Valid {
		c.orphaned = true
		c.OrphanedAt = parseTS(orphaned.String)
	}
	return &c, nil
}

// load reads one of the team's credentials. Another team's is ErrNotFound.
func (v *Vault) load(teamID int64, id string) (*Credential, error) {
	if !isCredID(id) {
		return nil, ErrNotFound
	}
	return scanCred(v.db.QueryRow(`SELECT `+credColumns+` FROM credentials WHERE id = ? AND team_id = ?`, id, teamID))
}

func (v *Vault) query(q string, args ...any) ([]*Credential, error) {
	rows, err := v.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Credential
	for rows.Next() {
		c, err := scanCred(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func isCredID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, r := range id {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
			return false
		}
	}
	return true
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
