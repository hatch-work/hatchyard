package gateway

// Changes of a removed app. Once an app is removed (or its record
// deleted) none of its changes can go live, so the ones still waiting are
// closed (model.ChangeClosed) with model.ChangeClosedAppRemoved: an
// approval waiting for one is then dismissed from the people's "Needs you"
// list at the console's next sweep, and a held request ends with it
// (sweepHeld). Changes are matched by the app's id, and only those opened
// before the removal: a removed app's record may be installed again under
// the same id, and that install's change is its own.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// closeAppChanges closes the changes of app id still waiting (building,
// waiting for approval or scheduled) that were opened no later than
// removed. It returns how many it closed.
func (g *Gateway) closeAppChanges(id string, removed time.Time) (int, error) {
	if id == "" || strings.HasPrefix(id, model.ChangeRepoAppPrefix) {
		return 0, nil
	}
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	open, err := g.store.ListChanges(store.ChangeFilter{AppID: id, States: model.ClosableChangeStates})
	if err != nil {
		return 0, err
	}
	now := g.now()
	closed := 0
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		for _, ch := range open {
			if ch.OpenedAt.After(removed) {
				continue
			}
			from := ch.State
			ch.State, ch.EndedAt, ch.StateReason = model.ChangeClosed, now, model.ChangeClosedAppRemoved
			ch.GoesLiveAt = time.Time{}
			err := tx.Update(ch, from)
			if errors.Is(err, store.ErrChangeMoved) {
				continue // it moved on meanwhile: going live, or ended
			}
			if err != nil {
				return err
			}
			if err := tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventClosed, Detail: model.ChangeClosedAppRemoved}); err != nil {
				return err
			}
			closed++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, ch := range open {
		g.chg.forgetJoin(ch.Number)
	}
	return closed, nil
}

// closeChange closes change n, still waiting (building, waiting for
// approval or scheduled), with reason why: what it holds back will never
// go live. store.ErrChangeMoved says it moved on meanwhile.
func (g *Gateway) closeChange(n int64, why string) error {
	g.chg.mu.Lock()
	defer g.chg.mu.Unlock()
	ch, err := g.store.Change(n)
	if err != nil {
		return err
	}
	if !slices.Contains(model.ClosableChangeStates, ch.State) {
		return store.ErrChangeMoved
	}
	now := g.now()
	err = g.store.Changes(func(tx *store.ChangeTx) error {
		from := ch.State
		ch.State, ch.EndedAt, ch.StateReason, ch.GoesLiveAt = model.ChangeClosed, now, why, time.Time{}
		if err := tx.Update(ch, from); err != nil {
			return err
		}
		return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventClosed, Detail: why})
	})
	if err != nil {
		return err
	}
	g.chg.forgetJoin(n)
	return nil
}

// appRemovedChanges closes the waiting changes of app id, just removed
// (or deleted) at removed, and logs what it could not do.
func (g *Gateway) appRemovedChanges(ctx context.Context, id string, removed time.Time) {
	n, err := g.closeAppChanges(id, removed)
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the changes of a removed app could not be closed; the next start closes them", "app", id, "err", err.Error())
		return
	}
	if n > 0 {
		g.changeLog().InfoContext(ctx, "changes: closed the changes of a removed app", "app", id, "count", n)
	}
}

// closeRemovedAppChanges is the start's cleanup: every change still
// waiting whose app is removed (opened before its removal) or no longer
// exists is closed. Safe to repeat: a closed change is no longer waiting.
func (g *Gateway) closeRemovedAppChanges(ctx context.Context) {
	open, err := g.store.ListChanges(store.ChangeFilter{States: model.ClosableChangeStates})
	if err != nil {
		g.changeLog().WarnContext(ctx, "changes: the changes of removed apps could not be read", "err", err.Error())
		return
	}
	var ids []string
	for _, ch := range open {
		if ch.AppID != "" && !strings.HasPrefix(ch.AppID, model.ChangeRepoAppPrefix) && !slices.Contains(ids, ch.AppID) {
			ids = append(ids, ch.AppID)
		}
	}
	total := 0
	for _, id := range ids {
		a, _, err := g.store.GetApp(id)
		var removed time.Time
		switch {
		case errors.Is(err, store.ErrNotFound):
			// The record is gone: nothing of it can go live.
			removed = g.now()
		case err != nil:
			g.changeLog().WarnContext(ctx, "changes: an app could not be read", "app", id, "err", err.Error())
			continue
		case a.State == "removed":
			// Its last update is its removal: a change opened since is a
			// new install of the record, and stays.
			removed = a.UpdatedAt
		default:
			continue
		}
		n, err := g.closeAppChanges(id, removed)
		if err != nil {
			g.changeLog().WarnContext(ctx, "changes: the changes of a removed app could not be closed", "app", id, "err", err.Error())
			continue
		}
		total += n
	}
	g.changeLog().InfoContext(ctx, "changes: closed the changes of removed apps", "count", total)
}
