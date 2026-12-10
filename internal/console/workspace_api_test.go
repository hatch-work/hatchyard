package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fixtureIP is the address the fixture's server and order carry: it must
// never reach Hatch.
const fixtureIP = "192.0.2.10"

// tokensOf signs the person in browser b in to Hatch and returns the
// tokens.
func (e *tokenEnv) tokensOf(b *browser) tokenBody {
	e.t.Helper()
	code := e.mustCode(b, nil).Get("code")
	return mustTokens(e.t, e.postToken(codeForm(code), "hatch", e.secret))
}

// workspace is GET /api/workspace with token, wanting a 200.
func (e *tokenEnv) workspace(token string) *httptest.ResponseRecorder {
	e.t.Helper()
	rec := e.bearerGet("/api/workspace", token)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("workspace: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		e.t.Errorf("workspace headers %v", rec.Header())
	}
	return rec
}

// addTeamInstall stores a server in the member's team, at fixtureIP.
func (e *tokenEnv) addTeamInstall(id string) {
	e.t.Helper()
	in := Install{ID: id, TeamID: teamOf(e.t, e.testEnv, e.acct), AccountID: e.acct, Name: "Box " + id,
		URL: "https://" + id + ".example.test", InstallID: "gw-" + id, SealedKey: []byte{1}, CreatedAt: e.clock.Now(), PinIP: fixtureIP}
	if err := e.store.CreateInstall(in); err != nil {
		e.t.Fatal(err)
	}
}

// addTeamOrder stores an order of the member's team in state, with a size
// slug and a reason that names fixtureIP.
func (e *tokenEnv) addTeamOrder(id, state string) {
	e.t.Helper()
	now := ts(e.clock.Now())
	if _, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, reason, token_expires_at, region, size, image, created_at, updated_at)
		VALUES (?, ?, ?, 'Hosted box', ?, ?, ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?)`,
		id, e.acct, teamOf(e.t, e.testEnv, e.acct), state, "the server at "+fixtureIP+" is down: failed", now, now, now); err != nil {
		e.t.Fatal(err)
	}
}

// putApps stores a read of install id whose apps are in states.
func (e *tokenEnv) putApps(id string, states ...string) {
	e.t.Helper()
	var sn stackSnap
	for i, st := range states {
		sn.Apps = append(sn.Apps, snapApp{Name: "app" + strconv.Itoa(i), Recipe: "wiki", State: st, URL: "http://" + fixtureIP})
	}
	b, err := json.Marshal(sn)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.PutOverviewRead(id, string(b), e.clock.Now()); err != nil {
		e.t.Fatal(err)
	}
}

// wordsOf is the workspace's status and line.
func wordsOf(t *testing.T, rec *httptest.ResponseRecorder) (string, string) {
	t.Helper()
	var v struct {
		Workspace struct{ Status, Line string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v.Workspace.Status, v.Workspace.Line
}

func TestWorkspaceNeedsTeamScope(t *testing.T) {
	e := newTokenEnv(t)
	code := e.mustCode(e.b, func(q url.Values) { q.Set("scope", "openid email profile") }).Get("code")
	tb := mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
	rec := e.bearerGet("/api/workspace", tb.AccessToken)
	if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"insufficient_scope"}` {
		t.Errorf("%d %s, want 403 insufficient_scope", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer error="insufficient_scope", scope="hatchyard:team"` {
		t.Errorf("WWW-Authenticate %q", got)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v", rec.Header())
	}
}

func TestWorkspaceShape(t *testing.T) {
	e := newTokenEnv(t)
	e.addTeamInstall("i1")
	tb := e.signInTokens()
	m, err := e.store.MembershipOf(e.acct)
	if err != nil {
		t.Fatal(err)
	}
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	want := `{"team":{"id":"` + strconv.FormatInt(m.TeamID, 10) + `","name":` + q(m.TeamName) + `,"short_name":` + q(m.TeamShortName) + `},` +
		`"role":"admin","workspace":{"status":"Running","line":"Your workspace is running."},"plan":null,"server":{"exists":true},` +
		`"links":{"team":"https://console.example.test/team"}}`
	rec := e.workspace(tb.AccessToken)
	if got := rec.Body.String(); got != want {
		t.Errorf("answer\n %s\nwant\n %s", got, want)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("a CORS header was sent")
	}
	// Read live: a new team name shows with the same token.
	if _, err := e.store.db.Exec(`UPDATE teams SET name = 'Example Bakery' WHERE id = ?`, m.TeamID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.workspace(tb.AccessToken).Body.String(), `"name":"Example Bakery"`) {
		t.Error("the team name was not read live")
	}
}

func TestWorkspaceTeamLinkOnlyForAdmins(t *testing.T) {
	e := newTokenEnv(t)
	dev, _ := joinTeam(t, e.b, "dev@example.test", "developer", "", "192.0.2.41")
	con, _ := joinTeam(t, e.b, "con@example.test", "contributor", "30", "192.0.2.42")
	for name, b := range map[string]*browser{"developer": dev, "contributor": con} {
		m := jsonMap(t, e.workspace(e.tokensOf(b).AccessToken))
		if _, ok := m["links"]; ok {
			t.Errorf("%s sees links: %v", name, m["links"])
		}
		if m["role"] != name {
			t.Errorf("%s: role %v", name, m["role"])
		}
	}
	m := jsonMap(t, e.workspace(e.signInTokens().AccessToken))
	links, ok := m["links"].(map[string]any)
	if !ok || len(links) != 1 || links["team"] != testPublicURL+"/team" {
		t.Errorf("admin links %v, want only team", m["links"])
	}
}

func TestWorkspaceStatusWords(t *testing.T) {
	cases := []struct {
		name         string
		dev          bool
		setup        func(e *tokenEnv)
		status, line string
		exists       bool
	}{
		{"waiting order", false, func(e *tokenEnv) { e.addTeamOrder("o1", orderBooting) },
			"Setting up", "We're setting up your workspace. This takes a few minutes.", false},
		{"waiting order beside a failed one", false, func(e *tokenEnv) {
			e.addTeamOrder("o1", orderFailed)
			e.addTeamOrder("o2", orderInstalling)
		}, "Setting up", "We're setting up your workspace. This takes a few minutes.", false},
		{"failed order, no server", false, func(e *tokenEnv) { e.addTeamOrder("o1", orderFailed) },
			"Setting up", "This is taking longer than usual. We have been told and are working on it.", false},
		{"deleted order only", false, func(e *tokenEnv) { e.addTeamOrder("o1", orderDeleted) },
			"Needs your input", "Your team has no workspace yet. Add one in the console.", false},
		{"nothing, admin", false, func(*tokenEnv) {},
			"Needs your input", "Your team has no workspace yet. Add one in the console.", false},
		{"nothing, developer", true, func(*tokenEnv) {},
			"Needs your input", "Your team has no workspace yet. Ask a team admin to add one.", false},
		{"a server, apps sleeping and failed", false, func(e *tokenEnv) {
			e.addTeamInstall("i1")
			e.addTeamOrder("o1", orderFailed)
			e.putApps("i1", "sleeping", "failed", "waking")
		}, "Running", "Your workspace is running.", true},
		{"a server, one app stopped and one running", false, func(e *tokenEnv) {
			e.addTeamInstall("i1")
			e.putApps("i1", "stopped", "running")
		}, "Running", "Your workspace is running.", true},
		{"a server, every app stopped", false, func(e *tokenEnv) {
			e.addTeamInstall("i1")
			e.putApps("i1", "stopped", "stopped", "removed")
		}, "Stopped", "Your workspace's apps are stopped. Their data is kept. Start them in the console.", true},
		{"a server, every app stopped, contributor", false, func(e *tokenEnv) {
			e.addTeamInstall("i1")
			e.putApps("i1", "stopped")
		}, "Stopped", "Your workspace's apps are stopped. Their data is kept. Ask a team admin or developer to start them.", true},
		{"two servers, one with a running app", false, func(e *tokenEnv) {
			e.addTeamInstall("i1")
			e.addTeamInstall("i2")
			e.putApps("i1", "stopped")
			e.putApps("i2", "running")
		}, "Running", "Your workspace is running.", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newTokenEnv(t)
			c.setup(e)
			b := e.b
			if c.dev {
				b, _ = joinTeam(t, e.b, "dev@example.test", "developer", "", "192.0.2.41")
			}
			if strings.HasSuffix(c.name, "contributor") {
				b, _ = joinTeam(t, e.b, "con@example.test", "contributor", "30", "192.0.2.42")
			}
			rec := e.workspace(e.tokensOf(b).AccessToken)
			status, line := wordsOf(t, rec)
			if status != c.status || line != c.line {
				t.Errorf("%q %q, want %q %q", status, line, c.status, c.line)
			}
			body := rec.Body.String()
			if strings.Contains(body, `"exists":true`) != c.exists {
				t.Errorf("server exists: %s", body)
			}
			for _, bad := range []string{fixtureIP, "s-2vcpu-4gb", "nyc3", "failed", "down", "sleeping", "shared", "Hosted box"} {
				if strings.Contains(strings.ToLower(body), strings.ToLower(bad)) {
					t.Errorf("the answer shows %q: %s", bad, body)
				}
			}
		})
	}
}

// The words for a team with no hosting plan (billing's case, owner: "a
// line saying the team has no plan yet"), and the order of the checks.
func TestWorkspaceWords(t *testing.T) {
	cases := []struct {
		name         string
		f            workspaceFacts
		role         Role
		status, line string
	}{
		{"no plan, admin", workspaceFacts{NoPlan: true}, RoleAdmin,
			"Needs your input", "Your team has no hosting plan yet. Choose one in Billing."},
		{"no plan, developer", workspaceFacts{NoPlan: true}, RoleDeveloper,
			"Needs your input", "Your team has no hosting plan yet. Ask a team admin to choose one in Billing."},
		{"no plan, contributor", workspaceFacts{NoPlan: true}, RoleContributor,
			"Needs your input", "Your team has no hosting plan yet. Ask a team admin to choose one in Billing."},
		{"a server outranks an order", workspaceFacts{Servers: true, Waiting: true}, RoleAdmin, "Running", "Your workspace is running."},
		{"stopped, admin", workspaceFacts{Servers: true, AllStopped: true}, RoleAdmin,
			"Stopped", "Your workspace's apps are stopped. Their data is kept. Start them in the console."},
		{"stopped, developer", workspaceFacts{Servers: true, AllStopped: true}, RoleDeveloper,
			"Stopped", "Your workspace's apps are stopped. Their data is kept. Start them in the console."},
		{"stopped, contributor", workspaceFacts{Servers: true, AllStopped: true}, RoleContributor,
			"Stopped", "Your workspace's apps are stopped. Their data is kept. Ask a team admin or developer to start them."},
	}
	for _, c := range cases {
		got := workspaceWords(c.f, c.role)
		if got.Status != c.status || got.Line != c.line || got.ServerExists != c.f.Servers {
			t.Errorf("%s: %+v, want %q %q", c.name, got, c.status, c.line)
		}
	}
}

// S12: an access token stops at the membership's end, so an ended
// membership is reached here only by moving the end after the token was
// issued. The workspace answers 403 access_ended; userinfo knows only
// invalid_token, so it answers 401.
func TestWorkspaceEndedMembership(t *testing.T) {
	e := newTokenEnv(t)
	con, conID := joinTeam(t, e.b, "con@example.test", "contributor", "30", "192.0.2.42")
	tb := e.tokensOf(con)
	if _, err := e.store.db.Exec(`UPDATE memberships SET expires_at = ? WHERE account_id = ?`, ts(e.clock.Now().Add(-time.Second)), conID); err != nil {
		t.Fatal(err)
	}
	rec := e.bearerGet("/api/workspace", tb.AccessToken)
	if rec.Code != http.StatusForbidden || rec.Body.String() != `{"error":"access_ended"}` {
		t.Errorf("workspace: %d %s, want 403 access_ended", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("headers %v", rec.Header())
	}
	wantBadToken(t, "userinfo", e.bearerGet("/api/oauth/userinfo", tb.AccessToken))
}

func TestWorkspaceRateLimitedPerToken(t *testing.T) {
	e := newTokenEnv(t)
	one, two := e.signInTokens(), e.signInTokens()
	for i := range 60 {
		if rec := e.bearerGet("/api/workspace", one.AccessToken); rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i+1, rec.Code)
		}
	}
	rec := e.bearerGet("/api/workspace", one.AccessToken)
	if rec.Code != http.StatusTooManyRequests || rec.Body.String() != `{"error":"rate_limited"}` || rec.Header().Get("Retry-After") != "60" {
		t.Errorf("61st call: %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	e.workspace(two.AccessToken)
	e.clock.Advance(time.Minute)
	e.workspace(one.AccessToken)
}

// The workspace sums up the team's servers and orders: never another
// team's.
func TestTeamOrdersNewestFirstAndOwnTeamOnly(t *testing.T) {
	e := newTokenEnv(t)
	e.addTeamOrder("o1", orderFailed)
	e.clock.Advance(time.Second)
	e.addTeamOrder("o2", orderBooting)
	e.clock.Advance(time.Second)
	e.addTeamOrder("o3", orderDeleted)
	other := e.addAccount("other@example.test", "a long test password", false)
	now := ts(e.clock.Now())
	if _, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, created_at, updated_at)
		VALUES ('o4', ?, ?, 'Theirs', 'booting', ?, 'nyc3', 's-1vcpu-1gb', 'img', ?, ?)`, other, teamOf(t, e.testEnv, other), now, now, now); err != nil {
		t.Fatal(err)
	}
	got, err := e.store.TeamOrders(teamOf(t, e.testEnv, e.acct))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "o2" || got[1].ID != "o1" {
		t.Errorf("orders %+v", got)
	}
}

// M4: a token of team A gets nothing of team B from either endpoint.
func TestBearerSeesOnlyItsOwnTeam(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	other := e.addAccount("other@example.test", "a long test password", false)
	otherTeam := teamOf(t, e.testEnv, other)
	if _, err := e.store.db.Exec(`UPDATE teams SET name = 'Other Bakery', short_name = 'other-bakery' WHERE id = ?`, otherTeam); err != nil {
		t.Fatal(err)
	}
	in := Install{ID: "theirs", TeamID: otherTeam, AccountID: other, Name: "Their box", URL: "https://theirs.example.test",
		InstallID: "gw-theirs", SealedKey: []byte{1}, CreatedAt: e.clock.Now(), PinIP: fixtureIP}
	if err := e.store.CreateInstall(in); err != nil {
		t.Fatal(err)
	}
	theirID := strconv.FormatInt(otherTeam, 10)
	for _, p := range []string{"/api/oauth/userinfo", "/api/workspace"} {
		rec := e.bearerGet(p, tb.AccessToken)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", p, rec.Code)
		}
		body := rec.Body.String()
		for _, bad := range []string{`"` + theirID + `"`, "Other Bakery", "other-bakery", "other@example.test", "Their box", fixtureIP} {
			if strings.Contains(body, bad) {
				t.Errorf("%s shows team B's %q: %s", p, bad, body)
			}
		}
	}
	// Team A has no server: team B's does not count.
	status, line := wordsOf(t, e.workspace(tb.AccessToken))
	if status != "Needs your input" || line != "Your team has no workspace yet. Add one in the console." {
		t.Errorf("%q %q", status, line)
	}
}
