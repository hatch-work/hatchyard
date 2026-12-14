package console

import (
	"database/sql"
	"errors"
	"time"
)

// The order rows of stopping and starting a server (stopstart.go). Every
// change is one conditional UPDATE, or one transaction, on the order's
// state, so two callers racing (a report sent twice, two clicks) change it
// once: the loser gets ErrNotFound and changes nothing.

// errRestoreMismatch is a restored server whose gateway is not the
// workspace the order's install row holds: another install id or address.
var errRestoreMismatch = errors.New("the restored gateway is not the workspace this order stopped")

// holdsServer reports whether the order has a server, or one on its way or
// kept to come back: waiting, ready, stopping or stopped, or a start that
// did not finish (the order's disk and workspace are still there). A team
// with such an order does not need a new one.
func (o Order) holdsServer() bool {
	switch {
	case o.waiting(), o.State == orderReady, o.State == orderStopping, o.State == orderStopped:
		return true
	}
	return o.State == orderFailed && o.Restarting
}

// OrderOfInstall is the team's newest order that is not deleted whose
// server is the install row installRow. ErrNotFound when the console did
// not order that server.
func (s *Store) OrderOfInstall(teamID int64, installRow string) (Order, error) {
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE team_id = ? AND install_row = ? AND state != ?
		ORDER BY created_at DESC, id LIMIT 1`, teamID, installRow, orderDeleted))
}

// OrderByParkRequest is the order whose open park request is reqID.
func (s *Store) OrderByParkRequest(reqID string) (Order, error) {
	if reqID == "" {
		return Order{}, ErrNotFound
	}
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE park_request_id = ?`, reqID))
}

// StartStopping moves the ready order id to stopping, with the park
// request reqID queued at at, for a server that runs release version.
// ErrNotFound when it is no longer ready.
func (s *Store) StartStopping(id, reqID, version string, at time.Time) error {
	if reqID == "" {
		return errors.New("a stop needs its park request's id")
	}
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, park_request_id = ?, park_requested_at = ?, park_reported_at = NULL,
		stopped_version = ?, step = '', reason = '', updated_at = ?
		WHERE id = ? AND state = ? AND restarting = 0`,
		orderStopping, reqID, ts(at), version, ts(at), id, orderReady))
}

// MarkParkSafe records the park report of request reqID for the stopping
// order id that said the server is parked and safe to delete, before the
// server is removed: the report is handled (a second one changes nothing)
// and the removal is pending until MarkStopped. ErrNotFound when the
// report was already handled or the order is not stopping with that
// request.
func (s *Store) MarkParkSafe(id, reqID string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET park_reported_at = ?, park_delete_pending = 1, updated_at = ?
		WHERE id = ? AND state = ? AND park_request_id = ? AND park_reported_at IS NULL`,
		ts(at), ts(at), id, orderStopping, reqID))
}

// MarkStopped records that the stopping order id's server, whose park of
// request reqID was reported safe (MarkParkSafe), is removed: the order is
// stopped, its droplet is gone, its data disk is kept, detached since at,
// and its install row no longer points at the old server's address, which
// DigitalOcean may give someone else. ErrNotFound when it is not stopping
// with that request and a removal pending.
func (s *Store) MarkStopped(id, reqID string, at time.Time) error {
	return s.stopOrder(id, at, `park_request_id = ? AND park_delete_pending = 1`, reqID)
}

// ForceStopped is MarkStopped for a stop a site admin finished by hand
// ("Finish the stop"): any stopping order, whatever its report.
func (s *Store) ForceStopped(id string, at time.Time) error {
	return s.stopOrder(id, at, `1 = 1`)
}

func (s *Store) stopOrder(id string, at time.Time, where string, args ...any) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q := `UPDATE orders SET state = ?, park_reported_at = COALESCE(park_reported_at, ?), park_delete_pending = 0, stopped_at = ?, droplet_id = 0,
		step = '', updated_at = ?,
		volume_detached_at = CASE WHEN volume_id != '' AND volume_state = ? THEN ? ELSE volume_detached_at END,
		volume_state = CASE WHEN volume_id != '' AND volume_state = ? THEN ? ELSE volume_state END
		WHERE id = ? AND state = ? AND ` + where
	all := append([]any{orderStopped, ts(at), ts(at), ts(at), volumeWithServer, ts(at), volumeWithServer, volumeKept, id, orderStopping}, args...)
	if err := oneRow(tx.Exec(q, all...)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE installs SET pin_ip = '' WHERE id = (SELECT install_row FROM orders WHERE id = ?)
		AND team_id = (SELECT team_id FROM orders WHERE id = ?)`, id, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearParkPending stops the sweep's tries to remove the server of the
// stopping order id: its park report no longer holds, or the tries ran
// out. The order stays stopping, with its report kept.
func (s *Store) ClearParkPending(id string) error {
	return oneRow(s.db.Exec(`UPDATE orders SET park_delete_pending = 0 WHERE id = ? AND state = ? AND park_delete_pending = 1`, id, orderStopping))
}

// MarkRunningAgain puts the stopping order id back to ready, for a server
// a site admin found running again ("Mark as running"): the park's
// fields are cleared, so a late report of it finds nothing.
func (s *Store) MarkRunningAgain(id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, park_request_id = '', park_requested_at = NULL, park_reported_at = NULL,
		park_delete_pending = 0, updated_at = ? WHERE id = ? AND state = ?`, orderReady, ts(at), id, orderStopping))
}

// RestartMayHaveMounted reports whether the restarting order id's new
// server may have mounted the kept disk: it fetched the recovery key after
// the start began, or reported a step past naming (the key is fetched,
// and the disk mounted, while it installs). Such a server is never removed
// automatically.
func (s *Store) RestartMayHaveMounted(id string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM orders WHERE id = ? AND (
		(recovery_key_fetched_at IS NOT NULL AND restart_started_at IS NOT NULL AND recovery_key_fetched_at >= restart_started_at)
		OR step NOT IN ('', 'booting', 'naming'))`, id).Scan(&n)
	return n > 0, err
}

// ParkFailedRunning records the park report of request reqID that said
// the park failed and the server runs again: the order is ready again.
// ErrNotFound as MarkStopped.
func (s *Store) ParkFailedRunning(id, reqID string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, park_reported_at = ?, updated_at = ?
		WHERE id = ? AND state = ? AND park_request_id = ? AND park_reported_at IS NULL`,
		orderReady, ts(at), ts(at), id, orderStopping, reqID))
}

// ParkFailedStopped records the park report of request reqID that said
// the park stopped part way and the server could not start again: the
// order stays stopping, for the operators. ErrNotFound as MarkStopped.
func (s *Store) ParkFailedStopped(id, reqID string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET park_reported_at = ?, updated_at = ?
		WHERE id = ? AND state = ? AND park_request_id = ? AND park_reported_at IS NULL`,
		ts(at), ts(at), id, orderStopping, reqID))
}

// StartRestart moves the stopped order id to creating, marked restarting,
// with a new registration token (its hash and expiry; every earlier one is
// void). Its kept data disk is recorded as with its server again, and the
// park's fields are cleared, so an old report finds nothing. ErrNotFound
// when it is no longer stopped.
func (s *Store) StartRestart(id, tokenHash string, expires, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := oneRow(tx.Exec(`UPDATE orders SET state = ?, restarting = 1, token_hash = ?, token_expires_at = ?, droplet_id = 0,
		step = '', reason = '', failed_at = NULL, park_request_id = '', park_requested_at = NULL, park_reported_at = NULL,
		park_delete_pending = 0, restart_started_at = ?,
		volume_state = CASE WHEN volume_state = ? THEN ? ELSE volume_state END, volume_detached_at = NULL, updated_at = ?
		WHERE id = ? AND state = ?`,
		orderCreating, tokenHash, ts(expires), ts(at), volumeKept, volumeWithServer, ts(at), id, orderStopped)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM order_tokens WHERE order_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ReturnToStopped puts a restarting order whose start did not go through
// back to stopped: one still creating with no droplet (DigitalOcean made
// nothing), or one failed whose droplet the sweep has deleted. Its token
// is void and its data disk kept again, detached since at.
func (s *Store) ReturnToStopped(id string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := oneRow(tx.Exec(`UPDATE orders SET state = ?, restarting = 0, token_hash = NULL, droplet_id = 0, step = '', updated_at = ?,
		volume_detached_at = CASE WHEN volume_id != '' AND volume_state = ? THEN ? ELSE volume_detached_at END,
		volume_state = CASE WHEN volume_id != '' AND volume_state = ? THEN ? ELSE volume_state END
		WHERE id = ? AND restarting = 1 AND (state = ? OR (state = ? AND droplet_id = 0))`,
		orderStopped, ts(at), volumeWithServer, ts(at), volumeWithServer, volumeKept, id, orderFailed, orderCreating)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM order_tokens WHERE order_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// restoredServer is what a restarted server's registration changes on the
// install row the order kept: the address the console connects to, and
// the operator key, sealed again for the same row.
type restoredServer struct {
	GatewayID string // the gateway's install id; must be the row's
	URL       string // the gateway address; must be the row's
	PinIP     string
	SealedKey []byte
}

// RestartedOrder is CompleteOrder for a restarting order: the token is
// burned and the order is ready again, and the install row it kept is
// brought up to date with the new server, never inserted again, all in one
// transaction. errRestoreMismatch when the row is gone or holds another
// gateway; ErrOrderNotWaiting when the token is not this order's waiting
// one.
func (s *Store) RestartedOrder(accountID int64, id, tokenHash string, r restoredServer, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE orders SET token_hash = NULL, state = ?, step = '', reason = '', restarting = 0, updated_at = ?
		WHERE id = ? AND account_id = ? AND restarting = 1 AND token_hash IS NOT NULL AND state IN (?, ?) AND token_hash = ?`,
		orderReady, ts(at), id, accountID, orderBooting, orderInstalling, tokenHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrOrderNotWaiting
	}
	if _, err := tx.Exec(`DELETE FROM order_tokens WHERE order_id = ?`, id); err != nil {
		return err
	}
	var row, gwID, url string
	err = tx.QueryRow(`SELECT i.id, i.install_id, i.url FROM installs i JOIN orders o ON o.install_row = i.id AND o.team_id = i.team_id
		WHERE o.id = ?`, id).Scan(&row, &gwID, &url)
	if errors.Is(err, sql.ErrNoRows) {
		return errRestoreMismatch
	}
	if err != nil {
		return err
	}
	if gwID != r.GatewayID || url != r.URL || len(r.SealedKey) == 0 {
		return errRestoreMismatch
	}
	if err := oneRow(tx.Exec(`UPDATE installs SET pin_ip = ?, sealed_key = ? WHERE id = ?`, r.PinIP, r.SealedKey, row)); err != nil {
		return err
	}
	// The server runs again from its disk: the snapshots of its stop are
	// spare copies from now (disksnapshot.go).
	if err := markSnapshotsSpare(tx, id, at); err != nil {
		return err
	}
	return tx.Commit()
}

// ParkedInstalls are the install rows whose ordered server is stopping or
// stopped, or still coming back from a stop: their gateway is not expected
// to answer, so the checks that alert a down server leave them out.
func (s *Store) ParkedInstalls() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT install_row FROM orders WHERE install_row IS NOT NULL AND install_row != ''
		AND (state IN (?, ?) OR (restarting = 1 AND state != ?))`, orderStopping, orderStopped, orderDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
