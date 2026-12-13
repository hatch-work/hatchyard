package console

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The app accounts' tables come right after the door's, numbered 54.
func TestAppAccountsMigrationIsNext(t *testing.T) {
	if len(migrations) < 54 || migrations[52] != doorMigration || migrations[53] != appAccountsMigration {
		t.Fatal("appAccountsMigration is not migration 54, right after doorMigration")
	}
}

// App clients are a<n>, n from 10 and never used twice; bundle clients b<gw>-<bundle>.
// Calling again keeps the id and the secret; each is a slug of at most 40.
func TestAppClientIDs(t *testing.T) {
	f := newDoorFix(t)
	st, now := f.e.store, f.e.clock.Now()
	app1, app2 := strings.Repeat("1", 32), strings.Repeat("2", 32)
	id1, made, err := st.putAppClient(f.gw, app1, hashToken("s1"), []string{"https://crm.acme.example.test/cb"}, now)
	if err != nil || !made || id1 != "a10" {
		t.Fatalf("first app: %q %v %v", id1, made, err)
	}
	again, made, err := st.putAppClient(f.gw, app1, hashToken("other"), []string{"https://crm.acme.example.test/cb2"}, now)
	if err != nil || made || again != id1 {
		t.Fatalf("again: %q %v %v", again, made, err)
	}
	c, err := st.OAuthClient(id1)
	if err != nil || c.SecretHash != hashToken("s1") || len(c.RedirectURIs) != 1 || c.RedirectURIs[0] != "https://crm.acme.example.test/cb2" {
		t.Fatalf("client after the second call: %+v (%v)", c, err)
	}
	id2, _, err := st.putAppClient(f.gw, app2, hashToken("s2"), nil, now)
	if err != nil || id2 != "a11" {
		t.Fatalf("second app: %q %v", id2, err)
	}
	// A removed client's number is never given again.
	if _, err := st.db.Exec(`DELETE FROM app_clients WHERE client_id = ?`, id2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OAuthClient(id2); err == nil {
		t.Fatal("the client's oauth_clients row outlived it")
	}
	id3, _, err := st.putAppClient(f.gw, app2, hashToken("s3"), nil, now)
	if err != nil || id3 != "a12" {
		t.Fatalf("after a delete: %q %v", id3, err)
	}
	b, made, err := st.putAppClient(f.gw, "bundle:gitea", hashToken("s4"), nil, now)
	if err != nil || !made || b != "b"+gwNum(f.gw)+"-gitea" {
		t.Fatalf("bundle: %q %v %v", b, made, err)
	}
	for _, id := range []string{id1, id3, b} {
		if !isAppClientID(id) || !slugRE.MatchString(id) || len(id) > 40 {
			t.Errorf("%s is not a good app client id", id)
		}
	}
	// The server going takes its clients with it.
	if _, err := st.db.Exec(`DELETE FROM mcp_gateways WHERE id = ?`, f.gw); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT count(*) FROM oauth_clients WHERE id IN (?, ?, ?)`, id1, id3, b).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d clients left after the server went (%v)", n, err)
	}
}

func TestIsAppClientID(t *testing.T) {
	for _, id := range []string{"a1", "a42", "a" + strings.Repeat("9", 18), "b1-gitea", "b7-jenkins", "b" + strings.Repeat("9", 18) + "-jenkins"} {
		if !isAppClientID(id) {
			t.Errorf("%s is an app client", id)
		}
	}
	for _, id := range []string{"a", "a0", "a01", "a1x", "a" + strings.Repeat("9", 19), "b1", "b0-gitea", "b1-immich", "b1-gitea-x",
		"gw-1", "hatch", "xa1", "A1", "b01-gitea"} {
		if isAppClientID(id) {
			t.Errorf("%s is not an app client", id)
		}
	}
	for _, app := range []string{strings.Repeat("a", 32), "0123456789abcdef0123456789abcdef", "bundle:gitea", "bundle:jenkins"} {
		if !appValueOK(app) {
			t.Errorf("%s is a good app", app)
		}
	}
	for _, app := range []string{"", strings.Repeat("A", 32), strings.Repeat("a", 31), strings.Repeat("a", 33), "bundle:", "bundle:immich", "gitea", "bundle:gitea "} {
		if appValueOK(app) {
			t.Errorf("%q is not a good app", app)
		}
	}
}

// No one makes an app client's id by hand, nor gives one a secret.
func TestAppClientIDsAreKept(t *testing.T) {
	for _, id := range []string{"a10", "a42", "a00", "b7-gitea", "b7-jenkins", "b12-anything"} {
		c := oidcHatch
		c.ID = id
		if err := CheckClient(c); err == nil || !strings.Contains(err.Error(), "kept for the apps") {
			t.Errorf("CheckClient(%s): %v", id, err)
		}
	}
	for _, id := range []string{"hatch", "ab1", "app", "b-gitea", "bob"} {
		c := oidcHatch
		c.ID = id
		if err := CheckClient(c); err != nil {
			t.Errorf("CheckClient(%s): %v", id, err)
		}
	}
	f := newDoorFix(t)
	id, _, err := f.e.store.putAppClient(f.gw, strings.Repeat("1", 32), hashToken("s"), nil, f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewClientSecret(f.e.store, id, f.e.clock.Now()); err == nil {
		t.Fatal("an app client got a secret by hand")
	}
}

const testApp = "0123456789abcdef0123456789abcdef"

func (f *doorFix) appClientPath() string { return "/api/door/app-client?install=" + gwNum(f.gw) }

// putApp asks for app's client with body fields, answering the decoded
// answer when the status is 200.
func (f *doorFix) putApp(t *testing.T, body map[string]any) (int, appClientAnswer, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	rec := f.doorCall("PUT", f.appClientPath(), f.client, f.secret, string(b))
	var out appClientAnswer
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return rec.Code, out, rec.Body.String()
}

// An app's client: made with a secret, its addresses exactly host x path
// for the team's own hosts; asked again, the same id and no secret, unless
// a new one is asked for.
func TestAppClientPut(t *testing.T) {
	f := newDoorFix(t)
	code, out, raw := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/oauth/oidc/callback", "/b"},
		"hosts": []string{"chat.acme.example.test", "evil.example.com", "ai.acme.example.test", "chat.acme.example.test"}})
	if code != http.StatusOK {
		t.Fatalf("put: %d %s", code, raw)
	}
	if out.ClientID != "a10" || out.ClientSecret == "" || out.Issuer != testPublicURL ||
		!slices.Equal(out.Hosts, []string{"chat.acme.example.test", "ai.acme.example.test"}) || !slices.Equal(out.Refused, []string{"evil.example.com"}) {
		t.Fatalf("answer %+v", out)
	}
	c, err := f.e.store.OAuthClient(out.ClientID)
	if err != nil || c.Disabled || c.SecretHash != hashToken(out.ClientSecret) {
		t.Fatalf("client %+v (%v)", c, err)
	}
	want := []string{"https://ai.acme.example.test/b", "https://ai.acme.example.test/oauth/oidc/callback",
		"https://chat.acme.example.test/b", "https://chat.acme.example.test/oauth/oidc/callback"}
	if !slices.Equal(c.RedirectURIs, want) {
		t.Fatalf("redirects %v, want %v", c.RedirectURIs, want)
	}
	// Again, one host fewer: same id, no secret, the addresses follow.
	code, again, raw := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/oauth/oidc/callback"}, "hosts": []string{"chat.acme.example.test"}})
	if code != http.StatusOK || again.ClientID != out.ClientID || again.ClientSecret != "" || strings.Contains(raw, "client_secret") {
		t.Fatalf("again: %d %s", code, raw)
	}
	if c, _ := f.e.store.OAuthClient(out.ClientID); !slices.Equal(c.RedirectURIs, []string{"https://chat.acme.example.test/oauth/oidc/callback"}) {
		t.Fatalf("redirects after again: %v", c.RedirectURIs)
	}
	// A new secret, on request; the old one works a day more.
	code, rot, raw := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/oauth/oidc/callback"}, "hosts": []string{"chat.acme.example.test"}, "new_secret": true})
	if code != http.StatusOK || rot.ClientID != out.ClientID || rot.ClientSecret == "" || rot.ClientSecret == out.ClientSecret {
		t.Fatalf("new secret: %d %s", code, raw)
	}
	c, _ = f.e.store.OAuthClient(out.ClientID)
	if c.SecretHash != hashToken(rot.ClientSecret) || c.OldSecretHash != hashToken(out.ClientSecret) || !c.OldSecretUntil.Equal(f.e.clock.Now().Add(oldClientSecretFor)) {
		t.Fatalf("after a new secret: %+v", c)
	}
	// A bundle.
	code, b, raw := f.putApp(t, map[string]any{"app": "bundle:gitea", "redirect_paths": []string{"/user/oauth2/hatchyard/callback"}, "hosts": []string{"git.acme.example.test"}})
	if code != http.StatusOK || b.ClientID != "b"+gwNum(f.gw)+"-gitea" || b.ClientSecret == "" {
		t.Fatalf("bundle: %d %s", code, raw)
	}
}

// Every limit is a plain 400 {"error"}, and nothing is made.
func TestAppClientPutRefusals(t *testing.T) {
	f := newDoorFix(t)
	good := func(mod func(m map[string]any)) map[string]any {
		m := map[string]any{"app": testApp, "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}}
		mod(m)
		return m
	}
	many := func(n int, f func(i int) string) []string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, f(i))
		}
		return out
	}
	for name, body := range map[string]map[string]any{
		"no app":         good(func(m map[string]any) { delete(m, "app") }),
		"upper-case app": good(func(m map[string]any) { m["app"] = strings.ToUpper(testApp) }),
		"short app":      good(func(m map[string]any) { m["app"] = testApp[1:] }),
		"other bundle":   good(func(m map[string]any) { m["app"] = "bundle:immich" }),
		"no paths":       good(func(m map[string]any) { m["redirect_paths"] = []string{} }),
		"five paths": good(func(m map[string]any) {
			m["redirect_paths"] = many(5, func(i int) string { return "/p" + strconv.Itoa(i) })
		}),
		"relative path":     good(func(m map[string]any) { m["redirect_paths"] = []string{"cb"} }),
		"dot dot":           good(func(m map[string]any) { m["redirect_paths"] = []string{"/a/../cb"} }),
		"query":             good(func(m map[string]any) { m["redirect_paths"] = []string{"/cb?x=1"} }),
		"fragment":          good(func(m map[string]any) { m["redirect_paths"] = []string{"/cb#x"} }),
		"backslash":         good(func(m map[string]any) { m["redirect_paths"] = []string{"/cb\\x"} }),
		"space":             good(func(m map[string]any) { m["redirect_paths"] = []string{"/c b"} }),
		"tab":               good(func(m map[string]any) { m["redirect_paths"] = []string{"/c\tb"} }),
		"long path":         good(func(m map[string]any) { m["redirect_paths"] = []string{"/" + strings.Repeat("p", 200)} }),
		"encoded dots":      good(func(m map[string]any) { m["redirect_paths"] = []string{"/a/%2e%2e/cb"} }),
		"half-encoded dots": good(func(m map[string]any) { m["redirect_paths"] = []string{"/a/.%2e/cb"} }),
		"dot segment":       good(func(m map[string]any) { m["redirect_paths"] = []string{"/a/./cb"} }),
		"ends in dot":       good(func(m map[string]any) { m["redirect_paths"] = []string{"/a/."} }),
		"no hosts":          good(func(m map[string]any) { m["hosts"] = []string{} }),
		"seventeen hosts": good(func(m map[string]any) {
			m["hosts"] = many(17, func(i int) string { return "h" + strconv.Itoa(i) + ".acme.example.test" })
		}),
		"every host refused": good(func(m map[string]any) { m["hosts"] = []string{"evil.example.com", "yard.acme.example.test"} }),
	} {
		code, _, raw := f.putApp(t, body)
		var e struct{ Error string }
		if code != http.StatusBadRequest || json.Unmarshal([]byte(raw), &e) != nil || e.Error == "" {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	if code, _, raw := f.putApp(t, good(func(m map[string]any) { m["redirect_paths"] = []string{"/" + strings.Repeat("p", 199)} })); code != http.StatusOK {
		t.Errorf("a 200-character path: %d %s", code, raw)
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM app_clients`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d app clients (%v), want only the good one", n, err)
	}
	// Not JSON.
	req := f.doorCall("PUT", f.appClientPath(), f.client, f.secret, "")
	if req.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("no body: %d", req.Code)
	}
}

// One server's door client can neither ask for, nor turn off, another
// server's app clients; the same app id on two servers is two clients.
func TestAppClientIsPerServer(t *testing.T) {
	f := newDoorFix(t)
	other := newDoorFixIn(t, f.e, "out@example.test", "192.0.2.162", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.other.example.test")
	_, mine, _ := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	body := `{"app":"` + testApp + `","redirect_paths":["/cb"],"hosts":["chat.acme.example.test"]}`
	if rec := f.doorCall("PUT", f.appClientPath(), other.client, other.secret, body); rec.Code != http.StatusForbidden {
		t.Fatalf("another server's client, PUT: %d", rec.Code)
	}
	if rec := f.doorCall("DELETE", f.appClientPath()+"&app="+testApp, other.client, other.secret, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("another server's client, DELETE: %d", rec.Code)
	}
	// On its own server, the same app id with this team's host: refused.
	rec := other.doorCall("PUT", other.appClientPath(), other.client, other.secret, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("another team's host: %d %s", rec.Code, rec.Body.String())
	}
	// Its own DELETE of the same app id leaves this server's client alone.
	if rec := other.doorCall("DELETE", other.appClientPath()+"&app="+testApp, other.client, other.secret, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete on its own server: %d", rec.Code)
	}
	if c, err := f.e.store.OAuthClient(mine.ClientID); err != nil || c.Disabled {
		t.Fatalf("this server's client after the other's delete: %+v (%v)", c, err)
	}
	// An app client is no door client: it cannot call the door's routes.
	if rec := f.doorCall("PUT", f.appClientPath(), mine.ClientID, mine.ClientSecret, body); rec.Code != http.StatusForbidden {
		t.Fatalf("an app client calling: %d", rec.Code)
	}
}

// DELETE turns the client off, ends its sign-ins and drops its people;
// again, and for an app with no client, it is 204 too. Asked for again,
// the client comes back on with the same id.
func TestAppClientDelete(t *testing.T) {
	f := newDoorFix(t)
	_, out, _ := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	if _, err := f.e.store.db.Exec(`INSERT INTO app_people (gateway_id, app, member_scope) VALUES (?, ?, 'team')`, f.gw, testApp); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.store.db.Exec(`INSERT INTO oauth_grants (id, client_id, account_id, scope, auth_time, created_at, last_used_at)
		VALUES ('g1', ?, ?, 'openid', ?, ?, ?)`, out.ClientID, f.devID, ts(f.e.clock.Now()), ts(f.e.clock.Now()), ts(f.e.clock.Now())); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if rec := f.doorCall("DELETE", f.appClientPath()+"&app="+testApp, f.client, f.secret, ""); rec.Code != http.StatusNoContent {
			t.Fatalf("delete %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if c, err := f.e.store.OAuthClient(out.ClientID); err != nil || !c.Disabled {
		t.Fatalf("after delete: %+v (%v)", c, err)
	}
	var n int
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM app_people WHERE gateway_id = ?`, f.gw).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d people rows left (%v)", n, err)
	}
	if err := f.e.store.db.QueryRow(`SELECT count(*) FROM oauth_grants WHERE client_id = ? AND revoked_at IS NULL`, out.ClientID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d live grants left (%v)", n, err)
	}
	if rec := f.doorCall("DELETE", f.appClientPath()+"&app="+strings.Repeat("f", 32), f.client, f.secret, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete of no client: %d", rec.Code)
	}
	for _, q := range []string{"", "&app=bad", "&app=" + testApp + "&app=" + testApp} {
		if rec := f.doorCall("DELETE", f.appClientPath()+q, f.client, f.secret, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("delete %q: %d", q, rec.Code)
		}
	}
	code, back, raw := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	if code != http.StatusOK || back.ClientID != out.ClientID {
		t.Fatalf("asked again: %d %s", code, raw)
	}
	if c, _ := f.e.store.OAuthClient(out.ClientID); c.Disabled {
		t.Fatal("asked again, the client stayed off")
	}
}

// A verified domain removed takes the app clients' addresses on it away.
func TestAppRedirectsFollowDomainChanges(t *testing.T) {
	f := newDoorFix(t)
	if err := f.e.store.SetDomainVerified(f.team, "chat.acme-own.example", "host", f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	_, out, _ := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test", "chat.acme-own.example"}})
	if err := f.e.store.ForgetDomainVerified(f.team, "chat.acme-own.example"); err != nil {
		t.Fatal(err)
	}
	f.e.srv.recheckDoorRedirects(context.Background(), f.team, "")
	if c, _ := f.e.store.OAuthClient(out.ClientID); !slices.Equal(c.RedirectURIs, []string{"https://chat.acme.example.test/cb"}) {
		t.Fatalf("after the domain went: %v", c.RedirectURIs)
	}
}

func (f *doorFix) peoplePath() string { return peoplePath + "?install=" + gwNum(f.gw) }

// putPeople sends body as the people list.
func (f *doorFix) putPeople(body string) *httptest.ResponseRecorder {
	return f.doorCall("PUT", f.peoplePath(), f.client, f.secret, body)
}

// storedPeople is every app_people row of f's server, by app.
func (f *doorFix) storedPeople(t *testing.T) map[string]appPeople {
	t.Helper()
	rows, err := f.e.store.db.Query(`SELECT app FROM app_people WHERE gateway_id = ?`, f.gw)
	if err != nil {
		t.Fatal(err)
	}
	var apps []string
	for rows.Next() {
		var a string
		rows.Scan(&a)
		apps = append(apps, a)
	}
	rows.Close()
	out := map[string]appPeople{}
	for _, a := range apps {
		p, err := appPeopleOf(f.e.store.db, f.gw, a)
		if err != nil {
			t.Fatal(err)
		}
		out[a] = p
	}
	return out
}

// The people list replaces the last one whole; people not in the team are
// dropped and named; an older version is 409 with the one kept, and the
// same version again changes nothing.
func TestPeoplePut(t *testing.T) {
	f := newDoorFix(t)
	out := newDoorFixIn(t, f.e, "out@example.test", "192.0.2.163", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.other.example.test")
	appB := strings.Repeat("b", 32)
	body := fmt.Sprintf(`{"version": 3, "apps": [
		{"app": %q, "member_scope": "listed", "members": [%d, %d, %d], "roles": {"%d": "reader", "%d": "admin", "999": "admin"}},
		{"app": %q, "member_scope": "team", "members": [], "roles": {}},
		{"app": "bundle:gitea", "member_scope": "team"}]}`,
		testApp, f.devID, out.adminID, f.devID, f.devID, out.adminID, appB)
	rec := f.putPeople(body)
	if rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
	}
	var ans struct {
		Version int64
		Dropped map[string][]int64
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	if ans.Version != 3 || len(ans.Dropped) != 1 || !slices.Equal(ans.Dropped[testApp], sortedInts(999, out.adminID)) {
		t.Fatalf("answer %+v", ans)
	}
	got := f.storedPeople(t)
	if len(got) != 3 {
		t.Fatalf("stored %+v", got)
	}
	if p := got[testApp]; p.MemberScope != "listed" || !slices.Equal(p.Members, []int64{f.devID}) || len(p.Roles) != 1 || p.Roles[subjectOf(f.devID)] != "reader" {
		t.Fatalf("app a %+v", p)
	}
	if p := got["bundle:gitea"]; p.MemberScope != "team" || len(p.Members) != 0 || len(p.Roles) != 0 {
		t.Fatalf("gitea %+v", p)
	}
	// Older: 409, nothing changes.
	rec = f.putPeople(`{"version": 2, "apps": []}`)
	if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != `{"error":"stale","have":3}` {
		t.Fatalf("stale: %d %s", rec.Code, rec.Body.String())
	}
	// The same version and content again (in another order, with the same
	// people dropped): 200, nothing changes.
	again := fmt.Sprintf(`{"version": 3, "apps": [
		{"app": "bundle:gitea", "member_scope": "team", "members": [], "roles": {}},
		{"app": %q, "member_scope": "team"},
		{"app": %q, "member_scope": "listed", "members": [%d, 999], "roles": {"%d": "reader"}}]}`,
		appB, testApp, f.devID, f.devID)
	if rec := f.putPeople(again); rec.Code != http.StatusOK {
		t.Fatalf("same version, same content: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.storedPeople(t); len(got) != 3 || got[testApp].MemberScope != "listed" {
		t.Fatalf("the same copy again changed the list: %+v", got)
	}
	// The same version with other content (a server restored from a
	// backup): 409 like an older one, and the stored copy is kept.
	rec = f.putPeople(`{"version": 3, "apps": []}`)
	if rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != `{"error":"stale","have":3}` {
		t.Fatalf("same version, other content: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.storedPeople(t); len(got) != 3 || got[testApp].MemberScope != "listed" || got["bundle:gitea"].MemberScope != "team" {
		t.Fatalf("other content under the same version changed the list: %+v", got)
	}
	// A copy kept from before the hash has none: the same version is
	// refused whatever it holds.
	if _, err := f.e.store.db.Exec(`UPDATE app_people_version SET content_hash = ''`); err != nil {
		t.Fatal(err)
	}
	if rec := f.putPeople(again); rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != `{"error":"stale","have":3}` {
		t.Fatalf("no stored hash: %d %s", rec.Code, rec.Body.String())
	}
	if len(f.storedPeople(t)) != 3 {
		t.Fatal("a refused copy changed the list")
	}
	// Newer, without two of the apps: they go.
	if rec := f.putPeople(`{"version": 4, "apps": [{"app": "` + appB + `", "member_scope": "listed", "members": []}]}`); rec.Code != http.StatusOK {
		t.Fatalf("newer: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.storedPeople(t); len(got) != 1 || got[appB].MemberScope != "listed" {
		t.Fatalf("after newer: %+v", got)
	}
	// Another server's client cannot send this one's people; its own list
	// is its own.
	if rec := f.doorCall("PUT", f.peoplePath(), out.client, out.secret, `{"version": 9, "apps": []}`); rec.Code != http.StatusForbidden {
		t.Fatalf("another server's client: %d", rec.Code)
	}
	if rec := out.putPeople(`{"version": 1, "apps": []}`); rec.Code != http.StatusOK {
		t.Fatalf("the other server's own: %d %s", rec.Code, rec.Body.String())
	}
	if got := f.storedPeople(t); len(got) != 1 {
		t.Fatalf("the other server's list changed this one's: %+v", got)
	}
}

func sortedInts(v ...int64) []int64 {
	slices.Sort(v)
	return v
}

// Every limit and shape is a plain 400 {"error"}, and nothing is kept.
func TestPeoplePutRefusals(t *testing.T) {
	f := newDoorFix(t)
	app := func(fields string) string {
		return `{"version": 1, "apps": [{"app": "` + testApp + `", ` + fields + `}]}`
	}
	nums := func(n int) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			if i > 1 {
				b.WriteString(",")
			}
			b.WriteString(strconv.Itoa(i))
		}
		return b.String()
	}
	roles := func(n int) string {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			if i > 1 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `"%d": "reader"`, i)
		}
		return b.String()
	}
	apps := func(n int) string {
		var parts []string
		for i := 0; i < n; i++ {
			parts = append(parts, fmt.Sprintf(`{"app": "%032x", "member_scope": "team"}`, i))
		}
		return `{"version": 1, "apps": [` + strings.Join(parts, ",") + `]}`
	}
	for name, body := range map[string]string{
		"no version":       `{"apps": []}`,
		"version 0":        `{"version": 0, "apps": []}`,
		"negative version": `{"version": -1, "apps": []}`,
		"fractional":       `{"version": 1.5, "apps": []}`,
		"string version":   `{"version": "1", "apps": []}`,
		"too big version":  `{"version": 99999999999999999999, "apps": []}`,
		"bad app":          `{"version": 1, "apps": [{"app": "nope", "member_scope": "team"}]}`,
		"other bundle":     `{"version": 1, "apps": [{"app": "bundle:immich", "member_scope": "team"}]}`,
		"twice":            `{"version": 1, "apps": [{"app": "` + testApp + `", "member_scope": "team"}, {"app": "` + testApp + `", "member_scope": "team"}]}`,
		"bad scope":        app(`"member_scope": "everyone"`),
		"no scope":         app(`"members": []`),
		"zero member":      app(`"member_scope": "listed", "members": [0]`),
		"negative member":  app(`"member_scope": "listed", "members": [-4]`),
		"string member":    app(`"member_scope": "listed", "members": ["4"]`),
		"bad role":         app(`"member_scope": "team", "roles": {"1": "owner"}`),
		"contributor role": app(`"member_scope": "team", "roles": {"1": "contributor"}`),
		"bad role key":     app(`"member_scope": "team", "roles": {"x1": "admin"}`),
		"zero role key":    app(`"member_scope": "team", "roles": {"0": "admin"}`),
		"padded role key":  app(`"member_scope": "team", "roles": {"01": "admin"}`),
		"huge role key":    app(`"member_scope": "team", "roles": {"99999999999999999999": "admin"}`),
		"501 members":      app(`"member_scope": "listed", "members": [` + nums(501) + `]`),
		"501 roles":        app(`"member_scope": "team", "roles": {` + roles(501) + `}`),
		"201 apps":         apps(201),
		"not an object":    `[]`,
	} {
		rec := f.putPeople(body)
		var e struct{ Error string }
		if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Error == "" {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// At the limits: taken.
	if rec := f.putPeople(apps(200)); rec.Code != http.StatusOK {
		t.Fatalf("200 apps: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.doorCall("PUT", f.peoplePath(), f.client, f.secret, ""); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("no JSON: %d", rec.Code)
	}
	// 500 members and 500 roles an app fit in the 1 MiB body.
	if rec := f.putPeople(`{"version": 2, "apps": [{"app": "` + testApp + `", "member_scope": "listed", "members": [` + nums(500) + `], "roles": {` + roles(500) + `}}]}`); rec.Code != http.StatusOK {
		t.Fatalf("500 members and roles: %d %s", rec.Code, rec.Body.String())
	}
	// Over 1 MiB: refused.
	big := `{"version": 3, "apps": [], "pad": "` + strings.Repeat("x", maxPeopleBody) + `"}`
	if rec := f.putPeople(big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over 1 MiB: %d", rec.Code)
	}
	var v int64
	if err := f.e.store.db.QueryRow(`SELECT version FROM app_people_version WHERE gateway_id = ?`, f.gw).Scan(&v); err != nil || v != 2 {
		t.Fatalf("version kept %d (%v)", v, err)
	}
}

// A server has at most 220 app clients; asking again for one it has is
// still fine.
func TestAppClientCap(t *testing.T) {
	f := newDoorFix(t)
	for i := 0; i < maxAppClients; i++ {
		if _, _, err := f.e.store.putAppClient(f.gw, fmt.Sprintf("%032x", i), hashToken("s"), nil, f.e.clock.Now()); err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
	}
	code, _, raw := f.putApp(t, map[string]any{"app": strings.Repeat("f", 32), "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	var e struct{ Error string }
	if code != http.StatusConflict || json.Unmarshal([]byte(raw), &e) != nil || e.Error == "" {
		t.Fatalf("one too many: %d %s", code, raw)
	}
	code, out, raw := f.putApp(t, map[string]any{"app": fmt.Sprintf("%032x", 7), "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	if code != http.StatusOK || out.ClientSecret != "" {
		t.Fatalf("an existing one again: %d %s", code, raw)
	}
}

// A hand-made client that already holds the next a<n> is stepped over;
// one that holds a bundle's id is a plain 409, not a 500.
func TestAppClientIDClash(t *testing.T) {
	f := newDoorFix(t)
	now := ts(f.e.clock.Now())
	for _, id := range []string{"a10", "a11", "b" + gwNum(f.gw) + "-gitea"} {
		if _, err := f.e.store.db.Exec(`INSERT INTO oauth_clients (id, name, secret_hash, redirect_uris, created_at) VALUES (?, 'old', 'x', '[]', ?)`, id, now); err != nil {
			t.Fatal(err)
		}
	}
	code, out, raw := f.putApp(t, map[string]any{"app": testApp, "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	if code != http.StatusOK || out.ClientID != "a12" {
		t.Fatalf("stepping over: %d %s", code, raw)
	}
	if c, _ := f.e.store.OAuthClient("a10"); c.Name != "old" {
		t.Fatal("the hand-made client was changed")
	}
	code, _, raw = f.putApp(t, map[string]any{"app": "bundle:gitea", "redirect_paths": []string{"/cb"}, "hosts": []string{"git.acme.example.test"}})
	if code != http.StatusConflict || !strings.Contains(raw, "b"+gwNum(f.gw)+"-gitea") {
		t.Fatalf("bundle clash: %d %s", code, raw)
	}
	// Five taken numbers in a row: a plain 409 too.
	for n := 13; n <= 17; n++ {
		if _, err := f.e.store.db.Exec(`INSERT INTO oauth_clients (id, name, secret_hash, redirect_uris, created_at) VALUES (?, 'old', 'x', '[]', ?)`, "a"+strconv.Itoa(n), now); err != nil {
			t.Fatal(err)
		}
	}
	code, _, raw = f.putApp(t, map[string]any{"app": strings.Repeat("e", 32), "redirect_paths": []string{"/cb"}, "hosts": []string{"chat.acme.example.test"}})
	if code != http.StatusConflict {
		t.Fatalf("five clashes: %d %s", code, raw)
	}
}

// A bundle is open to the whole team for now; the version stops at 2^53.
func TestPeopleBundleScopeAndVersionCap(t *testing.T) {
	f := newDoorFix(t)
	rec := f.putPeople(`{"version": 1, "apps": [{"app": "bundle:gitea", "member_scope": "listed", "members": []}]}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "whole team") {
		t.Fatalf("listed bundle: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.putPeople(`{"version": 9007199254740993, "apps": []}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("past 2^53: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.putPeople(`{"version": 9007199254740992, "apps": []}`); rec.Code != http.StatusOK {
		t.Fatalf("2^53: %d %s", rec.Code, rec.Body.String())
	}
}
