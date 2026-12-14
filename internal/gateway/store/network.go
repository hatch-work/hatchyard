package store

// The team's private network (gateway/network.go): its switch, its
// connectors and people's VPN devices, the names of its office systems and
// connectors' join codes. Every write moves network_settings.rev on, in
// the same transaction.

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Device kinds of a tunnel peer.
const (
	PeerConnector = "connector"
	PeerPerson    = "person"
)

// Join refusals (JoinConnector).
var (
	// ErrJoinUnknown is a code no connector was given.
	ErrJoinUnknown = errors.New("unknown join code")
	// ErrJoinExpired is a code past its hour.
	ErrJoinExpired = errors.New("join code expired")
	// ErrJoinUsed is a code already used once.
	ErrJoinUsed = errors.New("join code used")
	// ErrJoinRemoved is a code for a connector removed since.
	ErrJoinRemoved = errors.New("connector removed")
	// ErrKeyTaken is a public key another device in use already has.
	ErrKeyTaken = errors.New("public key taken")
)

// TunnelPeer is one connector or VPN device. PublicKey and Address are
// "" for a connector that has not joined.
type TunnelPeer struct {
	ID         string
	Kind       string
	Member     string
	PublicKey  string
	Address    string
	Name       string
	Version    string
	LANAddress string
	CreatedAt  time.Time
	// RevokedAt is zero for a device in use.
	RevokedAt time.Time
}

// OfficeTargetName is the team's name for an office system a connector
// reports: Connector is the connector's id, Target its host:port.
type OfficeTargetName struct {
	Connector string
	Target    string
	Name      string
}

// NetworkSettings is the private network's switch and its revision.
func (s *Store) NetworkSettings() (enabled bool, rev int64, err error) {
	var on int
	err = s.db.QueryRow(`SELECT enabled, rev FROM network_settings WHERE one = 1`).Scan(&on, &rev)
	return on == 1, rev, err
}

// NetworkRouted is what the tunnel-only apps were last deployed again for
// (gateway/network_routes.go); "" before the first time.
func (s *Store) NetworkRouted() (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT routed FROM network_settings WHERE one = 1`).Scan(&v)
	return v, err
}

// SetNetworkRouted records what the tunnel-only apps were deployed again
// for. It is not a change to the network: rev stays.
func (s *Store) SetNetworkRouted(v string) error {
	_, err := s.db.Exec(`UPDATE network_settings SET routed = ? WHERE one = 1`, v)
	return err
}

// bumpNetwork moves rev on inside tx.
func bumpNetwork(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE network_settings SET rev = rev + 1 WHERE one = 1`)
	return err
}

// networkTx runs fn in a transaction and moves rev on when it succeeds.
func (s *Store) networkTx(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := bumpNetwork(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// SetNetworkEnabled turns the private network on or off.
func (s *Store) SetNetworkEnabled(on bool) error {
	return s.networkTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE network_settings SET enabled = ? WHERE one = 1`, boolInt(on))
		return err
	})
}

const peerCols = `id, kind, member, COALESCE(public_key, ''), COALESCE(address, ''), name, version, lan_address, created_at, revoked_at`

func scanPeer(row interface{ Scan(...any) error }) (TunnelPeer, error) {
	var p TunnelPeer
	var created, revoked int64
	if err := row.Scan(&p.ID, &p.Kind, &p.Member, &p.PublicKey, &p.Address, &p.Name, &p.Version, &p.LANAddress, &created, &revoked); err != nil {
		return p, err
	}
	p.CreatedAt = time.Unix(created, 0).UTC()
	if revoked != 0 {
		p.RevokedAt = time.Unix(revoked, 0).UTC()
	}
	return p, nil
}

// TunnelPeers lists the devices in use (not revoked), oldest first.
func (s *Store) TunnelPeers() ([]TunnelPeer, error) {
	rows, err := s.db.Query(`SELECT ` + peerCols + ` FROM tunnel_peers WHERE revoked_at = 0 ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TunnelPeer
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// TunnelPeer reads one device in use; ErrNotFound when there is none (or
// it was revoked).
func (s *Store) TunnelPeer(id string) (TunnelPeer, error) {
	p, err := scanPeer(s.db.QueryRow(`SELECT `+peerCols+` FROM tunnel_peers WHERE id = ? AND revoked_at = 0`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// usedAddresses are the addresses of the devices in use.
func usedAddresses(tx *sql.Tx) ([]string, error) {
	rows, err := tx.Query(`SELECT address FROM tunnel_peers WHERE address IS NOT NULL AND revoked_at = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// keyTaken reports whether a device in use other than id has key.
func keyTaken(tx *sql.Tx, key, id string) (bool, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM tunnel_peers WHERE public_key = ? AND revoked_at = 0 AND id <> ?`, key, id).Scan(&n)
	return n > 0, err
}

// AddConnector records a connector that has not joined yet, with its join
// code's hash, good until expires.
func (s *Store) AddConnector(id, name string, created time.Time, codeHash string, expires time.Time) error {
	return s.networkTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tunnel_peers (id, kind, name, created_at) VALUES (?, ?, ?, ?)`, id, PeerConnector, name, created.Unix()); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO network_join_codes (connector, code_hash, expires_at) VALUES (?, ?, ?)`, id, codeHash, expires.Unix())
		return err
	})
}

// AddPersonPeer records a person's VPN device. mk is given the addresses
// in use and answers the device's address and public key; it runs inside
// the transaction, so two devices never get the same address.
func (s *Store) AddPersonPeer(p TunnelPeer, mk func(used []string) (addr, pub string, err error)) (TunnelPeer, error) {
	p.Kind = PeerPerson
	err := s.networkTx(func(tx *sql.Tx) error {
		used, err := usedAddresses(tx)
		if err != nil {
			return err
		}
		addr, pub, err := mk(used)
		if err != nil {
			return err
		}
		if taken, err := keyTaken(tx, pub, p.ID); err != nil {
			return err
		} else if taken {
			return ErrKeyTaken
		}
		p.Address, p.PublicKey = addr, pub
		_, err = tx.Exec(`INSERT INTO tunnel_peers (id, kind, member, public_key, address, name, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			p.ID, PeerPerson, p.Member, pub, addr, p.Name, p.CreatedAt.Unix())
		return err
	})
	return p, err
}

// RevokeTunnelPeer revokes device id (of kind) and drops a connector's
// office system names and unused join codes. ErrNotFound when no such
// device is in use.
func (s *Store) RevokeTunnelPeer(id, kind string, at time.Time) (TunnelPeer, error) {
	var p TunnelPeer
	err := s.networkTx(func(tx *sql.Tx) error {
		var err error
		p, err = scanPeer(tx.QueryRow(`SELECT `+peerCols+` FROM tunnel_peers WHERE id = ? AND kind = ? AND revoked_at = 0`, id, kind))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return revokeIn(tx, []string{id}, at)
	})
	if err == nil {
		p.RevokedAt = at.UTC().Truncate(time.Second)
	}
	return p, err
}

// revokeIn revokes ids inside tx, with their office names and join codes.
func revokeIn(tx *sql.Tx, ids []string, at time.Time) error {
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE tunnel_peers SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, revokedStamp(at), id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM office_targets WHERE connector = ?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM network_join_codes WHERE connector = ?`, id); err != nil {
			return err
		}
	}
	return nil
}

// revokedStamp is at in seconds, never 0 (0 means in use).
func revokedStamp(at time.Time) int64 {
	if t := at.Unix(); t > 0 {
		return t
	}
	return 1
}

// RevokeMemberPeers revokes every VPN device of member and returns them.
func (s *Store) RevokeMemberPeers(member string, at time.Time) ([]TunnelPeer, error) {
	return s.revokePeopleWhere(at, func(p TunnelPeer) bool { return p.Member == member })
}

// PruneMemberPeers revokes the VPN devices whose member is not in keep,
// made before before (a device made after the member list was read is
// never judged by it), and returns them.
func (s *Store) PruneMemberPeers(keep map[string]bool, before, at time.Time) ([]TunnelPeer, error) {
	return s.revokePeopleWhere(at, func(p TunnelPeer) bool {
		return !keep[p.Member] && p.CreatedAt.Unix() < before.Unix()
	})
}

func (s *Store) revokePeopleWhere(at time.Time, match func(TunnelPeer) bool) ([]TunnelPeer, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+peerCols+` FROM tunnel_peers WHERE kind = ? AND revoked_at = 0 ORDER BY created_at, rowid`, PeerPerson)
	if err != nil {
		return nil, err
	}
	var out []TunnelPeer
	var ids []string
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if match(p) {
			p.RevokedAt = at.UTC().Truncate(time.Second)
			out = append(out, p)
			ids = append(ids, p.ID)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if err := revokeIn(tx, ids, at); err != nil {
		return nil, err
	}
	if err := bumpNetwork(tx); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// JoinInput is what a connector sends to join, checked by the caller.
type JoinInput struct {
	// CodeHash is the sha256 of the code, in lower-case hex.
	CodeHash   string
	PublicKey  string
	Version    string
	LANAddress string
}

// JoinConnector uses a join code, once: it finds the code by its hash
// (compared in constant time), checks it is unused, unexpired and for a
// connector still in use, and records the connector's key, version and
// office address with an address pick chooses from those in use. A
// connector joins once: joining again means a new connector (and removing
// the old one), so a connector that already has a key refuses with
// ErrJoinUsed. The code is marked used in the same transaction. It refuses
// with ErrJoinUnknown, ErrJoinExpired, ErrJoinUsed, ErrJoinRemoved or
// ErrKeyTaken, and then changes nothing.
func (s *Store) JoinConnector(in JoinInput, now time.Time, pick func(used []string) (string, error)) (TunnelPeer, error) {
	var p TunnelPeer
	err := s.networkTx(func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id, connector, code_hash, expires_at, used_at FROM network_join_codes`)
		if err != nil {
			return err
		}
		var (
			found           bool
			codeID          int64
			connector       string
			expires, usedAt int64
		)
		want := []byte(strings.ToLower(in.CodeHash))
		for rows.Next() {
			var id, exp, used int64
			var conn, hash string
			if err := rows.Scan(&id, &conn, &hash, &exp, &used); err != nil {
				rows.Close()
				return err
			}
			if subtle.ConstantTimeCompare([]byte(hash), want) == 1 && !found {
				found, codeID, connector, expires, usedAt = true, id, conn, exp, used
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		switch {
		case !found:
			return ErrJoinUnknown
		case usedAt != 0:
			return ErrJoinUsed
		case now.Unix() >= expires:
			return ErrJoinExpired
		}
		p, err = scanPeer(tx.QueryRow(`SELECT `+peerCols+` FROM tunnel_peers WHERE id = ? AND kind = ?`, connector, PeerConnector))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJoinRemoved
		}
		if err != nil {
			return err
		}
		if !p.RevokedAt.IsZero() {
			return ErrJoinRemoved
		}
		if p.PublicKey != "" {
			return ErrJoinUsed
		}
		if taken, err := keyTaken(tx, in.PublicKey, p.ID); err != nil {
			return err
		} else if taken {
			return ErrKeyTaken
		}
		used, err := usedAddresses(tx)
		if err != nil {
			return err
		}
		if p.Address, err = pick(used); err != nil {
			return err
		}
		p.PublicKey, p.Version, p.LANAddress = in.PublicKey, in.Version, in.LANAddress
		if _, err := tx.Exec(`UPDATE tunnel_peers SET public_key = ?, address = ?, version = ?, lan_address = ? WHERE id = ?`,
			p.PublicKey, p.Address, p.Version, p.LANAddress, p.ID); err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE network_join_codes SET used_at = ? WHERE id = ? AND used_at = 0`, revokedStamp(now), codeID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrJoinUsed
		}
		return nil
	})
	return p, err
}

// JoinCodeKnown reports whether a code with this hash was ever given and
// is still kept, comparing every hash in constant time. It changes
// nothing: the gateway uses it to refuse an unknown code before asking the
// tunnel anything.
func (s *Store) JoinCodeKnown(codeHash string) (bool, error) {
	rows, err := s.db.Query(`SELECT code_hash FROM network_join_codes`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	want := []byte(strings.ToLower(codeHash))
	found := false
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return false, err
		}
		if subtle.ConstantTimeCompare([]byte(h), want) == 1 {
			found = true
		}
	}
	return found, rows.Err()
}

// CountMemberPeers is how many VPN devices in use member has.
func (s *Store) CountMemberPeers(member string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM tunnel_peers WHERE kind = ? AND member = ? AND revoked_at = 0`, PeerPerson, member).Scan(&n)
	return n, err
}

// PruneUnjoinedConnectors revokes the connectors that never joined and
// were made before before, with their join codes, and returns them. A
// connector that joined is never touched here.
func (s *Store) PruneUnjoinedConnectors(before, at time.Time) ([]TunnelPeer, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT `+peerCols+` FROM tunnel_peers WHERE kind = ? AND public_key IS NULL AND revoked_at = 0 AND created_at < ? ORDER BY created_at, rowid`, PeerConnector, before.Unix())
	if err != nil {
		return nil, err
	}
	var out []TunnelPeer
	var ids []string
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		p.RevokedAt = at.UTC().Truncate(time.Second)
		out = append(out, p)
		ids = append(ids, p.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if err := revokeIn(tx, ids, at); err != nil {
		return nil, err
	}
	if err := bumpNetwork(tx); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// PruneJoinCodes deletes the join codes that ended before before, and
// returns how many.
func (s *Store) PruneJoinCodes(before time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM network_join_codes WHERE expires_at < ?`, before.Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OfficeTargetNames lists the office systems' names, by connector and
// target.
func (s *Store) OfficeTargetNames() ([]OfficeTargetName, error) {
	rows, err := s.db.Query(`SELECT connector, target, name FROM office_targets ORDER BY connector, target`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OfficeTargetName
	for rows.Next() {
		var t OfficeTargetName
		if err := rows.Scan(&t.Connector, &t.Target, &t.Name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetOfficeTargetName names office system target of connector ("" removes
// the name). ErrNotFound when the connector is not in use.
func (s *Store) SetOfficeTargetName(connector, target, name string) error {
	return s.networkTx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM tunnel_peers WHERE id = ? AND kind = ? AND revoked_at = 0`, connector, PeerConnector).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		if name == "" {
			_, err := tx.Exec(`DELETE FROM office_targets WHERE connector = ? AND target = ?`, connector, target)
			return err
		}
		_, err := tx.Exec(`INSERT INTO office_targets (connector, target, name) VALUES (?, ?, ?)
			ON CONFLICT (connector, target) DO UPDATE SET name = excluded.name`, connector, target, name)
		return err
	})
}
