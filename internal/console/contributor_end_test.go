package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// contributorDaysMsg is the plain sentence for a bad number of days.
const contributorDaysMsg = "Access ends: give a number of days from 1 to 90, or leave it blank to keep access until removed."

// A contributor invited without days has no end date: they keep access
// until an admin removes them, well past the 90 days the old rule forced.
func TestContributorWithoutDaysHasNoEnd(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("boss@example.test", "a long test password", false)
	admin := e.browser("192.0.2.100")
	admin.mustSignIn("boss@example.test", "a long test password")
	con, conID := joinTeam(t, admin, "con@example.test", "contributor", "", "192.0.2.102")
	m, err := e.store.MembershipOf(conID)
	if err != nil || m.Role != RoleContributor || !m.Expires.IsZero() {
		t.Fatalf("membership %+v %v, want a contributor with no end", m, err)
	}
	if body := admin.do("GET", "/team", nil).Body.String(); !strings.Contains(body, "No end date") {
		t.Error("the team page does not say the contributor has no end")
	}
	e.clock.Advance(91 * 24 * time.Hour)
	con.cookies = map[string]*http.Cookie{}
	con.mustSignIn("con@example.test", "a long test password")
	if rec := con.do("GET", "/credentials", nil); rec.Code != http.StatusOK {
		t.Fatalf("after 91 days: %d, want 200", rec.Code)
	}
}

// A contributor invited with 10 days loses access after them, and their
// tokens never outlive that end.
func TestContributorWithDaysEnds(t *testing.T) {
	e := newTokenEnv(t)
	start := e.clock.Now()
	con, conID := joinTeam(t, e.b, "con@example.test", "contributor", "10", "192.0.2.43")
	end := start.Add(10 * 24 * time.Hour)
	if m, err := e.store.MembershipOf(conID); err != nil || !m.Expires.Equal(end) {
		t.Fatalf("membership %+v %v, want the end %v", m, err, end)
	}
	tb := mustTokens(t, e.postToken(codeForm(e.mustCode(con, nil).Get("code")), "hatch", e.secret))

	// Five minutes before the end, a refresh's tokens stop at the end.
	e.clock.Advance(end.Add(-5 * time.Minute).Sub(e.clock.Now()))
	next := e.refresh(tb.RefreshToken)
	if next.ExpiresIn != 300 {
		t.Errorf("expires_in %d, want 300", next.ExpiresIn)
	}
	if c := e.idClaims(next.IDToken); c["exp"] != float64(end.Unix()) {
		t.Errorf("ID token exp %v, want %d", c["exp"], end.Unix())
	}

	e.clock.Advance(start.Add(11 * 24 * time.Hour).Sub(e.clock.Now()))
	e.wantRefused("ended", next.RefreshToken)
	con.cookies = map[string]*http.Cookie{}
	con.mustSignIn("con@example.test", "a long test password")
	if rec := con.do("GET", "/credentials", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("after 11 days: %d, want 403", rec.Code)
	}
}

// Changing a developer to a contributor with no days gives no end date;
// with days, the end is that many days on.
func TestChangeToContributorWithoutDays(t *testing.T) {
	f := newTeam(t)
	tok := f.admin.csrf("/team")
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"contributor"}, "days": {""}}); rec.Code != http.StatusOK {
		t.Fatalf("change: %d %s", rec.Code, rec.Body.String())
	}
	m, err := f.e.store.MembershipOf(f.devID)
	if err != nil || m.Role != RoleContributor || !m.Expires.IsZero() {
		t.Fatalf("membership %+v %v, want a contributor with no end", m, err)
	}
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"contributor"}, "days": {"5"}}); rec.Code != http.StatusOK {
		t.Fatalf("change with days: %d", rec.Code)
	}
	if m, _ := f.e.store.MembershipOf(f.devID); !m.Expires.Equal(f.e.clock.Now().Add(5 * 24 * time.Hour)) {
		t.Fatalf("end %v, want 5 days on", m.Expires)
	}
	// Only a contributor may have an end date.
	if err := f.e.store.SetRole(m.TeamID, f.devID, RoleDeveloper, f.e.clock.Now().Add(time.Hour), f.e.clock.Now()); err == nil {
		t.Fatal("a developer was given an end date")
	}
	if err := f.e.store.SetRole(m.TeamID, f.devID, RoleContributor, time.Time{}, f.e.clock.Now()); err != nil {
		t.Fatalf("a contributor with no end: %v", err)
	}
}

// Days of 0, 91 or a non-number are refused with a plain sentence, in the
// invite form and the role form alike.
func TestContributorDaysRefused(t *testing.T) {
	f := newTeam(t)
	for _, days := range []string{"0", "91", "ten", "-3"} {
		res, link := teamInvite(t, f.admin, "contributor", days)
		if res.StatusCode != http.StatusBadRequest || link != "" {
			t.Errorf("invite with %q: %d %q", days, res.StatusCode, link)
		}
		rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {f.admin.csrf("/team")}, "role": {"contributor"}, "days": {days}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), contributorDaysMsg) {
			t.Errorf("role change with %q: %d", days, rec.Code)
		}
	}
	if m, _ := f.e.store.MembershipOf(f.devID); m.Role != RoleDeveloper {
		t.Fatalf("role %s after refused changes", m.Role)
	}
	page := f.admin.do("GET", "/team", nil).Body.String()
	if !strings.Contains(page, "Contributors only, up to 90 days. Leave it blank to keep access until removed.") {
		t.Error("the team page does not explain the optional days")
	}
}

// The contributor migration clears every contributor's end date, which the old
// rule forced, and leaves every other row alone.
func TestMigrationClearsContributorEnds(t *testing.T) {
	f := newTeam(t)
	db := f.e.store.db
	// A second contributor, and a developer row with a date the migration
	// must not touch.
	_, con2 := joinTeam(t, f.admin, "con2@example.test", "contributor", "7", "192.0.2.103")
	devEnd := ts(f.e.clock.Now().Add(48 * time.Hour))
	if _, err := db.Exec(`UPDATE memberships SET expires_at = ? WHERE account_id = ?`, devEnd, f.devID); err != nil {
		t.Fatal(err)
	}
	var inviteEnds int
	db.QueryRow(`SELECT count(*) FROM invites WHERE expires_at IS NOT NULL`).Scan(&inviteEnds)
	// Run that migration again on its own: later migrations follow it, so
	// rewinding the version would re-run them too.
	idx := -1
	for i, m := range migrations {
		if strings.Contains(m, "SET expires_at = NULL WHERE role = 'contributor'") {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("the contributor end-date migration is missing")
	}
	if _, err := db.Exec(migrations[idx]); err != nil {
		t.Fatal(err)
	}
	end := func(id int64) string {
		var s string
		if err := db.QueryRow(`SELECT COALESCE(expires_at, '') FROM memberships WHERE account_id = ?`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, id := range []int64{f.conID, con2} {
		if got := end(id); got != "" {
			t.Errorf("contributor %d still ends %q", id, got)
		}
	}
	if got := end(f.devID); got != devEnd {
		t.Errorf("developer end %q, want %q", got, devEnd)
	}
	if got := end(f.adminID); got != "" {
		t.Errorf("admin end %q", got)
	}
	var after int
	db.QueryRow(`SELECT count(*) FROM invites WHERE expires_at IS NOT NULL`).Scan(&after)
	if after != inviteEnds {
		t.Errorf("invite ends %d, want %d", after, inviteEnds)
	}
	var v int
	db.QueryRow(`SELECT version FROM schema_version`).Scan(&v)
	if v != len(migrations) {
		t.Errorf("schema version %d, want %d", v, len(migrations))
	}
}
