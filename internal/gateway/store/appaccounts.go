package store

// Per-member app accounts (gateway/appaccounts.go): each app's personal
// sign-in, the version of the people list sent to the console, and the
// people to switch off inside an app.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// AppSignin is an app's personal sign-in. Secret is the client secret,
// sealed; People are who could sign in at the last push, by account id.
type AppSignin struct {
	AppID      string
	State      string
	WantOn     bool
	Message    string
	ClientID   string
	Issuer     string
	Secret     []byte
	ClientLive bool
	People     map[int64]string
	// Hosts are the hosts the console's client was last given.
	Hosts     []string
	UpdatedAt time.Time
}

const appSigninCols = `app_id, state, want_on, message, client_id, issuer, secret, client_live, people_json, hosts_json, updated_at`

// putAppSignin writes a with ex (the store or a transaction).
func putAppSignin(ex interface {
	Exec(string, ...any) (sql.Result, error)
}, a AppSignin) error {
	people, hosts := "", ""
	if len(a.People) > 0 {
		b, _ := json.Marshal(a.People)
		people = string(b)
	}
	if len(a.Hosts) > 0 {
		b, _ := json.Marshal(a.Hosts)
		hosts = string(b)
	}
	_, err := ex.Exec(`INSERT OR REPLACE INTO app_signin (`+appSigninCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.AppID, a.State, boolInt(a.WantOn), a.Message, a.ClientID, a.Issuer, a.Secret, boolInt(a.ClientLive), people, hosts, fmtTime(a.UpdatedAt))
	return err
}

func scanAppSignin(row interface{ Scan(...any) error }) (AppSignin, error) {
	var s AppSignin
	var want, live int
	var people, hosts, updated string
	err := row.Scan(&s.AppID, &s.State, &want, &s.Message, &s.ClientID, &s.Issuer, &s.Secret, &live, &people, &hosts, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	if err != nil {
		return s, err
	}
	s.WantOn, s.ClientLive = want == 1, live == 1
	s.People = map[int64]string{}
	if people != "" {
		if err := json.Unmarshal([]byte(people), &s.People); err != nil {
			return s, err
		}
	}
	if hosts != "" {
		if err := json.Unmarshal([]byte(hosts), &s.Hosts); err != nil {
			return s, err
		}
	}
	s.UpdatedAt, _ = time.Parse(timeLayout, updated)
	return s, nil
}

// AppSignin reads app id's personal sign-in; ErrNotFound when it never
// had one.
func (s *Store) AppSignin(id string) (AppSignin, error) {
	return scanAppSignin(s.db.QueryRow(`SELECT `+appSigninCols+` FROM app_signin WHERE app_id = ?`, id))
}

// AppSignins lists every app's personal sign-in, by app id.
func (s *Store) AppSignins() ([]AppSignin, error) {
	rows, err := s.db.Query(`SELECT ` + appSigninCols + ` FROM app_signin ORDER BY app_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AppSignin
	for rows.Next() {
		a, err := scanAppSignin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// PutAppSignin saves an app's personal sign-in, replacing what it had.
func (s *Store) PutAppSignin(a AppSignin) error { return putAppSignin(s.db, a) }

// UpdateAppSignin reads app id's personal sign-in (a new one, state off,
// when it has none), lets change edit it and saves it, in one
// transaction. An error from change is returned and nothing is saved.
func (s *Store) UpdateAppSignin(id string, change func(*AppSignin) error) (AppSignin, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return AppSignin{}, err
	}
	defer tx.Rollback()
	a, err := scanAppSignin(tx.QueryRow(`SELECT `+appSigninCols+` FROM app_signin WHERE app_id = ?`, id))
	if errors.Is(err, ErrNotFound) {
		a, err = AppSignin{AppID: id, State: "off", People: map[int64]string{}}, nil
	}
	if err != nil {
		return a, err
	}
	if err := change(&a); err != nil {
		return a, err
	}
	if err := putAppSignin(tx, a); err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// DeleteAppSignin forgets app id's personal sign-in and its people to
// switch off.
func (s *Store) DeleteAppSignin(id string) error {
	if _, err := s.db.Exec(`DELETE FROM app_account_drops WHERE app_id = ?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM app_signin WHERE app_id = ?`, id)
	return err
}

// NextPeopleVersion saves and returns the next version of the people
// list: one above the last, and at least least.
func (s *Store) NextPeopleVersion(least int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var v int64
	err = tx.QueryRow(`SELECT version FROM people_version WHERE one = 1`).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	v = max(v+1, least)
	if _, err := tx.Exec(`INSERT OR REPLACE INTO people_version (one, version) VALUES (1, ?)`, v); err != nil {
		return 0, err
	}
	return v, tx.Commit()
}

// AccountDrop is one person to switch off inside one app. SeenAt is when
// a run first tried it (zero: never); Tries how many runs failed.
type AccountDrop struct {
	AppID     string
	AccountID int64
	Email     string
	SeenAt    time.Time
	NextTryAt time.Time
	Tries     int
}

// AddAccountDrop queues a person to switch off inside an app. One
// already queued keeps its tries; a known email is kept.
func (s *Store) AddAccountDrop(appID string, account int64, email string) error {
	_, err := s.db.Exec(`INSERT INTO app_account_drops (app_id, account_id, email) VALUES (?, ?, ?)
		ON CONFLICT (app_id, account_id) DO UPDATE SET email = CASE WHEN excluded.email != '' THEN excluded.email ELSE email END`,
		appID, account, email)
	return err
}

// AccountDrops lists the people due to be switched off at now, at most
// limit, those never tried first.
func (s *Store) AccountDrops(now time.Time, limit int) ([]AccountDrop, error) {
	rows, err := s.db.Query(`SELECT app_id, account_id, email, seen_at, next_try_at, tries FROM app_account_drops
		WHERE next_try_at IS NULL OR next_try_at <= ? ORDER BY next_try_at IS NOT NULL, next_try_at, rowid LIMIT ?`, fmtTime(now), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountDrop
	for rows.Next() {
		var d AccountDrop
		var seen, next sql.NullString
		if err := rows.Scan(&d.AppID, &d.AccountID, &d.Email, &seen, &next, &d.Tries); err != nil {
			return nil, err
		}
		if seen.Valid {
			d.SeenAt, _ = time.Parse(timeLayout, seen.String)
		}
		if next.Valid {
			d.NextTryAt, _ = time.Parse(timeLayout, next.String)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AllAccountDrops lists every queued person, due or not.
func (s *Store) AllAccountDrops() ([]AccountDrop, error) {
	return s.AccountDrops(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), 1<<20)
}

// AccountDropFailed records a failed try of d at now: the next one is at
// next.
func (s *Store) AccountDropFailed(d AccountDrop, now, next time.Time) error {
	seen := d.SeenAt
	if seen.IsZero() {
		seen = now
	}
	_, err := s.db.Exec(`UPDATE app_account_drops SET seen_at = ?, tries = ?, next_try_at = ? WHERE app_id = ? AND account_id = ?`,
		fmtTime(seen), d.Tries+1, fmtTime(next), d.AppID, d.AccountID)
	return err
}

// DeleteAccountDrop forgets a queued person.
func (s *Store) DeleteAccountDrop(appID string, account int64) error {
	_, err := s.db.Exec(`DELETE FROM app_account_drops WHERE app_id = ? AND account_id = ?`, appID, account)
	return err
}

// BundleRoles reads the people's own roles in a building block, by email;
// empty when none was ever set.
func (s *Store) BundleRoles(bundle string) (map[string]string, error) {
	var raw string
	err := s.db.QueryRow(`SELECT roles_json FROM bundle_roles WHERE bundle = ?`, bundle).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeRoles(raw)
}

func decodeRoles(raw string) (map[string]string, error) {
	out := map[string]string{}
	if raw == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateBundleRoles reads a building block's roles, lets change make the
// new ones and saves them, in one transaction. An error from change is
// returned and nothing is saved.
func (s *Store) UpdateBundleRoles(bundle string, change func(cur map[string]string) (map[string]string, error)) (map[string]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var raw string
	err = tx.QueryRow(`SELECT roles_json FROM bundle_roles WHERE bundle = ?`, bundle).Scan(&raw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	cur, err := decodeRoles(raw)
	if err != nil {
		return nil, err
	}
	next, err := change(cur)
	if err != nil {
		return nil, err
	}
	enc := ""
	if len(next) > 0 {
		b, _ := json.Marshal(next)
		enc = string(b)
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO bundle_roles (bundle, roles_json) VALUES (?, ?)`, bundle, enc); err != nil {
		return nil, err
	}
	return next, tx.Commit()
}

// BundleSource is the id of building block bundle's sign-in source, 0
// when it is not known.
func (s *Store) BundleSource(bundle string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT source_id FROM bundle_signin_source WHERE bundle = ?`, bundle).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// SetBundleSource records the id of building block bundle's sign-in
// source; 0 forgets it.
func (s *Store) SetBundleSource(bundle string, id int64) error {
	if id == 0 {
		_, err := s.db.Exec(`DELETE FROM bundle_signin_source WHERE bundle = ?`, bundle)
		return err
	}
	_, err := s.db.Exec(`INSERT OR REPLACE INTO bundle_signin_source (bundle, source_id) VALUES (?, ?)`, bundle, id)
	return err
}

// BundleAccount is one person the gateway keeps in line inside a block.
type BundleAccount struct {
	Role   string
	Locked bool
}

// BundleAccounts are the people the gateway keeps in line inside
// building block bundle, by account id.
func (s *Store) BundleAccounts(bundle string) (map[int64]BundleAccount, error) {
	rows, err := s.db.Query(`SELECT account_id, role, locked FROM bundle_accounts WHERE bundle = ?`, bundle)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]BundleAccount{}
	for rows.Next() {
		var id int64
		var a BundleAccount
		if err := rows.Scan(&id, &a.Role, &a.Locked); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// SetBundleAccount records what the gateway set for one person inside
// building block bundle.
func (s *Store) SetBundleAccount(bundle string, account int64, a BundleAccount) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO bundle_accounts (bundle, account_id, role, locked) VALUES (?, ?, ?, ?)`,
		bundle, account, a.Role, a.Locked)
	return err
}

// ForgetBundle drops what the gateway keeps about building block bundle's
// accounts: its source and its people. Its roles stay.
func (s *Store) ForgetBundle(bundle string) error {
	if _, err := s.db.Exec(`DELETE FROM bundle_accounts WHERE bundle = ?`, bundle); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM bundle_signin_source WHERE bundle = ?`, bundle)
	return err
}
