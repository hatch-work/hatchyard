package console

import (
	"database/sql"
	"errors"
	"time"
)

// slugHold is how long a deleted workspace's address stays unused.
const slugHold = 30 * 24 * time.Hour

// ReleaseSlug marks the order's address as given up at at. Nobody can take it
// again for 30 days. An address that was never named (no record was ever
// made for it, so no link can point at it) is freed at once. An order with
// no address is not an error.
func (s *Store) ReleaseSlug(orderID string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM workspace_slugs WHERE order_id = ? AND released_at IS NULL AND named_at IS NULL`, orderID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE workspace_slugs SET released_at = ? WHERE order_id = ? AND released_at IS NULL`, at.Unix(), orderID); err != nil {
		return err
	}
	return tx.Commit()
}

// AddDNSRecord stores the id and domain of a record the console just made
// for the order, and marks the order's address as named. Records are only
// ever deleted by an id stored here, under the domain stored with it.
func (s *Store) AddDNSRecord(orderID string, r DNSRecord, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO dns_records (record_id, order_id, name, type, domain, created_at, app, data) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, orderID, r.Name, r.Type, r.Domain, at.Unix(), r.App, r.Data); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE workspace_slugs SET named_at = ? WHERE order_id = ? AND named_at IS NULL`, at.Unix(), orderID); err != nil {
		return err
	}
	return tx.Commit()
}

// DNSRecords returns the order's stored records: id, type, name, domain,
// app and data (data is "" for a record stored before it was kept).
func (s *Store) DNSRecords(orderID string) ([]DNSRecord, error) {
	rows, err := s.db.Query(`SELECT record_id, type, name, domain, app, data FROM dns_records WHERE order_id = ? ORDER BY created_at, record_id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DNSRecord
	for rows.Next() {
		var r DNSRecord
		if err := rows.Scan(&r.ID, &r.Type, &r.Name, &r.Domain, &r.App, &r.Data); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// namedOrder is a ready order whose workspace the console names: it has
// its own stored records (privnames.go).
type namedOrder struct {
	ID, Slug, InstallRow string
	TeamID               int64
}

// namedOrderWhere picks ready orders with a slug, a console install row and
// at least one stored workspace record.
const namedOrderWhere = `o.state = ? AND o.slug != '' AND COALESCE(o.install_row, '') != ''
	AND EXISTS (SELECT 1 FROM dns_records d WHERE d.order_id = o.id AND d.app = '')`

// namedOrders are every named workspace's orders.
func (s *Store) namedOrders() ([]namedOrder, error) {
	rows, err := s.db.Query(`SELECT o.id, o.slug, o.install_row, o.team_id FROM orders o WHERE `+namedOrderWhere+` ORDER BY o.id`, orderReady)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []namedOrder
	for rows.Next() {
		var o namedOrder
		if err := rows.Scan(&o.ID, &o.Slug, &o.InstallRow, &o.TeamID); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// namedOrderOf is the named order whose server is install row row;
// ErrNotFound when there is none.
func (s *Store) namedOrderOf(row string) (namedOrder, error) {
	var o namedOrder
	err := s.db.QueryRow(`SELECT o.id, o.slug, o.install_row, o.team_id FROM orders o WHERE o.install_row = ? AND `+namedOrderWhere+` ORDER BY o.created_at DESC LIMIT 1`,
		row, orderReady).Scan(&o.ID, &o.Slug, &o.InstallRow, &o.TeamID)
	if errors.Is(err, sql.ErrNoRows) {
		return namedOrder{}, ErrNotFound
	}
	return o, err
}

// RemoveDNSRecord forgets a record once it is deleted.
func (s *Store) RemoveDNSRecord(recordID int64) error {
	_, err := s.db.Exec(`DELETE FROM dns_records WHERE record_id = ?`, recordID)
	return err
}

// OrphanDNSOrders returns the ids of orders that still have stored records
// but are deleted or no longer exist.
func (s *Store) OrphanDNSOrders() ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT d.order_id FROM dns_records d LEFT JOIN orders o ON o.id = d.order_id
		WHERE o.id IS NULL OR o.state = ? ORDER BY d.order_id`, orderDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SuspendOrder marks a ready workspace with an address as suspended. Any
// other order is ErrNotFound, so a workspace is never suspended twice.
func (s *Store) SuspendOrder(id, reason string, at time.Time) error {
	res, err := s.db.Exec(`UPDATE orders SET suspended_at = ?, suspend_reason = ?, updated_at = ?
		WHERE id = ? AND state = ? AND slug != '' AND suspended_at IS NULL`, at.Unix(), reason, ts(at), id, orderReady)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// RestoreOrder clears a suspension. An order that is not suspended is
// ErrNotFound.
func (s *Store) RestoreOrder(id string) error {
	res, err := s.db.Exec(`UPDATE orders SET suspended_at = NULL, suspend_reason = '' WHERE id = ? AND suspended_at IS NOT NULL`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrNotFound
	}
	return nil
}

// InstallSuspended reports whether the install row belongs to a suspended
// workspace.
func (s *Store) InstallSuspended(installRowID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM orders WHERE install_row = ? AND suspended_at IS NOT NULL AND state != ?`, installRowID, orderDeleted).Scan(&n)
	return n > 0, err
}
