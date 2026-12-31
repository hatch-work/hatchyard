package console

import (
	"database/sql"
	"errors"
	"time"
)

// Order states.
const (
	orderCreating   = "creating"
	orderBooting    = "booting"
	orderInstalling = "installing"
	orderReady      = "ready"
	orderFailed     = "failed"
	// orderDeleting is a delete asked for while DigitalOcean was still
	// creating the droplet; the droplet is deleted by tag once it appears.
	orderDeleting = "deleting"
	orderDeleted  = "deleted"
	// orderStopping is a server asked to stop (stopstart.go): the console
	// queued a park and waits for its signed report. orderStopped is a
	// server removed with its data disk and setup kept, and its address
	// held, so it can be started again on the same order.
	orderStopping = "stopping"
	orderStopped  = "stopped"
)

// ErrOrderNotWaiting is a registration or progress report for an order that
// is no longer waiting for its server (ready, failed or deleted).
var ErrOrderNotWaiting = errors.New("that order is not waiting for its server")

// orderLimits are the caps checked in the same statement that stores an
// order, so parallel orders cannot get past them.
type orderLimits struct {
	perAccountLive    int // servers that are not deleted, per account
	perAccountPerHour int // orders per account in any hour
	globalLive        int // servers that are not deleted, all accounts
	globalPerHour     int // orders in any hour, all accounts
}

// errOrderLimit is an order refused by one of the caps.
type errOrderLimit struct{ which string }

func (e *errOrderLimit) Error() string { return "order limit reached: " + e.which }

const (
	limitAccountLive    = "account servers"
	limitAccountPerHour = "account orders per hour"
	limitGlobalLive     = "servers in total"
	limitGlobalPerHour  = "orders per hour in total"
)

// Order is one server ordered from the console, as stored. TokenHash is empty
// once the registration token was used or voided.
type Order struct {
	ID string
	// TeamID is the team the ordered server's workspace belongs to.
	TeamID int64
	// AccountID is who ordered it.
	AccountID      int64
	Name           string
	State          string
	Step           string
	Reason         string
	TokenHash      string
	TokenExpiresAt time.Time
	DropletID      int64
	Region         string
	Size           string
	Image          string
	InstallRow     string // the console install row, once registered
	// Slug is the workspace's address under the workspace domain; "" when
	// names were off for the order.
	Slug string
	// SuspendedAt is when a site admin suspended the workspace (its address
	// is removed; the server runs on), nil when it is not suspended.
	SuspendedAt   *time.Time
	SuspendReason string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	FailedAt      time.Time
	DeletedAt     time.Time
	// PaidRef is the Checkout session a paid order was paid with ("" for an
	// order made through the form): one server per payment.
	PaidRef string
	// CreateAttempts is how many tries at creating a paid order's droplet
	// the console has claimed.
	CreateAttempts int
	// LastCreateOutcome is how the last try ended: outcomeUnknown from its
	// claim on, outcomeRefused when DigitalOcean made nothing, and
	// outcomeUnknownHeld when it was claimed before any tag lookup had run
	// since an earlier unknown try (that try's droplet may still show up).
	LastCreateOutcome string
	// TagAbsentChecks counts the sweeps since the last try that found no
	// droplet with the order's tag.
	TagAbsentChecks int
	// VolumeID, VolumeName and VolumeGB are the server's data disk at
	// DigitalOcean (datadisk.go), "" and 0 when none was recorded.
	// VolumeState is volumeWithServer, volumeKept, volumeMoved or
	// volumeArchived (then VolumeID is "" and VolumeName and VolumeGB are
	// what Start makes again from SnapshotID), and
	// VolumeDetachedAt when it was kept, nil before.
	VolumeID         string
	VolumeName       string
	VolumeGB         int
	VolumeState      string
	VolumeDetachedAt *time.Time
	// ParkRequestID is the gateway's id of the park request that stops the
	// server (stopstart.go), "" when none is open; ParkRequestedAt is when
	// it was queued and ParkReportedAt when its signed report came in.
	ParkRequestID   string
	ParkRequestedAt *time.Time
	ParkReportedAt  *time.Time
	// StoppedAt is when the server was removed with its data disk kept,
	// and StoppedVersion the release it ran then.
	StoppedAt      *time.Time
	StoppedVersion string
	// Restarting is true while the order brings its stopped server back,
	// on this same row, from the kept disk.
	Restarting bool
	// ParkDeletePending is true once a checked report said the park is
	// safe and until the server is removed; the sweep keeps trying.
	ParkDeletePending bool
	// SnapshotID is the snapshot that holds the data disk of a stopped
	// server whose disk is archived (VolumeState volumeArchived,
	// disksnapshot.go), "" otherwise; SnapshotUsedGB is the data it holds,
	// and DiskArchivedAt when the disk was deleted, nil before.
	SnapshotID     string
	SnapshotUsedGB float64
	DiskArchivedAt *time.Time
	// RestartStartedAt is when the order's last start of a stopped server
	// began, nil if none did: no snapshot asked for before it holds the
	// disk's data (disksnapshot.go).
	RestartStartedAt *time.Time
}

// How a paid order's last try at creating its droplet ended.
const (
	outcomeUnknown = "unknown"
	outcomeRefused = "refused"
	// outcomeUnknownHeld keeps an earlier unknown try's wait: a later try
	// claimed before any tag lookup had run since it stays unknown, even
	// when that later try itself was refused.
	outcomeUnknownHeld = "unknown_held"
)

// waiting reports whether the order still waits for its server to register.
func (o Order) waiting() bool {
	return o.State == orderCreating || o.State == orderBooting || o.State == orderInstalling
}

const orderColumns = `id, COALESCE(team_id, 0), account_id, name, state, step, reason, COALESCE(token_hash, ''), token_expires_at, droplet_id,
	region, size, image, COALESCE(install_row, ''), created_at, updated_at, COALESCE(failed_at, ''), COALESCE(deleted_at, ''), slug, suspended_at, suspend_reason,
	COALESCE(paid_ref, ''), create_attempts, last_create_outcome, tag_absent_checks, volume_id, volume_name, volume_gb, volume_state,
	COALESCE(volume_detached_at, ''), park_request_id, COALESCE(park_requested_at, ''), COALESCE(park_reported_at, ''), COALESCE(stopped_at, ''),
	stopped_version, restarting, park_delete_pending, snapshot_id, snapshot_used_gb, COALESCE(disk_archived_at, ''),
	COALESCE(restart_started_at, '')`

// optTS is a stored time that may be empty: nil when it is.
func optTS(s string) *time.Time {
	if s == "" {
		return nil
	}
	t := parseTS(s)
	return &t
}

func scanOrder(row rowScanner, extra ...any) (Order, error) {
	var o Order
	var expires, created, updated, failed, deleted, detached, parkRequested, parkReported, stopped, archived, restartStarted string
	var suspended sql.NullInt64
	dest := []any{&o.ID, &o.TeamID, &o.AccountID, &o.Name, &o.State, &o.Step, &o.Reason, &o.TokenHash, &expires, &o.DropletID,
		&o.Region, &o.Size, &o.Image, &o.InstallRow, &created, &updated, &failed, &deleted, &o.Slug, &suspended, &o.SuspendReason,
		&o.PaidRef, &o.CreateAttempts, &o.LastCreateOutcome, &o.TagAbsentChecks, &o.VolumeID, &o.VolumeName, &o.VolumeGB, &o.VolumeState,
		&detached, &o.ParkRequestID, &parkRequested, &parkReported, &stopped, &o.StoppedVersion, &o.Restarting, &o.ParkDeletePending,
		&o.SnapshotID, &o.SnapshotUsedGB, &archived, &restartStarted}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Order{}, ErrNotFound
		}
		return Order{}, err
	}
	o.TokenExpiresAt, o.CreatedAt, o.UpdatedAt = parseTS(expires), parseTS(created), parseTS(updated)
	if failed != "" {
		o.FailedAt = parseTS(failed)
	}
	if deleted != "" {
		o.DeletedAt = parseTS(deleted)
	}
	o.VolumeDetachedAt = optTS(detached)
	o.ParkRequestedAt, o.ParkReportedAt, o.StoppedAt = optTS(parkRequested), optTS(parkReported), optTS(stopped)
	o.DiskArchivedAt, o.RestartStartedAt = optTS(archived), optTS(restartStarted)
	if suspended.Valid {
		at := time.Unix(suspended.Int64, 0).UTC()
		o.SuspendedAt = &at
	}
	return o, nil
}

// CreateOrder stores a new order if every cap still allows it. The counts and
// the insert are one statement, which SQLite runs atomically, so parallel
// orders cannot all see room for one more. The hourly counts come from the
// orders table itself, so a restart resets nothing.
func (s *Store) CreateOrder(o Order, l orderLimits) error {
	if o.TeamID == 0 {
		return errors.New("an order must belong to a team")
	}
	// Every ordered server gets its own address. Orders without one exist
	// only from before that rule; none is made now.
	if o.Slug == "" {
		return errors.New("an order must have a workspace address")
	}
	hourAgo := ts(o.CreatedAt.Add(-time.Hour))
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The address is claimed in the same transaction, so two orders cannot
	// both get it. A released one can be taken again after its hold.
	if err := claimSlug(tx, o); err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO orders (id, team_id, account_id, name, state, token_hash, token_expires_at, region, size, image, created_at, updated_at, slug)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE (SELECT count(*) FROM orders WHERE account_id = ? AND state != 'deleted') < ?
		  AND (SELECT count(*) FROM orders WHERE account_id = ? AND created_at > ?) < ?
		  AND (SELECT count(*) FROM orders WHERE state != 'deleted') < ?
		  AND (SELECT count(*) FROM orders WHERE created_at > ?) < ?`,
		o.ID, o.TeamID, o.AccountID, o.Name, o.State, o.TokenHash, ts(o.TokenExpiresAt), o.Region, o.Size, o.Image, ts(o.CreatedAt), ts(o.CreatedAt), o.Slug,
		o.AccountID, l.perAccountLive,
		o.AccountID, hourAgo, l.perAccountPerHour,
		l.globalLive,
		hourAgo, l.globalPerHour)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return tx.Commit()
	}
	// Refused: nothing was kept, not even the address.
	tx.Rollback()
	// Refused: find which cap, for the message. These reads may race with
	// other orders, which only changes the wording.
	var accLive, accHour, allLive, allHour int
	s.db.QueryRow(`SELECT
		(SELECT count(*) FROM orders WHERE account_id = ? AND state != 'deleted'),
		(SELECT count(*) FROM orders WHERE account_id = ? AND created_at > ?),
		(SELECT count(*) FROM orders WHERE state != 'deleted'),
		(SELECT count(*) FROM orders WHERE created_at > ?)`,
		o.AccountID, o.AccountID, hourAgo, hourAgo).Scan(&accLive, &accHour, &allLive, &allHour)
	switch {
	case accLive >= l.perAccountLive:
		return &errOrderLimit{limitAccountLive}
	case accHour >= l.perAccountPerHour:
		return &errOrderLimit{limitAccountPerHour}
	case allLive >= l.globalLive:
		return &errOrderLimit{limitGlobalLive}
	default:
		return &errOrderLimit{limitGlobalPerHour}
	}
}

// claimSlug claims o's address for o inside tx: errSlugTaken while another
// order holds it, errSlugHeld while a released one is still held.
func claimSlug(tx *sql.Tx, o Order) error {
	// A server added by hand that holds the address for its certificate
	// (acme_linked_slugs) keeps it.
	var linked int
	if err := tx.QueryRow(`SELECT count(*) FROM acme_linked_slugs WHERE slug = ?`, o.Slug).Scan(&linked); err != nil {
		return err
	}
	if linked > 0 {
		return errSlugTaken
	}
	res, err := tx.Exec(`INSERT INTO workspace_slugs (slug, order_id) VALUES (?, ?)
		ON CONFLICT(slug) DO UPDATE SET order_id = excluded.order_id, released_at = NULL, named_at = NULL
		WHERE released_at IS NOT NULL AND released_at <= ?`,
		o.Slug, o.ID, o.CreatedAt.Add(-slugHold).Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	var released *int64
	if err := tx.QueryRow(`SELECT released_at FROM workspace_slugs WHERE slug = ?`, o.Slug).Scan(&released); err != nil {
		return err
	}
	if released == nil {
		return errSlugTaken
	}
	return errSlugHeld
}

// Order loads one of the account's orders. Another account's order is
// ErrNotFound, exactly like one that does not exist.
func (s *Store) Order(accountID int64, id string) (Order, error) {
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE id = ? AND account_id = ?`, id, accountID))
}

// ListOrders returns the account's orders, newest first.
func (s *Store) ListOrders(accountID int64) ([]Order, error) {
	rows, err := s.db.Query(`SELECT `+orderColumns+` FROM orders WHERE account_id = ? ORDER BY created_at DESC, id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// TeamOrders returns teamID's orders that are not deleted, newest first.
func (s *Store) TeamOrders(teamID int64) ([]Order, error) {
	rows, err := s.db.Query(`SELECT `+orderColumns+` FROM orders WHERE team_id = ? AND state != ? ORDER BY created_at DESC, id`, teamID, orderDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// CountLiveOrders is the number of the account's orders that are not deleted.
func (s *Store) CountLiveOrders(accountID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM orders WHERE account_id = ? AND state != ?`, accountID, orderDeleted).Scan(&n)
	return n, err
}

// adminOrder is an order with its account's email, for the admin page and
// the sweeper.
type adminOrder struct {
	Order
	Email string
}

// AllOrders returns every order of every account, newest first. Only the
// admin page and the sweeper use it; no customer page does.
func (s *Store) AllOrders() ([]adminOrder, error) {
	rows, err := s.db.Query(`SELECT ` + orderColumns + `, email FROM
		(SELECT o.*, a.email AS email FROM orders o JOIN accounts a ON a.id = o.account_id)
		ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adminOrder
	for rows.Next() {
		var ao adminOrder
		o, err := scanOrder(rows, &ao.Email)
		if err != nil {
			return nil, err
		}
		ao.Order = o
		out = append(out, ao)
	}
	return out, rows.Err()
}

// AnyOrder loads an order by id whatever its account: for the admin page and
// the sweeper only.
func (s *Store) AnyOrder(id string) (Order, error) {
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE id = ?`, id))
}

// OrderSizeOf is the size slug of the team's ready order whose server is
// the install row installRow; ErrNotFound when the console did not order
// that server.
func (s *Store) OrderSizeOf(teamID int64, installRow string) (string, error) {
	var size string
	err := s.db.QueryRow(`SELECT size FROM orders WHERE team_id = ? AND install_row = ? AND state = ? ORDER BY created_at DESC LIMIT 1`,
		teamID, installRow, orderReady).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return size, err
}

// OrderDropletByInstall is the droplet id of the ready order whose server
// is the install row installRowID; ErrNotFound when the console did not
// order that server or its droplet is not known.
func (s *Store) OrderDropletByInstall(installRowID string) (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT droplet_id FROM orders WHERE install_row = ? AND state = ? AND droplet_id > 0 ORDER BY created_at DESC LIMIT 1`,
		installRowID, orderReady).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// InstallOrdered reports whether the console ordered the server behind
// the install row: a hosted workspace, which we look after, rather than
// one the customer runs.
func (s *Store) InstallOrdered(teamID int64, installRow string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM orders WHERE team_id = ? AND install_row = ? AND state != ?`, teamID, installRow, orderDeleted).Scan(&n)
	return n > 0, err
}

// OrderByTokenHash finds the order a registration token belongs to. It is
// the one customer-facing order lookup without an account id: the token is
// the caller's only credential, and every write that follows is scoped by
// the order's own account id. A paid order's earlier try's token finds the
// order too while its own token is not void; the order then comes back with
// that token's hash and expiry.
func (s *Store) OrderByTokenHash(hash string) (Order, error) {
	if hash == "" {
		return Order{}, ErrNotFound
	}
	o, err := scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE token_hash = ?`, hash))
	if !errors.Is(err, ErrNotFound) {
		return o, err
	}
	var expires string
	if err := s.db.QueryRow(`SELECT t.order_id, t.expires_at FROM order_tokens t JOIN orders o ON o.id = t.order_id
		WHERE t.token_hash = ? AND o.token_hash IS NOT NULL`, hash).Scan(&o.ID, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Order{}, ErrNotFound
		}
		return Order{}, err
	}
	o, err = s.AnyOrder(o.ID)
	if err != nil {
		return Order{}, err
	}
	o.TokenHash, o.TokenExpiresAt = hash, parseTS(expires)
	return o, nil
}

// RecordDroplet stores the droplet id DigitalOcean gave the order, whatever
// state the order is in by now, so a droplet is never unaccounted for.
func (s *Store) RecordDroplet(accountID int64, id string, dropletID int64, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET droplet_id = ?, updated_at = ? WHERE id = ? AND account_id = ?`,
		dropletID, ts(at), id, accountID))
}

// RecordVolume records the order's data disk, with its server.
func (s *Store) RecordVolume(id, volumeID, name string, gb int) error {
	return oneRow(s.db.Exec(`UPDATE orders SET volume_id = ?, volume_name = ?, volume_gb = ?, volume_state = ?, volume_detached_at = NULL
		WHERE id = ?`, volumeID, name, gb, volumeWithServer, id))
}

// KeepVolume records that the order's server is gone and its data disk is
// kept, detached since at. ErrNotFound when it has no disk with a server.
func (s *Store) KeepVolume(id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET volume_state = ?, volume_detached_at = ? WHERE id = ? AND volume_id != '' AND volume_state = ?`,
		volumeKept, ts(at), id, volumeWithServer))
}

// TeamKeptVolume is the order whose data disk the team's newest kept one in
// region is, other than order except, and of workspace address slug unless
// slug is "". ErrNotFound when there is none.
func (s *Store) TeamKeptVolume(teamID int64, region, slug, except string) (Order, error) {
	// A stopped server's disk is kept for that server to start again on:
	// no other order takes it.
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE team_id = ? AND region = ? AND volume_state = ? AND id != ?
		AND (? = '' OR slug = ?) AND state NOT IN (?, ?)
		ORDER BY volume_detached_at DESC, id LIMIT 1`, teamID, region, volumeKept, except, slug, slug, orderStopping, orderStopped))
}

// MoveVolume gives the kept data disk of order from to order to. ErrNotFound
// when it is no longer kept (another order took it first). A non-nil
// recoveryKey (sealed for order to) replaces to's recovery key in the same
// step, so the disk and the key that opens its setup record move together.
func (s *Store) MoveVolume(from, to, volumeID, name string, gb int, recoveryKey []byte) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := oneRow(tx.Exec(`UPDATE orders SET volume_state = ? WHERE id = ? AND volume_state = ? AND volume_id = ?`,
		volumeMoved, from, volumeKept, volumeID)); err != nil {
		return err
	}
	if err := oneRow(tx.Exec(`UPDATE orders SET volume_id = ?, volume_name = ?, volume_gb = ?, volume_state = ?, volume_detached_at = NULL
		WHERE id = ?`, volumeID, name, gb, volumeWithServer, to)); err != nil {
		return err
	}
	if recoveryKey != nil {
		if err := oneRow(tx.Exec(`UPDATE orders SET recovery_key = ? WHERE id = ?`, recoveryKey, to)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StartBooting moves an order that DigitalOcean created from creating to
// booting. ErrNotFound when it is no longer creating (deleted meanwhile).
func (s *Store) StartBooting(accountID int64, id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, updated_at = ? WHERE id = ? AND account_id = ? AND state = ?`,
		orderBooting, ts(at), id, accountID, orderCreating))
}

// FailOrder marks a waiting order failed with a plain reason and voids its
// registration tokens (every try's).
func (s *Store) FailOrder(accountID int64, id, reason string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := oneRow(tx.Exec(`UPDATE orders SET state = ?, reason = ?, token_hash = NULL, updated_at = ?, failed_at = ?
		WHERE id = ? AND account_id = ? AND state IN (?, ?, ?)`,
		orderFailed, reason, ts(at), ts(at), id, accountID, orderCreating, orderBooting, orderInstalling)); err != nil {
		return err
	}
	// Every try's token goes with the order's own.
	if _, err := tx.Exec(`DELETE FROM order_tokens WHERE order_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// OrderProgress records the step a waiting order's server reported.
func (s *Store) OrderProgress(accountID int64, id, step, state string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET step = ?, state = ?, updated_at = ?
		WHERE id = ? AND account_id = ? AND state IN (?, ?)`,
		step, state, ts(at), id, accountID, orderBooting, orderInstalling))
}

// CompleteOrder burns the registration token, stores the install in the
// order's team (added by the order's account) and marks the order ready, in
// one transaction. The token is checked again inside it, so two racing
// registrations cannot both win.
func (s *Store) CompleteOrder(accountID int64, id, tokenHash string, in Install, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The token is the order's own, or a paid order's earlier try's while
	// the order's own is not void. Every one of them is void after.
	res, err := tx.Exec(`UPDATE orders SET token_hash = NULL, state = ?, step = '', updated_at = ?
		WHERE id = ? AND account_id = ? AND token_hash IS NOT NULL AND state IN (?, ?)
		  AND (token_hash = ? OR EXISTS (SELECT 1 FROM order_tokens t WHERE t.order_id = orders.id AND t.token_hash = ?))`,
		orderReady, ts(at), id, accountID, orderBooting, orderInstalling, tokenHash, tokenHash)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrOrderNotWaiting
	}
	if _, err := tx.Exec(`DELETE FROM order_tokens WHERE order_id = ?`, id); err != nil {
		return err
	}
	if in.AccountID != accountID {
		return errors.New("an ordered server's install must belong to the order's account")
	}
	if err := tx.QueryRow(`SELECT COALESCE(team_id, 0) FROM orders WHERE id = ?`, id).Scan(&in.TeamID); err != nil {
		return err
	}
	if err := insertInstall(tx, in); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE orders SET install_row = ? WHERE id = ? AND account_id = ?`, in.ID, id, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkOrderDeleting records a delete asked for while the droplet is still
// being created, and voids the token.
func (s *Store) MarkOrderDeleting(accountID int64, id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, token_hash = NULL, updated_at = ? WHERE id = ? AND account_id = ? AND state = ?`,
		orderDeleting, ts(at), id, accountID, orderCreating))
}

// DeleteOrder marks one of the account's orders deleted, voids its tokens
// (every try's) and removes the install it registered, in one transaction. The row stays, for
// billing. reason, when not empty, replaces the order's reason.
func (s *Store) DeleteOrder(accountID int64, id, reason string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var installRow sql.NullString
	err = tx.QueryRow(`SELECT install_row FROM orders WHERE id = ? AND account_id = ? AND state != ?`, id, accountID, orderDeleted).Scan(&installRow)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if installRow.Valid && installRow.String != "" {
		if _, err := tx.Exec(`DELETE FROM installs WHERE id = ? AND team_id = (SELECT team_id FROM orders WHERE id = ?)`, installRow.String, id); err != nil {
			return err
		}
		if err := forgetACME(tx, installRow.String); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE orders SET state = ?, token_hash = NULL, install_row = NULL, step = '',
		reason = CASE WHEN ? = '' THEN reason ELSE ? END, updated_at = ?, deleted_at = ?
		WHERE id = ? AND account_id = ?`, orderDeleted, reason, reason, ts(at), ts(at), id, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM order_tokens WHERE order_id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// --- paid orders ---

// LiveOrderRoom says whether the account and the console have room for one
// more server: "" when they do, otherwise the cap that is full
// (limitAccountLive or limitGlobalLive). The order exceptID, the paid order
// being created, is left out of the counts, so it never takes its own
// place; checkout passes "". The per-hour caps are not checked: a paid
// order skips them. The check and the create that follows are not one
// statement, so two paid orders at once can pass one server over a cap:
// these caps guard cost, not safety.
func (s *Store) LiveOrderRoom(accountID int64, l orderLimits, exceptID string) (which string, err error) {
	var accLive, allLive int
	err = s.db.QueryRow(`SELECT
		(SELECT count(*) FROM orders WHERE account_id = ? AND state != 'deleted' AND id != ?),
		(SELECT count(*) FROM orders WHERE state != 'deleted' AND id != ?)`,
		accountID, exceptID, exceptID).Scan(&accLive, &allLive)
	switch {
	case err != nil:
		return "", err
	case accLive >= l.perAccountLive:
		return limitAccountLive, nil
	case allLive >= l.globalLive:
		return limitGlobalLive, nil
	}
	return "", nil
}

// OrderByPaidRef is the order paid with the Checkout session ref.
func (s *Store) OrderByPaidRef(ref string) (Order, error) {
	if ref == "" {
		return Order{}, ErrNotFound
	}
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE paid_ref = ?`, ref))
}

// CreatePaidOrder stores the paid order o, in state creating with no token
// (each create attempt makes one), and claims its address like CreateOrder.
// No cap is checked here: the live caps are checked before each create
// attempt, and a paid order skips the per-hour caps. When an order with the
// same PaidRef is already stored, nothing is written and that order comes
// back instead: one server per payment.
func (s *Store) CreatePaidOrder(o Order) (Order, error) {
	if o.TeamID == 0 {
		return Order{}, errors.New("an order must belong to a team")
	}
	if o.Slug == "" {
		return Order{}, errors.New("an order must have a workspace address")
	}
	if o.PaidRef == "" {
		return Order{}, errors.New("a paid order must carry its payment")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Order{}, err
	}
	defer tx.Rollback()
	if err := claimSlug(tx, o); err != nil {
		return Order{}, err
	}
	res, err := tx.Exec(`INSERT INTO orders (id, team_id, account_id, name, state, token_hash, token_expires_at, region, size, image, created_at, updated_at, slug, paid_ref)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(paid_ref) WHERE paid_ref IS NOT NULL DO NOTHING`,
		o.ID, o.TeamID, o.AccountID, o.Name, orderCreating, o.TokenHash, ts(o.TokenExpiresAt), o.Region, o.Size, o.Image,
		ts(o.CreatedAt), ts(o.CreatedAt), o.Slug, o.PaidRef)
	if err != nil {
		return Order{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		// Another call stored this payment's order first. Its address claim
		// is rolled back with the rest.
		tx.Rollback()
		return s.OrderByPaidRef(o.PaidRef)
	}
	if err := tx.Commit(); err != nil {
		return Order{}, err
	}
	return s.AnyOrder(o.ID)
}

// NoteCreateAttempt claims the next try at creating the paid order id's
// droplet: it counts the try, stores the new registration token's hash and
// expiry (kept beside every earlier try's, so whichever try's droplet comes
// up can register), marks the outcome unknown until the try says otherwise
// (a crash after the claim stays unknown; outcomeUnknownHeld when the last
// try was unknown and no tag lookup has run since it, so that try's wait
// survives this one), and returns the new count. Only
// the caller that read the order with attempts tries can win it, and only
// while the order is creating with no droplet; every other caller gets
// ErrNotFound and must not create anything.
func (s *Store) NoteCreateAttempt(id string, attempts int, tokenHash string, expires, at time.Time) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	err = oneRow(tx.Exec(`UPDATE orders SET create_attempts = create_attempts + 1, token_hash = ?, token_expires_at = ?, updated_at = ?,
			last_create_outcome = CASE WHEN last_create_outcome IN (?, ?) AND tag_absent_checks = 0 THEN ? ELSE ? END,
			tag_absent_checks = 0
		WHERE id = ? AND create_attempts = ? AND droplet_id = 0 AND state = ? AND paid_ref IS NOT NULL`,
		tokenHash, ts(expires), ts(at), outcomeUnknown, outcomeUnknownHeld, outcomeUnknownHeld, outcomeUnknown,
		id, attempts, orderCreating))
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO order_tokens (token_hash, order_id, expires_at) VALUES (?, ?, ?)`, tokenHash, id, ts(expires)); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return attempts + 1, nil
}

// NoteCreateRefused records that the paid order id's last try made nothing
// (DigitalOcean refused it, or it was never sent). A held try keeps
// outcomeUnknownHeld: an earlier try's droplet may still show up, so its
// wait goes on. recorded is false when the outcome stays unknown.
func (s *Store) NoteCreateRefused(id string) (recorded bool, err error) {
	res, err := s.db.Exec(`UPDATE orders SET last_create_outcome = ? WHERE id = ? AND state = ? AND droplet_id = 0 AND last_create_outcome = ?`,
		outcomeRefused, id, orderCreating, outcomeUnknown)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// NoteTagAbsent counts a sweep that found no droplet with the paid order
// id's tag since its last try, and returns the count.
func (s *Store) NoteTagAbsent(id string) (int, error) {
	var n int
	err := s.db.QueryRow(`UPDATE orders SET tag_absent_checks = tag_absent_checks + 1 WHERE id = ? RETURNING tag_absent_checks`, id).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return n, err
}

// PaidOrdersToCreate are the paid orders whose droplet is still to be
// created: creating, with no droplet recorded. Oldest first.
func (s *Store) PaidOrdersToCreate() ([]Order, error) {
	return s.paidOrders(`state = ? AND droplet_id = 0`, orderCreating)
}

// WaitingPaidOrders are the paid orders still waiting for their server.
func (s *Store) WaitingPaidOrders() ([]Order, error) {
	return s.paidOrders(`state IN (?, ?, ?)`, orderCreating, orderBooting, orderInstalling)
}

// A paid order that restarts its stopped server is not one of them: its
// start makes its own droplet (stopstart.go) and is never retried here.
func (s *Store) paidOrders(where string, args ...any) ([]Order, error) {
	rows, err := s.db.Query(`SELECT `+orderColumns+` FROM orders WHERE paid_ref IS NOT NULL AND restarting = 0 AND `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// --- orphan droplets ---

// orphan is a droplet with an order tag and no live order behind it.
type orphan struct {
	DropletID int64
	Tag       string
	FirstSeen time.Time
}

// NoteOrphan records a droplet first seen as an orphan now; a droplet already
// recorded keeps its first time. It returns the recorded row.
func (s *Store) NoteOrphan(dropletID int64, tag string, at time.Time) (orphan, error) {
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO orphan_droplets (droplet_id, tag, first_seen_at) VALUES (?, ?, ?)`, dropletID, tag, ts(at)); err != nil {
		return orphan{}, err
	}
	o := orphan{DropletID: dropletID}
	var first string
	err := s.db.QueryRow(`SELECT tag, first_seen_at FROM orphan_droplets WHERE droplet_id = ?`, dropletID).Scan(&o.Tag, &first)
	o.FirstSeen = parseTS(first)
	return o, err
}

// ListOrphans returns every recorded orphan droplet.
func (s *Store) ListOrphans() ([]orphan, error) {
	rows, err := s.db.Query(`SELECT droplet_id, tag, first_seen_at FROM orphan_droplets ORDER BY first_seen_at, droplet_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orphan
	for rows.Next() {
		var o orphan
		var first string
		if err := rows.Scan(&o.DropletID, &o.Tag, &first); err != nil {
			return nil, err
		}
		o.FirstSeen = parseTS(first)
		out = append(out, o)
	}
	return out, rows.Err()
}

// ForgetOrphans removes every recorded orphan not in keep.
func (s *Store) ForgetOrphans(keep map[int64]bool) error {
	all, err := s.ListOrphans()
	if err != nil {
		return err
	}
	for _, o := range all {
		if !keep[o.DropletID] {
			if _, err := s.db.Exec(`DELETE FROM orphan_droplets WHERE droplet_id = ?`, o.DropletID); err != nil {
				return err
			}
		}
	}
	return nil
}

// oneRow turns an UPDATE's result into ErrNotFound unless exactly one row
// changed.
func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}
