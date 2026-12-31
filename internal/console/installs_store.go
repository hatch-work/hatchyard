package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ErrInstallTaken is a team adding the same gateway install twice.
var ErrInstallTaken = errors.New("that install is already added to this team")

// Install is one of a team's installs (workspaces) as stored. SealedKey is
// the operator key sealed for this row; it never leaves the server.
type Install struct {
	ID string
	// TeamID is the team the install belongs to: every member sees it,
	// and access is decided by it alone.
	TeamID int64
	// AccountID is who added it (or ordered its server). It decides no
	// access.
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
const installInsertColumns = `id, team_id, account_id, name, url, install_id, sealed_key, created_at, pin_ip`

const installColumns = installInsertColumns + `, base_domain, base_verified`

// installColumnsOf is installColumns with each column prefixed "<alias>.".
func installColumnsOf(alias string) string {
	cols := strings.Split(installColumns, ", ")
	for i, c := range cols {
		cols[i] = alias + "." + c
	}
	return strings.Join(cols, ", ")
}

func scanInstall(row rowScanner) (Install, error) {
	var in Install
	var created string
	var verified int
	if err := row.Scan(&in.ID, &in.TeamID, &in.AccountID, &in.Name, &in.URL, &in.InstallID, &in.SealedKey, &created, &in.PinIP, &in.BaseDomain, &verified); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Install{}, ErrNotFound
		}
		return Install{}, err
	}
	in.CreatedAt = parseTS(created)
	in.BaseVerified = verified == 1
	if !usableBase(in.BaseDomain, in.URL) {
		in.BaseDomain, in.BaseVerified = "", false
	}
	return in, nil
}

// usableBase says whether base can be a workspace's base domain: a name
// that is not made from an IP, and neither the workspace's own domain (the
// gateway is yard.<domain>) nor a name under it, where its apps already
// get names and recipes.CheckExtraHost refuses <app>.<base>. Every install
// read goes through it, so a stored base that is not usable (ordered
// workspaces once got their own domain as base) counts as unset, without a
// migration.
func usableBase(base, gwURL string) bool {
	if base == "" {
		return true
	}
	if ipBasedHost(base) {
		return false
	}
	own, ipBased := stackDomainOf(gwURL)
	return ipBased || own == "" || (base != own && !strings.HasSuffix(base, "."+own))
}

// insertInstall stores a new install inside tx. It needs a team, and
// refuses with ErrInstallTaken a gateway install the team already has.
// No unique index backs that: members may each have added the same
// gateway before installs belonged to the team, and those rows stay.
func insertInstall(tx *sql.Tx, in Install) error {
	if in.TeamID == 0 {
		return errors.New("an install must belong to a team")
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM installs WHERE team_id = ? AND install_id = ?`, in.TeamID, in.InstallID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrInstallTaken
	}
	_, err := tx.Exec(`INSERT INTO installs (`+installInsertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.TeamID, in.AccountID, in.Name, in.URL, in.InstallID, in.SealedKey, ts(in.CreatedAt), in.PinIP)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return ErrInstallTaken
	}
	return err
}

// CreateInstall stores a checked install in its team. ErrInstallTaken when
// the team already has that gateway install.
func (s *Store) CreateInstall(in Install) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertInstall(tx, in); err != nil {
		return err
	}
	return tx.Commit()
}

// Install loads one of the team's installs. Another team's install is
// ErrNotFound, exactly like one that does not exist.
func (s *Store) Install(teamID int64, id string) (Install, error) {
	return scanInstall(s.db.QueryRow(`SELECT `+installColumns+` FROM installs WHERE id = ? AND team_id = ?`, id, teamID))
}

// InstallByGatewayID finds the team's install of a gateway install id (the
// oldest, should two members have added it before installs belonged to the
// team).
func (s *Store) InstallByGatewayID(teamID int64, gatewayInstallID string) (Install, error) {
	return scanInstall(s.db.QueryRow(`SELECT `+installColumns+` FROM installs WHERE install_id = ? AND team_id = ?
		ORDER BY created_at, id LIMIT 1`, gatewayInstallID, teamID))
}

// ListInstalls returns the team's installs by name. Every one is listed,
// whoever added it and whether or not they are still on the team: the
// install belongs to the team.
func (s *Store) ListInstalls(teamID int64) ([]Install, error) {
	rows, err := s.db.Query(`SELECT `+installColumns+` FROM installs WHERE team_id = ? ORDER BY name, created_at`, teamID)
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

// RenameInstall changes the name of one of the team's installs.
func (s *Store) RenameInstall(teamID int64, id, name string) error {
	return oneRow(s.db.Exec(`UPDATE installs SET name = ? WHERE id = ? AND team_id = ?`, name, id, teamID))
}

// SetInstallBaseDomain sets (or, with "", clears) the base domain of one of
// the team's installs, and whether it is verified.
func (s *Store) SetInstallBaseDomain(teamID int64, id, base string, verified bool) error {
	return oneRow(s.db.Exec(`UPDATE installs SET base_domain = ?, base_verified = ? WHERE id = ? AND team_id = ?`, base, boolInt(verified), id, teamID))
}

// MoveInstall records, in one transaction, that the gateway with install
// id gwID moved from oldURL to newURL: every install row of that gateway at
// the old address, and the records kept per address (the apps' and
// templates' connections, overview keys still to revoke), take the new
// address; the moved rows' cached overview reads, which hold the old
// addresses, are dropped. A move never sets a base domain: the workspace's
// own domain is not one (recipes.CheckExtraHost refuses names under it).
// A moved row's base domain that is under the old or the new own domain
// (oldDomain, newDomain) is cleared, and so is the team's when clearBase
// says it is made from an IP. The audit row is written in the same
// transaction.
func (s *Store) MoveInstall(accountID, teamID int64, id, gwID, oldURL, newURL, oldDomain, newDomain string, clearBase bool, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := oneRow(tx.Exec(`UPDATE installs SET url = ? WHERE id = ? AND team_id = ? AND url = ?`, newURL, id, teamID, oldURL)); err != nil {
		return err
	}
	if clearBase {
		if _, err := tx.Exec(`UPDATE installs SET base_domain = '', base_verified = 0 WHERE id = ? AND team_id = ?`, id, teamID); err != nil {
			return err
		}
	}
	for _, q := range []sqlStmt{
		{`DELETE FROM overview_cache WHERE install_id IN (SELECT id FROM installs WHERE install_id = ? AND url = ?)`, []any{gwID, oldURL}},
		{`DELETE FROM overview_cache WHERE install_id = ?`, []any{id}},
		{`UPDATE installs SET url = ? WHERE install_id = ? AND url = ?`, []any{newURL, gwID, oldURL}},
		clearUnder(gwID, newURL, newDomain),
		clearUnder(gwID, newURL, oldDomain),
		{`UPDATE stack_apps SET gateway_url = ? WHERE stack_id = ? AND gateway_url = ?`, []any{newURL, gwID, oldURL}},
		{`UPDATE template_installs SET stack_url = ? WHERE stack_id = ? AND stack_url = ?`, []any{newURL, gwID, oldURL}},
		{`UPDATE overview_revokes SET url = ? WHERE url = ?`, []any{newURL, oldURL}},
		// No gateway tokens for the old address: the issuer sweep tells
		// the server its new one, and tokens start again.
		{`UPDATE mcp_gateways SET issuer_set_at = NULL WHERE install_row IN (SELECT id FROM installs WHERE install_id = ?)`, []any{gwID}},
		// The workspace address a server added by hand claimed for its
		// certificate was its old one: it no longer holds it.
		{`DELETE FROM acme_linked_slugs WHERE install_row = ? OR install_row IN (SELECT id FROM installs WHERE install_id = ?)`, []any{id, gwID}},
		{`INSERT INTO audit (at, account_id, action, detail) VALUES (?, ?, ?, ?)`, []any{ts(at), accountID, "install_moved", "install " + id + " stack " + gwID + " to " + newDomain}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// sqlStmt is one statement of a transaction, with its arguments.
type sqlStmt struct {
	sql  string
	args []any
}

// clearUnder clears the base domain of every row of gateway gwID at url
// whose base is domain or a name under it; with no domain (an address made
// from an IP has none to speak of) it changes nothing.
func clearUnder(gwID, url, domain string) sqlStmt {
	if domain == "" {
		return sqlStmt{`SELECT 1`, nil}
	}
	return sqlStmt{`UPDATE installs SET base_domain = '', base_verified = 0 WHERE install_id = ? AND url = ?
		AND (base_domain = ? OR substr(base_domain, -length(?) - 1) = '.' || ?)`, []any{gwID, url, domain, domain, domain}}
}

// DeleteInstall removes one of the team's installs from the console. The
// gateway and its box are not touched. Its ACME credential and the
// workspace address it claimed for its certificate go with it.
func (s *Store) DeleteInstall(teamID int64, id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := oneRow(tx.Exec(`DELETE FROM installs WHERE id = ? AND team_id = ?`, id, teamID)); err != nil {
		return err
	}
	if err := forgetACME(tx, id); err != nil {
		return err
	}
	return tx.Commit()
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
	rows, err := s.db.Query(`SELECT ` + installColumnsOf("i") + `, a.email FROM installs i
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

// InstallSlugs is the address (slug) of each of the team's installs that
// came from an order with one, by install row id.
func (s *Store) InstallSlugs(teamID int64) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT install_row, slug FROM orders
		WHERE team_id = ? AND install_row IS NOT NULL AND slug <> '' AND state <> ?
		ORDER BY created_at`, teamID, orderDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, slug string
		if err := rows.Scan(&id, &slug); err != nil {
			return nil, err
		}
		out[id] = slug
	}
	return out, rows.Err()
}
