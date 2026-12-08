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
