package store

import (
	"context"
	"database/sql"
)

// AppTrafficDay is one app's traffic on one UTC day (2006-01-02): bytes
// in and out at the front door, and requests.
type AppTrafficDay struct {
	AppID, Day                  string
	BytesIn, BytesOut, Requests int64
}

// AppTrafficSum is an app's traffic from a day on: its sums, and First,
// the first day held ("" when none is).
type AppTrafficSum struct {
	BytesIn, BytesOut, Requests int64
	First                       string
}

// AddAppTrafficDays adds rows to what each app's day holds, in one
// transaction.
func (s *Store) AddAppTrafficDays(ctx context.Context, rows []AppTrafficDay) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range rows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO app_traffic_days (app_id, day, bytes_in, bytes_out, requests) VALUES (?, ?, ?, ?, ?)
ON CONFLICT(app_id, day) DO UPDATE SET bytes_in = bytes_in + excluded.bytes_in, bytes_out = bytes_out + excluded.bytes_out, requests = requests + excluded.requests`,
			r.AppID, r.Day, r.BytesIn, r.BytesOut, r.Requests); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AppTrafficMonth sums the app's days from from (2006-01-02) on.
func (s *Store) AppTrafficMonth(ctx context.Context, appID, from string) (AppTrafficSum, error) {
	var out AppTrafficSum
	var first sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bytes_in), 0), COALESCE(SUM(bytes_out), 0), COALESCE(SUM(requests), 0), MIN(day)
FROM app_traffic_days WHERE app_id = ? AND day >= ?`, appID, from).Scan(&out.BytesIn, &out.BytesOut, &out.Requests, &first)
	out.First = first.String
	return out, err
}

// EachAppTrafficDay calls fn with every row, by app and day.
func (s *Store) EachAppTrafficDay(ctx context.Context, fn func(AppTrafficDay)) error {
	rows, err := s.db.QueryContext(ctx, `SELECT app_id, day, bytes_in, bytes_out, requests FROM app_traffic_days ORDER BY app_id, day`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d AppTrafficDay
		if err := rows.Scan(&d.AppID, &d.Day, &d.BytesIn, &d.BytesOut, &d.Requests); err != nil {
			return err
		}
		fn(d)
	}
	return rows.Err()
}

// PruneAppTrafficDays deletes the days before before (2006-01-02), of
// every app, removed ones included, and says how many rows went.
func (s *Store) PruneAppTrafficDays(ctx context.Context, before string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM app_traffic_days WHERE day < ?`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
