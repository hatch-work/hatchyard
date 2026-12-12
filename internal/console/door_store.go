package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// The front door's rows (migration 53): each gateway's door client, and the
// requests people make to open a private app.

// doorMigration is migration 53. It comes after testRunsMigration.
const doorMigration = `
-- The front door of private apps (door_*.go, access_*.go). door_clients is
-- each gateway's sign-in client: its row in oauth_clients (id gw-<n>, n the
-- mcp_gateways id) keeps the secret's SHA-256, the previous one for 24
-- hours after a change, and the redirect addresses the gateway registered.
-- sealed_secret is the secret sealed with the master key, so the console
-- can send it again; key_hash is the SHA-256 of the server's sealed
-- operator key when the secret was made (a new key makes a new secret).
-- pushed_hash is the SHA-256 of the secret the gateway last took, NULL
-- until it took one (and again once sign-in for the server is turned off).
CREATE TABLE door_clients (
  gateway_id    INTEGER PRIMARY KEY REFERENCES mcp_gateways(id) ON DELETE CASCADE,
  client_id     TEXT NOT NULL UNIQUE,
  sealed_secret BLOB NOT NULL,
  key_hash      TEXT NOT NULL,
  pushed_hash   TEXT,
  pushed_at     TEXT,
  created_at    TEXT NOT NULL,
  rotated_at    TEXT NOT NULL);
CREATE TRIGGER door_clients_gone AFTER DELETE ON door_clients
BEGIN DELETE FROM oauth_clients WHERE id = OLD.client_id; END;
-- Requests to open a private app (access_requests.go). stack_id is the
-- gateway's own id of the server (installs.install_id) and app_id the
-- app's; account_id is who asked, with no foreign key, so the record
-- outlives them. One request per person per app is open at a time. An
-- approved request with ends_at is a grant for a time: the access sweep
-- removes it then and marks it ended. replaced is an approval a later one
-- for the same person and app took over. mailed_at is when the team's
-- admins were told.
CREATE TABLE access_requests (
  id         TEXT PRIMARY KEY,
  team_id    INTEGER NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  stack_id   TEXT NOT NULL,
  app_id     TEXT NOT NULL,
  app_name   TEXT NOT NULL,
  account_id INTEGER NOT NULL,
  reason     TEXT NOT NULL DEFAULT '',
  state      TEXT NOT NULL CHECK (state IN ('open','approved','denied','ended','replaced','dropped')),
  decided_by INTEGER,
  decided_at TEXT,
  note       TEXT NOT NULL DEFAULT '',
  ends_at    TEXT,
  ended_at   TEXT,
  mailed_at  TEXT,
  created_at TEXT NOT NULL);
CREATE UNIQUE INDEX access_requests_open ON access_requests(team_id, stack_id, app_id, account_id) WHERE state = 'open';
CREATE INDEX access_requests_due ON access_requests(ends_at) WHERE state = 'approved' AND ends_at IS NOT NULL;
CREATE INDEX access_requests_app ON access_requests(team_id, stack_id, app_id, created_at);
CREATE INDEX access_requests_unmailed ON access_requests(team_id, created_at) WHERE mailed_at IS NULL;
-- People who left a team, still to be taken off its apps' lists of people
-- on its servers (door_members.go), so an invite back does not quietly
-- give back what they could open. The trigger fills it on every way a
-- membership ends; the push sweep empties it, trying again until each
-- server took the change. No foreign keys: a team or account deleted
-- leaves nothing to do, and the sweep drops the row. seen_at is when a
-- sweep first saw the row (the sweep gives up 7 days after); a server
-- that does not take it makes the row wait until next_try_at, longer each
-- time (tries).
CREATE TABLE door_member_drops (
  team_id     INTEGER NOT NULL,
  account_id  INTEGER NOT NULL,
  seen_at     TEXT,
  next_try_at TEXT,
  tries       INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (team_id, account_id));
CREATE TRIGGER door_member_left AFTER DELETE ON memberships
BEGIN INSERT OR IGNORE INTO door_member_drops (team_id, account_id) VALUES (OLD.team_id, OLD.account_id); END;
`

// --- door clients ---

// doorClientRow is one row of door_clients.
type doorClientRow struct {
	GatewayID    int64
	ClientID     string
	SealedSecret []byte
	KeyHash      string
	PushedHash   string // "" until the gateway took a secret
	PushedAt     time.Time
	CreatedAt    time.Time
	RotatedAt    time.Time
}

const doorClientCols = `gateway_id, client_id, sealed_secret, key_hash, COALESCE(pushed_hash, ''), pushed_at, created_at, rotated_at`

func scanDoorClient(row rowScanner) (doorClientRow, error) {
	var d doorClientRow
	var pushed sql.NullString
	var created, rotated string
	err := row.Scan(&d.GatewayID, &d.ClientID, &d.SealedSecret, &d.KeyHash, &d.PushedHash, &pushed, &created, &rotated)
	if errors.Is(err, sql.ErrNoRows) {
		return doorClientRow{}, ErrNotFound
	}
	if err != nil {
		return doorClientRow{}, err
	}
	if pushed.Valid {
		d.PushedAt = parseTS(pushed.String)
	}
	d.CreatedAt, d.RotatedAt = parseTS(created), parseTS(rotated)
	return d, nil
}

// doorClientOf is gateway gatewayID's door client, or ErrNotFound.
func (s *Store) doorClientOf(gatewayID int64) (doorClientRow, error) {
	return scanDoorClient(s.db.QueryRow(`SELECT `+doorClientCols+` FROM door_clients WHERE gateway_id = ?`, gatewayID))
}

// newDoorSecret is what putDoorSecret stores for a new or changed secret:
// the secret's hash and its sealed copy, and the operator key's hash.
type newDoorSecret struct {
	Hash, KeyHash string
	Sealed        []byte
}

// putDoorClient makes gateway gatewayID's door client, or gives it a new
// secret (the old one keeps working for oldClientSecretFor), and turns it
// on. The redirect addresses the client has are kept.
func (s *Store) putDoorClient(gatewayID int64, clientID, name string, sec newDoorSecret, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE oauth_clients SET old_secret_hash = secret_hash, old_secret_until = ?, secret_hash = ?, disabled = 0 WHERE id = ?`,
		ts(now.Add(oldClientSecretFor)), sec.Hash, clientID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := tx.Exec(`INSERT INTO oauth_clients (id, name, secret_hash, redirect_uris, logout_uris, after_signup_uri, dev, created_at)
			VALUES (?, ?, ?, '[]', '[]', '', 0, ?)`, clientID, name, sec.Hash, ts(now)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO door_clients (gateway_id, client_id, sealed_secret, key_hash, created_at, rotated_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (gateway_id) DO UPDATE SET sealed_secret = excluded.sealed_secret, key_hash = excluded.key_hash, rotated_at = excluded.rotated_at`,
		gatewayID, clientID, sec.Sealed, sec.KeyHash, ts(now), ts(now)); err != nil {
		return err
	}
	return tx.Commit()
}

// enableDoorClient turns clientID on again, keeping its secret.
func (s *Store) enableDoorClient(clientID string) error {
	_, err := s.db.Exec(`UPDATE oauth_clients SET disabled = 0 WHERE id = ? AND disabled = 1`, clientID)
	return err
}

// markDoorPushed records that gateway gatewayID took the secret whose hash
// is hash.
func (s *Store) markDoorPushed(gatewayID int64, hash string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE door_clients SET pushed_hash = ?, pushed_at = ? WHERE gateway_id = ?`, hash, ts(at), gatewayID)
	return err
}

// endDoorClient, for an install whose sign-in was turned off, marks its
// gateway's door client as not pushed and turns the client off, which
// revokes every sign-in it holds with their tokens. It reports the client
// id, "" when the install has none.
func (s *Store) endDoorClient(installRow string, at time.Time) (string, error) {
	var clientID string
	err := s.db.QueryRow(`SELECT d.client_id FROM door_clients d JOIN mcp_gateways g ON g.id = d.gateway_id WHERE g.install_row = ?`, installRow).Scan(&clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`UPDATE door_clients SET pushed_hash = NULL, pushed_at = NULL WHERE client_id = ?`, clientID); err != nil {
		return "", err
	}
	return clientID, s.SetClientDisabled(clientID, true, at)
}

// doorGateway is what a door client's console calls are checked against:
// the gateway row, its install and its team.
type doorGateway struct {
	GatewayID  int64
	ClientID   string
	InstallRow string
	TeamID     int64
	Install    Install
}

// doorGatewayOf is gateway gatewayID's door client with its install, when
// the client exists, the install should have sign-in (signInLive) and the
// client was pushed; else ErrNotFound.
func (s *Store) doorGatewayOf(gatewayID int64) (doorGateway, error) {
	var d doorGateway
	err := s.db.QueryRow(`SELECT d.gateway_id, d.client_id, i.id, i.team_id FROM door_clients d
		JOIN mcp_gateways g ON g.id = d.gateway_id JOIN installs i ON i.id = g.install_row
		WHERE d.gateway_id = ? AND d.pushed_hash IS NOT NULL AND `+signInLive, gatewayID, orderDeleted).Scan(&d.GatewayID, &d.ClientID, &d.InstallRow, &d.TeamID)
	if errors.Is(err, sql.ErrNoRows) {
		return doorGateway{}, ErrNotFound
	}
	if err != nil {
		return doorGateway{}, err
	}
	if d.Install, err = s.Install(d.TeamID, d.InstallRow); err != nil {
		return doorGateway{}, err
	}
	return d, nil
}

// doorClientTeam is the team whose server door client clientID belongs
// to, or ErrNotFound.
func (s *Store) doorClientTeam(clientID string) (int64, error) {
	var team int64
	err := s.db.QueryRow(`SELECT i.team_id FROM door_clients d JOIN mcp_gateways g ON g.id = d.gateway_id
		JOIN installs i ON i.id = g.install_row WHERE d.client_id = ?`, clientID).Scan(&team)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return team, err
}

// doorReadyFor says whether the server of install row installRow has a
// door client its gateway took, and its gateway id (0 when none).
func (s *Store) doorReadyFor(installRow string) (int64, bool, error) {
	var id int64
	var pushed sql.NullString
	err := s.db.QueryRow(`SELECT d.gateway_id, d.pushed_hash FROM door_clients d JOIN mcp_gateways g ON g.id = d.gateway_id
		JOIN installs i ON i.id = g.install_row WHERE g.install_row = ? AND `+signInLive, installRow, orderDeleted).Scan(&id, &pushed)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, pushed.Valid, nil
}

// setDoorRedirects sets door client clientID's redirect addresses.
func (s *Store) setDoorRedirects(clientID string, uris []string) error {
	b, err := json.Marshal(nonNil(uris))
	if err != nil {
		return err
	}
	return oneRow(s.db.Exec(`UPDATE oauth_clients SET redirect_uris = ? WHERE id = ?`, string(b), clientID))
}

// doorMember is one member of a team, as the door and the card list them.
type doorMember struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
	Role  string `json:"role"`
}

// doorMembers lists teamID's turned-on members whose access has not
// ended, by email.
func (s *Store) doorMembers(teamID int64, now time.Time) ([]doorMember, error) {
	rows, err := s.db.Query(`SELECT a.id, a.name, a.email, m.role FROM memberships m JOIN accounts a ON a.id = m.account_id
		WHERE a.disabled = 0 AND m.team_id = ? AND (m.expires_at IS NULL OR m.expires_at > ?) ORDER BY a.email`, teamID, ts(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []doorMember{}
	for rows.Next() {
		var m doorMember
		if err := rows.Scan(&m.ID, &m.Name, &m.Email, &m.Role); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
