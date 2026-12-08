package console

import "time"

// slugHold is how long a deleted workspace's address stays unused.
const slugHold = 30 * 24 * time.Hour

// ReleaseSlug marks the order's address as given up at at. Nobody can take it
// again for 30 days. An order with no address is not an error.
func (s *Store) ReleaseSlug(orderID string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE workspace_slugs SET released_at = ? WHERE order_id = ? AND released_at IS NULL`, at.Unix(), orderID)
	return err
}

// AddDNSRecord stores the id of a record the console just made for the
// order. Records are only ever deleted by an id stored here.
func (s *Store) AddDNSRecord(orderID string, r DNSRecord, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO dns_records (record_id, order_id, name, type, created_at) VALUES (?, ?, ?, ?, ?)`,
		r.ID, orderID, r.Name, r.Type, at.Unix())
	return err
}

// DNSRecords returns the order's stored records: id, type and name.
func (s *Store) DNSRecords(orderID string) ([]DNSRecord, error) {
	rows, err := s.db.Query(`SELECT record_id, type, name FROM dns_records WHERE order_id = ? ORDER BY created_at, record_id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DNSRecord
	for rows.Next() {
		var r DNSRecord
		if err := rows.Scan(&r.ID, &r.Type, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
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
