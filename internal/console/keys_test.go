package console

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

var clientKeyInPage = regexp.MustCompile(`hy_CLIENTKEY[A-Za-z0-9_-]+`)

// keysSetup is a signed-in account with an install whose gateway has two
// bundles with scopes and the built-in scans bundle. The install has a
// domain of its own (yard.example.test, pinned to the fake gateway), so its
// MCP address is shown.
func keysSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, string) {
	t.Helper()
	e, a, g, id := marketSetup(t)
	port := g.URL()[strings.LastIndex(g.URL(), ":"):]
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ?, pin_ip = '127.0.0.1' WHERE id = ?`, "http://yard.example.test"+port, id); err != nil {
		t.Fatal(err)
	}
	g.bundles = []gateway.Bundle{
		{Name: "gitea", Revision: 3, Scopes: map[string][]string{"read": {"gitea.list"}, "write": {"gitea.make"}, "operator": {}}},
		{Name: "scans", Revision: 1, Scopes: map[string][]string{"read": {"scans.latest"}, "report": {}}, GrantOnly: []string{"report"}},
	}
	return e, a, g, id
}

func (b *browser) createKey(id, name string, grants ...string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	tok := b.csrf("/installs/" + id + "/keys")
	f := url.Values{"csrf": {tok}, "name": {name}}
	for _, g := range grants {
		f.Add("grant", g)
	}
	return b.do("POST", "/installs/"+id+"/keys", f)
}

func TestKeysPageOffersScopesNeverOperator(t *testing.T) {
	_, a, _, id := keysSetup(t)
	rec := a.do("GET", "/installs/"+id+"/keys", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`value="gitea:read"`, `value="gitea:write"`, `value="scans:report"`, `value="scans:read"`} {
		if !strings.Contains(body, want) {
			t.Errorf("no checkbox %s", want)
		}
	}
	if strings.Contains(body, `value="operator"`) || strings.Contains(body, `value="gitea:operator"`) {
		t.Error("operator is offered")
	}
	for _, want := range []string{"/mcp", "Authorization"} {
		if !strings.Contains(body, want) {
			t.Errorf("no hand-off text %q", want)
		}
	}
}

func TestCreateKeyShownOnceNotStored(t *testing.T) {
	e, a, g, id := keysSetup(t)
	rec := a.createKey(id, "claude-laptop", "gitea:read", "scans:report")
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	key := clientKeyInPage.FindString(rec.Body.String())
	if key == "" {
		t.Fatal("the create response does not show the key")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Copy it now; it is not shown again.") {
		t.Error("no copy-it-now line")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
	for _, want := range []string{"http://yard.example.test" + g.URL()[strings.LastIndex(g.URL(), ":"):] + "/mcp", `Authorization: Bearer ` + key} {
		if !strings.Contains(body, want) {
			t.Errorf("hand-off lacks %q", want)
		}
	}
	if len(g.keyReqs) != 1 || g.keyReqs[0].Name != "claude-laptop" || strings.Join(g.keyReqs[0].Grants, ",") != "gitea:read,scans:report" {
		t.Fatalf("gateway got %+v", g.keyReqs)
	}
	// The key is in no other response, not the log, not the console's database.
	pages := []string{"/", "/account", "/installs/" + id, "/installs/" + id + "/keys", "/installs/" + id + "/calls", "/installs/" + id + "/scans", "/installs/" + id + "/market"}
	for _, p := range pages {
		if strings.Contains(a.do("GET", p, nil).Body.String(), key) {
			t.Errorf("the key is on %s", p)
		}
	}
	// Reloading the create URL does not show it again either.
	if strings.Contains(a.do("GET", "/installs/"+id+"/keys", nil).Body.String(), key) {
		t.Error("the keys page shows the key")
	}
	if strings.Contains(e.log.String(), key) {
		t.Error("the key is in the log")
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE detail LIKE ?`, "%"+key+"%").Scan(&n); err != nil || n != 0 {
		t.Errorf("the key is in the audit log (%d rows, %v)", n, err)
	}
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'key_created'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("key creation not audited: %d %v", n, err)
	}
}

func TestCreateKeyNeverOperator(t *testing.T) {
	_, a, g, id := keysSetup(t)
	for _, bad := range [][]string{{"operator"}, {"gitea:operator"}, {"gitea:read", "operator"}, {"nope:read"}, {"gitea:admin"}, {"gitea:read "}, {" operator"}, {"OPERATOR"}} {
		rec := a.createKey(id, "evil-key", bad...)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("grants %q: status %d", bad, rec.Code)
		}
		if clientKeyInPage.MatchString(rec.Body.String()) {
			t.Errorf("grants %q: a key was made", bad)
		}
	}
	if len(g.keyReqs) != 0 {
		t.Fatalf("the gateway was asked to make %+v", g.keyReqs)
	}
	// no grants at all is refused with a plain sentence
	rec := a.createKey(id, "empty-key")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Tick at least one") || len(g.keyReqs) != 0 {
		t.Fatalf("no grants: %d", rec.Code)
	}
	// a grant given twice is sent once
	a.createKey(id, "dup-key", "gitea:read", "gitea:read")
	if len(g.keyReqs) != 1 || len(g.keyReqs[0].Grants) != 1 {
		t.Fatalf("duplicate grants: %+v", g.keyReqs)
	}
}

func TestCreateKeyNameAndGatewayError(t *testing.T) {
	_, a, g, id := keysSetup(t)
	for _, name := range []string{"", "Upper", "1abc", "has space", "a_b", strings.Repeat("a", 65)} {
		rec := a.createKey(id, name, "gitea:read")
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "lower-case letters") {
			t.Errorf("name %q: %d", name, rec.Code)
		}
	}
	if len(g.keyReqs) != 0 {
		t.Fatal("a bad name reached the gateway")
	}
	g.keyRefuse = "a key named \"taken\" already exists; " + strings.Repeat("x", 400)
	rec := a.createKey(id, "taken", "gitea:read")
	body := rec.Body.String()
	if rec.Code != http.StatusBadRequest || !strings.Contains(body, "already exists") || strings.Contains(body, strings.Repeat("x", 201)) {
		t.Fatalf("gateway error: %d", rec.Code)
	}
	if rec := a.do("POST", "/installs/"+id+"/keys", url.Values{"name": {"claude"}, "grant": {"gitea:read"}}); rec.Code == http.StatusOK || len(g.keyReqs) != 0 {
		t.Fatalf("no csrf: %d", rec.Code)
	}
}

func TestCreateKeyRateLimit(t *testing.T) {
	e, a, g, id := keysSetup(t)
	for i := 0; i < 20; i++ {
		if rec := a.createKey(id, "key-"+strings.Repeat("a", i%5), "gitea:read"); rec.Code != http.StatusOK {
			t.Fatalf("create %d: %d", i, rec.Code)
		}
	}
	rec := a.createKey(id, "one-more", "gitea:read")
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "20 keys an hour") || len(g.keyReqs) != 20 {
		t.Fatalf("21st: %d, %d made", rec.Code, len(g.keyReqs))
	}
	e.clock.Advance(61 * time.Minute)
	if rec := a.createKey(id, "later-key", "gitea:read"); rec.Code != http.StatusOK {
		t.Fatalf("after an hour: %d", rec.Code)
	}
}

func TestRevokeKeyConfirm(t *testing.T) {
	_, a, g, id := keysSetup(t)
	g.keys = []gateway.Key{
		{Name: "claude", Grants: []string{"gitea:read"}, CreatedAt: time.Now()},
		{Name: "ops", Grants: []string{"operator"}},
		{Name: "old", Grants: []string{"gitea:read"}, Revoked: true},
	}
	body := a.do("GET", "/installs/"+id+"/keys", nil).Body.String()
	if !strings.Contains(body, "/installs/"+id+"/keys/claude/revoke") {
		t.Error("no revoke button for a live key")
	}
	for _, n := range []string{"ops", "old"} {
		if strings.Contains(body, "/keys/"+n+"/revoke") {
			t.Errorf("revoke offered for %s", n)
		}
	}
	tok := a.csrf("/installs/" + id + "/keys")
	path := "/installs/" + id + "/keys/claude/revoke"
	// the first POST only asks
	rec := a.do("POST", path, url.Values{"csrf": {tok}})
	if rec.Code != http.StatusOK || len(g.revoked) != 0 || !strings.Contains(rec.Body.String(), `name="confirm"`) {
		t.Fatalf("first POST: %d, revoked %v", rec.Code, g.revoked)
	}
	// a wrong confirm does not revoke
	if rec := a.do("POST", path, url.Values{"csrf": {tok}, "confirm": {"maybe"}}); len(g.revoked) != 0 {
		t.Fatalf("wrong confirm: %d", rec.Code)
	}
	// no csrf does not revoke
	if rec := a.do("POST", path, url.Values{"confirm": {"yes"}}); len(g.revoked) != 0 {
		t.Fatalf("no csrf: %d", rec.Code)
	}
	// the operator key is never revoked from here
	if rec := a.do("POST", "/installs/"+id+"/keys/ops/revoke", url.Values{"csrf": {tok}, "confirm": {"yes"}}); len(g.revoked) != 0 || rec.Code != http.StatusBadRequest {
		t.Fatalf("operator revoke: %d %v", rec.Code, g.revoked)
	}
	// a name that is not a key name is refused before the gateway
	if rec := a.do("POST", "/installs/"+id+"/keys/..%2Fx/revoke", url.Values{"csrf": {tok}, "confirm": {"yes"}}); len(g.revoked) != 0 {
		t.Fatalf("odd name: %d", rec.Code)
	}
	rec = a.do("POST", path, url.Values{"csrf": {tok}, "confirm": {"yes"}})
	if rec.Code != http.StatusOK || len(g.revoked) != 1 || g.revoked[0] != "claude" || !strings.Contains(rec.Body.String(), "revoked") {
		t.Fatalf("confirmed: %d %v", rec.Code, g.revoked)
	}
}

func TestCallsAndScansRender(t *testing.T) {
	e, a, g, id := keysSetup(t)
	now := e.clock.Now()
	g.calls = []gateway.Call{
		{ID: 1, At: now, KeyName: "claude", Tool: "gitea.list", ArgsSummary: `{"q":"<script>alert(1)</script>"}`, Status: gateway.StatusOK, DurationMS: 42},
		{ID: 2, At: now, KeyName: "claude", Tool: "gitea.make", Status: gateway.StatusRefused, Error: strings.Repeat("e", 500)},
	}
	rec := a.do("GET", "/installs/"+id+"/calls", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || g.callsLimit != "200" {
		t.Fatalf("calls: %d, limit %q", rec.Code, g.callsLimit)
	}
	for _, want := range []string{"gitea.list", "gitea.make", "claude", "42", "refused", "&lt;script&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("calls page lacks %q", want)
		}
	}
	if strings.Contains(body, "<script>alert") || strings.Contains(body, strings.Repeat("e", 201)) {
		t.Error("calls page shows unescaped or uncut text")
	}
	g.scans = []gateway.Scan{
		{Repo: "acme/site", Commit: strings.Repeat("a", 40), Verdict: "blocked", Blocking: true, ReceivedAt: now, KeyName: "jenkins",
			Summary: gateway.ScanSummary{Secrets: 1, High: 7, Misconfig: 3, CriticalFixed: 2, CodeErrors: 4, CodeWarnings: 5}},
		{Repo: "acme/api", Commit: strings.Repeat("b", 40), Verdict: "clean", ReceivedAt: now},
	}
	rec = a.do("GET", "/installs/"+id+"/scans", nil)
	body = rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("scans: %d", rec.Code)
	}
	for _, want := range []string{"acme/site", "acme/api", "Blocked", "Clean", "aaaaaaaaaaaa", "Secrets", "7 high, 2 critical with a fix"} {
		if !strings.Contains(body, want) {
			t.Errorf("scans page lacks %q", want)
		}
	}
	if !regexp.MustCompile(`data-repo="acme/site"[^>]*data-high="7"`).MatchString(body) {
		t.Error("severity counts missing for acme/site")
	}
	// an empty gateway says so
	g.calls, g.scans = nil, nil
	if b := a.do("GET", "/installs/"+id+"/calls", nil).Body.String(); !strings.Contains(b, "No calls yet") {
		t.Error("empty calls not explained")
	}
	if b := a.do("GET", "/installs/"+id+"/scans", nil).Body.String(); !strings.Contains(b, "No scans yet") {
		t.Error("empty scans not explained")
	}
	// a gateway that is down is plain words
	g.key = "changed"
	if b := a.do("GET", "/installs/"+id+"/calls", nil).Body.String(); !strings.Contains(b, "can&#39;t reach this workspace with its key") {
		t.Error("calls page hides a bad key")
	}
}

func TestKeysCallsScansIsolation(t *testing.T) {
	e, _, g, id := keysSetup(t)
	b, _ := e.signedInBrowser("bob@example.test", "192.0.2.77")
	tok := b.csrf("/workspaces")
	hits := g.hits.Load()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/installs/" + id + "/keys"}, {"GET", "/installs/" + id + "/calls"}, {"GET", "/installs/" + id + "/scans"},
		{"POST", "/installs/" + id + "/keys"}, {"POST", "/installs/" + id + "/keys/claude/revoke"},
	} {
		var f url.Values
		if tc.method == "POST" {
			f = url.Values{"csrf": {tok}, "name": {"x"}, "grant": {"gitea:read"}, "confirm": {"yes"}}
		}
		if rec := b.do(tc.method, tc.path, f); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d", tc.method, tc.path, rec.Code)
		}
	}
	if g.hits.Load() != hits || len(g.keyReqs) != 0 || len(g.revoked) != 0 {
		t.Fatal("another account's request reached the gateway")
	}
}

// The created key string is in exactly one response across the whole flow.
func TestKeyAppearsInExactlyOneResponse(t *testing.T) {
	e, a, _, id := keysSetup(t)
	var key string
	hits := 0
	scan := func(rec *httptest.ResponseRecorder) {
		if key != "" && strings.Contains(rec.Body.String(), key) {
			hits++
		}
		for _, v := range rec.Header() {
			if key != "" && strings.Contains(strings.Join(v, ""), key) {
				t.Error("the key is in a response header")
			}
		}
	}
	rec := a.createKey(id, "claude", "gitea:read")
	key = clientKeyInPage.FindString(rec.Body.String())
	if key == "" {
		t.Fatal("no key in the create response")
	}
	hits = 1
	for _, p := range []string{"/", "/installs/" + id, "/installs/" + id + "/keys", "/installs/" + id + "/calls", "/installs/" + id + "/scans", "/installs/" + id + "/market", "/account", "/admin"} {
		scan(a.do("GET", p, nil))
	}
	tok := a.csrf("/installs/" + id + "/keys")
	scan(a.do("POST", "/installs/"+id+"/keys/claude/revoke", url.Values{"csrf": {tok}}))
	scan(a.do("POST", "/installs/"+id+"/keys/claude/revoke", url.Values{"csrf": {tok}, "confirm": {"yes"}}))
	if hits != 1 {
		t.Fatalf("the key is in %d responses, want 1", hits)
	}
	if strings.Contains(e.log.String(), key) {
		t.Error("the key is in the log")
	}
}

func TestRevokeKeyRefusesPlatformKeys(t *testing.T) {
	_, a, g, id := keysSetup(t)
	g.keys = []gateway.Key{
		{Name: "claude", Grants: []string{"gitea:read"}, CreatedAt: time.Now()},
		{Name: "gitea-ci", Grants: []string{"scans:report"}, CreatedAt: time.Now()},
		{Name: overviewKeyPrefix + "-abcd1234-x", Grants: []string{gateway.ObserverGrant}, CreatedAt: time.Now()},
	}
	body := a.do("GET", "/installs/"+id+"/keys", nil).Body.String()
	if !strings.Contains(body, "/keys/claude/revoke") {
		t.Error("no revoke form for a client key")
	}
	for _, n := range []string{"gitea-ci", overviewKeyPrefix + "-abcd1234-x"} {
		if strings.Contains(body, "/keys/"+n+"/revoke") {
			t.Errorf("revoke offered for %s", n)
		}
	}
	for _, want := range []string{"Used by gitea. It is replaced when that building block is upgraded.", "Used by this console."} {
		if !strings.Contains(body, want) {
			t.Errorf("no note %q", want)
		}
	}
	tok := a.csrf("/installs/" + id + "/keys")
	for n, want := range map[string]string{"gitea-ci": "Used by gitea. It is replaced when that building block is upgraded.", overviewKeyPrefix + "-abcd1234-x": "Used by this console."} {
		for _, f := range []url.Values{{"csrf": {tok}}, {"csrf": {tok}, "confirm": {"yes"}}} {
			rec := a.do("POST", "/installs/"+id+"/keys/"+n+"/revoke", f)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s: %d", n, rec.Code)
			}
		}
	}
	if len(g.revoked) != 0 {
		t.Fatalf("revoked %v", g.revoked)
	}
	rec := a.do("POST", "/installs/"+id+"/keys/claude/revoke", url.Values{"csrf": {tok}, "confirm": {"yes"}})
	if rec.Code != http.StatusOK || len(g.revoked) != 1 || g.revoked[0] != "claude" {
		t.Fatalf("normal key: %d %v", rec.Code, g.revoked)
	}
}
