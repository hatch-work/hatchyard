package console

import (
	"database/sql"
	"errors"
	"time"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// Role is what a member may do in their team; the vault's role table
// (vault.Roles) says what each may do with credentials.
type Role = vault.Role

const (
	// RoleAdmin manages the team, its members and its credentials.
	RoleAdmin = vault.RoleAdmin
	// RoleDeveloper manages their own credentials and sees the team's.
	RoleDeveloper = vault.RoleDeveloper
	// RoleContributor manages only their own credentials, for a limited time.
	RoleContributor = vault.RoleContributor
)

// maxContributorDays is the longest a contributor's access may run.
const maxContributorDays = 90

// ErrLastTeamAdmin is a change that would leave a team with no admin.
var ErrLastTeamAdmin = errors.New("that is the team's last admin")

// Team is a group of accounts that share credentials.
type Team struct {
	ID        int64
	Name      string
	CreatedAt time.Time
}

// Membership is an account's place in a team.
type Membership struct {
	TeamID    int64
	TeamName  string
	AccountID int64
	Email     string
	Role      Role
	Expires   time.Time // zero: no end
	CreatedAt time.Time
}

// Expired reports whether the membership has ended at now.
func (m Membership) Expired(now time.Time) bool {
	return !m.Expires.IsZero() && !now.Before(m.Expires)
}

const membershipColumns = `m.team_id, t.name, m.account_id, a.email, m.role, m.expires_at, m.created_at`

func scanMembership(row rowScanner) (Membership, error) {
	var m Membership
	var role, created string
	var exp sql.NullString
	if err := row.Scan(&m.TeamID, &m.TeamName, &m.AccountID, &m.Email, &role, &exp, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Membership{}, ErrNotFound
		}
		return Membership{}, err
	}
	m.Role, m.CreatedAt = Role(role), parseTS(created)
	if exp.Valid {
		m.Expires = parseTS(exp.String)
	}
	return m, nil
}

const membershipFrom = ` FROM memberships m JOIN teams t ON t.id = m.team_id JOIN accounts a ON a.id = m.account_id `

// MembershipOf returns the account's membership, or ErrNotFound when it is in
// no team (it was removed).
func (s *Store) MembershipOf(accountID int64) (Membership, error) {
	return scanMembership(s.db.QueryRow(`SELECT `+membershipColumns+membershipFrom+`WHERE m.account_id = ?`, accountID))
}

// TeamMember returns one member of the team; another team's member is
// ErrNotFound.
func (s *Store) TeamMember(teamID, accountID int64) (Membership, error) {
	return scanMembership(s.db.QueryRow(`SELECT `+membershipColumns+membershipFrom+`WHERE m.team_id = ? AND m.account_id = ?`, teamID, accountID))
}

// TeamMembers lists the team's members by email.
func (s *Store) TeamMembers(teamID int64) ([]Membership, error) {
	rows, err := s.db.Query(`SELECT `+membershipColumns+membershipFrom+`WHERE m.team_id = ? ORDER BY a.email`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// teamAdmins counts the team's admins inside tx.
func teamAdmins(tx *sql.Tx, teamID int64) (int, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM memberships WHERE team_id = ? AND role = 'admin'`, teamID).Scan(&n)
	return n, err
}

// SetRole changes a member's role. A contributor needs an end date; other
// roles have none. The last admin cannot be demoted.
func (s *Store) SetRole(teamID, accountID int64, role Role, expires time.Time) error {
	if !role.Valid() || (role == RoleContributor) == expires.IsZero() {
		return errors.New("a contributor needs an end date, and only a contributor has one")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exp any
	if !expires.IsZero() {
		exp = ts(expires)
	}
	res, err := tx.Exec(`UPDATE memberships SET role = ?, expires_at = ? WHERE team_id = ? AND account_id = ?`, string(role), exp, teamID, accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if n, err := teamAdmins(tx, teamID); err != nil {
		return err
	} else if n == 0 {
		return ErrLastTeamAdmin
	}
	return tx.Commit()
}

// RemoveMember takes an account out of the team: its membership and sessions
// are deleted and its personal credentials are marked orphaned (kept sealed,
// never resolved). It returns how many credentials were orphaned. The last
// admin cannot be removed.
func (s *Store) RemoveMember(teamID, accountID int64, at time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM memberships WHERE team_id = ? AND account_id = ?`, teamID, accountID)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, ErrNotFound
	}
	if n, err := teamAdmins(tx, teamID); err != nil {
		return 0, err
	} else if n == 0 {
		return 0, ErrLastTeamAdmin
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE account_id = ?`, accountID); err != nil {
		return 0, err
	}
	res, err = tx.Exec(`UPDATE credentials SET orphaned_at = ? WHERE team_id = ? AND owner_account_id = ? AND orphaned_at IS NULL`, ts(at), teamID, accountID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), tx.Commit()
}

// ListTeamInvites returns the team's most recent invites (newest first).
func (s *Store) ListTeamInvites(teamID int64, limit int) ([]Invite, error) {
	rows, err := s.db.Query(`SELECT id, email_lock, created_at, expires_at, used_at IS NOT NULL, role, COALESCE(member_days, 0)
		FROM invites WHERE team_id = ? ORDER BY id DESC LIMIT ?`, teamID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		var created, expires, role string
		if err := rows.Scan(&inv.ID, &inv.EmailLock, &created, &expires, &inv.Used, &role, &inv.MemberDays); err != nil {
			return nil, err
		}
		inv.CreatedAt, inv.ExpiresAt, inv.TeamID, inv.Role = parseTS(created), parseTS(expires), teamID, Role(role)
		out = append(out, inv)
	}
	return out, rows.Err()
}
