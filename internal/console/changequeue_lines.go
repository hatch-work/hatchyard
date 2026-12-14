package console

// The change queue's short lines outside its own pages: the Overview
// rail's "Changes" line above Workspace changes, and an app page's line
// under its state. Both keep the app's state as it is (Running stays
// Running): the line says a change waits or when it goes live.

import (
	"context"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// changesLine is one line about open changes and where they are listed.
type changesLine struct{ Text, Href string }

// openChanges reads a workspace's open changes, for app (all apps when
// ""). ok is false when they could not be read or the workspace's
// Hatchyard is older than the change queue: then no line is shown.
func (s *Server) openChanges(ctx context.Context, c *client.Client, app string) ([]model.Change, bool) {
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	l, err := c.ListChanges(ctx, app, false, model.MaxChangeList)
	if err != nil {
		return nil, false
	}
	return l.Changes, true
}

// railChangesLine is the Overview's line: how many changes wait for
// approval and when the next approved one goes live. nil when nothing is
// open.
func (s *Server) railChangesLine(in *Install, open []model.Change) *changesLine {
	waiting, scheduled := 0, 0
	var next model.Change
	for _, ch := range open {
		switch ch.State {
		case model.ChangeWaitingApproval:
			waiting++
		case model.ChangeScheduled:
			// The next is the earliest one with a time; one without a
			// time (none known yet) never hides a dated one.
			if !ch.GoesLiveAt.IsZero() && (next.GoesLiveAt.IsZero() || ch.GoesLiveAt.Before(next.GoesLiveAt)) {
				next = ch
			}
			scheduled++
		}
	}
	if waiting == 0 && scheduled == 0 {
		return nil
	}
	text := ""
	if waiting > 0 {
		text = countWords(waiting, "change waits", "changes wait") + " for approval"
	}
	if scheduled > 0 {
		if text != "" {
			text += " · "
		}
		text += countWords(scheduled, "approved change goes", "approved changes go") + " live"
		if when := s.changeWhen(in.TeamID, next.GoesLiveAt); when != "" {
			text += ", the next " + when
		}
	}
	return &changesLine{Text: text, Href: "/installs/" + in.ID + "/changes"}
}

// appChangeLine is an app page's line for the newest open change of the
// app: "A change waits for approval" or "A change goes live Mon 2 Jan
// 09:00"; for an app still being added, "Waits for approval" or "Goes
// live at …". nil when no change is open.
func (s *Server) appChangeLine(in *Install, open []model.Change, app string) *changesLine {
	for _, ch := range open {
		if ch.AppName != app {
			continue
		}
		install := ch.Kind == model.ChangeKindInstall
		href := "/installs/" + in.ID + "/changes/" + strconv.FormatInt(ch.Number, 10)
		switch ch.State {
		case model.ChangeWaitingApproval:
			if install {
				return &changesLine{Text: "Waits for approval", Href: href}
			}
			return &changesLine{Text: "A change waits for approval", Href: href}
		case model.ChangeScheduled:
			when := s.changeWhen(in.TeamID, ch.GoesLiveAt)
			switch {
			case install && when != "":
				return &changesLine{Text: "Goes live at " + when, Href: href}
			case install:
				return &changesLine{Text: "Approved; goes live in the next window", Href: href}
			case when != "":
				return &changesLine{Text: "A change goes live " + when, Href: href}
			}
			return &changesLine{Text: "A change goes live in the next window", Href: href}
		}
	}
	return nil
}

// countWords is "1 <one>" or "n <many>".
func countWords(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// changeWhen is at in team teamID's zone, as the change pages write it;
// "" for none.
func (s *Server) changeWhen(teamID int64, at time.Time) string {
	if at.IsZero() {
		return ""
	}
	t := changeTeam{loc: time.UTC}
	if tz, err := s.store.TeamTimeZone(teamID); err == nil && tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			t.loc = loc
		}
	}
	return t.when(at)
}
