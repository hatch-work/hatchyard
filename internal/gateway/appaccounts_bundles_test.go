package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// fakeSigninSecrets is the Secret writer in the blocks' namespaces.
type fakeSigninSecrets struct {
	mu     sync.Mutex
	puts   []string // namespace, client id, secret
	clears []string
	fail   error
}

func (f *fakeSigninSecrets) PutSigninSecret(_ context.Context, ns, id, secret string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.puts = append(f.puts, ns+" "+id+" "+secret)
	return nil
}

func (f *fakeSigninSecrets) ClearSigninSecret(_ context.Context, ns string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clears = append(f.clears, ns)
	return nil
}

// fakeBlocks is Gitea's and Jenkins' admin API, as the gateway calls it.
type fakeBlocks struct {
	mu       sync.Mutex
	calls    []string
	bodies   []string
	auth     []string
	users    []map[string]any // Gitea's accounts
	teams    []map[string]any // yard's teams
	teamPOST int              // the answer to making a team, 0: 201
	jusers   []string         // Jenkins' users
	revoke   int              // the answer to revokeAll, 0: 200
	userGET  int              // the answer to reading an account, 0: as found
}

const (
	giteaToken  = "gitea-admin-token-value"
	jenkinsAuth = "YWRtaW46amVua2lucy10b2tlbg=="
)

type blockHarness struct {
	*doorHarness
	acc    *fakeAccounts
	sec    *fakeSigninSecrets
	blocks *fakeBlocks
	srv    *httptest.Server
}

func newBlockHarness(t *testing.T) *blockHarness {
	t.Helper()
	h := &blockHarness{doorHarness: newDoorHarness(t)}
	h.acc = h.fakeAccounts(t)
	h.sec = &fakeSigninSecrets{}
	h.g.SetSigninSecrets(h.sec)
	fb := &fakeBlocks{
		users: []map[string]any{
			{"login": "cy", "login_name": "3", "source_id": 2, "email": "cy@example.com", "prohibit_login": false},
			// A local account whose login name is the same text: never touched.
			{"login": "three", "login_name": "3", "source_id": 0, "email": "cy@example.com", "prohibit_login": false},
			// Another source's account with the same subject: never touched.
			{"login": "cy-other", "login_name": "3", "source_id": 9, "email": "cy@example.test", "prohibit_login": false},
		},
		// readers was made by the setup job already.
		teams:  []map[string]any{{"id": 12, "name": "readers", "permission": "read", "includes_all_repositories": true}},
		jusers: []string{"cy@example.com"},
	}
	h.blocks = fb
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fb.mu.Lock()
		defer fb.mu.Unlock()
		fb.calls = append(fb.calls, r.Method+" "+r.URL.RequestURI())
		fb.bodies = append(fb.bodies, string(b))
		fb.auth = append(fb.auth, r.Header.Get("Authorization"))
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/orgs/yard/teams":
			json.NewEncoder(w).Encode(fb.teams)
		case r.Method == "POST" && r.URL.Path == "/api/v1/orgs/yard/teams":
			if fb.teamPOST != 0 {
				w.WriteHeader(fb.teamPOST)
				return
			}
			var in map[string]any
			json.Unmarshal(b, &in)
			in["id"] = 10 + len(fb.teams)
			fb.teams = append(fb.teams, in)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(in)
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/users/"):
			if fb.userGET != 0 {
				w.WriteHeader(fb.userGET)
				return
			}
			for _, u := range fb.users {
				if "/api/v1/users/"+u["login"].(string) == r.URL.Path {
					json.NewEncoder(w).Encode(u)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == "GET" && r.URL.Path == "/api/v1/admin/users":
			out := []map[string]any{}
			for _, u := range fb.users {
				if u["login_name"] == r.URL.Query().Get("login_name") {
					out = append(out, u)
				}
			}
			json.NewEncoder(w).Encode(out)
		case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/api/v1/admin/users/"):
			var in map[string]any
			json.Unmarshal(b, &in)
			for _, u := range fb.users {
				if "/api/v1/admin/users/"+u["login"].(string) == r.URL.Path {
					if v, ok := in["prohibit_login"]; ok {
						u["prohibit_login"] = v
					}
				}
			}
			w.Write([]byte(`{}`))
		case (r.Method == "PUT" || r.Method == "DELETE") && strings.HasPrefix(r.URL.Path, "/api/v1/teams/"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/user/") && strings.HasSuffix(r.URL.Path, "/api/json"):
			if !slices.Contains(fb.jusers, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/user/"), "/api/json")) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Write([]byte(`{}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/descriptorByName/jenkins.security.ApiTokenProperty/revokeAll"):
			if fb.revoke != 0 {
				w.WriteHeader(fb.revoke)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(h.srv.Close)
	h.g.accts.http = h.srv.Client()
	h.g.opts.Domain = "example.com"
	h.g.accts.blocks = map[string]bundleLogin{
		"gitea":   {Revision: 7, Host: "gitea", RedirectPaths: []string{"/user/oauth2/hatchyard/callback"}, StartPath: "/user/oauth2/hatchyard"},
		"jenkins": {Revision: 9, Host: "jenkins", RedirectPaths: []string{"/securityRealm/finishLogin"}, StartPath: "/securityRealm/commenceLogin"},
	}
	return h
}

// since are the calls to the blocks after the first n.
func (h *blockHarness) since(n int) []string { return h.took()[n:] }

// body is the body of the i-th call to the blocks.
func (h *blockHarness) body(i int) map[string]any {
	h.blocks.mu.Lock()
	defer h.blocks.mu.Unlock()
	var m map[string]any
	json.Unmarshal([]byte(h.blocks.bodies[i]), &m)
	return m
}

// leave takes member id off the team; join puts m on it.
func (h *blockHarness) leave(id int64) {
	h.console.mu.Lock()
	h.console.members = slices.DeleteFunc(h.console.members, func(m DoorMember) bool { return m.ID == id })
	h.console.mu.Unlock()
	h.g.door.members.reset()
}

func (h *blockHarness) join(m DoorMember) {
	h.console.mu.Lock()
	h.console.members = append(h.console.members, m)
	h.console.mu.Unlock()
	h.g.door.members.reset()
}

// install registers building block name at revision rev, with a tool
// that calls the fake, and its admin access.
func (h *blockHarness) install(t *testing.T, name string, rev int) {
	t.Helper()
	ctx := context.Background()
	up := `{"kind":"http","method":"GET","url":"` + h.srv.URL + `/api/json"}`
	secret, value := "admin-basic", jenkinsAuth
	if name == "gitea" {
		up = `{"kind":"openapi","base_url":"` + h.srv.URL + `/api/v1","operation":"repoGet"}`
		secret, value = "api-token", giteaToken
	}
	b := Bundle{Name: name, Revision: rev, Tools: []Tool{{Name: name + ".t", Description: "t", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(up)}},
		Scopes: map[string][]string{"read": {name + ".t"}}}
	if err := h.g.RegisterBundle(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := h.g.secrets.Put(ctx, name, secret, []byte(value)); err != nil {
		t.Fatal(err)
	}
}

func (h *blockHarness) blockSignin(t *testing.T, key, name string, on bool) (int, map[string]any, string) {
	t.Helper()
	return h.do(t, key, "POST", "/api/bundles/"+name+"/personal-signin", map[string]any{"on": on})
}

func (h *blockHarness) took() []string {
	h.blocks.mu.Lock()
	defer h.blocks.mu.Unlock()
	return slices.Clone(h.blocks.calls)
}

// lastPeopleRaw is the last people push as sent.
func (h *blockHarness) lastPeopleRaw(t *testing.T) string {
	t.Helper()
	h.acc.mu.Lock()
	defer h.acc.mu.Unlock()
	if len(h.acc.people) == 0 {
		t.Fatal("no people list was sent")
	}
	return string(h.acc.people[len(h.acc.people)-1])
}

// Turning Gitea's sign-in on makes the role teams, asks the console for a
// client named bundle:gitea, writes it into the block's Secret, applies
// the block again and lists it for the console as the whole team; off
// applies it again without, clears the Secret, turns the client off and
// takes it off the list. The secret is in no answer, log, history or
// settings.
func TestBundleSigninOnAndOff(t *testing.T) {
	logs := captureLogs(t)
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)

	code, m, raw := h.do(t, h.operator, "GET", "/api/bundles/gitea", nil)
	if ps := signinOf(t, m); code != 200 || ps["available"] != true || ps["state"] != SigninOff || m["signin_url"] != nil || m["name"] != "gitea" {
		t.Fatalf("before: %d %s", code, raw)
	}
	if !strings.Contains(raw, `"roles":{}`) {
		t.Fatalf("roles: %s", raw)
	}

	code, m, raw = h.blockSignin(t, h.operator, "gitea", true)
	if code != http.StatusAccepted || signinOf(t, m)["state"] != SigninTurningOn {
		t.Fatalf("turn on: %d %s", code, raw)
	}
	if got := h.took(); !slices.Equal(got, []string{"GET /api/v1/orgs/yard/teams?limit=50", "POST /api/v1/orgs/yard/teams"}) {
		t.Fatalf("gitea calls: %v", got)
	}
	if h.blocks.auth[0] != "token "+giteaToken {
		t.Fatal("the teams were not made with Gitea's admin token")
	}
	h.acc.mu.Lock()
	var sent appClientRequest
	json.Unmarshal(h.acc.clientPUT[0], &sent)
	h.acc.mu.Unlock()
	if sent.App != "bundle:gitea" || !sent.NewSecret || !slices.Equal(sent.Hosts, []string{"gitea.example.com"}) ||
		!slices.Equal(sent.RedirectPaths, []string{"/user/oauth2/hatchyard/callback"}) {
		t.Fatalf("client asked for: %+v", sent)
	}
	if !slices.Equal(h.sec.puts, []string{"gitea a10 " + h.acc.secret}) {
		t.Fatalf("Secret writes: %v", h.sec.puts)
	}
	reqs, _ := h.g.store.OpenInstallRequests()
	if len(reqs) != 1 || reqs[0].Kind != "bundle" || reqs[0].Action != "upgrade" || reqs[0].Bundle != "gitea" || !strings.Contains(reqs[0].RequestedBy, "personal sign-in") {
		t.Fatalf("apply queued: %+v", reqs)
	}

	// What the templates render from: no secret, only the Secret's name.
	code, _, settings := h.do(t, h.operator, "GET", "/api/bundles/gitea/signin-settings", nil)
	var s BundleSigninSettings
	json.Unmarshal([]byte(settings), &s)
	if code != 200 || !s.On || s.ClientID != "a10" || s.Issuer != h.console.srv.URL || s.Secret != BundleSigninSecret || len(s.Revision) != 16 {
		t.Fatalf("settings: %d %s", code, settings)
	}

	// Listed while on: the whole team, never a list.
	h.g.flushPeople(context.Background())
	p := h.lastPeopleRaw(t)
	if !strings.Contains(p, `{"app":"bundle:gitea","member_scope":"team","members":[],"roles":{}}`) {
		t.Fatalf("people: %s", p)
	}

	h.settle(t)
	code, m, raw = h.do(t, h.operator, "GET", "/api/bundles/gitea", nil)
	if signinOf(t, m)["state"] != SigninOn || m["signin_url"] != "https://gitea.example.com/user/oauth2/hatchyard" {
		t.Fatalf("on: %d %s", code, raw)
	}
	// Every push while on carries it.
	h.push(t)
	if p := h.lastPeopleRaw(t); !strings.Contains(p, `"app":"bundle:gitea"`) {
		t.Fatalf("second push: %s", p)
	}
	// On again: nothing to do, and no restart.
	if code, _, raw = h.blockSignin(t, h.operator, "gitea", true); code != http.StatusAccepted {
		t.Fatalf("on again: %d %s", code, raw)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("on again queued an apply: %+v", reqs)
	}

	// Off.
	code, m, raw = h.blockSignin(t, h.operator, "gitea", false)
	if code != http.StatusAccepted || signinOf(t, m)["state"] != SigninTurningOff {
		t.Fatalf("turn off: %d %s", code, raw)
	}
	if _, _, settings := h.do(t, h.operator, "GET", "/api/bundles/gitea/signin-settings", nil); settings != `{"on":false}`+"\n" && !strings.Contains(settings, `"on":false`) {
		t.Fatalf("settings while turning off: %s", settings)
	}
	h.g.flushPeople(context.Background())
	if p := h.lastPeopleRaw(t); strings.Contains(p, "bundle:gitea") {
		t.Fatalf("listed while turning off: %s", p)
	}
	if len(h.sec.clears) != 0 || len(h.acc.clientDEL) != 0 {
		t.Fatal("the client went before Gitea ran without it")
	}
	h.settle(t)
	h.g.DoorTick(context.Background())
	if !slices.Equal(h.sec.clears, []string{"gitea"}) || !slices.Equal(h.acc.clientDEL, []string{"bundle:gitea"}) {
		t.Fatalf("clears %v, deletes %v", h.sec.clears, h.acc.clientDEL)
	}
	code, m, raw = h.do(t, h.operator, "GET", "/api/bundles/gitea", nil)
	if signinOf(t, m)["state"] != SigninOff || m["signin_url"] != nil {
		t.Fatalf("off: %d %s", code, raw)
	}
	h.g.DoorTick(context.Background())
	if len(h.acc.clientDEL) != 1 {
		t.Fatal("the client was turned off again")
	}

	// On again: the sealed secret is reused, and written again.
	if code, _, raw = h.blockSignin(t, h.operator, "gitea", true); code != http.StatusAccepted {
		t.Fatalf("on again: %d %s", code, raw)
	}
	h.acc.mu.Lock()
	var second appClientRequest
	json.Unmarshal(h.acc.clientPUT[len(h.acc.clientPUT)-1], &second)
	h.acc.mu.Unlock()
	if second.NewSecret || len(h.sec.puts) != 2 || h.sec.puts[1] != "gitea a10 "+h.acc.secret {
		t.Fatalf("second time: %+v %v", second, h.sec.puts)
	}

	for what, text := range map[string]string{"logs": logs.String(), "answer": raw, "settings": settings, "people": h.lastPeopleRaw(t)} {
		if strings.Contains(text, h.acc.secret) || strings.Contains(text, giteaToken) {
			t.Fatalf("a secret is in the %s", what)
		}
	}
	calls, _ := h.g.Calls(context.Background(), CallFilter{})
	for _, c := range calls {
		if strings.Contains(c.ArgsSummary, h.acc.secret) || strings.Contains(c.Error, h.acc.secret) {
			t.Fatalf("the secret is in the history: %+v", c)
		}
	}
	if rows := h.audited(t, "bundles.personal_signin"); len(rows) < 3 {
		t.Fatalf("history: %d rows", len(rows))
	}
}

// Each rule that refuses says no, and nothing is asked of the console
// or written.
func TestBundleSigninRefusals(t *testing.T) {
	h := newBlockHarness(t)

	// Only Gitea and Jenkins.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/bundles/argocd"}, {"PATCH", "/api/bundles/argocd"}, {"POST", "/api/bundles/argocd/personal-signin"},
		{"GET", "/api/bundles/argocd/signin-settings"}, {"POST", "/api/bundles/apps/personal-signin"}, {"GET", "/api/bundles/gitea%2Fx"},
	} {
		body := map[string]any{"on": true}
		if c.method == "PATCH" {
			body = map[string]any{"roles": map[string]string{}}
		}
		if code, _, raw := h.do(t, h.operator, c.method, c.path, body); code != http.StatusNotFound {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, raw)
		}
	}
	// Not installed.
	if code, _, raw := h.blockSignin(t, h.operator, "jenkins", true); code != http.StatusNotFound {
		t.Fatalf("not installed: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/bundles/jenkins", nil); code != http.StatusNotFound {
		t.Fatalf("not installed: %d %s", code, raw)
	}

	// Installed at an older revision: upgrade first.
	h.install(t, "jenkins", 8)
	code, m, raw := h.do(t, h.operator, "GET", "/api/bundles/jenkins", nil)
	if code != 200 || !strings.Contains(signinOf(t, m)["message"].(string), "pgrade") {
		t.Fatalf("old: %d %s", code, raw)
	}
	if code, _, raw := h.blockSignin(t, h.operator, "jenkins", true); code != http.StatusConflict || !strings.Contains(raw, "pgrade") {
		t.Fatalf("old revision: %d %s", code, raw)
	}

	// While the block is being upgraded, or Hatchyard is.
	h.install(t, "jenkins", 9)
	if _, err := h.g.QueueInstall(context.Background(), "ops", InstallInput{Kind: "bundle", Action: "upgrade", Bundle: "jenkins"}); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := h.blockSignin(t, h.operator, "jenkins", true); code != http.StatusConflict || !strings.Contains(raw, "being installed, upgraded or removed") {
		t.Fatalf("while upgrading: %d %s", code, raw)
	}
	h.settle(t)

	// Not an operator.
	if code, _, raw := h.blockSignin(t, h.reader, "jenkins", true); code != http.StatusForbidden {
		t.Fatalf("reader: %d %s", code, raw)
	}

	// No way to write the Secret: refused before the console is asked.
	h.g.SetSigninSecrets(nil)
	if code, _, raw := h.blockSignin(t, h.operator, "jenkins", true); code != http.StatusConflict || !strings.Contains(raw, "outside the cluster") {
		t.Fatalf("no writer: %d %s", code, raw)
	}
	h.acc.mu.Lock()
	asked := len(h.acc.clientPUT)
	h.acc.mu.Unlock()
	if asked != 0 {
		t.Fatalf("the console was asked %d times", asked)
	}

	// The Secret cannot be written: the console's client is turned off
	// again, nothing is saved and nothing is applied.
	h.g.SetSigninSecrets(h.sec)
	h.sec.fail = errors.New("the gateway's service account may not change the sign-in Secret")
	if code, _, raw := h.blockSignin(t, h.operator, "jenkins", true); code != http.StatusServiceUnavailable || strings.Contains(raw, h.acc.secret) {
		t.Fatalf("write fails: %d %s", code, raw)
	}
	if !slices.Equal(h.acc.clientDEL, []string{"bundle:jenkins"}) {
		t.Fatalf("client deletes: %v", h.acc.clientDEL)
	}
	if _, err := h.g.store.AppSignin("bundle:jenkins"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("saved: %v", err)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("queued: %+v", reqs)
	}
	if rows := h.audited(t, "bundles.personal_signin"); len(rows) == 0 {
		t.Fatal("refusals are not in the history")
	}
}

// Roles in a block: checked before anything is saved, a merge, "team"
// takes one away, nothing restarts, and the console gets them by account
// id while sign-in is on. An observer sees no one's role.
func TestBundleRoles(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "jenkins", 9)
	patch := func(roles map[string]string) (int, map[string]any, string) {
		return h.do(t, h.operator, "PATCH", "/api/bundles/jenkins", map[string]any{"roles": roles})
	}
	if code, m, raw := patch(map[string]string{"Ben@Example.com": "reader", "cy@example.com": "developer"}); code != 200 ||
		m["roles"].(map[string]any)["ben@example.com"] != "reader" || m["roles"].(map[string]any)["cy@example.com"] != "developer" {
		t.Fatalf("set: %d %s", code, raw)
	}
	for name, bad := range map[string]map[string]string{
		"not on the team": {"ana@example.com": "reader", "zed@example.test": "reader"},
		"no such role":    {"ana@example.com": "owner"},
		"not an email":    {"ana": "reader"},
	} {
		if code, _, raw := patch(bad); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/bundles/jenkins", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("nothing: %d %s", code, raw)
	}
	roles, _ := h.g.store.BundleRoles("jenkins")
	if len(roles) != 2 || roles["ana@example.com"] != "" {
		t.Fatalf("a refused change was saved: %v", roles)
	}
	if code, m, raw := patch(map[string]string{"cy@example.com": "team"}); code != 200 || len(m["roles"].(map[string]any)) != 1 {
		t.Fatalf("team: %d %s", code, raw)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("roles restarted the block: %+v", reqs)
	}

	// Off: not sent. On: sent by account id.
	h.push(t)
	if p := h.lastPeopleRaw(t); strings.Contains(p, "bundle:jenkins") {
		t.Fatalf("sent while off: %s", p)
	}
	if code, _, raw := h.blockSignin(t, h.operator, "jenkins", true); code != http.StatusAccepted {
		t.Fatalf("on: %d %s", code, raw)
	}
	h.settle(t)
	h.push(t)
	if p := h.lastPeopleRaw(t); !strings.Contains(p, `{"app":"bundle:jenkins","member_scope":"team","members":[],"roles":{"2":"reader"}}`) {
		t.Fatalf("people: %s", p)
	}
	if rows := h.audited(t, "bundles.roles"); len(rows) < 3 {
		t.Fatalf("history: %d", len(rows))
	}

	// An observer reads the block, without anyone's role, and changes
	// nothing.
	observer, _, err := h.g.CreateKey(context.Background(), "overview", []string{ObserverGrant})
	if err != nil {
		t.Fatal(err)
	}
	code, m, raw := h.do(t, observer, "GET", "/api/bundles/jenkins", nil)
	if code != 200 || len(m["roles"].(map[string]any)) != 0 || strings.Contains(raw, "example.com\"") {
		t.Fatalf("observer: %d %s", code, raw)
	}
	for _, c := range []struct{ method, path string }{{"PATCH", "/api/bundles/jenkins"}, {"POST", "/api/bundles/jenkins/personal-signin"}, {"GET", "/api/bundles/jenkins/signin-settings"}} {
		if code, _, raw := h.do(t, observer, c.method, c.path, map[string]any{"on": false}); code != http.StatusForbidden {
			t.Fatalf("observer %s %s: %d %s", c.method, c.path, code, raw)
		}
	}
}

// A leaver is switched off inside the blocks: Gitea's account made by
// their sign-in may no longer sign in, Jenkins' API tokens of their user
// are dropped. Local accounts are never touched.
func TestBundleRemovalSwitchesPeopleOff(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	h.install(t, "jenkins", 9)
	for _, name := range []string{"gitea", "jenkins"} {
		if code, _, raw := h.blockSignin(t, h.operator, name, true); code != http.StatusAccepted {
			t.Fatalf("%s on: %d %s", name, code, raw)
		}
	}
	h.settle(t)
	h.push(t)
	before := len(h.took())

	// Cy and Ben leave the team.
	h.console.mu.Lock()
	h.console.members = h.console.members[:1]
	h.console.mu.Unlock()
	h.g.door.members.reset()
	h.push(t)
	ds := drops(t, h.doorHarness)
	if len(ds) != 4 {
		t.Fatalf("queued: %+v", ds)
	}
	h.g.runAccountDrops(context.Background())
	got := h.took()[before:]
	slices.Sort(got)
	want := []string{
		"GET /api/v1/admin/users?limit=50&login_name=2",
		"GET /api/v1/admin/users?limit=50&login_name=3",
		"GET /user/ben@example.com/api/json?tree=id",
		"GET /user/cy@example.com/api/json?tree=id",
		"PATCH /api/v1/admin/users/cy",
		"POST /user/cy@example.com/descriptorByName/jenkins.security.ApiTokenProperty/revokeAll",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("calls:\n got %v\nwant %v", got, want)
	}
	h.blocks.mu.Lock()
	for i, c := range h.blocks.calls {
		if strings.HasPrefix(c, "PATCH") {
			var body map[string]any
			json.Unmarshal([]byte(h.blocks.bodies[i]), &body)
			if body["prohibit_login"] != true || body["login_name"] != "3" || body["source_id"] != float64(2) || len(body) != 3 {
				t.Errorf("patch: %s", h.blocks.bodies[i])
			}
		}
		if strings.Contains(c, "/user/") && h.blocks.auth[i] != "Basic "+jenkinsAuth {
			t.Errorf("jenkins call without its admin access")
		}
	}
	h.blocks.mu.Unlock()
	if src, _ := h.g.store.BundleSource("gitea"); src != 2 {
		t.Fatalf("source learnt: %d", src)
	}
	if ds := drops(t, h.doorHarness); len(ds) != 0 {
		t.Fatalf("left queued: %+v", ds)
	}
}

// Removing a block takes its sign-in away: the console's client goes and
// the row with it.
func TestBundleRemovedDropsSignin(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	if code, _, raw := h.blockSignin(t, h.operator, "gitea", true); code != http.StatusAccepted {
		t.Fatalf("on: %d %s", code, raw)
	}
	h.settle(t)
	if err := h.g.UnregisterBundle(context.Background(), "gitea"); err != nil {
		t.Fatal(err)
	}
	h.g.DoorTick(context.Background())
	if !slices.Equal(h.acc.clientDEL, []string{"bundle:gitea"}) {
		t.Fatalf("deletes: %v", h.acc.clientDEL)
	}
	if _, err := h.g.store.AppSignin("bundle:gitea"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("row: %v", err)
	}
	h.push(t)
	if p := h.lastPeopleRaw(t); strings.Contains(p, "bundle:gitea") {
		t.Fatalf("listed: %s", p)
	}
}

// Gitea names accounts after the part of the email before the @: a
// reserved name, or one a member with a lower id has, is a clash.
func TestGiteaClashes(t *testing.T) {
	team := []DoorMember{
		{ID: 5, Email: "Ana@example.test"},
		{ID: 2, Email: "ana@example.com"},
		{ID: 3, Email: "admin@example.com"},
		{ID: 4, Email: "yard@example.com"},
		{ID: 6, Email: "ben@example.com"},
	}
	if got := giteaClashes(team); !slices.Equal(got, []string{"admin@example.com", "yard@example.com", "ana@example.test"}) {
		t.Fatalf("clashes: %v", got)
	}
	if note := giteaClashNote(team[4:]); note != "" {
		t.Fatalf("no clash: %q", note)
	}
	if note := giteaClashNote(team); !strings.Contains(note, "ana@example.test") {
		t.Fatalf("note: %q", note)
	}
}

// The catalog's blocks say where they sign people in.
func TestBundleLoginsFromCatalog(t *testing.T) {
	g := &Gateway{}
	blocks := g.signinBlocks()
	if b := blocks["gitea"]; b.Revision < 7 || b.Host != "gitea" || !slices.Equal(b.RedirectPaths, []string{"/user/oauth2/hatchyard/callback"}) || b.StartPath != "/user/oauth2/hatchyard" {
		t.Fatalf("gitea: %+v", b)
	}
	if b := blocks["jenkins"]; b.Revision < 9 || b.Host != "jenkins" || !slices.Equal(b.RedirectPaths, []string{"/securityRealm/finishLogin"}) {
		t.Fatalf("jenkins: %+v", b)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks: %v", blocks)
	}
}

// A push is credited to a member only by their Gitea account's external
// login: the hatchyard source's subject, their account id, read with the
// admin token. Never by name or email: a local account, another source's,
// one switched off, or one whose member left is an unknown pusher, as is
// every pusher while personal sign-in is off or the source not yet known.
func TestPusherByExternalLogin(t *testing.T) {
	h := newBlockHarness(t)
	h.install(t, "gitea", 7)
	ctx := context.Background()
	pol := model.ChangePolicy{Members: []model.ChangeMember{
		{Account: "3", Email: "cy@example.com", Role: model.RoleDeveloper},
		{Account: "1", Email: "three@example.com", Role: model.RoleAdmin},
		{Account: "2", Email: "cy-other@example.com", Role: model.RoleAdmin},
	}}
	who := func(login string) string {
		p := CodePush{PusherLogin: login, PusherEmail: "cy@example.com"}
		return pusherActor(p, pol, h.g.pusherAccount(ctx, p)).Member
	}
	if m := who("cy"); m != "" {
		t.Fatalf("sign-in off: %q", m)
	}
	if err := h.g.store.PutAppSignin(store.AppSignin{AppID: bundleSigninID("gitea"), State: SigninOn}); err != nil {
		t.Fatal(err)
	}
	if m := who("cy"); m != "" {
		t.Fatalf("the source not known yet: %q", m)
	}
	if err := h.g.store.SetBundleSource("gitea", 2); err != nil {
		t.Fatal(err)
	}
	if m := who("cy"); m != "3" {
		t.Fatalf("cy: %q", m)
	}
	for _, login := range []string{"three", "cy-other", "mallory", "admin", "../admin"} {
		if m := who(login); m != "" {
			t.Fatalf("%s credited to %q", login, m)
		}
	}
	// Cy left the team: their account is no one's.
	if m := pusherActor(CodePush{PusherLogin: "cy"}, model.ChangePolicy{Members: pol.Members[1:]}, h.g.pusherAccount(ctx, CodePush{PusherLogin: "cy"})); m.Member != "" || m.Role != model.ChangeRequesterUnknown {
		t.Fatalf("a departed member: %+v", m)
	}
	h.blocks.mu.Lock()
	h.blocks.users[0]["prohibit_login"] = true
	h.blocks.mu.Unlock()
	if m := who("cy"); m != "" {
		t.Fatalf("an account switched off: %q", m)
	}
	// Gitea failing to answer, or without its admin token, nothing is
	// credited, and that is said once, not on every push.
	logs := captureLogs(t)
	h.blocks.mu.Lock()
	h.blocks.users[0]["prohibit_login"] = false
	h.blocks.userGET = http.StatusBadGateway
	h.blocks.mu.Unlock()
	for range 3 {
		if m := who("cy"); m != "" {
			t.Fatalf("credited while Gitea failed: %q", m)
		}
	}
	if n := strings.Count(logs.String(), "Gitea could not be asked who pushed"); n != 1 {
		t.Fatalf("the outage said %d times: %s", n, logs.String())
	}
	h.blocks.mu.Lock()
	h.blocks.userGET = 0
	h.blocks.mu.Unlock()
	if m := who("cy"); m != "3" {
		t.Fatalf("after Gitea answered again: %q", m)
	}
	if err := h.g.secrets.Delete(ctx, "gitea", "api-token"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if m := who("cy"); m != "" {
			t.Fatalf("credited without the admin token: %q", m)
		}
	}
	if n := strings.Count(logs.String(), "no push can be credited"); n != 1 {
		t.Fatalf("said %d times: %s", n, logs.String())
	}
}
