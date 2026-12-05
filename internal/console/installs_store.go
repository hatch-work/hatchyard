package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ErrInstallTaken is an account adding the same gateway install twice.
var ErrInstallTaken = errors.New("that install is already added to this account")

// Install is one of an account's installs as stored. SealedKey is the
// operator key sealed for this row; it never leaves the server.
type Install struct {
	ID        string
	AccountID int64
	Name      string
	URL       string
	InstallID string
	SealedKey []byte
	CreatedAt time.Time
	// PinIP, for an ordered server, is the droplet IP DigitalOcean reported:
	// the console always connects there, whatever DNS says for the URL.
	PinIP string
	// BaseDomain, when set, is a domain of the customer's own under which
	// new apps also get <app>.<base> (a wildcard DNS record points it at
	// the server). Checked with recipes.CheckExtraHost.
	BaseDomain string
	// BaseVerified says the team proved it owns BaseDomain (its TXT record)
	// and that *.<base> points at the server. Until then no app gets a
	// name under it.
	BaseVerified bool
}

// installInsertColumns are the columns a new install is stored with; the
// base domain is set later, in the stack's settings.
const installInsertColumns = `id, account_id, name, url, install_id, sealed_key, created_at, pin_ip`

const installColumns = installInsertColumns + `, base_domain, base_verified`

func scanInstall(row rowScanner) (Install, error) {
	var in Install
	var created string
	var verified int
	if err := row.Scan(&in.ID, &in.AccountID, &in.Name, &in.URL, &in.InstallID, &in.SealedKey, &created, &in.PinIP, &in.BaseDomain, &verified); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Install{}, ErrNotFound
		}
		return Install{}, err
	}
	in.CreatedAt = parseTS(created)
	in.BaseVerified = verified == 1
	return in, nil
}

// CreateInstall stores a checked install. ErrInstallTaken when the account
// already has that gateway install.
func (s *Store) CreateInstall(in Install) error {
	_, err := s.db.Exec(`INSERT INTO installs (`+installInsertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.AccountID, in.Name, in.URL, in.InstallID, in.SealedKey, ts(in.CreatedAt), in.PinIP)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrInstallTaken
	}
	return err
}

// Install loads one of the account's installs. Another account's install is
// ErrNotFound, exactly like one that does not exist.
func (s *Store) Install(accountID int64, id string) (Install, error) {
	return scanInstall(s.db.QueryRow(`SELECT `+installColumns+` FROM installs WHERE id = ? AND account_id = ?`, id, accountID))
}

// InstallByGatewayID finds the account's install of a gateway install id.
func (s *Store) InstallByGatewayID(accountID int64, installID string) (Install, error) {
	return scanInstall(s.db.QueryRow(`SELECT `+installColumns+` FROM installs WHERE install_id = ? AND account_id = ?`, installID, accountID))
}

// ListInstalls returns the account's installs by name.
func (s *Store) ListInstalls(accountID int64) ([]Install, error) {
	rows, err := s.db.Query(`SELECT `+installColumns+` FROM installs WHERE account_id = ? ORDER BY name, created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Install
	for rows.Next() {
		in, err := scanInstall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// RenameInstall changes the name of one of the account's installs.
func (s *Store) RenameInstall(accountID int64, id, name string) error {
	res, err := s.db.Exec(`UPDATE installs SET name = ? WHERE id = ? AND account_id = ?`, name, id, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// SetInstallBaseDomain sets (or, with "", clears) the base domain of one of
// the account's installs, and whether it is verified.
func (s *Store) SetInstallBaseDomain(accountID int64, id, base string, verified bool) error {
	res, err := s.db.Exec(`UPDATE installs SET base_domain = ?, base_verified = ? WHERE id = ? AND account_id = ?`, base, boolInt(verified), id, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// DeleteInstall removes one of the account's installs from the console. The
// gateway and its box are not touched.
func (s *Store) DeleteInstall(accountID int64, id string) error {
	res, err := s.db.Exec(`DELETE FROM installs WHERE id = ? AND account_id = ?`, id, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// adminInstall is an install with its account's email, for the Health page.
type adminInstall struct {
	Install
	Email string
}

// withExtra scans a row's leading columns with scan and the rest into extra.
type withExtra struct {
	row   rowScanner
	extra []any
}

func (w withExtra) Scan(dest ...any) error { return w.row.Scan(append(dest, w.extra...)...) }

// AllInstalls returns every install of every account with its email, by
// name. Only the site admin's Health page and its sweep use it.
func (s *Store) AllInstalls() ([]adminInstall, error) {
	cols := strings.Split(installColumns, ", ")
	for i, c := range cols {
		cols[i] = "i." + c
	}
	rows, err := s.db.Query(`SELECT ` + strings.Join(cols, ", ") + `, a.email FROM installs i
		JOIN accounts a ON a.id = i.account_id ORDER BY i.name, i.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminInstall
	for rows.Next() {
		var ai adminInstall
		in, err := scanInstall(withExtra{rows, []any{&ai.Email}})
		if err != nil {
			return nil, err
		}
		ai.Install = in
		out = append(out, ai)
	}
	return out, rows.Err()
}
