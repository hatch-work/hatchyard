package console

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Requests to open a private app (migration 53, access_requests.go).

// accessHeldMigration: held_change is the change an approval waits for
// (the workspace held the addition for approval): the approval is
// recorded, with its end, but waiting until that change goes live.
// replaced_by is the approval that replaced a request, so a held one that
// is cancelled gives the earlier approvals back.
const accessHeldMigration = `
ALTER TABLE access_requests ADD COLUMN held_change INTEGER;
ALTER TABLE access_requests ADD COLUMN replaced_by TEXT;
`

// The states of a request.
const (
	reqOpen     = "open"
	reqApproved = "approved"
	reqDenied   = "denied"
	reqEnded    = "ended"
	reqReplaced = "replaced"
	reqDropped  = "dropped"
)

var (
	// errAccessOpen is a request while the person already has one open for
	// the app.
	errAccessOpen = errors.New("a request for this app is already open")
	// errAccessDecided is a decision on a request that is no longer open.
	errAccessDecided = errors.New("this request was already decided")
)

// accessRequest is one row of access_requests. Account ids are 0 for
// none; times are zero for unset.
type accessRequest struct {
	ID        string
	TeamID    int64
	StackID   string
	AppID     string
	AppName   string
	AccountID int64
	Reason    string
	State     string
	DecidedBy int64
	DecidedAt time.Time
	Note      string
	EndsAt    time.Time
	EndedAt   time.Time
	MailedAt  time.Time
	CreatedAt time.Time
	// HeldChange is the change an approval waits for, 0 for none: the
	// approval is "waiting" until it goes live (accessHeld).
	HeldChange int64
}

// waiting reports whether a is an approval whose change has not gone
// live yet.
func (a accessRequest) waiting() bool { return a.HeldChange > 0 && a.State == reqApproved }

const accessCols = `id, team_id, stack_id, app_id, app_name, account_id, reason, state, COALESCE(decided_by, 0), decided_at, note, ends_at, ended_at, mailed_at, created_at, COALESCE(held_change, 0)`

func scanAccess(row rowScanner) (accessRequest, error) {
	var a accessRequest
	var decided, ends, ended, mailed sql.NullString
	var created string
	err := row.Scan(&a.ID, &a.TeamID, &a.StackID, &a.AppID, &a.AppName, &a.AccountID, &a.Reason, &a.State, &a.DecidedBy,
		&decided, &a.Note, &ends, &ended, &mailed, &created, &a.HeldChange)
	if errors.Is(err, sql.ErrNoRows) {
		return accessRequest{}, ErrNotFound
	}
	if err != nil {
		return accessRequest{}, err
	}
	for _, p := range []struct {
		v   sql.NullString
		dst *time.Time
	}{{decided, &a.DecidedAt}, {ends, &a.EndsAt}, {ended, &a.EndedAt}, {mailed, &a.MailedAt}} {
		if p.v.Valid {
			*p.dst = parseTS(p.v.String)
		}
	}
	a.CreatedAt = parseTS(created)
	return a, nil
}

func (s *Store) accessList(q string, args ...any) ([]accessRequest, error) {
	rows, err := s.db.Query(`SELECT `+accessCols+` FROM access_requests `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []accessRequest
	for rows.Next() {
		a, err := scanAccess(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// newAccessID is a random request id: 24 hex characters.
func newAccessID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// createAccessRequest stores a as a new open request and returns it, or
// errAccessOpen while the person has one open for the app.
func (s *Store) createAccessRequest(a accessRequest, at time.Time) (accessRequest, error) {
	a.ID, a.State, a.CreatedAt = newAccessID(), reqOpen, at
	_, err := s.db.Exec(`INSERT INTO access_requests (id, team_id, stack_id, app_id, app_name, account_id, reason, state, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, a.ID, a.TeamID, a.StackID, a.AppID, a.AppName, a.AccountID, a.Reason, a.State, ts(at))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return accessRequest{}, errAccessOpen
	}
	return a, err
}

// accessRequestOf is the team's request id, or ErrNotFound (also for
// another team's).
func (s *Store) accessRequestOf(teamID int64, id string) (accessRequest, error) {
	return scanAccess(s.db.QueryRow(`SELECT `+accessCols+` FROM access_requests WHERE team_id = ? AND id = ?`, teamID, id))
}

// lastAccessRequest is the person's newest request for the app, or
// ErrNotFound.
func (s *Store) lastAccessRequest(teamID int64, stackID, appID string, accountID int64) (accessRequest, error) {
	return scanAccess(s.db.QueryRow(`SELECT `+accessCols+` FROM access_requests WHERE team_id = ? AND stack_id = ? AND app_id = ? AND account_id = ?
		ORDER BY created_at DESC, rowid DESC LIMIT 1`, teamID, stackID, appID, accountID))
}

// decideAccess closes the team's open request id as state (approved,
// denied or dropped) by decidedBy, with note and, for an approval for a
// time, endsAt. An approval replaces the person's earlier approvals for
// the same app, so an earlier time limit no longer ends their access.
// errAccessDecided when it is not open.
func (s *Store) decideAccess(teamID int64, id, state string, decidedBy int64, note string, endsAt, at time.Time) (accessRequest, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return accessRequest{}, err
	}
	defer tx.Rollback()
	a, err := scanAccess(tx.QueryRow(`SELECT `+accessCols+` FROM access_requests WHERE team_id = ? AND id = ?`, teamID, id))
	if err != nil {
		return accessRequest{}, err
	}
	if a.State != reqOpen {
		return accessRequest{}, errAccessDecided
	}
	if state == reqApproved {
		if _, err := tx.Exec(`UPDATE access_requests SET state = ?, replaced_by = ? WHERE team_id = ? AND stack_id = ? AND app_id = ? AND account_id = ? AND state = ?`,
			reqReplaced, id, teamID, a.StackID, a.AppID, a.AccountID, reqApproved); err != nil {
			return accessRequest{}, err
		}
	}
	if err := oneRow(tx.Exec(`UPDATE access_requests SET state = ?, decided_by = ?, decided_at = ?, note = ?, ends_at = ? WHERE id = ? AND state = ?`,
		state, nullID(decidedBy), ts(at), note, nullTime(endsAt), id, reqOpen)); err != nil {
		return accessRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return accessRequest{}, err
	}
	a.State, a.DecidedBy, a.DecidedAt, a.Note, a.EndsAt = state, decidedBy, at, note, endsAt
	return a, nil
}

// holdAccess marks approval id as waiting for change n.
func (s *Store) holdAccess(id string, n int64) error {
	return oneRow(s.db.Exec(`UPDATE access_requests SET held_change = ? WHERE id = ? AND state = ?`, n, id, reqApproved))
}

// heldAccessAfter are the approvals, running or ended, still marked as
// waiting for a change, with an id after after, in id order, at most
// limit: a sweep pages through them all.
func (s *Store) heldAccessAfter(after string, limit int) ([]accessRequest, error) {
	return s.accessList(`WHERE held_change IS NOT NULL AND state IN (?, ?) AND id > ? ORDER BY id LIMIT ?`, reqApproved, reqEnded, after, limit)
}

// accessEntitled reports whether account may still open the app by
// another way than approval except: another approval whose change is
// live and whose time has not ended (or that lasts for good, as a team
// admin's adding them makes it).
func (s *Store) accessEntitled(teamID int64, stackID, appID string, account int64, except string, now time.Time) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM access_requests WHERE team_id = ? AND stack_id = ? AND app_id = ? AND account_id = ?
		AND id != ? AND state = ? AND held_change IS NULL AND (ends_at IS NULL OR ends_at > ?)`,
		teamID, stackID, appID, account, except, reqApproved, ts(now)).Scan(&n)
	return n > 0, err
}

// keepHeldAfterAdmin records that a team admin put account on the app's
// people for good: an ended approval still waiting for its change no
// longer waits, so that change going live takes nothing away.
func (s *Store) keepHeldAfterAdmin(teamID int64, stackID, appID string, account int64) error {
	_, err := s.db.Exec(`UPDATE access_requests SET held_change = NULL WHERE team_id = ? AND stack_id = ? AND app_id = ? AND account_id = ?
		AND state = ? AND held_change IS NOT NULL`, teamID, stackID, appID, account, reqEnded)
	return err
}

// settleHeldLive records that approval id's change went live, deciding
// from its row as it is under the write lock: done is false when it no
// longer waited (another settle got there first) or is no longer in
// state. cur is the row as it
// was, so the caller mails or audits only once, and only for access that
// has not ended.
func (s *Store) settleHeldLive(ctx context.Context, id, state string) (cur accessRequest, done bool, err error) {
	err = s.writeLocked(ctx, func(conn *sql.Conn) error {
		var err error
		cur, err = scanAccess(conn.QueryRowContext(ctx, `SELECT `+accessCols+` FROM access_requests WHERE id = ?`, id))
		if err != nil || cur.HeldChange == 0 || cur.State != state {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE access_requests SET held_change = NULL WHERE id = ?`, id); err != nil {
			return err
		}
		done = true
		return nil
	})
	return cur, done, err
}

// cancelHeldAccess undoes approval id, whose change will not go live:
// the approvals it replaced are given back, and it is open again for a
// team admin to decide, with no grant. When the person has another open
// request for the app by now, it is closed as declined with note
// instead. False when it was not waiting.
func (s *Store) cancelHeldAccess(ctx context.Context, id, note string) (accessRequest, bool, error) {
	var a accessRequest
	done := false
	err := s.writeLocked(ctx, func(conn *sql.Conn) error {
		var err error
		a, err = scanAccess(conn.QueryRowContext(ctx, `SELECT `+accessCols+` FROM access_requests WHERE id = ?`, id))
		if err != nil {
			return err
		}
		if a.HeldChange == 0 || (a.State != reqApproved && a.State != reqEnded) {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `UPDATE access_requests SET state = ?, replaced_by = NULL WHERE replaced_by = ? AND state = ?`, reqApproved, id, reqReplaced); err != nil {
			return err
		}
		var open int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM access_requests WHERE team_id = ? AND stack_id = ? AND app_id = ? AND account_id = ? AND state = ?`,
			a.TeamID, a.StackID, a.AppID, a.AccountID, reqOpen).Scan(&open); err != nil {
			return err
		}
		if open == 0 {
			_, err = conn.ExecContext(ctx, `UPDATE access_requests SET state = ?, decided_by = NULL, decided_at = NULL, ends_at = NULL, ended_at = NULL, held_change = NULL WHERE id = ?`, reqOpen, id)
			a.State, a.DecidedBy, a.DecidedAt, a.EndsAt, a.EndedAt = reqOpen, 0, time.Time{}, time.Time{}, time.Time{}
		} else {
			_, err = conn.ExecContext(ctx, `UPDATE access_requests SET state = ?, note = ?, ends_at = NULL, held_change = NULL WHERE id = ?`, reqDenied, note, id)
			a.State, a.Note, a.EndsAt = reqDenied, note, time.Time{}
		}
		if err != nil {
			return err
		}
		a.HeldChange, done = 0, true
		return nil
	})
	return a, done, err
}

// dueAccessGrants are the approvals for a time that have ended by now,
// oldest first, at most limit.
func (s *Store) dueAccessGrants(now time.Time, limit int) ([]accessRequest, error) {
	return s.accessList(`WHERE state = ? AND ends_at IS NOT NULL AND ends_at <= ? ORDER BY ends_at LIMIT ?`, reqApproved, ts(now), limit)
}

// runningAccessGrants are the team's approvals for a time of the app that
// have not ended.
func (s *Store) runningAccessGrants(teamID int64, stackID, appID string) ([]accessRequest, error) {
	return s.accessList(`WHERE team_id = ? AND stack_id = ? AND app_id = ? AND state = ? AND ends_at IS NOT NULL ORDER BY ends_at`,
		teamID, stackID, appID, reqApproved)
}

// endAccessGrant marks approval id ended at at: the person's access from
// it is over. False when it was not a running approval.
func (s *Store) endAccessGrant(id string, at time.Time) (bool, error) {
	res, err := s.db.Exec(`UPDATE access_requests SET state = ?, ended_at = ? WHERE id = ? AND state = ?`, reqEnded, ts(at), id, reqApproved)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// keepAccessGrant makes approval id last for good: the person was given
// a lasting place another way (a team admin ticked them), so the end of
// its time takes nothing away.
func (s *Store) keepAccessGrant(id string) error {
	_, err := s.db.Exec(`UPDATE access_requests SET ends_at = NULL WHERE id = ? AND state = ?`, id, reqApproved)
	return err
}

// hasRunningGrant says whether account has an approval for a time, not yet
// ended, to open the app.
func (s *Store) hasRunningGrant(teamID int64, stackID, appID string, account int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM access_requests WHERE team_id = ? AND stack_id = ? AND app_id = ? AND account_id = ?
		AND state = ? AND ends_at IS NOT NULL`, teamID, stackID, appID, account, reqApproved).Scan(&n)
	return n > 0, err
}

// accessMailTeams are the teams with requests their admins were not told
// of, the oldest of which was made at or before cutoff.
func (s *Store) accessMailTeams(cutoff time.Time) ([]int64, error) {
	rows, err := s.db.Query(`SELECT team_id FROM access_requests WHERE mailed_at IS NULL GROUP BY team_id HAVING MIN(created_at) <= ?`, ts(cutoff))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// unmailedAccess are the team's requests its admins were not told of,
// oldest first.
func (s *Store) unmailedAccess(teamID int64) ([]accessRequest, error) {
	return s.accessList(`WHERE team_id = ? AND mailed_at IS NULL ORDER BY created_at, id`, teamID)
}

// markAccessMailed records that the admins were told of requests ids.
func (s *Store) markAccessMailed(ids []string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE access_requests SET mailed_at = ? WHERE id = ? AND mailed_at IS NULL`, ts(at), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// accessHistory is the team's requests for the app that were made,
// decided or ended at or after since, newest first, at most limit.
func (s *Store) accessHistory(teamID int64, stackID, appID string, since time.Time, limit int) ([]accessRequest, error) {
	t := ts(since)
	return s.accessList(`WHERE team_id = ? AND stack_id = ? AND app_id = ? AND (created_at >= ? OR decided_at >= ? OR ended_at >= ?)
		ORDER BY created_at DESC, id LIMIT ?`, teamID, stackID, appID, t, t, t, limit)
}

// accountNames are the name (else the email) of each account in ids that
// still exists.
func (s *Store) accountNames(ids []int64) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if _, ok := out[subjectOf(id)]; ok {
			continue
		}
		var name, email string
		err := s.db.QueryRow(`SELECT name, email FROM accounts WHERE id = ?`, id).Scan(&name, &email)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if name == "" {
			name = email
		}
		out[subjectOf(id)] = name
	}
	return out, nil
}

// teamInstallOfStack is one of the team's installs of the server whose
// gateway id is stackID, preferring one whose front door is ready, or
// ErrNotFound.
func (s *Store) teamInstallOfStack(teamID int64, stackID string) (Install, error) {
	rows, err := s.db.Query(`SELECT i.id FROM installs i WHERE i.team_id = ? AND i.install_id = ?
		ORDER BY EXISTS (SELECT 1 FROM mcp_gateways g JOIN door_clients d ON d.gateway_id = g.id
			WHERE g.install_row = i.id AND d.pushed_hash IS NOT NULL) DESC, i.created_at, i.id`, teamID, stackID)
	if err != nil {
		return Install{}, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return Install{}, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Install{}, err
	}
	if len(ids) == 0 {
		return Install{}, ErrNotFound
	}
	return s.Install(teamID, ids[0])
}
