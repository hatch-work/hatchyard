package console

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// addCredential posts the add form for a type.
func (b *browser) addCredential(typ, label, scope string, fields url.Values) *httptest.ResponseRecorder {
	b.e.t.Helper()
	tok := b.csrf("/credentials/new?type=" + typ)
	f := url.Values{"csrf": {tok}, "type": {typ}, "label": {label}, "scope": {scope}}
	for k, v := range fields {
		f[k] = v
	}
	return b.do("POST", "/credentials", f)
}

// mustAddCredential adds a credential and returns its id.
func (b *browser) mustAddCredential(typ, label, scope string, fields url.Values) string {
	b.e.t.Helper()
	rec := b.addCredential(typ, label, scope, fields)
	if rec.Code != http.StatusSeeOther {
		b.e.t.Fatalf("add credential %s: %d %s", label, rec.Code, rec.Body.String())
	}
	var id string
	if err := b.e.store.db.QueryRow(`SELECT id FROM credentials WHERE label = ? ORDER BY rowid DESC LIMIT 1`, label).Scan(&id); err != nil {
		b.e.t.Fatal(err)
	}
	return id
}

// joinTeam makes a team invite as admin and signs a new account up with it.
func joinTeam(t *testing.T, admin *browser, email, role, days, ip string) (*browser, int64) {
	t.Helper()
	tok := admin.csrf("/team")
	rec := admin.do("POST", "/team/invites", url.Values{"csrf": {tok}, "role": {role}, "days": {days}})
	if rec.Code != http.StatusCreated {
		t.Fatalf("team invite: %d %s", rec.Code, rec.Body.String())
	}
	m := inviteLinkRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatal("no invite link")
	}
	b := admin.e.browser(ip)
	if rec := signUp(b, "/invite/"+m[2], email, "a long test password"); rec.Code != http.StatusSeeOther {
		t.Fatalf("sign up: %d %s", rec.Code, rec.Body.String())
	}
	a, err := admin.e.store.AccountByEmail(email)
	if err != nil {
		t.Fatal(err)
	}
	return b, a.ID
}

type teamFixture struct {
	e                     *testEnv
	admin, dev, con       *browser
	adminID, devID, conID int64
	teamC, adminP, devP   string
	conP                  string
}

func ghTok(c string) url.Values { return url.Values{"f_token": {"ghp_" + strings.Repeat(c, 36)}} }

func newTeam(t *testing.T) *teamFixture {
	e := newEnv(t, "")
	f := &teamFixture{e: e}
	f.adminID = e.addAccount("boss@example.test", "a long test password", false)
	f.admin = e.browser("192.0.2.100")
	f.admin.mustSignIn("boss@example.test", "a long test password")
	f.dev, f.devID = joinTeam(t, f.admin, "dev@example.test", "developer", "", "192.0.2.101")
	f.con, f.conID = joinTeam(t, f.admin, "con@example.test", "contributor", "30", "192.0.2.102")
	f.teamC = f.admin.mustAddCredential("github.token", "Team token", "team", ghTok("T"))
	f.adminP = f.admin.mustAddCredential("github.token", "Boss token", "me", ghTok("B"))
	f.devP = f.dev.mustAddCredential("github.token", "Dev token", "me", ghTok("D"))
	f.conP = f.con.mustAddCredential("github.token", "Con token", "me", ghTok("C"))
	return f
}

// The role matrix: every team and credential route, for each role.
func TestCredentialRoleMatrix(t *testing.T) {
	f := newTeam(t)
	type c struct {
		who    string
		method string
		path   string
		form   url.Values
		want   int
	}
	browsers := map[string]*browser{"admin": f.admin, "dev": f.dev, "con": f.con}
	edit := func(id string) string { return "/credentials/" + id + "/edit" }
	del := func(id string) string { return "/credentials/" + id + "/delete" }
	wrongConfirm := url.Values{"confirm": {"not the name"}}
	sameValues := url.Values{"label": {""}}
	var cases []c
	for _, who := range []string{"admin", "dev", "con"} {
		cases = append(cases,
			c{who, "GET", "/credentials", nil, 200},
			c{who, "GET", "/credentials/new", nil, 200},
			c{who, "GET", "/credentials/new?type=smtp", nil, 200},
		)
	}
	cases = append(cases,
		// Team credential.
		c{"admin", "GET", edit(f.teamC), nil, 200}, c{"dev", "GET", edit(f.teamC), nil, 403}, c{"con", "GET", edit(f.teamC), nil, 404},
		c{"admin", "POST", edit(f.teamC), sameValues, 200}, c{"dev", "POST", edit(f.teamC), sameValues, 403}, c{"con", "POST", edit(f.teamC), sameValues, 404},
		c{"admin", "GET", del(f.teamC), nil, 200}, c{"dev", "GET", del(f.teamC), nil, 403}, c{"con", "GET", del(f.teamC), nil, 404},
		c{"admin", "POST", del(f.teamC), wrongConfirm, 400}, c{"dev", "POST", del(f.teamC), wrongConfirm, 403}, c{"con", "POST", del(f.teamC), wrongConfirm, 404},
		// The developer's personal credential: only they change it; an admin may delete it.
		c{"admin", "GET", edit(f.devP), nil, 403}, c{"dev", "GET", edit(f.devP), nil, 200}, c{"con", "GET", edit(f.devP), nil, 404},
		c{"admin", "POST", edit(f.devP), sameValues, 403}, c{"dev", "POST", edit(f.devP), sameValues, 200}, c{"con", "POST", edit(f.devP), sameValues, 404},
		c{"admin", "GET", del(f.devP), nil, 200}, c{"dev", "GET", del(f.devP), nil, 200}, c{"con", "GET", del(f.devP), nil, 404},
		c{"admin", "POST", del(f.devP), wrongConfirm, 400}, c{"dev", "POST", del(f.devP), wrongConfirm, 400}, c{"con", "POST", del(f.devP), wrongConfirm, 404},
		// The admin's personal credential: hidden from the others.
		c{"dev", "GET", edit(f.adminP), nil, 404}, c{"con", "GET", del(f.adminP), nil, 404}, c{"admin", "GET", edit(f.adminP), nil, 200},
		// The contributor's own.
		c{"con", "GET", edit(f.conP), nil, 200}, c{"con", "POST", edit(f.conP), sameValues, 200}, c{"con", "POST", del(f.conP), wrongConfirm, 400},
		c{"dev", "GET", edit(f.conP), nil, 404},
		// Creating.
		c{"admin", "POST", "/credentials", url.Values{"type": {"github.token"}, "label": {"x1"}, "scope": {"team"}, "f_token": ghTok("X")["f_token"]}, 303},
		c{"dev", "POST", "/credentials", url.Values{"type": {"github.token"}, "label": {"x2"}, "scope": {"team"}, "f_token": ghTok("Y")["f_token"]}, 403},
		c{"con", "POST", "/credentials", url.Values{"type": {"github.token"}, "label": {"x3"}, "scope": {"team"}, "f_token": ghTok("Z")["f_token"]}, 403},
		c{"con", "POST", "/credentials", url.Values{"type": {"github.token"}, "label": {"x4"}, "scope": {"me"}, "f_token": ghTok("W")["f_token"]}, 303},
		// The team page and member routes.
		c{"admin", "GET", "/team", nil, 200}, c{"dev", "GET", "/team", nil, 200}, c{"con", "GET", "/team", nil, 403},
		c{"dev", "POST", "/team/invites", url.Values{"role": {"developer"}}, 403}, c{"con", "POST", "/team/invites", url.Values{"role": {"developer"}}, 403},
		c{"admin", "POST", "/team/members/" + itoa(f.devID) + "/role", url.Values{"confirm": {"yes"}, "role": {"boss"}}, 400},
		c{"dev", "POST", "/team/members/" + itoa(f.conID) + "/role", url.Values{"confirm": {"yes"}, "role": {"admin"}}, 403},
		c{"con", "POST", "/team/members/" + itoa(f.conID) + "/role", url.Values{"confirm": {"yes"}, "role": {"admin"}}, 403},
		c{"admin", "POST", "/team/members/" + itoa(f.adminID) + "/remove", nil, 400},
		c{"dev", "POST", "/team/members/" + itoa(f.conID) + "/remove", nil, 403},
		c{"con", "POST", "/team/members/" + itoa(f.devID) + "/remove", nil, 403},
		c{"admin", "POST", "/team/members/999999/remove", nil, 404},
	)
	for _, tc := range cases {
		b := browsers[tc.who]
		form := tc.form
		if tc.method == "POST" {
			form = url.Values{"csrf": {b.csrf("/account")}}
			for k, v := range tc.form {
				form[k] = v
			}
		}
		rec := b.do(tc.method, tc.path, form)
		if rec.Code != tc.want {
			t.Errorf("%s %s %s: %d, want %d", tc.who, tc.method, tc.path, rec.Code, tc.want)
		}
	}
	// Nothing was deleted or orphaned, and roles stand.
	var n int
	f.e.store.db.QueryRow(`SELECT count(*) FROM credentials WHERE orphaned_at IS NULL`).Scan(&n)
	if n != 6 {
		t.Fatalf("%d credentials, want 6", n)
	}
	if m, _ := f.e.store.MembershipOf(f.conID); m.Role != RoleContributor {
		t.Fatalf("contributor's role = %s", m.Role)
	}

	// What each role sees on the list.
	list := func(b *browser) string { return b.do("GET", "/credentials", nil).Body.String() }
	for who, want := range map[string][2][]string{
		"admin": {{"Team token", "Boss token", "Dev token", "Con token", "dev@example.test", "con@example.test"}, nil},
		"dev":   {{"Team token", "Dev token"}, {"Boss token", "Con token"}},
		"con":   {{"Con token"}, {"Team token", "Boss token", "Dev token"}},
	} {
		body := list(browsers[who])
		for _, s := range want[0] {
			if !strings.Contains(body, s) {
				t.Errorf("%s does not see %q", who, s)
			}
		}
		for _, s := range want[1] {
			if strings.Contains(body, s) {
				t.Errorf("%s sees %q", who, s)
			}
		}
	}
}

func TestCredentialEditShowsOnlyHints(t *testing.T) {
	f := newTeam(t)
	id := f.admin.mustAddCredential("smtp", "Mail", "team", url.Values{
		"f_host": {"smtp.mail.example.test"}, "f_port": {"587"}, "f_user": {"mailer-account"}, "f_password": {"the smtp password value"}})
	body := f.admin.do("GET", "/credentials/"+id+"/edit", nil).Body.String()
	for _, want := range []string{"ends in test", "ends in ount", "Password (set)", "Port (set)"} {
		if !strings.Contains(body, want) {
			t.Errorf("edit page missing %q", want)
		}
	}
	// Replace the password only; the rest stays.
	tok := f.admin.csrf("/credentials/" + id + "/edit")
	rec := f.admin.do("POST", "/credentials/"+id+"/edit", url.Values{"csrf": {tok}, "label": {"Mail server"}, "f_password": {"a new smtp password"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("replace: %d %s", rec.Code, rec.Body.String())
	}
	am, _ := f.e.store.MembershipOf(f.adminID)
	if err := f.e.srv.vault.Bind(t.Context(), am.vaultMember(), id, "mail-app"); err != nil {
		t.Fatal(err)
	}
	vals, err := f.e.srv.vault.Resolve(t.Context(), teamOf(t, f.e, f.adminID), "mail-app", vault.Ref{CredentialID: id})
	if err != nil || vals["password"] != "a new smtp password" || vals["host"] != "smtp.mail.example.test" {
		t.Fatalf("after replace: %v", err)
	}
	// A bad value is refused without echoing anything typed.
	rec = f.admin.do("POST", "/credentials/"+id+"/edit", url.Values{"csrf": {tok}, "f_port": {"not-a-port-number"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Port does not look right") {
		t.Fatalf("bad port: %d %s", rec.Code, rec.Body.String())
	}
	rec = f.admin.addCredential("openai.api_key", "Bad key", "team", url.Values{"f_key": {"not-an-openai-key"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "API key does not look right") {
		t.Fatalf("bad key: %d", rec.Code)
	}
	// Typed confirmation deletes.
	tok = f.admin.csrf("/credentials/" + id + "/delete")
	if rec := f.admin.do("POST", "/credentials/"+id+"/delete", url.Values{"csrf": {tok}, "confirm": {"Mail server"}}); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := f.admin.do("GET", "/credentials/"+id+"/edit", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("after delete: %d", rec.Code)
	}
}

func teamOf(t *testing.T, e *testEnv, acct int64) int64 {
	t.Helper()
	m, err := e.store.MembershipOf(acct)
	if err != nil {
		t.Fatal(err)
	}
	return m.TeamID
}

func TestContributorExpiry(t *testing.T) {
	f := newTeam(t)
	if !strings.Contains(f.admin.do("GET", "/team", nil).Body.String(), "2027-01-03") {
		t.Fatal("the team page does not show the contributor's end date")
	}
	// Sessions idle out after 12 hours, so sign in again near the end.
	f.e.clock.Advance(29*24*time.Hour + 20*time.Hour)
	f.con.mustSignIn("con@example.test", "a long test password")
	f.admin.mustSignIn("boss@example.test", "a long test password")
	if rec := f.con.do("GET", "/credentials", nil); rec.Code != http.StatusOK {
		t.Fatalf("before the end: %d", rec.Code)
	}
	f.e.clock.Advance(5 * time.Hour)
	for _, p := range []string{"/", "/credentials", "/account", "/credentials/" + f.conP + "/edit"} {
		rec := f.con.do("GET", p, nil)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Your access has ended") {
			t.Fatalf("after the end, %s: %d", p, rec.Code)
		}
	}
	tok := csrfField.FindStringSubmatch(f.con.last.Body.String())[1]
	if rec := f.con.do("POST", "/credentials", url.Values{"csrf": {tok}, "type": {"github.token"}, "label": {"late"}, "scope": {"me"}, "f_token": ghTok("L")["f_token"]}); rec.Code != http.StatusForbidden {
		t.Fatalf("an expired contributor posted: %d", rec.Code)
	}
	if rec := f.con.do("POST", "/signout", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("an expired contributor cannot sign out: %d", rec.Code)
	}
	// An admin renews: access is back.
	f.con.mustSignIn("con@example.test", "a long test password")
	tok = f.admin.csrf("/team")
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.conID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"contributor"}, "days": {"10"}}); rec.Code != http.StatusOK {
		t.Fatalf("renew: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.con.do("GET", "/credentials", nil); rec.Code != http.StatusOK {
		t.Fatalf("after renewal: %d", rec.Code)
	}
	// A chosen end is 1 to 90 days; blank means no end (contributor_end_test.go).
	for _, days := range []string{"0", "91", "x"} {
		if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"contributor"}, "days": {days}}); rec.Code != http.StatusBadRequest {
			t.Errorf("days %q: %d", days, rec.Code)
		}
		if rec := f.admin.do("POST", "/team/invites", url.Values{"csrf": {tok}, "role": {"contributor"}, "days": {days}}); rec.Code != http.StatusBadRequest {
			t.Errorf("invite days %q: %d", days, rec.Code)
		}
	}
}

func TestLastTeamAdmin(t *testing.T) {
	f := newTeam(t)
	tok := f.admin.csrf("/team")
	rec := f.admin.do("POST", "/team/members/"+itoa(f.adminID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"developer"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "last admin") {
		t.Fatalf("demoting the last admin: %d", rec.Code)
	}
	if _, err := f.e.store.RemoveMember(teamOf(t, f.e, f.adminID), f.adminID, f.e.clock.Now()); !errors.Is(err, ErrLastTeamAdmin) {
		t.Fatalf("removing the last admin: %v", err)
	}
	// With a second admin, the first may step down.
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"admin"}}); rec.Code != http.StatusOK {
		t.Fatalf("promote: %d", rec.Code)
	}
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.adminID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"developer"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("step down: %d", rec.Code)
	}
	if rec := f.admin.do("GET", "/team/members/"+itoa(f.conID)+"/remove", nil); rec.Code == http.StatusOK {
		t.Fatal("a GET removed someone")
	}
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.conID)+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusForbidden {
		t.Fatalf("a former admin removed someone: %d", rec.Code)
	}
}

func TestRemoveMemberOrphansCredentials(t *testing.T) {
	f := newTeam(t)
	team := teamOf(t, f.e, f.adminID)
	ctx := t.Context()
	// The developer binds their own token to an app; it resolves.
	dm, _ := f.e.store.MembershipOf(f.devID)
	if err := f.e.srv.vault.Bind(ctx, dm.vaultMember(), f.devP, "app-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.srv.vault.Resolve(ctx, team, "app-1", vault.Ref{Type: "github.token", Owner: itoa(f.devID)}); err != nil {
		t.Fatalf("before removal: %v", err)
	}
	tok := f.admin.csrf("/team")
	rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/remove", url.Values{"csrf": {tok}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "revoke them at the provider") {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := f.e.store.MembershipOf(f.devID); !errors.Is(err, ErrNotFound) {
		t.Fatal("the membership is still there")
	}
	if n, _ := f.e.store.CountSessions(f.devID); n != 0 {
		t.Fatal("the removed member is still signed in")
	}
	if rec := f.dev.do("GET", "/credentials", nil); rec.Code == http.StatusOK {
		t.Fatal("the removed member still sees credentials")
	}
	if _, err := f.e.srv.vault.Resolve(ctx, team, "app-1", vault.Ref{CredentialID: f.devP}); !errors.Is(err, vault.ErrUnusable) {
		t.Fatalf("an orphaned credential resolved: %v", err)
	}
	var sealed []byte
	f.e.store.db.QueryRow(`SELECT sealed_fields FROM credentials WHERE id = ?`, f.devP).Scan(&sealed)
	if len(sealed) == 0 {
		t.Fatal("the orphaned credential was not kept")
	}
	body := f.admin.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(body, "1 credential(s) belonged to people who left the team") || !strings.Contains(body, "dev@example.test (left the team)") {
		t.Fatalf("no orphan notice: %s", body)
	}
	// Only an admin may delete it; nobody may change it.
	if rec := f.admin.do("GET", "/credentials/"+f.devP+"/edit", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("edit orphan: %d", rec.Code)
	}
	tok = f.admin.csrf("/credentials/" + f.devP + "/delete")
	if rec := f.admin.do("POST", "/credentials/"+f.devP+"/delete", url.Values{"csrf": {tok}, "confirm": {"Dev token"}}); rec.Code != http.StatusOK {
		t.Fatalf("delete orphan: %d", rec.Code)
	}
	var audits int
	f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'member_removed'`).Scan(&audits)
	if audits != 1 {
		t.Fatal("no audit row for the removal")
	}
}

// Every account made before teams gets a team of its own, as its admin;
// an invite made before teams still gives a team of its own.
func TestMigrationGivesEachAccountATeam(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(ON)")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations[:4] {
		if _, err := db.Exec(m); err != nil {
			t.Fatal(err)
		}
	}
	db.Exec(`UPDATE schema_version SET version = 4`)
	now := ts(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	db.Exec(`INSERT INTO accounts (id, email, password_hash, admin, created_at) VALUES (5, 'old-admin@example.test', 'x', 1, ?), (9, 'old-user@example.test', 'x', 0, ?)`, now, now)
	db.Exec(`INSERT INTO invites (token_hash, created_by, created_at, expires_at) VALUES ('h', 5, ?, '2099-01-01T00:00:00.000000000Z')`, now)
	db.Close()

	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seen := map[int64]bool{}
	for _, id := range []int64{5, 9} {
		m, err := st.MembershipOf(id)
		if err != nil || m.Role != RoleAdmin || !m.Expires.IsZero() {
			t.Fatalf("account %d: %+v %v", id, m, err)
		}
		if seen[m.TeamID] {
			t.Fatal("two old accounts share a team")
		}
		seen[m.TeamID] = true
	}
	inv, err := st.OpenInvite("h", time.Now())
	if err != nil || inv.TeamID != 0 {
		t.Fatalf("old invite: %+v %v", inv, err)
	}
	id, err := st.RedeemInvite("h", "new@example.test", "x", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.MembershipOf(id)
	if err != nil || m.Role != RoleAdmin || seen[m.TeamID] {
		t.Fatalf("new account from an old invite: %+v %v", m, err)
	}
	// A new team's id does not collide with the migrated ones.
	nid, _ := st.CreateAccount("later@example.test", "x", false, time.Now())
	if lm, _ := st.MembershipOf(nid); seen[lm.TeamID] || lm.TeamID == m.TeamID {
		t.Fatalf("new team id %d collides", lm.TeamID)
	}
}

// A team invite joins the team with its role; the admin page's invite makes
// a team of its own.
func TestInvitesCarryTheTeam(t *testing.T) {
	f := newTeam(t)
	team := teamOf(t, f.e, f.adminID)
	if dm, _ := f.e.store.MembershipOf(f.devID); dm.TeamID != team || dm.Role != RoleDeveloper || !dm.Expires.IsZero() {
		t.Fatalf("developer: %+v", dm)
	}
	cm, _ := f.e.store.MembershipOf(f.conID)
	if cm.TeamID != team || cm.Role != RoleContributor || !cm.Expires.Equal(f.e.clock.Now().Add(30*24*time.Hour)) {
		t.Fatalf("contributor: %+v", cm)
	}
	e, admin := adminEnv(t)
	path, _ := newInvite(t, admin, "")
	b := e.browser("192.0.2.140")
	if rec := signUp(b, path, "solo@example.test", "a long test password"); rec.Code != http.StatusSeeOther {
		t.Fatalf("sign up: %d", rec.Code)
	}
	solo, _ := e.store.AccountByEmail("solo@example.test")
	adm, _ := e.store.AccountByEmail("admin@example.test")
	sm, _ := e.store.MembershipOf(solo.ID)
	am, _ := e.store.MembershipOf(adm.ID)
	if sm.TeamID == am.TeamID || sm.Role != RoleAdmin {
		t.Fatalf("an admin-page invite: %+v vs %+v", sm, am)
	}
}
