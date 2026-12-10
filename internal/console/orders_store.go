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
}

// waiting reports whether the order still waits for its server to register.
func (o Order) waiting() bool {
	return o.State == orderCreating || o.State == orderBooting || o.State == orderInstalling
}

const orderColumns = `id, COALESCE(team_id, 0), account_id, name, state, step, reason, COALESCE(token_hash, ''), token_expires_at, droplet_id,
	region, size, image, COALESCE(install_row, ''), created_at, updated_at, COALESCE(failed_at, ''), COALESCE(deleted_at, ''), slug, suspended_at, suspend_reason`

func scanOrder(row rowScanner, extra ...any) (Order, error) {
	var o Order
	var expires, created, updated, failed, deleted string
	var suspended sql.NullInt64
	dest := []any{&o.ID, &o.TeamID, &o.AccountID, &o.Name, &o.State, &o.Step, &o.Reason, &o.TokenHash, &expires, &o.DropletID,
		&o.Region, &o.Size, &o.Image, &o.InstallRow, &created, &updated, &failed, &deleted, &o.Slug, &suspended, &o.SuspendReason}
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
	if o.Slug != "" {
		res, err := tx.Exec(`INSERT INTO workspace_slugs (slug, order_id) VALUES (?, ?)
			ON CONFLICT(slug) DO UPDATE SET order_id = excluded.order_id, released_at = NULL, named_at = NULL
			WHERE released_at IS NOT NULL AND released_at <= ?`,
			o.Slug, o.ID, o.CreatedAt.Add(-slugHold).Unix())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			var released *int64
			if err := tx.QueryRow(`SELECT released_at FROM workspace_slugs WHERE slug = ?`, o.Slug).Scan(&released); err != nil {
				return err
			}
			if released == nil {
				return errSlugTaken
			}
			return errSlugHeld
		}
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
// the order's own account id.
func (s *Store) OrderByTokenHash(hash string) (Order, error) {
	if hash == "" {
		return Order{}, ErrNotFound
	}
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE token_hash = ?`, hash))
}

// RecordDroplet stores the droplet id DigitalOcean gave the order, whatever
// state the order is in by now, so a droplet is never unaccounted for.
func (s *Store) RecordDroplet(accountID int64, id string, dropletID int64, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET droplet_id = ?, updated_at = ? WHERE id = ? AND account_id = ?`,
		dropletID, ts(at), id, accountID))
}

// StartBooting moves an order that DigitalOcean created from creating to
// booting. ErrNotFound when it is no longer creating (deleted meanwhile).
func (s *Store) StartBooting(accountID int64, id string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, updated_at = ? WHERE id = ? AND account_id = ? AND state = ?`,
		orderBooting, ts(at), id, accountID, orderCreating))
}

// FailOrder marks a waiting order failed with a plain reason and voids its
// registration token.
func (s *Store) FailOrder(accountID int64, id, reason string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, reason = ?, token_hash = NULL, updated_at = ?, failed_at = ?
		WHERE id = ? AND account_id = ? AND state IN (?, ?, ?)`,
		orderFailed, reason, ts(at), ts(at), id, accountID, orderCreating, orderBooting, orderInstalling))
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
	res, err := tx.Exec(`UPDATE orders SET token_hash = NULL, state = ?, step = '', updated_at = ?
		WHERE id = ? AND account_id = ? AND token_hash = ? AND state IN (?, ?)`,
		orderReady, ts(at), id, accountID, tokenHash, orderBooting, orderInstalling)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrOrderNotWaiting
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

// DeleteOrder marks one of the account's orders deleted, voids its token and
// removes the install it registered, in one transaction. The row stays, for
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
	}
	if _, err := tx.Exec(`UPDATE orders SET state = ?, token_hash = NULL, install_row = NULL, step = '',
		reason = CASE WHEN ? = '' THEN reason ELSE ? END, updated_at = ?, deleted_at = ?
		WHERE id = ? AND account_id = ?`, orderDeleted, reason, reason, ts(at), ts(at), id, accountID); err != nil {
		return err
	}
	return tx.Commit()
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
