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
}

// CreateInvite stores the SHA-256 of a new invite token.
func (s *Store) CreateInvite(tokenHash, emailLock string, createdBy int64, at, expires time.Time) error {
	_, err := s.db.Exec(`INSERT INTO invites (token_hash, email_lock, created_by, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		tokenHash, normalizeEmail(emailLock), createdBy, ts(at), ts(expires))
	return err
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
	var created, expires string
	err := q.QueryRow(`SELECT id, email_lock, created_at, expires_at FROM invites
		WHERE token_hash = ? AND used_at IS NULL AND expires_at > ?`, tokenHash, ts(now)).
		Scan(&inv.ID, &inv.EmailLock, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrInviteInvalid
	}
	if err != nil {
		return Invite{}, err
	}
	inv.CreatedAt, inv.ExpiresAt = parseTS(created), parseTS(expires)
	return inv, nil
}

// RedeemInvite uses an invite and creates the (non-admin) account in one
// transaction, so an invite works once even when two requests race. The
// invite is checked again inside the transaction.
func (s *Store) RedeemInvite(tokenHash, email, passwordHash string, at time.Time) (int64, error) {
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
	id, err := insertAccount(tx, email, passwordHash, false, at)
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE invites SET used_at = ?, used_by = ? WHERE id = ? AND used_at IS NULL`, ts(at), id, inv.ID)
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
// sessions in the same transaction. ErrNotFound when there is no such account.
func (s *Store) SetDisabled(accountID int64, disabled bool) error {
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
	}
	return tx.Commit()
}

// ChangePassword stores a new password hash and deletes the account's other
// sessions (every one except keepSession).
func (s *Store) ChangePassword(accountID int64, passwordHash, keepSession string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE accounts SET password_hash = ? WHERE id = ?`, passwordHash, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE account_id = ? AND id_hash != ?`, accountID, keepSession); err != nil {
		return err
	}
	return tx.Commit()
}

// TouchSignIn records an account's latest sign-in.
func (s *Store) TouchSignIn(accountID int64, at time.Time) error {
	_, err := s.db.Exec(`UPDATE accounts SET last_signin_at = ? WHERE id = ?`, ts(at), accountID)
	return err
}
