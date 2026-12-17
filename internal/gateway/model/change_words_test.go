package model

import (
	"strings"
	"testing"
	"time"
)

// What something held by a change says, state by state: never that it
// went live or is on its way while a person still has to approve it.
func TestChangeHeldWords(t *testing.T) {
	at := time.Date(2026, 12, 17, 15, 0, 0, 0, time.FixedZone("CET", 3600))
	for _, c := range []struct {
		ch   Change
		want string
	}{
		{Change{Number: 7, State: ChangeWaitingApproval}, "Waiting for a person to approve change #7 before it goes live."},
		{Change{Number: 7, Kind: ChangeKindCode, State: ChangeScheduled, GoesLiveAt: at}, "Approved; change #7 goes live in the team's next change window, at Thu 17 Dec 14:00 UTC."},
		{Change{Number: 7, Kind: ChangeKindRemove, State: ChangeScheduled, GoesLiveAt: at}, "Approved; change #7 goes live at Thu 17 Dec 14:00 UTC."},
		{Change{Number: 7, Kind: ChangeKindCode, State: ChangeScheduled, GoesLiveAt: at, StateReason: ChangeFreezeWait + " (Fri), then goes live at …"},
			"Approved; change #7 waits for the change freeze to end, then goes live at Thu 17 Dec 14:00 UTC."},
		{Change{Number: 7, State: ChangeScheduled, StateReason: "Approved, but no window is set"}, "Change #7 is approved but has no time to go live yet. Approved, but no window is set."},
		{Change{Number: 7, State: ChangeBuilding}, "Change #7 waits for its build; once built, a person approves it before it goes live."},
		{Change{Number: 7, State: ChangeGoingLive}, "Change #7 is going live now."},
		{Change{Number: 7, State: ChangeLive}, "Change #7 is live."},
		{Change{Number: 7, State: ChangeDeclined, StateReason: "Declined: not now"}, "Change #7 won't go live. Declined: not now."},
		{Change{Number: 7, State: ChangeCancelled}, "Change #7 won't go live. Cancelled."},
	} {
		if got := ChangeHeldWords(c.ch); got != c.want {
			t.Errorf("%s: %q, want %q", c.ch.State, got, c.want)
		}
	}
	// Only a change waiting for approval says who approves it, and where.
	if n := ChangeHeldNote(Change{Number: 7, State: ChangeWaitingApproval}); !strings.HasSuffix(n, ChangeApproveWhere) {
		t.Errorf("note: %q", n)
	}
	if n := ChangeHeldNote(Change{Number: 7, State: ChangeGoingLive}); strings.Contains(n, "approve") {
		t.Errorf("note of a change going live: %q", n)
	}
	for st, holds := range map[ChangeState]bool{ChangeBuilding: true, ChangeWaitingApproval: true, ChangeScheduled: true, ChangeGoingLive: false, ChangeLive: false, ChangeClosed: false} {
		if ChangeHolds(Change{State: st}) != holds {
			t.Errorf("ChangeHolds(%s) = %t", st, !holds)
		}
	}
}
