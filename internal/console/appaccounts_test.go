package console

import (
	"context"
	"encoding/json"
	"net/http"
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
		"relative path": good(func(m map[string]any) { m["redirect_paths"] = []string{"cb"} }),
		"dot dot":       good(func(m map[string]any) { m["redirect_paths"] = []string{"/a/../cb"} }),
		"query":         good(func(m map[string]any) { m["redirect_paths"] = []string{"/cb?x=1"} }),
		"fragment":      good(func(m map[string]any) { m["redirect_paths"] = []string{"/cb#x"} }),
		"backslash":     good(func(m map[string]any) { m["redirect_paths"] = []string{"/cb\\x"} }),
		"space":         good(func(m map[string]any) { m["redirect_paths"] = []string{"/c b"} }),
		"tab":           good(func(m map[string]any) { m["redirect_paths"] = []string{"/c\tb"} }),
		"long path":     good(func(m map[string]any) { m["redirect_paths"] = []string{"/" + strings.Repeat("p", 200)} }),
		"no hosts":      good(func(m map[string]any) { m["hosts"] = []string{} }),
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
