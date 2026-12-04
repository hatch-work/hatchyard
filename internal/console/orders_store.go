package console

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Order states.
const (
	orderCreating   = "creating"
	orderBooting    = "booting"
	orderInstalling = "installing"
	orderReady      = "ready"
	orderFailed     = "failed"
	orderDeleted    = "deleted"
)

// ErrOrderNotWaiting is a registration or progress report for an order that
// is no longer waiting for its server (ready, failed or deleted).
var ErrOrderNotWaiting = errors.New("that order is not waiting for its server")

// Order is one server ordered from the console, as stored. TokenHash is empty
// once the registration token was used or voided.
type Order struct {
	ID             string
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
	CreatedAt      time.Time
	UpdatedAt      time.Time
	DeletedAt      time.Time
}

// waiting reports whether the order still waits for its server to register.
func (o Order) waiting() bool {
	return o.State == orderCreating || o.State == orderBooting || o.State == orderInstalling
}

const orderColumns = `id, account_id, name, state, step, reason, COALESCE(token_hash, ''), token_expires_at, droplet_id,
	region, size, image, COALESCE(install_row, ''), created_at, updated_at, COALESCE(deleted_at, '')`

func scanOrder(row rowScanner) (Order, error) {
	var o Order
	var expires, created, updated, deleted string
	if err := row.Scan(&o.ID, &o.AccountID, &o.Name, &o.State, &o.Step, &o.Reason, &o.TokenHash, &expires, &o.DropletID,
		&o.Region, &o.Size, &o.Image, &o.InstallRow, &created, &updated, &deleted); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Order{}, ErrNotFound
		}
		return Order{}, err
	}
	o.TokenExpiresAt, o.CreatedAt, o.UpdatedAt = parseTS(expires), parseTS(created), parseTS(updated)
	if deleted != "" {
		o.DeletedAt = parseTS(deleted)
	}
	return o, nil
}

// CreateOrder stores a new order.
func (s *Store) CreateOrder(o Order) error {
	_, err := s.db.Exec(`INSERT INTO orders (id, account_id, name, state, token_hash, token_expires_at, region, size, image, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.ID, o.AccountID, o.Name, o.State, o.TokenHash, ts(o.TokenExpiresAt), o.Region, o.Size, o.Image, ts(o.CreatedAt), ts(o.CreatedAt))
	return err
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

// CountLiveOrders is the number of the account's orders that are not deleted.
func (s *Store) CountLiveOrders(accountID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM orders WHERE account_id = ? AND state != ?`, accountID, orderDeleted).Scan(&n)
	return n, err
}

// OrderByTokenHash finds the order a registration token belongs to. It is
// the one order lookup without an account id: the token is the caller's only
// credential, and every write that follows is scoped by the order's own
// account id.
func (s *Store) OrderByTokenHash(hash string) (Order, error) {
	if hash == "" {
		return Order{}, ErrNotFound
	}
	return scanOrder(s.db.QueryRow(`SELECT `+orderColumns+` FROM orders WHERE token_hash = ?`, hash))
}

// SetOrderDroplet records the droplet DigitalOcean created for the order and
// moves it to booting.
func (s *Store) SetOrderDroplet(accountID int64, id string, dropletID int64, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET droplet_id = ?, state = ?, updated_at = ? WHERE id = ? AND account_id = ? AND state = ?`,
		dropletID, orderBooting, ts(at), id, accountID, orderCreating))
}

// FailOrder marks a waiting order failed with a plain reason and voids its
// registration token.
func (s *Store) FailOrder(accountID int64, id, reason string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET state = ?, reason = ?, token_hash = NULL, updated_at = ?
		WHERE id = ? AND account_id = ? AND state IN (?, ?, ?)`,
		orderFailed, reason, ts(at), id, accountID, orderCreating, orderBooting, orderInstalling))
}

// OrderProgress records the step a waiting order's server reported.
func (s *Store) OrderProgress(accountID int64, id, step, state string, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET step = ?, state = ?, updated_at = ?
		WHERE id = ? AND account_id = ? AND state IN (?, ?)`,
		step, state, ts(at), id, accountID, orderBooting, orderInstalling))
}

// CompleteOrder burns the registration token, stores the install under the
// order's account and marks the order ready, in one transaction. The token
// is checked again inside it, so two racing registrations cannot both win.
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
	if _, err := tx.Exec(`INSERT INTO installs (`+installColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.ID, in.AccountID, in.Name, in.URL, in.InstallID, in.SealedKey, ts(in.CreatedAt)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return ErrInstallTaken
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE orders SET install_row = ? WHERE id = ? AND account_id = ?`, in.ID, id, accountID); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteOrder marks one of the account's orders deleted, voids its token and
// removes the install it registered, in one transaction. The row stays, for
// billing.
func (s *Store) DeleteOrder(accountID int64, id string, at time.Time) error {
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
		if _, err := tx.Exec(`DELETE FROM installs WHERE id = ? AND account_id = ?`, installRow.String, accountID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE orders SET state = ?, token_hash = NULL, install_row = NULL, step = '', updated_at = ?, deleted_at = ?
		WHERE id = ? AND account_id = ?`, orderDeleted, ts(at), ts(at), id, accountID); err != nil {
		return err
	}
	return tx.Commit()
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
