package console

import (
	"database/sql"
	"time"
)

// diskArchiveMigration keeps a stopped server's data disk as a snapshot
// (disksnapshot.go). On orders: snapshot_id is the snapshot that holds an
// archived disk (volume_state 'archived', volume_id ”), snapshot_used_gb
// the data it holds, and disk_archived_at when the disk was deleted.
// order_snapshots are every snapshot the console asked for and has not
// deleted, so a sweep that crashed never asks twice and none is forgotten:
// volume_id and volume_gb are the disk it was taken of, done_at when it
// was found finished (NULL before), used_gb the data it holds, and
// spare_since when its server ran again from a disk (NULL before): from
// then it is a spare copy, deleted after a while.
const diskArchiveMigration = `
ALTER TABLE orders ADD COLUMN snapshot_id TEXT NOT NULL DEFAULT '';
ALTER TABLE orders ADD COLUMN snapshot_used_gb REAL NOT NULL DEFAULT 0;
ALTER TABLE orders ADD COLUMN disk_archived_at TEXT;
CREATE TABLE order_snapshots (
  id           TEXT PRIMARY KEY,
  order_id     TEXT NOT NULL REFERENCES orders(id),
  name         TEXT NOT NULL,
  volume_id    TEXT NOT NULL,
  volume_gb    INTEGER NOT NULL,
  requested_at TEXT NOT NULL,
  done_at      TEXT,
  used_gb      REAL NOT NULL DEFAULT 0,
  spare_since  TEXT
);
CREATE INDEX order_snapshots_order ON order_snapshots(order_id, requested_at);
`

// orderSnapshot is one row of order_snapshots.
type orderSnapshot struct {
	ID          string
	OrderID     string
	Name        string
	VolumeID    string
	VolumeGB    int
	RequestedAt time.Time
	DoneAt      *time.Time
	UsedGB      float64
	SpareSince  *time.Time
}

// AddOrderSnapshot records a snapshot the console asked for. A snapshot
// recorded already is left as it is.
func (s *Store) AddOrderSnapshot(sn orderSnapshot) error {
	_, err := s.db.Exec(`INSERT INTO order_snapshots (id, order_id, name, volume_id, volume_gb, requested_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO NOTHING`, sn.ID, sn.OrderID, sn.Name, sn.VolumeID, sn.VolumeGB, ts(sn.RequestedAt))
	return err
}

const orderSnapshotColumns = `id, order_id, name, volume_id, volume_gb, requested_at, COALESCE(done_at, ''), used_gb, COALESCE(spare_since, '')`

// OrderSnapshots are the order's recorded snapshots, oldest first.
func (s *Store) OrderSnapshots(orderID string) ([]orderSnapshot, error) {
	return s.orderSnapshots(`SELECT `+orderSnapshotColumns+` FROM order_snapshots WHERE order_id = ? ORDER BY requested_at, rowid`, orderID)
}

// AllOrderSnapshots are every recorded snapshot, by order, oldest first.
func (s *Store) AllOrderSnapshots() (map[string][]orderSnapshot, error) {
	all, err := s.orderSnapshots(`SELECT ` + orderSnapshotColumns + ` FROM order_snapshots ORDER BY requested_at, rowid`)
	if err != nil {
		return nil, err
	}
	out := map[string][]orderSnapshot{}
	for _, sn := range all {
		out[sn.OrderID] = append(out[sn.OrderID], sn)
	}
	return out, nil
}

func (s *Store) orderSnapshots(q string, args ...any) ([]orderSnapshot, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []orderSnapshot
	for rows.Next() {
		var sn orderSnapshot
		var requested, done, spare string
		if err := rows.Scan(&sn.ID, &sn.OrderID, &sn.Name, &sn.VolumeID, &sn.VolumeGB, &requested, &done, &sn.UsedGB, &spare); err != nil {
			return nil, err
		}
		sn.RequestedAt, sn.DoneAt, sn.SpareSince = parseTS(requested), optTS(done), optTS(spare)
		out = append(out, sn)
	}
	return out, rows.Err()
}

// OrdersWithSnapshots are the ids of the orders that have a recorded
// snapshot.
func (s *Store) OrdersWithSnapshots() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT DISTINCT order_id FROM order_snapshots`)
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

// SnapshotDone records that snapshot id is finished, holding usedGB.
func (s *Store) SnapshotDone(id string, usedGB float64, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE order_snapshots SET done_at = ?, used_gb = ? WHERE id = ? AND done_at IS NULL`, ts(at), usedGB, id))
}

// SnapshotNotDone clears the done mark of snapshot id: it no longer reads
// as finished, so its disk is kept until it does again.
func (s *Store) SnapshotNotDone(id string) error {
	return oneRow(s.db.Exec(`UPDATE order_snapshots SET done_at = NULL, used_gb = 0 WHERE id = ? AND done_at IS NOT NULL`, id))
}

// ForgetOrderSnapshot removes snapshot id's row, once DigitalOcean no
// longer has it. The snapshot an archived disk is in is never forgotten.
func (s *Store) ForgetOrderSnapshot(id string) error {
	return oneRow(s.db.Exec(`DELETE FROM order_snapshots WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM orders WHERE snapshot_id = order_snapshots.id AND volume_state = ?)`, id, volumeArchived))
}

// ArchiveDisk records that the stopped order id's kept disk volumeID is
// deleted and its data is in the finished snapshot snapshotID: the disk is
// archived. The disk's name and size stay, for Start to make it again.
// ErrNotFound when the order is no longer stopped with that disk kept. The
// order's updated_at stays: it dates the stop (stoppedListGrace).
func (s *Store) ArchiveDisk(id, volumeID, snapshotID string, usedGB float64, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET volume_state = ?, volume_id = '', snapshot_id = ?, snapshot_used_gb = ?, disk_archived_at = ?
		WHERE id = ? AND state = ? AND restarting = 0 AND volume_state = ? AND volume_id = ?
		AND EXISTS (SELECT 1 FROM order_snapshots WHERE id = ? AND order_id = ? AND done_at IS NOT NULL)`,
		volumeArchived, snapshotID, usedGB, ts(at), id, orderStopped, volumeKept, volumeID, snapshotID, id))
}

// RestoreDisk records the disk volumeID of gb GB that Start made again from
// the archived order id's snapshot: it is kept, detached, until the new
// server takes it. The snapshot stays recorded, as a spare copy.
// ErrNotFound when the order is no longer stopped with its disk archived.
func (s *Store) RestoreDisk(id, volumeID string, gb int, at time.Time) error {
	return oneRow(s.db.Exec(`UPDATE orders SET volume_state = ?, volume_id = ?, volume_gb = ?, volume_detached_at = ?, snapshot_id = '', snapshot_used_gb = 0,
		disk_archived_at = NULL, updated_at = ?
		WHERE id = ? AND state = ? AND restarting = 0 AND volume_state = ?`,
		volumeKept, volumeID, gb, ts(at), ts(at), id, orderStopped, volumeArchived))
}

// markSnapshotsSpare records, in tx, that the order's server runs again,
// so every snapshot of it is a spare copy from at.
func markSnapshotsSpare(tx *sql.Tx, orderID string, at time.Time) error {
	_, err := tx.Exec(`UPDATE order_snapshots SET spare_since = ? WHERE order_id = ? AND spare_since IS NULL`, ts(at), orderID)
	return err
}
