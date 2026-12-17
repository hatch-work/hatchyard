package model

// What a person and an AI read while something waits for its change: the
// one place these sentences live. Every status that something new is held
// by (an install, a remove, new settings, a new commit) says it with
// ChangeHeldWords, never as if it were live or on its way to the server.

import (
	"fmt"
	"strings"
	"time"
)

// ChangeApproveWhere says who approves a change and where.
const ChangeApproveWhere = "A team admin, or a member an admin lets approve changes, approves it on the console's Changes page."

// ChangeFreezeWait starts the reason of an approved change that waits for
// a change freeze to end (gateway/changes.go).
const ChangeFreezeWait = "Approved; waits for the freeze to end"

// ChangeTimeLayout is how a time a change goes live is written in its
// sentences, always in UTC.
const ChangeTimeLayout = "Mon 2 Jan 15:04 UTC"

// ChangeTimeWords is t as ChangeTimeLayout writes it.
func ChangeTimeWords(t time.Time) string { return t.UTC().Format(ChangeTimeLayout) }

// ChangeHeldWords says, in one plain sentence, where change ch stands for
// what it holds back: waiting for a person, approved and waiting for its
// time, going live, live, or that it won't go live.
func ChangeHeldWords(ch Change) string {
	n := ch.Number
	switch ch.State {
	case ChangeBuilding:
		return fmt.Sprintf("Change #%d waits for its build; once built, a person approves it before it goes live.", n)
	case ChangeWaitingApproval:
		return fmt.Sprintf("Waiting for a person to approve change #%d before it goes live.", n)
	case ChangeScheduled:
		switch {
		case ch.GoesLiveAt.IsZero():
			return fmt.Sprintf("Change #%d is approved but has no time to go live yet. %s", n, reasonOr(ch, "No change window is open to it."))
		case strings.HasPrefix(ch.StateReason, ChangeFreezeWait):
			return fmt.Sprintf("Approved; change #%d waits for the change freeze to end, then goes live at %s.", n, ChangeTimeWords(ch.GoesLiveAt))
		case ChangeKindRules[ch.Kind].SkipsWindows:
			return fmt.Sprintf("Approved; change #%d goes live at %s.", n, ChangeTimeWords(ch.GoesLiveAt))
		}
		return fmt.Sprintf("Approved; change #%d goes live in the team's next change window, at %s.", n, ChangeTimeWords(ch.GoesLiveAt))
	case ChangeGoingLive:
		return fmt.Sprintf("Change #%d is going live now.", n)
	case ChangeLive:
		return fmt.Sprintf("Change #%d is live.", n)
	}
	return fmt.Sprintf("Change #%d won't go live. %s", n, reasonOr(ch, ch.State.Words()))
}

// ChangeHeldNote is ChangeHeldWords with what to do about it: for a
// change waiting for approval, who approves it and where.
func ChangeHeldNote(ch Change) string {
	w := ChangeHeldWords(ch)
	if ch.State == ChangeWaitingApproval {
		w += " " + ChangeApproveWhere
	}
	return w
}

// ChangeHolds reports whether ch still holds back what it puts live: it is
// building, waiting for approval or scheduled. Going live and the ends
// hold nothing back any more.
func ChangeHolds(ch Change) bool {
	return ch.State == ChangeBuilding || ch.State == ChangeWaitingApproval || ch.State == ChangeScheduled
}

// reasonOr is ch's reason as a sentence, or else or as one.
func reasonOr(ch Change, or string) string {
	w := strings.TrimSpace(ch.StateReason)
	if w == "" {
		w = or
	}
	w = strings.ToUpper(w[:1]) + w[1:]
	if !strings.HasSuffix(w, ".") {
		w += "."
	}
	return w
}
