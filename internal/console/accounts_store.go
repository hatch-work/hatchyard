package console

import (
	"database/sql"
	"errors"
	"time"
)

// ErrInviteInvalid is an invite that does not exist, was already used or has
// expired. The three look the same to the person holding the link.
var ErrInviteInvalid = errors.New("that invite link does not work")

// ErrInviteEmail is an invite locked to a different email address.
var ErrInviteEmail = errors.New("that invite is for a different email address")

// ErrLastAdmin is an attempt to turn off the last turned-on admin.
var ErrLastAdmin = errors.New("that is the last turned-on admin")

// Invite is one invite link's record. The token itself is never stored.
type Invite struct {
	ID        int64
	EmailLock string
	CreatedAt time.Time
	ExpiresAt time.Time
	Used      bool
	// TeamID is the team the new account joins, 0 for a new team of its own
	// (as admin). Role and MemberDays apply only when TeamID is set.
	TeamID     int64
	Role       Role
	MemberDays int
	Withdrawn  bool
}

// CreateInvite stores the SHA-256 of a new invite token. The new account
// gets a team of its own, as its admin.
func (s *Store) CreateInvite(tokenHash, emailLock string, createdBy int64, at, expires time.Time) error {
	_, err := s.db.Exec(`INSERT INTO invites (token_hash, email_lock, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash, normalizeEmail(emailLock), createdBy, ts(at), ts(expires))
	return err
}

// CreateTeamInvite stores the SHA-256 of a new invite token that joins the
// team with the role; memberDays > 0 ends a contributor's access that many
// days after sign-up. A team has at most maxOpenTeamInvites open invites.
func (s *Store) CreateTeamInvite(tokenHash, emailLock string, createdBy, teamID int64, role Role, memberDays int, at, expires time.Time) error {
	if !role.Valid() {
		return errors.New("an invite needs a role")
	}
	var days any
	if memberDays > 0 {
		days = memberDays
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var open int
	if err := tx.QueryRow(`SELECT count(*) FROM invites WHERE team_id = ? AND used_at IS NULL AND withdrawn_at IS NULL AND expires_at > ?`,
		teamID, ts(at)).Scan(&open); err != nil {
		return err
	}
	if open >= maxOpenTeamInvites {
		return ErrTooManyInvites
	}
	if _, err := tx.Exec(`INSERT INTO invites (token_hash, email_lock, created_by, created_at, expires_at, team_id, role, member_days) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		tokenHash, normalizeEmail(emailLock), createdBy, ts(at), ts(expires), teamID, string(role), days); err != nil {
		return err
	}
	return tx.Commit()
}

// OpenInvite returns the invite for a token hash when it is unused and has
// not expired; otherwise ErrInviteInvalid.
func (s *Store) OpenInvite(tokenHash string, now time.Time) (Invite, error) {
	return openInvite(s.db, tokenHash, now)
}

type queryRower interface {
	QueryRow(string, ...any) *sql.Row
}

func openInvite(q queryRower, tokenHash string, now time.Time) (Invite, error) {
	var inv Invite
	var created, expires, role string
	var team, days sql.NullInt64
	err := q.QueryRow(`SELECT id, email_lock, created_at, expires_at, team_id, role, member_days FROM invites
		WHERE token_hash = ? AND used_at IS NULL AND withdrawn_at IS NULL AND expires_at > ?
		AND (team_id IS NULL OR EXISTS (SELECT 1 FROM memberships m JOIN accounts a ON a.id = m.account_id
			WHERE m.team_id = invites.team_id AND m.account_id = invites.created_by AND m.role = 'admin' AND a.disabled = 0))`, tokenHash, ts(now)).
		Scan(&inv.ID, &inv.EmailLock, &created, &expires, &team, &role, &days)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrInviteInvalid
	}
	if err != nil {
		return Invite{}, err
	}
	inv.CreatedAt, inv.ExpiresAt = parseTS(created), parseTS(expires)
	inv.TeamID, inv.Role, inv.MemberDays = team.Int64, Role(role), int(days.Int64)
	return inv, nil
}

// RedeemInvite uses an invite and creates the (non-admin) account in one
// transaction, so an invite works once even when two requests race. The
// invite is checked again inside the transaction. The account joins the
// invite's team, or gets a team of its own named teamName ("" names it by
// the email); a team invite ignores teamName.
func (s *Store) RedeemInvite(tokenHash, email, passwordHash, teamName string, at time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	inv, err := openInvite(tx, tokenHash, at)
	if err != nil {
		return 0, err
	}
	if inv.EmailLock != "" && inv.EmailLock != normalizeEmail(email) {
		return 0, ErrInviteEmail
	}
	var join *teamJoin
	if inv.TeamID != 0 {
		if !inv.Role.Valid() {
			return 0, ErrInviteInvalid
		}
		join = &teamJoin{TeamID: inv.TeamID, Role: inv.Role}
		if inv.MemberDays > 0 {
			join.Expires = at.Add(time.Duration(inv.MemberDays) * 24 * time.Hour)
		}
		if inv.Role == RoleContributor && join.Expires.IsZero() {
			return 0, ErrInviteInvalid
		}
	}
	id, err := insertAccount(tx, email, passwordHash, false, at, join, teamName)
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE invites SET used_at = ?, used_by = ? WHERE id = ? AND used_at IS NULL AND withdrawn_at IS NULL`, ts(at), id, inv.ID)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, ErrInviteInvalid
	}
	return id, tx.Commit()
}

// ListInvites returns the most recent invites (newest first).
func (s *Store) ListInvites(limit int) ([]Invite, error) {
	rows, err := s.db.Query(`SELECT id, email_lock, created_at, expires_at, used_at IS NOT NULL FROM invites ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		var created, expires string
		if err := rows.Scan(&inv.ID, &inv.EmailLock, &created, &expires, &inv.Used); err != nil {
			return nil, err
		}
		inv.CreatedAt, inv.ExpiresAt = parseTS(created), parseTS(expires)
		out = append(out, inv)
	}
	return out, rows.Err()
}

// ListAccounts returns every account (an admin-only view), oldest first.
func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accountColumns + ` FROM accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetDisabled turns an account off or on. Turning it off deletes its
// sessions and revokes its app grants, with every token, in the same
// transaction. ErrNotFound when there is no such account.
func (s *Store) SetDisabled(accountID int64, disabled bool, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE accounts SET disabled = ? WHERE id = ?`, boolInt(disabled), accountID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	if disabled {
		// Checked after the update, inside the same transaction: if no
		// turned-on admin is left, the whole change rolls back.
		var admins int
		if err := tx.QueryRow(`SELECT count(*) FROM accounts WHERE admin = 1 AND disabled = 0`).Scan(&admins); err != nil {
			return err
		}
		var wasAdmin int
		if err := tx.QueryRow(`SELECT admin FROM accounts WHERE id = ?`, accountID).Scan(&wasAdmin); err != nil {
			return err
		}
		if wasAdmin == 1 && admins == 0 {
			return ErrLastAdmin
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE account_id = ?`, accountID); err != nil {
			return err
		}
		if err := revokeAccountGrants(tx, accountID, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ChangePassword stores a new password hash, deletes the account's other
// sessions (every one except keepSession) and revokes its app grants.
func (s *Store) ChangePassword(accountID int64, passwordHash, keepSession string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setPasswordTx(tx, accountID, passwordHash, keepSession, at); err != nil {
		return err
	}
	return tx.Commit()
}

// setPasswordTx is every new password, inside tx, whatever set it: the
// hash is stored, every session but keepSession ("" for none) is deleted,
// and every app grant is revoked with its tokens, so a new password signs
// out everywhere else.
func setPasswordTx(tx *sql.Tx, accountID int64, passwordHash, keepSession string, at time.Time) error {
	if _, err := tx.Exec(`UPDATE accounts SET password_hash = ? WHERE id = ?`, passwordHash, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE account_id = ? AND id_hash != ?`, accountID, keepSession); err != nil {
		return err
	}
	return revokeAccountGrants(tx, accountID, at)
}

// TouchSignIn records an account's latest sign-in.
func (s *Store) TouchSignIn(accountID int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE accounts SET last_signin_at = ? WHERE id = ?`, ts(at), accountID)
	return err
}
