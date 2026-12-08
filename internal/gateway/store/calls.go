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
	res, err := s.db.Exec(`INSERT INTO calls (at, key_name, tool, args_summary, status, error, duration_ms, bundle, upstream_status, trace_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		at.UTC().Format(timeLayout), c.KeyName, c.Tool, c.ArgsSummary, string(c.Status), c.Error, c.DurationMS, c.Bundle, c.UpstreamStatus, c.TraceID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateCall fills in the outcome of a row written by InsertCallID.
func (s *Store) UpdateCall(id int64, status model.Status, errText string, durationMS int64, upstreamStatus int) error {
	_, err := s.db.Exec(`UPDATE calls SET status = ?, error = ?, duration_ms = ?, upstream_status = ? WHERE id = ?`, string(status), errText, durationMS, upstreamStatus, id)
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

const callColumns = `id, at, key_name, tool, args_summary, status, error, duration_ms, bundle, upstream_status, trace_id`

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
		if err := rows.Scan(&c.ID, &at, &c.KeyName, &c.Tool, &c.ArgsSummary, &status, &c.Error, &c.DurationMS, &c.Bundle, &c.UpstreamStatus, &c.TraceID); err != nil {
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

// EachCall calls fn with the time, tool, bundle, status and duration of
// every row matching the filter (Limit and Before ignored), in no set
// order. It is what the activity numbers are summed from.
func (s *Store) EachCall(f model.CallFilter, fn func(at time.Time, tool, bundle string, status model.Status, durationMS int64)) error {
	where, args, err := callWhere(f, false)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(`SELECT at, tool, bundle, status, duration_ms FROM calls`+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at, tool, bundle, status string
		var ms int64
		if err := rows.Scan(&at, &tool, &bundle, &status, &ms); err != nil {
			return err
		}
		t, _ := time.Parse(timeLayout, at)
		fn(t, tool, bundle, model.Status(status), ms)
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
