package store

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// --- audit log ---

// ErrBadCursor is a CallFilter.Before that this store did not make.
var ErrBadCursor = errors.New("the page cursor is not one the gateway gave out")

// InsertCall appends one audit row.
func (s *Store) InsertCall(c model.Call) error {
	_, err := s.InsertCallID(c)
	return err
}

// InsertCallID appends one audit row and returns its id, for a row that is
// written before a call runs and finished afterwards. An empty Bundle is
// taken from the tool's name.
func (s *Store) InsertCallID(c model.Call) (int64, error) {
	at := c.At
	if at.IsZero() {
		at = time.Now()
	}
	if c.Bundle == "" {
		c.Bundle = model.BundleOf(c.Tool)
	}
	res, err := s.db.Exec(`INSERT INTO calls (at, key_name, tool, args_summary, status, error, duration_ms, bundle, upstream_status, trace_id, request_bytes, response_bytes, member, client_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		at.UTC().Format(timeLayout), c.KeyName, c.Tool, c.ArgsSummary, string(c.Status), c.Error, c.DurationMS, c.Bundle, c.UpstreamStatus, c.TraceID, c.RequestBytes, c.ResponseBytes, c.Member, c.ClientID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateCall fills in the outcome of a row written by InsertCallID:
// responseBytes is how big the tool's answer was.
func (s *Store) UpdateCall(id int64, status model.Status, errText string, durationMS int64, upstreamStatus int, responseBytes int64) error {
	_, err := s.db.Exec(`UPDATE calls SET status = ?, error = ?, duration_ms = ?, upstream_status = ?, response_bytes = ? WHERE id = ?`, string(status), errText, durationMS, upstreamStatus, responseBytes, id)
	return err
}

// callWhere is the WHERE clause and its arguments for a filter. With paging
// it also applies Before.
func callWhere(f model.CallFilter, paging bool) (string, []any, error) {
	q := ` WHERE 1=1`
	var args []any
	if f.KeyName != "" {
		q += ` AND key_name = ?`
		args = append(args, f.KeyName)
	}
	if f.Keys != nil {
		// A token principal's name (member:<sub>) has a colon, which no
		// key name has, so the LIKE matches token calls only.
		tokens := ""
		if f.TokenMembers {
			tokens = ` OR key_name LIKE 'member:%'`
		}
		if len(f.Keys) == 0 {
			if tokens == "" {
				q += ` AND 0`
			} else {
				q += ` AND (0` + tokens + `)`
			}
		} else {
			q += ` AND (key_name IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(f.Keys)), ", ") + `)` + tokens + `)`
			for _, k := range f.Keys {
				args = append(args, k)
			}
		}
	}
	if f.Tool != "" {
		q += ` AND tool = ?`
		args = append(args, f.Tool)
	}
	if f.Bundle != "" {
		q += ` AND bundle = ?`
		args = append(args, f.Bundle)
	}
	if f.Result != "" {
		statuses := model.StatusesOf(f.Result)
		if statuses == nil {
			if !model.KnownStatus(model.Status(f.Result)) {
				return "", nil, fmt.Errorf("there is no result or status %q", f.Result)
			}
			statuses = []model.Status{model.Status(f.Result)}
		}
		q += ` AND status IN (` + strings.TrimSuffix(strings.Repeat("?, ", len(statuses)), ", ") + `)`
		for _, st := range statuses {
			args = append(args, string(st))
		}
	}
	if !f.Since.IsZero() {
		q += ` AND at >= ?`
		args = append(args, f.Since.UTC().Format(timeLayout))
	}
	if !f.Until.IsZero() {
		q += ` AND at < ?`
		args = append(args, f.Until.UTC().Format(timeLayout))
	}
	if paging && f.Before != "" {
		at, id, err := parseCursor(f.Before)
		if err != nil {
			return "", nil, err
		}
		// The same order as ORDER BY at DESC, id DESC.
		q += ` AND (at < ? OR (at = ? AND id < ?))`
		args = append(args, at, at, id)
	}
	return q, args, nil
}

// cursor names a row's place in the order: its at text and its id.
func cursor(at string, id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at + "|" + strconv.FormatInt(id, 10)))
}

func parseCursor(c string) (string, int64, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return "", 0, ErrBadCursor
	}
	at, idText, ok := strings.Cut(string(b), "|")
	if !ok {
		return "", 0, ErrBadCursor
	}
	if _, err := time.Parse(timeLayout, at); err != nil {
		return "", 0, ErrBadCursor
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 {
		return "", 0, ErrBadCursor
	}
	return at, id, nil
}

const callColumns = `id, at, key_name, tool, args_summary, status, error, duration_ms, bundle, upstream_status, trace_id, request_bytes, response_bytes, member, client_id`

// ListCalls returns audit rows matching the filter, newest first.
func (s *Store) ListCalls(f model.CallFilter) ([]model.Call, error) {
	calls, _, err := s.listCalls(f)
	return calls, err
}

// ListCallsPage is ListCalls with a cursor: next, when not empty, is the
// Before of the following page. Limit must be above 0.
func (s *Store) ListCallsPage(f model.CallFilter) (calls []model.Call, next string, err error) {
	if f.Limit <= 0 {
		return nil, "", errors.New("a page needs a limit")
	}
	want := f.Limit
	f.Limit++
	calls, ats, err := s.listCalls(f)
	if err != nil {
		return nil, "", err
	}
	if len(calls) > want {
		calls, ats = calls[:want], ats[:want]
		next = cursor(ats[want-1], calls[want-1].ID)
	}
	return calls, next, nil
}

func (s *Store) listCalls(f model.CallFilter) ([]model.Call, []string, error) {
	where, args, err := callWhere(f, true)
	if err != nil {
		return nil, nil, err
	}
	q := `SELECT ` + callColumns + ` FROM calls` + where + ` ORDER BY at DESC, id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out []model.Call
	var ats []string
	for rows.Next() {
		var c model.Call
		var at, status string
		if err := rows.Scan(&c.ID, &at, &c.KeyName, &c.Tool, &c.ArgsSummary, &status, &c.Error, &c.DurationMS, &c.Bundle, &c.UpstreamStatus, &c.TraceID, &c.RequestBytes, &c.ResponseBytes, &c.Member, &c.ClientID); err != nil {
			return nil, nil, err
		}
		c.At, _ = time.Parse(timeLayout, at)
		c.Status = model.Status(status)
		c.Result = model.ResultOf(c.Status)
		c.Allowed = c.Result != model.ResultDenied
		out = append(out, c)
		ats = append(ats, at)
	}
	return out, ats, rows.Err()
}

// EachCall calls fn with the time, key name, tool, bundle, status and
// duration of every row matching the filter (Limit and Before ignored), in
// no set order. It is what the activity numbers are summed from.
func (s *Store) EachCall(f model.CallFilter, fn func(at time.Time, keyName, tool, bundle string, status model.Status, durationMS int64)) error {
	where, args, err := callWhere(f, false)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(`SELECT at, key_name, tool, bundle, status, duration_ms FROM calls`+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at, key, tool, bundle, status string
		var ms int64
		if err := rows.Scan(&at, &key, &tool, &bundle, &status, &ms); err != nil {
			return err
		}
		t, _ := time.Parse(timeLayout, at)
		fn(t, key, tool, bundle, model.Status(status), ms)
	}
	return rows.Err()
}

// DeleteCallsBefore prunes audit rows older than t and returns how many went.
func (s *Store) DeleteCallsBefore(t time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM calls WHERE at < ?`, t.UTC().Format(timeLayout))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- the call archive ---

// ArchiveCall is what the call archive keeps of one audit row: its usage
// metadata, never its arguments, error text or trace.
type ArchiveCall struct {
	ID             int64
	At             time.Time
	KeyName        string
	Tool           string
	Bundle         string
	Status         model.Status
	UpstreamStatus int
	DurationMS     int64
	RequestBytes   int64
	ResponseBytes  int64
}

// CallDaysBefore lists the UTC days (2006-01-02), oldest first, before
// day (2006-01-02) that have audit rows. Whole days are compared: every
// at of a day starts with "2006-01-02T", which sorts after the bare day,
// whatever its fraction of a second.
func (s *Store) CallDaysBefore(day string) ([]string, error) {
	if _, err := time.Parse(time.DateOnly, day); err != nil {
		return nil, fmt.Errorf("a day must be written 2006-01-02, not %q", day)
	}
	rows, err := s.db.Query(`SELECT DISTINCT substr(at, 1, 10) FROM calls WHERE at < ? ORDER BY 1`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// dayRange is the at range of one UTC day: from the bare day to the next.
func dayRange(day string) (string, string, error) {
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return "", "", fmt.Errorf("a day must be written 2006-01-02, not %q", day)
	}
	return day, d.AddDate(0, 0, 1).Format(time.DateOnly), nil
}

// EachArchiveCall calls fn with every audit row of one UTC day
// (2006-01-02), by id, and returns the highest id it read (0 for none).
// An error from fn stops it.
func (s *Store) EachArchiveCall(day string, fn func(ArchiveCall) error) (maxID int64, err error) {
	from, to, err := dayRange(day)
	if err != nil {
		return 0, err
	}
	rows, err := s.db.Query(`SELECT id, at, key_name, tool, bundle, status, upstream_status, duration_ms, request_bytes, response_bytes FROM calls WHERE at >= ? AND at < ? ORDER BY id`, from, to)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var c ArchiveCall
		var at, status string
		if err := rows.Scan(&c.ID, &at, &c.KeyName, &c.Tool, &c.Bundle, &status, &c.UpstreamStatus, &c.DurationMS, &c.RequestBytes, &c.ResponseBytes); err != nil {
			return 0, err
		}
		c.At, _ = time.Parse(timeLayout, at)
		c.Status = model.Status(status)
		if err := fn(c); err != nil {
			return 0, err
		}
		maxID = max(maxID, c.ID)
	}
	return maxID, rows.Err()
}

// DeleteArchivedCalls deletes the audit rows of one UTC day (2006-01-02)
// with an id up to maxID, the rows EachArchiveCall read, and returns how
// many went.
func (s *Store) DeleteArchivedCalls(day string, maxID int64) (int64, error) {
	from, to, err := dayRange(day)
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`DELETE FROM calls WHERE at >= ? AND at < ? AND id <= ?`, from, to, maxID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- the daily roll-up ---

// CallDay is one row of the daily roll-up: the calls of one key to one
// tool on one UTC day (2006-01-02), counted by result.
type CallDay struct {
	Day     string
	KeyName string
	Tool    string
	Bundle  string
	Calls   int64
	OK      int64
	Errors  int64
	Denied  int64
	Running int64
}

// sqlList is "?, ?, ?" for n values.
func sqlList(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

// RollUpCallDay counts the audit rows of one UTC day (2006-01-02) into the
// daily roll-up, replacing what it held for that day, and marks the day
// rolled up. The audit rows themselves are left as they are.
func (s *Store) RollUpCallDay(day string) error {
	d, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return fmt.Errorf("a roll-up day must be written 2006-01-02, not %q", day)
	}
	// Every at of the day starts with "2006-01-02T", so it sorts after the
	// bare day and before the next one.
	next := d.AddDate(0, 0, 1).Format(time.DateOnly)
	statusArgs := func(r string) []any {
		var out []any
		for _, st := range model.StatusesOf(r) {
			out = append(out, string(st))
		}
		return out
	}
	ok, errs, running := statusArgs(model.ResultOK), statusArgs(model.ResultError), statusArgs(model.ResultRunning)
	args := []any{day}
	args = append(args, ok...)
	args = append(args, errs...)
	args = append(args, running...)
	args = append(args, day, next)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM call_days WHERE day = ?`, day); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO call_days (day, key_name, tool, bundle, calls, ok, errors, running)
SELECT ?, key_name, tool, bundle, count(*),
  sum(status IN (`+sqlList(len(ok))+`)),
  sum(status IN (`+sqlList(len(errs))+`)),
  sum(status IN (`+sqlList(len(running))+`))
FROM calls WHERE at >= ? AND at < ? GROUP BY key_name, tool, bundle`, args...); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE call_days SET denied = calls - ok - errors - running WHERE day = ?`, day); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO call_days_done (day, rolled_at) VALUES (?, ?) ON CONFLICT(day) DO UPDATE SET rolled_at = excluded.rolled_at`, day, now()); err != nil {
		return err
	}
	return tx.Commit()
}

// CallDaysRolled lists the days from from on (2006-01-02, inclusive) that
// are rolled up.
func (s *Store) CallDaysRolled(from string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT day FROM call_days_done WHERE day >= ?`, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out[d] = true
	}
	return out, rows.Err()
}

// EachCallDay calls fn with every roll-up row of the given days that
// matches the filter's KeyName, Keys, Tool and Bundle (its times, Result,
// Limit and Before are not looked at), in no set order.
func (s *Store) EachCallDay(f model.CallFilter, days []string, fn func(CallDay)) error {
	if len(days) == 0 {
		return nil
	}
	where, args, err := callWhere(model.CallFilter{KeyName: f.KeyName, Keys: f.Keys, TokenMembers: f.TokenMembers, Tool: f.Tool, Bundle: f.Bundle}, false)
	if err != nil {
		return err
	}
	where += ` AND day IN (` + sqlList(len(days)) + `)`
	for _, d := range days {
		args = append(args, d)
	}
	rows, err := s.db.Query(`SELECT day, key_name, tool, bundle, calls, ok, errors, denied, running FROM call_days`+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var c CallDay
		if err := rows.Scan(&c.Day, &c.KeyName, &c.Tool, &c.Bundle, &c.Calls, &c.OK, &c.Errors, &c.Denied, &c.Running); err != nil {
			return err
		}
		fn(c)
	}
	return rows.Err()
}

// DeleteCallDaysBefore prunes the roll-up's days before day (2006-01-02)
// and returns how many rows went.
func (s *Store) DeleteCallDaysBefore(day string) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM call_days WHERE day < ?`, day)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.Exec(`DELETE FROM call_days_done WHERE day < ?`, day); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
