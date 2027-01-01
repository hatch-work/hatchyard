package console

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// dbSnapshot is every row of every table, in a stable order, as text.
func dbSnapshot(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	rows.Close()
	if len(tables) < 6 {
		t.Fatalf("only %d tables: %v", len(tables), tables)
	}
	var b strings.Builder
	for _, tbl := range tables {
		fmt.Fprintf(&b, "== %s\n", tbl)
		r, err := db.Query(`SELECT * FROM "` + tbl + `"`)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		var lines []string
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			var cells []string
			for i, v := range vals {
				if bs, ok := v.([]byte); ok {
					v = fmt.Sprintf("%x", bs)
				}
				cells = append(cells, fmt.Sprintf("%s=%v", cols[i], v))
			}
			lines = append(lines, strings.Join(cells, " "))
		}
		r.Close()
		sort.Strings(lines)
		b.WriteString(strings.Join(lines, "\n"))
		b.WriteString("\n")
	}
	return b.String()
}

// registeredRoutes is every pattern the console registers, from the same
// routes() call that Handler makes.
func registeredRoutes(s *Server) []string {
	var out []string
	s.routes(func(pattern string, _ func(http.ResponseWriter, *http.Request)) {
		out = append(out, pattern)
	})
	return out
}

// sweepForm is one form with every field any console form reads, so each
// POST reaches its handler's real work if the guards let it through.
func sweepForm(csrf string) url.Values {
	return url.Values{
		"csrf": {csrf}, "name": {"taken over"}, "url": {"https://gateway.example.test"}, "key": {"x"},
		"action": {"remove"}, "bundle": {"gitea"}, "purge": {"1"}, "confirm": {"yes"}, "grant": {"gitea:read"},
		"email": {"intruder@example.test"}, "password": {"an intruder password"}, "current": {"an intruder password"},
		"new": {"another intruder password"}, "token": {"not-the-setup-token"},
		"role": {"admin"}, "days": {"30"}, "label": {"taken over"}, "type": {"github.token"}, "scope": {"team"},
		"f_token": {sweepToken}, "recipe": {"uptime-kuma"}, "size": {"small"}, "app": {"install/x/app/y"},
		"host": {"taken.acme.org"}, "base": {"apps.acme.org"},
	}
}

// sweepToken is a well-formed GitHub token the sweep posts everywhere.
var sweepToken = "ghp_sweep" + strings.Repeat("Q", 36)

// firstCred is the first account's credential's name. Delete routes get it
// as their confirmation, so only the guards stand in the way.
const firstCred = "First's token"

// sweepWorld is a console with one account that has one of everything: a
// workspace, a queued request, an app, a template install, a key, invites,
// a credential and an ordered server. fill turns a route pattern into a
// concrete path with that account's ids.
type sweepWorld struct {
	e                   *testEnv
	g                   *fakeGateway
	do                  *fakeDO
	a                   *browser
	acctA               int64
	id, orderID, credID string
	fill                func(pattern string) (method, path string)

	// The billing run's additions (newSweepWorldWithBilling): more public
	// routes and what they answer a stranger, more routes that carry no id
	// of another account, GET routes the first account is sent on from, and
	// more of the first team's rows that must stay put.
	public    map[string]int
	own       map[string]bool
	sendsOn   map[string]bool
	firstTeam func() string
}

func newSweepWorld(t *testing.T) *sweepWorld {
	return newSweepWorldOn(t, newInstallEnv(t))
}

// newSweepWorldOn is newSweepWorld on the console e.
func newSweepWorldOn(t *testing.T, e *testEnv) *sweepWorld {
	w := &sweepWorld{}
	e.srv.abuseEmail = "abuse@example.com" // so security.txt answers 200
	e.srv.templates = []marketItem{stubTemplate(e.srv)}
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.bundles = []gateway.Bundle{
		{Name: "gitea", Revision: 3, Scopes: map[string][]string{"read": {"gitea.list"}, "write": {"gitea.make"}}},
	}
	acctA := e.addAccount("first@example.test", "the first account's password", true)
	a := e.browser("192.0.2.60")
	a.mustSignIn("first@example.test", "the first account's password")
	id := a.mustAddInstall("First's box", g.URL(), gwKeyA)
	tok := a.csrf("/installs/" + id + "/market")
	if rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"registry"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("queue: %d %s", rec.Code, rec.Body.String())
	}
	rid := g.requests[0].ID
	if rec := a.do("POST", "/installs/"+id+"/apps", url.Values{"csrf": {tok}, "recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("install an app: %d %s", rec.Code, rec.Body.String())
	}
	appID := g.apps[0].ID
	tinst := addTemplateInstallRow(t, e, acctA, id, appID)
	upload := newTemplateID()
	e.srv.uploads = map[string]uploadRecord{upload: {TeamID: teamOf(t, e, acctA), InstallRow: id, At: e.clock.Now(), Title: "status", NextHref: "/installs/" + id + "/apps"}}
	if rec := a.createKey(id, "claude", "gitea:read"); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("create key: %d", rec.Code)
	}
	newInvite(t, a, "")
	if rec := a.do("POST", "/team/invites", url.Values{"csrf": {a.csrf("/team")}, "role": {"developer"}}); rec.Code != http.StatusCreated {
		t.Fatalf("team invite: %d", rec.Code)
	}
	var teamInvite int64
	if err := e.store.db.QueryRow(`SELECT id FROM invites WHERE team_id IS NOT NULL AND created_by = ?`, acctA).Scan(&teamInvite); err != nil {
		t.Fatal(err)
	}
	credID := a.mustAddCredential("github.token", firstCred, "team", url.Values{"f_token": {"ghp_first" + strings.Repeat("F", 36)}})
	unknownToken, _ := randomToken()
	do := newFakeDO()
	e.srv.provision = &ProvisionConfig{DO: do, Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64",
		MaxServers: defaultMaxServers, MaxOrdersPerHour: defaultMaxOrdersPerHour, FailedRetention: defaultFailedRetention}
	e.srv.useNames(&WorkspaceNames{DNS: newRecordingDNS(), Domain: "example.com"})
	orderID := a.mustOrder("First's server")
	testRunID, _ := newRowID()
	if err := e.store.InsertTestRun(TestRun{ID: testRunID, Trigger: triggerManual, State: runQueued, QueuedAt: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}

	ask, err := e.store.createAccessRequest(accessRequest{TeamID: teamOf(t, e, acctA), StackID: gwInstallID, AppID: appID, AppName: "status",
		AccountID: acctA, Reason: "the first account's reason"}, e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}

	// A change on the queue, for the change pages.
	g.addChange(model.Change{Number: 1, Kind: model.ChangeKindCode, State: model.ChangeWaitingApproval, AppName: "status", Summary: "first's change"})

	// Each pattern's concrete path, with the first account's ids.
	w.fill = func(pattern string) (method, path string) {
		var found bool
		method, path, found = strings.Cut(pattern, " ")
		if !found { // a pattern without a method matches any
			method, path = "GET", pattern
		}
		r := strings.NewReplacer(
			"{$}", "?stack=First%27s+box&repo=yard%2Ffirst&rp=2",
			"/marketplace/templates/{name}", "/marketplace/templates/website",
			"/marketplace/apps/{name}", "/marketplace/apps/uptime-kuma",
			"/marketplace/tools/{name}", "/marketplace/tools/gitea",
			"/servers/{id}", "/servers/"+orderID,
			"/admin/accounts/{id}", "/admin/accounts/"+itoa(acctA),
			"/admin/testruns/{id}", "/admin/testruns/"+testRunID,
			"/team/members/{id}", "/team/members/"+itoa(acctA),
			"/avatars/{file}", "/avatars/"+itoa(acctA)+".png",
			"/team/invites/{id}", "/team/invites/"+itoa(teamInvite),
			"/credentials/{id}", "/credentials/"+credID,
			"/access/requests/{id}", "/access/requests/"+ask.ID,
			"{app}", appID,
			"{id}", id,
			"{rid}", rid,
			"{tinst}", tinst,
			"{upload}", upload,
			"{name}", "claude",
			"{token}", unknownToken,
			"{recipe}", "uptime-kuma",
			"{template}", "website",
			"{file}", "icon.svg",
			"{bundle}", "gitea",
			"{n}", "1",
			"{decision}", string(model.ChangeApprove),
		)
		path = r.Replace(path)
		if pattern == "/" {
			path = "/no-such-page"
		}
		return method, path
	}
	w.e, w.g, w.do, w.a, w.acctA, w.id, w.orderID, w.credID = e, g, do, a, acctA, id, orderID, credID
	// The stop and start confirm pages send a workspace the console did
	// not order back to its settings.
	w.sendsOn = map[string]bool{"GET /installs/{id}/stop": true, "GET /installs/{id}/start": true}
	return w
}

// Review Focus 1, over every registered route: signed out, a route sends the
// browser to sign in (or answers 404); signed in as a second account with
// the first account's ids, it answers 404 or 403, never reaches the first
// account's gateway and changes no row in any table.
func TestSweepEveryRouteSignedOutAndCrossAccount(t *testing.T) {
	sweepEveryRoute(t, newSweepWorld(t))
}

// sweepEveryRoute is the sweep of TestSweepEveryRouteSignedOutAndCrossAccount
// over w's console, with w's additions.
func sweepEveryRoute(t *testing.T, w *sweepWorld) {
	e, g, do, a, acctA, id, orderID, credID, fill := w.e, w.g, w.do, w.a, w.acctA, w.id, w.orderID, w.credID, w.fill

	// Routes anyone may use, and what they answer to a stranger. Every other
	// route must send a signed-out browser to sign in.
	public := map[string]int{
		"GET /healthz":                    http.StatusOK,
		"GET /static/app.css":             http.StatusOK,
		"GET /static/market.js":           http.StatusOK,
		"GET /static/field.js":            http.StatusOK,
		"GET /static/console.js":          http.StatusOK,
		"GET /static/env.js":              http.StatusOK,
		"GET /static/geist.woff2":         http.StatusOK,
		"GET /static/geist-mono.woff2":    http.StatusOK,
		"GET /static/hatchyard-demo.webm": http.StatusOK,
		"GET /static/hatchyard-demo.jpg":  http.StatusOK,
		"GET /favicon.svg":                http.StatusOK,
		"GET /favicon.ico":                http.StatusMovedPermanently,
		"GET /setup":                      http.StatusNotFound, // setup is closed: an admin exists
		"POST /setup":                     http.StatusNotFound,
		"GET /signin":                     http.StatusOK,
		"GET /{$}":                        http.StatusOK, // the public homepage
		"POST /signin":                    http.StatusUnauthorized,
		"GET /invite/{token}":             http.StatusNotFound,
		// Sign-up: the form, and a post with no invite code is refused.
		"GET /signup":          http.StatusOK,
		"POST /signup":         http.StatusForbidden,
		"POST /invite/{token}": http.StatusNotFound,
		// Forgotten password: this console sends no mail, so both say to
		// ask an admin; a link that is not one is gone.
		"GET /password/forgot":        http.StatusOK,
		"POST /password/forgot":       http.StatusOK,
		"GET /password/reset/{token}": http.StatusGone,
		"GET /password/reset":         http.StatusGone,
		"POST /password/reset":        http.StatusGone,
		"/":                           http.StatusNotFound,
		// The ordered server's API: a form post is not JSON.
		"POST /api/register":            http.StatusUnsupportedMediaType,
		"POST /api/register/progress":   http.StatusUnsupportedMediaType,
		"POST /api/orders/recovery-key": http.StatusUnsupportedMediaType,
		"POST /api/orders/park-report":  http.StatusUnsupportedMediaType,
		"POST /api/servers/checkin":     http.StatusUnsupportedMediaType,
		// The command line's ops sign-in and certificates (ops_device.go,
		// ops_ssh.go): JSON only, and an ops token where one is needed.
		"POST /api/ops/device":       http.StatusUnsupportedMediaType,
		"POST /api/ops/device/token": http.StatusUnsupportedMediaType,
		"POST /api/ops/ssh-cert":     http.StatusUnauthorized,
		"POST /api/ops/logout":       http.StatusUnauthorized,
		"GET /api/ops/testruns":      http.StatusUnauthorized,
		"GET /api/ops/testruns/{id}": http.StatusUnauthorized,
		// Marketplace icons, the same for everyone.
		"GET /marketplace/assets/{recipe}/{file}":             http.StatusOK,
		"GET /marketplace/assets/tools/{bundle}/{file}":       http.StatusOK,
		"GET /marketplace/assets/templates/{template}/{file}": http.StatusOK,
		// The public marketplace. Import sends a stranger to sign in, with
		// the listing to come back to.
		"GET /marketplace":                         http.StatusOK,
		"GET /marketplace/templates/{name}":        http.StatusOK,
		"GET /marketplace/apps/{name}":             http.StatusOK,
		"GET /marketplace/tools/{name}":            http.StatusOK,
		"GET /marketplace/templates/{name}/import": http.StatusSeeOther,
		"GET /marketplace/apps/{name}/import":      http.StatusSeeOther,
		"GET /marketplace/tools/{name}/import":     http.StatusSeeOther,
		"GET /robots.txt":                          http.StatusOK,
		"GET /.well-known/security.txt":            http.StatusOK,
		"GET /abuse":                               http.StatusOK,
		"GET /install.sh":                          http.StatusOK,
		// The OpenID provider's public documents.
		"GET /.well-known/openid-configuration": http.StatusOK,
		"GET /api/oauth/jwks":                   http.StatusOK,
		// App sign-in: with no client, a plain page and no redirect; with
		// no pending request, the start-again page.
		"GET /oauth/authorize": http.StatusBadRequest,
		"GET /oauth/continue":  http.StatusBadRequest,
		// MCP sign-in: the metadata and the token keys are public; with no
		// pending request the consent page is the start-again page; a
		// registration that is not JSON is refused.
		"GET /.well-known/oauth-authorization-server": http.StatusOK,
		"GET /api/oauth/gateway-jwks":                 http.StatusOK,
		"POST /api/oauth/register":                    http.StatusBadRequest,
		"GET /oauth/consent":                          http.StatusBadRequest,
		"POST /oauth/consent":                         http.StatusBadRequest,
		// Sign-out from an app: nothing to end, no address to go back to.
		"GET /oauth/logout": http.StatusOK,
		// The token and revoke endpoints: no client credentials.
		"POST /api/oauth/token":  http.StatusUnauthorized,
		"POST /api/oauth/revoke": http.StatusUnauthorized,
		// Userinfo and the workspace summary: no access token.
		"GET /api/oauth/userinfo": http.StatusUnauthorized,
		"GET /api/workspace":      http.StatusUnauthorized,
		// The "Needs you" queue: no access token.
		"GET /api/needs":               http.StatusUnauthorized,
		"POST /api/needs":              http.StatusUnauthorized,
		"GET /api/needs/closed":        http.StatusUnauthorized,
		"GET /api/needs/{id}":          http.StatusUnauthorized,
		"POST /api/needs/{id}/done":    http.StatusUnauthorized,
		"POST /api/needs/{id}/dismiss": http.StatusUnauthorized,
		"POST /api/needs/{id}/reopen":  http.StatusUnauthorized,
		"POST /api/needs/{id}/assign":  http.StatusUnauthorized,
		"POST /api/needs/{id}/decide":  http.StatusUnauthorized,
		// A server's front door: no client credentials.
		"GET /api/door/members":       http.StatusUnauthorized,
		"PUT /api/door/hosts":         http.StatusUnauthorized,
		"PUT /api/door/app-client":    http.StatusUnauthorized,
		"DELETE /api/door/app-client": http.StatusUnauthorized,
		"PUT /api/door/people":        http.StatusUnauthorized,
		// Workspace certificates (acme.go): no credentials.
		"POST /api/acme/credential": http.StatusUnauthorized,
		"POST /api/acme/present":    http.StatusUnauthorized,
		"POST /api/acme/cleanup":    http.StatusUnauthorized,
	}
	// Routes that carry no id of another account. The second account uses
	// them on itself; the check is that the first account's rows stay put and
	// nothing of the first account shows.
	own := map[string]bool{
		"GET /healthz": true, "GET /static/app.css": true, "GET /static/market.js": true, "GET /static/field.js": true, "GET /static/console.js": true, "GET /static/env.js": true, "GET /static/geist.woff2": true, "GET /static/geist-mono.woff2": true,
		"GET /static/hatchyard-demo.webm": true, "GET /static/hatchyard-demo.jpg": true, "GET /favicon.svg": true, "GET /favicon.ico": true, "GET /setup": true, "POST /setup": true,
		"GET /signin": true, "POST /signin": true, "GET /signup": true, "POST /signup": true, "GET /invite/{token}": true, "POST /invite/{token}": true,
		"GET /password/forgot": true, "POST /password/forgot": true, "GET /password/reset/{token}": true, "GET /password/reset": true, "POST /password/reset": true,
		"GET /account": true, "POST /account/password": true, "GET /account/confirm": true, "POST /account/confirm": true, "POST /account/name": true, "POST /account/avatar/photo": true, "POST /account/avatar/photo/remove": true, "POST /account/avatar": true, "POST /signout": true, "POST /signout-everywhere": true, "POST /view-as/exit": true,
		// Ops API calls carry no account ids; a browser session is not an ops token.
		"POST /api/ops/device": true, "POST /api/ops/device/token": true, "POST /api/ops/ssh-cert": true, "POST /api/ops/logout": true,
		"GET /api/ops/testruns": true, "GET /api/ops/testruns/{id}": true,
		"GET /{$}": true, "GET /workspaces": true, "GET /workspaces/fresh": true, "GET /installs": true, "GET /installs/new": true, "POST /installs": true, "/": true,
		"GET /servers": true, "GET /servers/new": true, "POST /servers": true,
		"GET /apps": true, "GET /map": true, "GET /marketplace": true, "GET /connect": true, "GET /activity": true, "GET /changes": true, "GET /builds": true, "GET /backups": true, "GET /search": true,
		"POST /api/register": true, "POST /api/register/progress": true, "POST /api/orders/recovery-key": true, "POST /api/orders/park-report": true, "POST /api/servers/checkin": true,
		"GET /marketplace/assets/{recipe}/{file}": true, "GET /marketplace/assets/tools/{bundle}/{file}": true,
		"GET /marketplace/assets/templates/{template}/{file}": true,
		"GET /marketplace/templates/{name}":                   true, "GET /marketplace/apps/{name}": true, "GET /marketplace/tools/{name}": true,
		"GET /marketplace/templates/{name}/import": true, "GET /marketplace/apps/{name}/import": true, "GET /marketplace/tools/{name}/import": true,
		"GET /robots.txt": true, "GET /.well-known/security.txt": true, "GET /abuse": true, "GET /install.sh": true, "GET /suggest": true, "POST /suggest": true, "GET /report": true, "POST /report": true,
		"GET /.well-known/openid-configuration": true, "GET /api/oauth/jwks": true,
		"GET /oauth/authorize": true, "GET /oauth/continue": true, "GET /oauth/consent": true, "POST /oauth/consent": true,
		"GET /.well-known/oauth-authorization-server": true, "GET /api/oauth/gateway-jwks": true, "POST /api/oauth/register": true, "GET /oauth/logout": true, "POST /api/oauth/token": true, "POST /api/oauth/revoke": true,
		"GET /api/oauth/userinfo": true, "GET /api/workspace": true,
		"GET /api/needs": true, "POST /api/needs": true, "GET /api/needs/closed": true, "GET /api/needs/{id}": true,
		"POST /api/needs/{id}/done": true, "POST /api/needs/{id}/dismiss": true, "POST /api/needs/{id}/reopen": true,
		"POST /api/needs/{id}/assign": true, "POST /api/needs/{id}/decide": true,
		"GET /api/door/members": true, "PUT /api/door/hosts": true,
		"PUT /api/door/app-client": true, "DELETE /api/door/app-client": true, "PUT /api/door/people": true,
		"POST /api/acme/credential": true, "POST /api/acme/present": true, "POST /api/acme/cleanup": true,
		// The server and app of a request to open an app are in its query,
		// none here (access_requests_test.go checks another team's).
		"GET /access/request": true, "POST /access/request": true,
		"GET /team": true, "POST /team/invites": true, "POST /team/settings": true, "POST /team/changes": true, "GET /credentials": true, "GET /credentials/new": true, "POST /credentials": true,
	}
	for p, code := range w.public {
		public[p] = code
	}
	for p := range w.own {
		own[p] = true
	}

	routes := registeredRoutes(e.srv)
	if len(routes) < 30 {
		t.Fatalf("only %d routes registered", len(routes))
	}
	seen := map[string]bool{}
	for _, p := range routes {
		if seen[p] {
			t.Fatalf("route %s registered twice", p)
		}
		seen[p] = true
	}
	for p := range public {
		if !seen[p] {
			t.Fatalf("the sweep lists %s as public but the console does not register it", p)
		}
	}

	// The paths are real: the first account reaches every GET page.
	for _, p := range routes {
		method, path := fill(p)
		if method != "GET" || public[p] != 0 || p == "GET /installs" || p == "GET /map" || p == "GET /installs/{id}/map" || p == "GET /installs/{id}/open/{bundle}" || p == "GET /installs/{id}/apps/{app}/open" || p == "GET /installs/{id}/apps/{app}/env" || p == "GET /installs/{id}/templates/{tinst}/env" || p == "GET /avatars/{file}" || p == "GET /access/request" || p == "GET /installs/{id}/network" || w.sendsOn[p] {
			// (GET /map redirects to /apps and a workspace's /map to its Apps page; the sweep's stack has no domain and its app no address, so open
			// answers 404; TestOpenToolRedirect and TestListingsOnIPStackShowNoIP cover them;
			// the sweep's account has no photo, so its photo is 404: TestAvatarPhoto covers it;
			// a request to open an app names a server and an app, none here: access_requests_test.go covers it;
			// the private network is off by default, so its page says so with 404: network_test.go covers it;
			// the sweep's app is made from no template, so it has no Environment, and a setup's Environment
			// sends the browser to its app's: appenv_test.go covers them)
			continue
		}
		rec := a.do("GET", path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("the first account gets %d on its own %s", rec.Code, path)
		}
	}

	// Signed out.
	anon := e.browser("192.0.2.61")
	anonCSRFTok := anon.csrf("/signin")
	for _, p := range routes {
		method, path := fill(p)
		var form url.Values
		if method == "POST" {
			form = sweepForm(anonCSRFTok)
		}
		before := dbSnapshot(t, e.store.db)
		hits := g.hits.Load()
		rec := anon.do(method, path, form)
		if want, ok := public[p]; ok {
			if rec.Code != want {
				t.Errorf("signed out %s: status %d, want %d", p, rec.Code, want)
			}
		} else if rec.Code != http.StatusNotFound && (rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin")) {
			t.Errorf("signed out %s: status %d location %q, want a redirect to /signin or 404", p, rec.Code, rec.Header().Get("Location"))
		}
		after := dbSnapshot(t, e.store.db)
		if p == "POST /signin" {
			// A failed sign-in is audited and nothing else changes.
			before, after = withoutTable(before, "audit"), withoutTable(after, "audit")
		}
		if before != after {
			t.Errorf("signed out %s changed the database", p)
		}
		if g.hits.Load() != hits {
			t.Errorf("signed out %s reached the gateway", p)
		}
	}

	// Signed in as the second account, with the first account's ids. The
	// routes that end the second account's session run last.
	b, acctB := e.signedInBrowser("second@example.test", "192.0.2.62")
	var ordered []string
	var last []string
	for _, p := range routes {
		if strings.HasPrefix(p, "POST /signout") {
			last = append(last, p)
			continue
		}
		ordered = append(ordered, p)
	}
	ordered = append(ordered, last...)
	firstRows := func() string {
		rows := accountRows(t, e.store.db, acctA)
		if w.firstTeam != nil {
			rows += w.firstTeam()
		}
		return rows
	}
	for _, p := range ordered {
		method, path := fill(p)
		var form url.Values
		if method == "POST" {
			if b.cookies[sessionCookie] == nil { // after the first sign-out
				b.mustSignIn("second@example.test", "a long test password")
			}
			form = sweepForm(b.csrf("/account"))
			if strings.HasPrefix(path, "/credentials/") {
				form.Set("confirm", firstCred)
			}
		}
		before := dbSnapshot(t, e.store.db)
		beforeA := firstRows()
		hits := g.hits.Load()
		rec := b.do(method, path, form)
		body := rec.Body.String()
		if g.hits.Load() != hits {
			t.Errorf("second account %s reached the first account's gateway", p)
		}
		if strings.Contains(body, id) || strings.Contains(body, "First's box") || strings.Contains(body, "first@example.test") ||
			strings.Contains(body, orderID) || strings.Contains(body, "First's server") ||
			strings.Contains(body, credID) || strings.Contains(body, "First&#39;s token") || strings.Contains(body, firstCred) {
			t.Errorf("second account %s shows the first account's data", p)
		}
		if own[p] {
			if firstRows() != beforeA {
				t.Errorf("second account %s changed the first account's rows", p)
			}
			continue
		}
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
			t.Errorf("second account %s with the first account's ids: status %d, want 404 or 403", p, rec.Code)
		}
		if dbSnapshot(t, e.store.db) != before {
			t.Errorf("second account %s with the first account's ids changed the database", p)
		}
	}
	for p := range own {
		if !seen[p] {
			t.Errorf("the sweep lists %s but the console does not register it", p)
		}
	}
	_ = acctB

	// The first account's things are all still there and still work.
	if rec := a.do("GET", "/installs/"+id, nil); rec.Code != http.StatusOK {
		t.Fatalf("first account's install after the sweep: %d", rec.Code)
	}
	if inst, err := e.store.Install(teamOf(t, e, acctA), id); err != nil || inst.Name != "First's box" {
		t.Fatalf("first account's install changed: %+v %v", inst, err)
	}
	if o, err := e.store.Order(acctA, orderID); err != nil || o.State != orderBooting || o.Name != "First's server" {
		t.Fatalf("first account's order changed: %+v %v", o, err)
	}
	if len(do.deletedTags) != 0 {
		t.Fatalf("droplets were deleted: %v", do.deletedTags)
	}
	if rec := a.do("GET", "/credentials/"+credID+"/edit", nil); rec.Code != http.StatusOK {
		t.Fatalf("first account's credential after the sweep: %d", rec.Code)
	}
	if len(g.revoked) != 0 || len(g.keyReqs) != 1 || len(g.queued) != 2 || len(g.apps) != 1 || len(g.appDeletes) != 0 {
		t.Fatalf("the gateway saw other changes: revoked %v keys %d queued %d", g.revoked, len(g.keyReqs), len(g.queued))
	}
}

// withoutTable drops one table's section from a snapshot.
func withoutTable(snap, table string) string {
	var out []string
	skip := false
	for _, line := range strings.Split(snap, "\n") {
		if strings.HasPrefix(line, "== ") {
			skip = line == "== "+table
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// accountRows is the first account's own rows: its account, sessions,
// installs and invites.
func accountRows(t *testing.T, db *sql.DB, acct int64) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT id, email, password_hash, admin, disabled, created_at, COALESCE(last_signin_at, '') FROM accounts WHERE id = ?`,
		`SELECT id_hash, csrf, created_at, last_seen_at, '', '', '' FROM sessions WHERE account_id = ? ORDER BY id_hash`,
		`SELECT id, name, url, install_id, hex(sealed_key), created_at, '' FROM installs WHERE account_id = ? ORDER BY id`,
		`SELECT id, token_hash, email_lock, expires_at, COALESCE(used_at, ''), '', '' FROM invites WHERE created_by = ? ORDER BY id`,
		`SELECT id, name, state, step || reason, COALESCE(token_hash, ''), droplet_id, COALESCE(install_row, '') || COALESCE(deleted_at, '') FROM orders WHERE account_id = ? ORDER BY id`,
		`SELECT team_id, role, COALESCE(expires_at, ''), created_at, '', '', '' FROM memberships WHERE account_id = ?`,
		`SELECT c.id, c.label, c.version, hex(c.sealed_fields), COALESCE(c.owner_account_id, 0), COALESCE(c.orphaned_at, ''), c.updated_at
			FROM credentials c JOIN memberships m ON m.team_id = c.team_id WHERE m.account_id = ? ORDER BY c.id`,
	} {
		rows, err := db.Query(q, acct)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			v := make([]any, 7)
			p := make([]any, 7)
			for i := range v {
				p[i] = &v[i]
			}
			if err := rows.Scan(p...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, v...)
		}
		rows.Close()
	}
	return b.String()
}

// newSweepWorldWithBilling is newSweepWorld with billing on, against a fake
// Stripe. The first account's team pays for a plan: it has a Stripe
// customer, a paid checkout and an active subscription. Every billing route
// is the signed-in team admin's own, but for the return page, which carries
// the first team's checkout id. Signed out, the billing pages send the
// browser to sign in, and the webhook refuses a call without Stripe's
// signature.
func newSweepWorldWithBilling(t *testing.T) *sweepWorld {
	be := newBillingEnv(t)
	w := newSweepWorldOn(t, be.testEnv)
	if !w.e.srv.billingOn() {
		t.Fatal("billing is off")
	}
	team := teamOf(t, w.e, w.acctA)
	now := w.e.clock.Now()
	c := testCheckout(team, w.acctA, "chk_first", "cs_test_first", now)
	if err := w.e.store.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	if applied, err := w.e.store.ApplyPaidCheckout(c, "cus_first", testSub(team, "sub_first", subActive, now.Add(30*24*time.Hour), now.Unix()), planStandard, now); err != nil || !applied {
		t.Fatalf("the first team's plan: %v %v", applied, err)
	}
	fill := w.fill
	w.fill = func(pattern string) (string, string) {
		if pattern == "GET /billing/return" {
			return "GET", "/billing/return?c=chk_first"
		}
		if pattern == "GET /billing/plan" {
			return "GET", "/billing/plan?plan=plus&interval=year"
		}
		return fill(pattern)
	}
	w.public = map[string]int{"POST " + StripeWebhookPath: http.StatusBadRequest}
	w.own = map[string]bool{
		"GET /billing": true, "GET /billing/plans": true, "POST /billing/checkout": true,
		"GET /billing/plan": true, "POST /billing/plan": true, "POST /billing/card": true, "GET /billing/card/return": true,
		"GET /billing/cancel": true, "POST /billing/cancel": true, "POST /billing/resume": true, "POST " + StripeWebhookPath: true,
	}
	// The return page sends the first account on to its workspaces.
	// The card return page carries a Stripe session the sweep has none of.
	w.sendsOn = map[string]bool{"GET /billing/return": true, "GET /billing/card/return": true, "GET /installs/{id}/stop": true, "GET /installs/{id}/start": true}
	w.firstTeam = func() string { return teamBillingRows(t, w.e.store.db, team) }
	return w
}

// teamBillingRows is every billing row of team, as text.
func teamBillingRows(t *testing.T, db *sql.DB, team int64) string {
	t.Helper()
	var b strings.Builder
	for _, tbl := range []string{"billing_customers", "billing_subscriptions", "billing_checkouts", "billing_holds", "billing_held_apps"} {
		r, err := db.Query(`SELECT * FROM "`+tbl+`" WHERE team_id = ? ORDER BY 1`, team)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, tbl, vals)
		}
		r.Close()
	}
	return b.String()
}

// The sweep of TestSweepEveryRouteSignedOutAndCrossAccount with billing on:
// every billing route is in it, a stranger is sent to sign in, and a second
// team's admin changes no row of the first team's.
func TestSweepEveryRouteWithBillingOn(t *testing.T) {
	w := newSweepWorldWithBilling(t)
	team := teamOf(t, w.e, w.acctA)
	before := teamBillingRows(t, w.e.store.db, team)
	if !strings.Contains(before, "sub_first") || !strings.Contains(before, "cus_first") {
		t.Fatalf("the first team has no plan:\n%s", before)
	}
	billing := 0
	for _, p := range registeredRoutes(w.e.srv) {
		_, path, _ := strings.Cut(p, " ")
		if path == "/billing" || strings.HasPrefix(path, "/billing/") || path == StripeWebhookPath {
			billing++
			if !w.own[p] && !w.sendsOn[p] {
				t.Errorf("billing route %s is not in the sweep: add it", p)
			}
		}
	}
	if billing != len(billingPaths) {
		t.Fatalf("%d billing routes registered, want %d", billing, len(billingPaths))
	}
	sweepEveryRoute(t, w)
	if after := teamBillingRows(t, w.e.store.db, team); after != before {
		t.Errorf("the first team's billing rows changed:\n%s\n---\n%s", before, after)
	}
	if rec := w.a.do("GET", "/billing", nil); rec.Code != http.StatusOK || !strings.Contains(plainText(rec.Body.String()), "Renews on") {
		t.Errorf("the first team's Billing page after the sweep: %d", rec.Code)
	}
}
