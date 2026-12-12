package store

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func TestAppAccessRoundTrip(t *testing.T) {
	s := openTestStore(t)
	a := model.App{ID: "0123456789abcdef0123456789abcdef", Name: "wiki", Recipe: "r", Namespace: "app-wiki", State: "new", Access: model.AccessMembers}
	if err := s.InsertApp(a, "k"); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.GetApp(a.ID)
	if err != nil || got.Access != model.AccessMembers || got.Members == nil || len(got.Members) != 0 {
		t.Fatalf("a new private app: %q %v %v", got.Access, got.Members, err)
	}
	if _, err = s.UpdateApp(a.ID, func(x *model.App) error { x.Members = []int64{3, 8}; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(a.ID); got.Access != model.AccessMembers || !slices.Equal(got.Members, []int64{3, 8}) {
		t.Fatalf("people read back: %q %v", got.Access, got.Members)
	}
	// Anyone keeps the list, so choosing members again brings it back.
	if _, err = s.UpdateApp(a.ID, func(x *model.App) error { x.Access = model.AccessAnyone; return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(a.ID); got.Access != model.AccessAnyone || !slices.Equal(got.Members, []int64{3, 8}) {
		t.Fatalf("anyone read back: %q %v", got.Access, got.Members)
	}
	// Only the people listed, and nobody listed: kept as such, never read
	// back as the whole team.
	if _, err = s.UpdateApp(a.ID, func(x *model.App) error {
		x.Access, x.MemberScope, x.Members = model.AccessMembers, model.MemberScopeListed, []int64{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(a.ID); got.MemberScope != model.MemberScopeListed || len(got.Members) != 0 || got.Members == nil {
		t.Fatalf("listed, nobody: %q %v", got.MemberScope, got.Members)
	}
	// A record with people listed and no scope reads as only them; with
	// nobody listed, as the team.
	for raw, want := range map[string]string{
		`{"access":"members","members":[3]}`:                         model.MemberScopeListed,
		`{"access":"members","members":[]}`:                          model.MemberScopeTeam,
		`{"access":"members","member_scope":"team","members":[3]}`:   model.MemberScopeTeam,
		`{"access":"members","member_scope":"listed","members":[]}`:  model.MemberScopeListed,
		`{"access":"members","member_scope":"someone","members":[]}`: model.MemberScopeListed,
	} {
		if _, err := s.db.Exec(`UPDATE apps SET access_json = ? WHERE id = ?`, raw, a.ID); err != nil {
			t.Fatal(err)
		}
		if got, _, _ = s.GetApp(a.ID); got.MemberScope != want {
			t.Errorf("%s read as %q, want %q", raw, got.MemberScope, want)
		}
	}
	// The team's scope is written out, so it never reads as listed.
	if _, err = s.UpdateApp(a.ID, func(x *model.App) error {
		x.Access, x.MemberScope, x.Members = model.AccessMembers, model.MemberScopeTeam, []int64{3}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(a.ID); got.MemberScope != model.MemberScopeTeam {
		t.Fatalf("team with people listed read back as %q", got.MemberScope)
	}
	// A record from before the door reads as anyone.
	b := model.App{ID: "fedcba9876543210fedcba9876543210", Name: "old", Recipe: "r", Namespace: "app-old", State: "running"}
	if err := s.InsertApp(b, "k"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ = s.GetApp(b.ID); got.Access != model.AccessAnyone || got.Members == nil || got.MemberScope != model.MemberScopeTeam {
		t.Fatalf("old app: %q %v", got.Access, got.Members)
	}
}

func TestDoorSessions(t *testing.T) {
	s := openTestStore(t)
	if _, err := s.InstallID("i1"); err != nil {
		t.Fatal(err)
	}
	if v, err := s.DoorClient(); err != nil || v != "" {
		t.Fatalf("no client: %q %v", v, err)
	}
	if err := s.SetDoorClient(`{"client_id":"gw-1"}`); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.DoorClient(); v != `{"client_id":"gw-1"}` {
		t.Fatalf("client read back: %q", v)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	d := DoorSession{IDHash: "h1", AppID: "a", Sub: "7", Email: "pat@example.com", TeamID: "4", Role: "developer", Refresh: []byte{1, 2},
		CheckedAt: now, ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	if err := s.PutDoorSession(d); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDoorSession("h1")
	if err != nil || got.Sub != "7" || !got.CheckedAt.Equal(now) || !got.ExpiresAt.Equal(now.Add(time.Hour)) || string(got.Refresh) != "\x01\x02" {
		t.Fatalf("session read back: %+v %v", got, err)
	}
	if n, err := s.PruneDoorSessions(now.Add(30 * time.Minute)); err != nil || n != 0 {
		t.Fatalf("pruned a live session: %d %v", n, err)
	}
	if n, err := s.PruneDoorSessions(now.Add(2 * time.Hour)); err != nil || n != 1 {
		t.Fatalf("did not prune an ended session: %d %v", n, err)
	}
	if _, err := s.GetDoorSession("h1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pruned session: %v", err)
	}
	// One app's sessions go; another's stay.
	for i, app := range []string{"a", "a", "b"} {
		d.IDHash, d.AppID = "s"+strconv.Itoa(i), app
		if err := s.PutDoorSession(d); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.DeleteDoorSessionsForApp("a"); err != nil || n != 2 {
		t.Fatalf("app a's sessions: %d %v", n, err)
	}
	if _, err := s.GetDoorSession("s2"); err != nil {
		t.Fatalf("app b's session went too: %v", err)
	}
}
