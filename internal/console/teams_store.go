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
	// RoleContributor manages only their own credentials, until an admin
	// removes them or the end date an admin chose, if any, passes.
	RoleContributor = vault.RoleContributor
)

// maxContributorDays is the longest end date an admin may choose for a
// contributor. The end date itself is optional.
const maxContributorDays = 90

// ErrLastTeamAdmin is a change that would leave a team with no admin.
var ErrLastTeamAdmin = errors.New("that is the team's last admin")

// Team is a group of accounts that share credentials.
type Team struct {
	ID   int64
	Name string
	// ShortName is the team's unique short name (shortnames.go), the
	// team_short_name claim.
	ShortName string
	CreatedAt time.Time
}

// AllTeams lists every team, ordered by name, then id. Only site admins
// reach the pages that use it.
func (s *Store) AllTeams() ([]Team, error) {
	rows, err := s.db.Query(`SELECT id, name, COALESCE(short_name, ''), created_at FROM teams ORDER BY name, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Team
	for rows.Next() {
		var t Team
		var created string
		if err := rows.Scan(&t.ID, &t.Name, &t.ShortName, &created); err != nil {
			return nil, err
		}
		t.CreatedAt = parseTS(created)
		out = append(out, t)
	}
	return out, rows.Err()
}

// Team is the team with the id, or ErrNotFound.
func (s *Store) Team(id int64) (Team, error) {
	var t Team
	var created string
	err := s.db.QueryRow(`SELECT id, name, COALESCE(short_name, ''), created_at FROM teams WHERE id = ?`, id).Scan(&t.ID, &t.Name, &t.ShortName, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Team{}, ErrNotFound
	}
	t.CreatedAt = parseTS(created)
	return t, err
}

// TeamPlan is the team's plan (plan.go), or ErrNotFound.
func (s *Store) TeamPlan(id int64) (string, error) {
	var plan string
	err := s.db.QueryRow(`SELECT plan FROM teams WHERE id = ?`, id).Scan(&plan)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return plan, err
}

// Membership is an account's place in a team.
type Membership struct {
	TeamID   int64
	TeamName string
	// TeamShortName is the team's short name (shortnames.go).
	TeamShortName string
	AccountID     int64
	Email         string
	Role          Role
	Expires       time.Time // zero: no end
	CreatedAt     time.Time
	// AvatarStyle and AvatarColour are the member's avatar (avatar.go).
	AvatarStyle  string
	AvatarColour string
	AvatarPhoto  string
}

// Expired reports whether the membership has ended at now.
func (m Membership) Expired(now time.Time) bool {
	return !m.Expires.IsZero() && !now.Before(m.Expires)
}

const membershipColumns = `m.team_id, t.name, m.account_id, a.email, m.role, m.expires_at, m.created_at, a.avatar_style, a.avatar_colour, a.avatar_photo, COALESCE(t.short_name, '')`

func scanMembership(row rowScanner) (Membership, error) {
	var m Membership
	var role, created string
	var exp sql.NullString
	if err := row.Scan(&m.TeamID, &m.TeamName, &m.AccountID, &m.Email, &role, &exp, &created, &m.AvatarStyle, &m.AvatarColour, &m.AvatarPhoto, &m.TeamShortName); err != nil {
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

// Every member lookup treats a turned-off account as not a member: its
// personal credentials stop resolving and it does not count as an admin.
const activeMember = `WHERE a.disabled = 0 AND `

// MembershipOf returns the account's membership, or ErrNotFound when it is in
// no team (it was removed) or is turned off.
func (s *Store) MembershipOf(accountID int64) (Membership, error) {
	return scanMembership(s.db.QueryRow(`SELECT `+membershipColumns+membershipFrom+activeMember+`m.account_id = ?`, accountID))
}

// TeamMember returns one member of the team; another team's member and a
// turned-off account are ErrNotFound.
func (s *Store) TeamMember(teamID, accountID int64) (Membership, error) {
	return scanMembership(s.db.QueryRow(`SELECT `+membershipColumns+membershipFrom+activeMember+`m.team_id = ? AND m.account_id = ?`, teamID, accountID))
}

// TeamMembers lists the team's turned-on members by email.
func (s *Store) TeamMembers(teamID int64) ([]Membership, error) {
	rows, err := s.db.Query(`SELECT `+membershipColumns+membershipFrom+activeMember+`m.team_id = ? ORDER BY a.email`, teamID)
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

// teamAdmins counts the team's turned-on admins inside tx.
func teamAdmins(tx *sql.Tx, teamID int64) (int, error) {
	var n int
	err := tx.QueryRow(`SELECT count(*) FROM memberships m JOIN accounts a ON a.id = m.account_id
		WHERE m.team_id = ? AND m.role = 'admin' AND a.disabled = 0`, teamID).Scan(&n)
	return n, err
}

// withdrawInvitesBy withdraws the open invites an account made for the team,
// inside tx: when it leaves the team or stops being its admin.
func withdrawInvitesBy(tx *sql.Tx, teamID, accountID int64, at time.Time) error {
	_, err := tx.Exec(`UPDATE invites SET withdrawn_at = ? WHERE team_id = ? AND created_by = ? AND used_at IS NULL AND withdrawn_at IS NULL`,
		ts(at), teamID, accountID)
	return err
}

// SetRole changes a member's role. A contributor may have an end date
// (zero: none); other roles have none. The last admin cannot be demoted. A member who stops
// being an admin loses the open invites they made; one who becomes a
// contributor loses the bindings of their personal credentials, since
// contributors do not bind. Their app access tokens are deleted, so apps
// refresh and see the new role.
func (s *Store) SetRole(teamID, accountID int64, role Role, expires, at time.Time) error {
	if !role.Valid() || (role != RoleContributor && !expires.IsZero()) {
		return errors.New("only a contributor may have an end date")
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
	if role != RoleAdmin {
		if err := withdrawInvitesBy(tx, teamID, accountID, at); err != nil {
			return err
		}
	}
	if role == RoleContributor {
		if _, err := tx.Exec(`DELETE FROM credential_bindings WHERE credential_id IN
			(SELECT id FROM credentials WHERE team_id = ? AND owner_account_id = ?)`, teamID, accountID); err != nil {
			return err
		}
	}
	// The member's app access tokens carry the old role: they go, so the
	// app's next call fails and its refresh brings the new role. The grants
	// and refresh tokens stay.
	if _, err := tx.Exec(`DELETE FROM oauth_access_tokens WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveMember takes an account out of the team: its membership and sessions
// are deleted, its app grants revoked with their tokens, and its personal
// credentials marked orphaned (kept sealed, never resolved). It returns how
// many credentials were orphaned. The last admin cannot be removed.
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
	if err := revokeAccountGrants(tx, accountID, at); err != nil {
		return 0, err
	}
	if err := withdrawInvitesBy(tx, teamID, accountID, at); err != nil {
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
	rows, err := s.db.Query(`SELECT id, email_lock, created_at, expires_at, used_at IS NOT NULL, role, COALESCE(member_days, 0), withdrawn_at IS NOT NULL
		FROM invites WHERE team_id = ? ORDER BY id DESC LIMIT ?`, teamID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		var created, expires, role string
		if err := rows.Scan(&inv.ID, &inv.EmailLock, &created, &expires, &inv.Used, &role, &inv.MemberDays, &inv.Withdrawn); err != nil {
			return nil, err
		}
		inv.CreatedAt, inv.ExpiresAt, inv.TeamID, inv.Role = parseTS(created), parseTS(expires), teamID, Role(role)
		out = append(out, inv)
	}
	return out, rows.Err()
}

// maxOpenTeamInvites is how many unused, unexpired, unwithdrawn invites a
// team may have at once.
const maxOpenTeamInvites = 20

// ErrTooManyInvites is a team at maxOpenTeamInvites.
var ErrTooManyInvites = errors.New("the team has too many open invites")

// WithdrawInvite withdraws one of the team's open invites. Another team's
// invite, a used one and an unknown id are ErrNotFound.
func (s *Store) WithdrawInvite(teamID, inviteID int64, at time.Time) error {
	res, err := s.db.Exec(`UPDATE invites SET withdrawn_at = ? WHERE id = ? AND team_id = ? AND used_at IS NULL AND withdrawn_at IS NULL`,
		ts(at), inviteID, teamID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}
