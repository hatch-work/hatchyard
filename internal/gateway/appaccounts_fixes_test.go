package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// tick runs the door's tick and waits for the switch-offs it started.
func (h *doorHarness) tick(t *testing.T) {
	t.Helper()
	h.g.DoorTick(context.Background())
	h.g.accts.dropsWG.Wait()
}

// Someone who leaves the team, with nothing changing on this server, is
// found by the tick's fresh read of the team and switched off.
func TestTeamLeaverFoundByTheTick(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	ui := h.fakeWebUI(t)
	h.turnOn(t)
	h.tick(t) // who may sign in: the whole team
	ui.took()

	h.console.mu.Lock()
	h.console.members = slices.DeleteFunc(h.console.members, func(m DoorMember) bool { return m.ID == 3 })
	h.console.mu.Unlock()
	// No reset of the gateway's copy, and no push: only the tick.
	h.clock.add(teamCheckEvery + time.Second)
	h.tick(t)
	if got := ui.took(); !slices.Contains(got, "POST /api/v1/users/u-3/update") {
		t.Fatalf("the leaver was not switched off: %v", got)
	}
	if ds := drops(t, h); len(ds) != 0 {
		t.Fatalf("left queued: %+v", ds)
	}
}

// A failed sign-in recovers when the app runs again: on when it is to
// have it, off when not. An address change stays failed.
func TestFailedSigninRecovers(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	h.turnOn(t)
	set := func(want bool, msg string) {
		t.Helper()
		if _, err := h.g.store.UpdateAppSignin(h.id, func(s *store.AppSignin) error {
			s.State, s.WantOn, s.Message = SigninFailed, want, msg
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	state := func() string {
		t.Helper()
		s, _ := h.g.store.AppSignin(h.id)
		return s.State
	}

	set(true, signinFailedOn)
	h.report(t, h.id, "running", "chat.example.com")
	if st := state(); st != SigninOn {
		t.Fatalf("to have it: %s", st)
	}
	h.g.flushPeople(context.Background())
	if p := f.lastPeople(t); len(p.Apps) != 1 || p.Apps[0].App != h.id {
		t.Fatalf("not listed once on again: %+v", p)
	}

	set(false, signinFailedOff)
	h.report(t, h.id, "needs-setup", "chat.example.com")
	if st := state(); st != SigninOff {
		t.Fatalf("not to have it: %s", st)
	}

	set(true, signinMovedText)
	h.report(t, h.id, "running", "chat.example.com")
	if st := state(); st != SigninFailed {
		t.Fatalf("an address change recovered by itself: %s", st)
	}
}

// The tick never turns off a client a person has just turned on again,
// even from a row it read before the turn-on.
func TestReconcileKeepsAFreshTurnOn(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	h.turnOn(t)
	seen, _ := h.g.store.AppSignin(h.id)
	seen.WantOn, seen.State = false, SigninOff // read before the turn-on
	h.g.reconcileSignin(context.Background(), seen)
	f.mu.Lock()
	dels := len(f.clientDEL)
	f.mu.Unlock()
	if s, _ := h.g.store.AppSignin(h.id); dels != 0 || !s.ClientLive || !s.WantOn {
		t.Fatalf("deletes %d, row %+v", dels, s)
	}
}

// Switch-offs run beside the tick: an app that never answers does not
// hold it up, and only one run goes at a time.
func TestAccountDropsDoNotHoldUpTheTick(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	ui := h.fakeWebUI(t)
	h.turnOn(t)
	h.push(t)
	if err := h.g.store.AddAccountDrop(h.id, 9, "cy@example.com"); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	ui.mu.Lock()
	ui.hang = hang
	ui.mu.Unlock()
	done := make(chan struct{})
	go func() {
		h.g.DoorTick(context.Background())
		h.g.DoorTick(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		close(hang)
		t.Fatal("the tick waited for the app")
	}
	close(hang)
	h.g.accts.dropsWG.Wait()
	if got := ui.took(); len(got) != 4 {
		t.Fatalf("one run, four calls: %v", got)
	}
}

// The console refusing the app's main address fails the turn-on with a
// reason, and the client it made goes again.
func TestSigninMainHostRefused(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	f.mu.Lock()
	f.refuse = []string{"chat.example.com"}
	f.mu.Unlock()
	code, _, raw := h.signin(t, h.id, true)
	if code != http.StatusConflict || !strings.Contains(raw, "chat.example.com doesn't belong to the team") {
		t.Fatalf("turn on: %d %s", code, raw)
	}
	f.mu.Lock()
	dels := slices.Clone(f.clientDEL)
	f.mu.Unlock()
	if !slices.Equal(dels, []string{h.id}) {
		t.Fatalf("client deletes: %v", dels)
	}
	if s, err := h.g.store.AppSignin(h.id); err == nil && (s.WantOn || s.ClientLive) {
		t.Fatalf("row: %+v", s)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("deploy queued: %+v", reqs)
	}
}

// New hosts reach the console at the next tick, with no restart; a new
// main host fails sign-in with a reason and restarts nothing.
func TestSigninFollowsHostChanges(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	h.turnOn(t)
	lastPUT := func() appClientRequest {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		var r appClientRequest
		json.Unmarshal(f.clientPUT[len(f.clientPUT)-1], &r)
		return r
	}
	puts := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.clientPUT)
	}

	n := puts()
	h.tick(t)
	if puts() != n {
		t.Fatal("hosts sent again with nothing changed")
	}
	h.report(t, h.id, "running", "chat.example.com", "www.chat.example.com")
	h.tick(t)
	if r := lastPUT(); puts() != n+1 || r.NewSecret || !slices.Equal(r.Hosts, []string{"chat.example.com", "www.chat.example.com"}) {
		t.Fatalf("new hosts: %d puts, %+v", puts(), r)
	}
	if s, _ := h.g.store.AppSignin(h.id); s.State != SigninOn {
		t.Fatalf("an added host changed the state: %+v", s)
	}

	h.report(t, h.id, "running", "talk.example.com")
	h.tick(t)
	s, _ := h.g.store.AppSignin(h.id)
	if s.State != SigninFailed || s.Message != signinMovedText || !s.WantOn {
		t.Fatalf("moved: %+v", s)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("a host change queued a deploy: %+v", reqs)
	}
	n = puts()
	h.tick(t)
	if puts() != n {
		t.Fatal("hosts sent again after the move")
	}
}

// An account whose email matches but whose id can't be read is tried
// again, not taken as "never signed in".
func TestRemovalRetriesAnUnreadableID(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	ui := h.fakeWebUI(t)
	h.turnOn(t)
	ui.mu.Lock()
	ui.users = []map[string]any{{"id": map[string]any{"n": 3}, "email": "cy@example.com"}}
	ui.mu.Unlock()
	if err := h.g.store.AddAccountDrop(h.id, 3, "cy@example.com"); err != nil {
		t.Fatal(err)
	}
	h.g.runAccountDrops(context.Background())
	if ds := drops(t, h); len(ds) != 1 || ds[0].Tries != 1 {
		t.Fatalf("queue: %+v", ds)
	}
}

// Observer keys read the apps without anyone's email address.
func TestObserverSeesNoRoles(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"roles": map[string]string{"ben@example.com": "reader"}}); code != 200 {
		t.Fatalf("roles: %d %s", code, raw)
	}
	observer, _, err := h.g.CreateKey(context.Background(), "overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	code, _, raw := h.do(t, observer, "GET", "/api/apps", nil)
	if code != 200 || strings.Contains(raw, "ben@example.com") || !strings.Contains(raw, `"roles":{}`) {
		t.Fatalf("observer: %d %s", code, raw)
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil); !strings.Contains(raw, "ben@example.com") {
		t.Fatalf("operator: %s", raw)
	}
}

// A roles change that would pass the limit once merged refuses the whole
// PATCH: who may open the app does not change either.
func TestPatchWithBadRolesChangesNothing(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	if _, err := h.g.store.UpdateApp(h.id, func(a *App) error {
		a.Roles = map[string]string{}
		for i := range maxAppRoles {
			a.Roles["p"+itoa64(int64(i))+"@example.com"] = AppRoleReader
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{
		"member_scope": "listed", "members": []int64{2},
		"roles": map[string]string{"ben@example.com": "admin"},
	})
	if code != http.StatusBadRequest || !strings.Contains(raw, "at most 500") {
		t.Fatalf("patch: %d %s", code, raw)
	}
	a, _, _ := h.g.store.GetApp(h.id)
	if curScope(a) != MemberScopeTeam || len(a.Roles) != maxAppRoles {
		t.Fatalf("saved part of it: scope %s, %d roles", a.MemberScope, len(a.Roles))
	}
}

// When the sign-in can't be saved after the console made the client, the
// client goes again.
func TestSigninSaveFailureTurnsTheClientOff(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	h.g.accts.failSave = func() error { return errors.New("the disk is full") }
	if code, _, raw := h.signin(t, h.id, true); code < 400 {
		t.Fatalf("turn on: %d %s", code, raw)
	}
	f.mu.Lock()
	dels := slices.Clone(f.clientDEL)
	f.mu.Unlock()
	if !slices.Equal(dels, []string{h.id}) {
		t.Fatalf("client deletes: %v", dels)
	}
}

// Who could sign in is counted from the same members the console is sent.
func TestEligibleUsesTheSentMembers(t *testing.T) {
	a := App{ID: fixtureApp, MemberScope: MemberScopeListed}
	for i := range maxPeopleMembers + 1 {
		a.Members = append(a.Members, int64(i+1))
	}
	last := int64(maxPeopleMembers + 1)
	team := []DoorMember{{ID: last, Email: "late@example.com", Role: "contributor"}}
	sent := peopleOf([]App{a}, team)[0].Members
	_, ok := eligibleOn(a, team)[last]
	if ok != slices.Contains(sent, last) {
		t.Fatalf("eligible %v, sent %v", ok, slices.Contains(sent, last))
	}
}
