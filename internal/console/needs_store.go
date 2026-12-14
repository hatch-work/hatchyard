package console

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// The "Needs you" queue's rows (migration 44): a team's approvals, tasks
// and questions. Nothing is deleted. Every change writes one needs_events
// row in the same transaction, so the events are the whole history.

// The kinds of item.
const (
	needApproval = "approval"
	needTask     = "task"
	needQuestion = "question"
)

// The states of an item. Approvals end approved or declined (or dismissed
// by their source); tasks and questions end done or dismissed.
const (
	needOpen      = "open"
	needDone      = "done"
	needDismissed = "dismissed"
	needApproved  = "approved"
	needDeclined  = "declined"
)

// The actions needs_events records.
const (
	needEventCreate = "create"
	needEventClose  = "close"
	needEventReopen = "reopen"
	needEventAssign = "assign"
	needEventDecide = "decide"
)

// needItem is one row of needs_items. Member ids are account ids; 0 means
// none (no assignee, not closed).
type needItem struct {
	ID                 string
	TeamID             int64
	Kind, Title, Link  string
	Source, SourceRef  string
	CreatedBy          int64
	CreatedByAssistant bool
	Assignee           int64
	Approvers          []int64
	State              string
	ClosedBy           int64
	ClosedByAssistant  bool
	ClosedAt           time.Time
	Reason             string
	CreatedAt          time.Time
}

// needEvent is one row a change appends to needs_events: who (an account
// id), whether the assistant did it, and a short detail.
type needEvent struct {
	Action    string
	Actor     int64
	Assistant bool
	Detail    string
}

// errAssistantLimit is a create by the assistant while its team already
// has assistantOpenMax open items the assistant made.
var errAssistantLimit = errors.New("the assistant already has the most open items allowed")

// newNeedID is a random item id: 24 hex characters.
func newNeedID() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

const needColumns = `id, team_id, kind, title, link, source, source_ref, created_by, created_by_assistant,
	COALESCE(assignee, 0), approvers, state, COALESCE(closed_by, 0), closed_by_assistant, closed_at, reason, created_at`

func scanNeed(row rowScanner) (needItem, error) {
	var it needItem
	var approvers, created string
	var closed sql.NullString
	err := row.Scan(&it.ID, &it.TeamID, &it.Kind, &it.Title, &it.Link, &it.Source, &it.SourceRef, &it.CreatedBy, &it.CreatedByAssistant,
		&it.Assignee, &approvers, &it.State, &it.ClosedBy, &it.ClosedByAssistant, &closed, &it.Reason, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return needItem{}, ErrNotFound
	}
	if err != nil {
		return needItem{}, err
	}
	if err := json.Unmarshal([]byte(approvers), &it.Approvers); err != nil {
		return needItem{}, err
	}
	if closed.Valid {
		it.ClosedAt = parseTS(closed.String)
	}
	it.CreatedAt = parseTS(created)
	return it, nil
}

func nullID(id int64) any {
	if id == 0 {
		return nil
	}
	return id
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return ts(t)
}

func appendNeedEvent(tx *sql.Tx, it needItem, ev needEvent, at time.Time) error {
	_, err := tx.Exec(`INSERT INTO needs_events (item_id, team_id, action, actor, assistant, detail, at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		it.ID, it.TeamID, ev.Action, ev.Actor, ev.Assistant, ev.Detail, ts(at))
	return err
}

// CreateNeed stores it as a new open item, with its create event, in one
// transaction, and reports whether it was new. When it.SourceRef is set
// and the team already has an item from that source with that ref, that
// item is returned unchanged (a retried create). An item the assistant
// makes is refused with errAssistantLimit while the team has assistantMax
// open ones the assistant made.
func (s *Store) CreateNeed(it needItem, assistantMax int, at time.Time) (needItem, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return needItem{}, false, err
	}
	defer tx.Rollback()
	if it.SourceRef != "" {
		old, err := scanNeed(tx.QueryRow(`SELECT `+needColumns+` FROM needs_items WHERE team_id = ? AND source = ? AND source_ref = ?`,
			it.TeamID, it.Source, it.SourceRef))
		if err == nil {
			return old, false, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return needItem{}, false, err
		}
	}
	if it.CreatedByAssistant {
		var open int
		if err := tx.QueryRow(`SELECT count(*) FROM needs_items WHERE team_id = ? AND state = 'open' AND created_by_assistant = 1`,
			it.TeamID).Scan(&open); err != nil {
			return needItem{}, false, err
		}
		if open >= assistantMax {
			return needItem{}, false, errAssistantLimit
		}
	}
	it.ID, it.State, it.CreatedAt = newNeedID(), needOpen, at
	it.ClosedBy, it.ClosedByAssistant, it.ClosedAt, it.Reason = 0, false, time.Time{}, ""
	if it.Approvers == nil {
		it.Approvers = []int64{}
	}
	approvers, err := json.Marshal(it.Approvers)
	if err != nil {
		return needItem{}, false, err
	}
	if _, err := tx.Exec(`INSERT INTO needs_items (id, team_id, kind, title, link, source, source_ref, created_by, created_by_assistant,
			assignee, approvers, state, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.ID, it.TeamID, it.Kind, it.Title, it.Link, it.Source, it.SourceRef, it.CreatedBy, it.CreatedByAssistant,
		nullID(it.Assignee), string(approvers), it.State, ts(at)); err != nil {
		return needItem{}, false, err
	}
	if err := appendNeedEvent(tx, it, needEvent{Action: needEventCreate, Actor: it.CreatedBy, Assistant: it.CreatedByAssistant, Detail: it.Kind}, at); err != nil {
		return needItem{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return needItem{}, false, err
	}
	return it, true, nil
}

// NeedByID is the team's item id, or ErrNotFound (also for another team's).
func (s *Store) NeedByID(teamID int64, id string) (needItem, error) {
	return scanNeed(s.db.QueryRow(`SELECT `+needColumns+` FROM needs_items WHERE team_id = ? AND id = ?`, teamID, id))
}

// NeedBySourceRef is the team's item from source with ref, or ErrNotFound.
func (s *Store) NeedBySourceRef(teamID int64, source, ref string) (needItem, error) {
	return scanNeed(s.db.QueryRow(`SELECT `+needColumns+` FROM needs_items WHERE team_id = ? AND source = ? AND source_ref = ?`, teamID, source, ref))
}

func (s *Store) needList(q string, args ...any) ([]needItem, error) {
	rows, err := s.db.Query(`SELECT `+needColumns+` FROM needs_items `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []needItem{}
	for rows.Next() {
		it, err := scanNeed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// OpenNeeds is every open item of the team, oldest first.
func (s *Store) OpenNeeds(teamID int64) ([]needItem, error) {
	return s.needList(`WHERE team_id = ? AND state = 'open' ORDER BY created_at, id`, teamID)
}

// ClosedNeeds is every item of the team closed at or after since, the
// last closed first.
func (s *Store) ClosedNeeds(teamID int64, since time.Time) ([]needItem, error) {
	return s.needList(`WHERE team_id = ? AND state != 'open' AND closed_at >= ? ORDER BY closed_at DESC, id`, teamID, ts(since))
}

// ChangeNeed reads the team's item id and hands it to f, which checks the
// change and makes it on the item, returning the event to record; the item
// and the event are then written together. An error from f is returned as
// it is and changes nothing; ErrNotFound for an item not in the team.
func (s *Store) ChangeNeed(teamID int64, id string, at time.Time, f func(it *needItem) (needEvent, error)) (needItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return needItem{}, err
	}
	defer tx.Rollback()
	it, err := scanNeed(tx.QueryRow(`SELECT `+needColumns+` FROM needs_items WHERE team_id = ? AND id = ?`, teamID, id))
	if err != nil {
		return needItem{}, err
	}
	ev, err := f(&it)
	if err != nil {
		return needItem{}, err
	}
	if _, err := tx.Exec(`UPDATE needs_items SET assignee = ?, state = ?, closed_by = ?, closed_by_assistant = ?, closed_at = ?, reason = ?
		WHERE id = ? AND team_id = ?`,
		nullID(it.Assignee), it.State, nullID(it.ClosedBy), it.ClosedByAssistant, nullTime(it.ClosedAt), it.Reason, it.ID, teamID); err != nil {
		return needItem{}, err
	}
	if err := appendNeedEvent(tx, it, ev, at); err != nil {
		return needItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return needItem{}, err
	}
	return it, nil
}

// SetNeedApprovers replaces the approvers of the team's open item id: a
// source that made the item keeps who may decide it current. A closed
// item is left as it was.
func (s *Store) SetNeedApprovers(teamID int64, id string, approvers []int64) error {
	if approvers == nil {
		approvers = []int64{}
	}
	b, err := json.Marshal(approvers)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE needs_items SET approvers = ? WHERE team_id = ? AND id = ? AND state = ?`, string(b), teamID, id, needOpen)
	return err
}

// closeNeed marks it closed in state by actor at at, with reason.
func closeNeed(it *needItem, state string, actor int64, assistant bool, reason string, at time.Time) {
	it.State, it.ClosedBy, it.ClosedByAssistant, it.ClosedAt, it.Reason = state, actor, assistant, at, reason
}

// reopenNeed marks it open again, clearing how it was closed.
func reopenNeed(it *needItem) {
	it.State, it.ClosedBy, it.ClosedByAssistant, it.ClosedAt, it.Reason = needOpen, 0, false, time.Time{}, ""
}
