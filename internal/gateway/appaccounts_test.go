package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// The contract fixtures shared with the console (testdata/appaccounts):
// the console's tests answer them, these send and parse exactly them.

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", "appaccounts", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sameJSON fails unless a and b hold the same JSON value.
func sameJSON(t *testing.T, what string, a, b []byte) {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%s: %v in %s", what, err, a)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%s: %v in %s", what, err, b)
	}
	if !reflect.DeepEqual(x, y) {
		t.Fatalf("%s:\n got %s\nwant %s", what, a, b)
	}
}

// strict decodes b into v, refusing fields v does not have.
func strict(t *testing.T, b []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
}

const fixtureApp = "0123456789abcdef0123456789abcdef"

func TestAppAccountsContractFixtures(t *testing.T) {
	h := newAppsHarness(t)
	r := h.g.recipes["open-webui"]

	// PUT /api/door/app-client: the body the gateway sends for Open WebUI
	// on two hosts, holding its secret already.
	req := appClientRequestFor(App{ID: fixtureApp, Hosts: []string{"chat.acme.example.com", "chat.elsewhere.example.com"}}, r, false)
	b, _ := json.Marshal(req)
	sameJSON(t, "app-client request", b, fixture(t, "app-client-put-request.json"))

	// Its answers: made now (with the secret), and again (without).
	ans, err := parseAppClientAnswer(fixture(t, "app-client-put-response.json"))
	if err != nil || ans.ClientID != "a10" || ans.ClientSecret == "" || ans.Issuer != "https://console.example.com" ||
		!slices.Equal(ans.Hosts, []string{"chat.acme.example.com"}) || !slices.Equal(ans.Refused, []string{"chat.elsewhere.example.com"}) {
		t.Fatalf("app-client answer: %+v %v", ans, err)
	}
	again, err := parseAppClientAnswer(fixture(t, "app-client-put-again-response.json"))
	if err != nil || again.ClientID != "a10" || again.ClientSecret != "" {
		t.Fatalf("app-client answer again: %+v %v", again, err)
	}

	// PUT /api/door/people: the app's entry the gateway builds is the
	// fixture's, member 99 (who left) included for the console to drop,
	// and the whole body has the shape the gateway sends.
	var want peopleRequest
	strict(t, fixture(t, "people-put-request.json"), &want)
	back, _ := json.Marshal(want)
	sameJSON(t, "people request round trip", back, fixture(t, "people-put-request.json"))
	got := peopleOf([]App{{ID: fixtureApp, MemberScope: MemberScopeListed, Members: []int64{2, 99}, Roles: map[string]string{"ben@example.com": "reader"}}},
		[]DoorMember{{ID: 1, Email: "ana@example.com", Role: "admin"}, {ID: 2, Email: "Ben@example.com", Role: "developer"}})
	gb, _ := json.Marshal(got[0])
	wb, _ := json.Marshal(want.Apps[0])
	sameJSON(t, "people request app", gb, wb)

	var pa peopleAnswer
	strict(t, fixture(t, "people-put-response.json"), &pa)
	if pa.Version != 7 || !slices.Equal(pa.Dropped[fixtureApp], []int64{99}) {
		t.Fatalf("people answer: %+v", pa)
	}
	var st peopleStale
	strict(t, fixture(t, "people-put-stale-response.json"), &st)
	if st.Error != "stale" || st.Have != 7 {
		t.Fatalf("stale answer: %+v", st)
	}
}

// fakeAccounts is the console's app-client and people routes, beside the
// door harness's fake console.
type fakeAccounts struct {
	mu        sync.Mutex
	clientPUT [][]byte
	clientDEL []string
	people    [][]byte
	have      int64
	made      bool
	secret    string
	issuer    string
	// stale, when set, answers the next people push with this fixture.
	stale []byte
	// staleWant is the body that push must be.
	staleWant []byte
	// refuse are hosts the console says don't belong to the team.
	refuse []string
}

func (h *doorHarness) fakeAccounts(t *testing.T) *fakeAccounts {
	t.Helper()
	f := &fakeAccounts{secret: "app-secret-" + strings.Repeat("x", 40), issuer: h.console.srv.URL}
	mux := h.console.srv.Config.Handler.(*http.ServeMux)
	mux.HandleFunc("PUT /api/door/app-client", func(w http.ResponseWriter, r *http.Request) {
		if !h.console.client(r) || r.URL.Query().Get("install") != "7" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var in appClientRequest
		json.Unmarshal(b, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.clientPUT = append(f.clientPUT, b)
		hosts := slices.DeleteFunc(slices.Clone(in.Hosts), func(h string) bool { return slices.Contains(f.refuse, h) })
		refused := slices.DeleteFunc(slices.Clone(in.Hosts), func(h string) bool { return !slices.Contains(f.refuse, h) })
		out := map[string]any{"client_id": "a10", "issuer": f.issuer, "hosts": hosts, "refused": refused}
		if !f.made || in.NewSecret {
			out["client_secret"] = f.secret
		}
		f.made = true
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("DELETE /api/door/app-client", func(w http.ResponseWriter, r *http.Request) {
		if !h.console.client(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.clientDEL = append(f.clientDEL, r.URL.Query().Get("app"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/door/people", func(w http.ResponseWriter, r *http.Request) {
		if !h.console.client(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var in peopleRequest
		json.Unmarshal(b, &in)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.people = append(f.people, b)
		if f.stale != nil {
			if f.staleWant != nil {
				sameJSON(t, "the stale push", b, f.staleWant)
			}
			w.WriteHeader(http.StatusConflict)
			w.Write(f.stale)
			f.stale = nil
			return
		}
		if in.Version <= f.have {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"error": "stale", "have": f.have})
			return
		}
		f.have = in.Version
		json.NewEncoder(w).Encode(map[string]any{"version": in.Version, "dropped": map[string]any{}})
	})
	h.console.mu.Lock()
	h.console.members = []DoorMember{
		{ID: 1, Name: "Ana", Email: "ana@example.com", Role: "admin"},
		{ID: 2, Name: "Ben", Email: "ben@example.com", Role: "developer"},
		{ID: 3, Name: "Cy", Email: "cy@example.com", Role: "contributor"},
	}
	h.console.mu.Unlock()
	h.g.door.members.reset()
	t.Cleanup(h.g.accts.dropsWG.Wait) // a switch-off run started by a tick
	return f
}

// lastPeople is the last people list the console was sent.
func (f *fakeAccounts) lastPeople(t *testing.T) peopleRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.people) == 0 {
		t.Fatal("no people list was sent")
	}
	var p peopleRequest
	if err := json.Unmarshal(f.people[len(f.people)-1], &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// push sends the people now, as the coalesced push would.
func (h *doorHarness) push(t *testing.T) {
	t.Helper()
	h.g.markPeopleDirty()
	h.g.flushPeople(context.Background())
}

func (h *doorHarness) signin(t *testing.T, id string, on bool) (int, map[string]any, string) {
	t.Helper()
	return h.do(t, h.operator, "POST", "/api/apps/"+id+"/personal-signin", map[string]any{"on": on})
}

// turnOn turns personal sign-in on for the chat app and has the agent
// deploy it.
func (h *doorHarness) turnOn(t *testing.T) {
	t.Helper()
	if code, m, raw := h.signin(t, h.id, true); code != http.StatusAccepted || m["personal_signin"].(map[string]any)["state"] != SigninTurningOn {
		t.Fatalf("turn on: %d %s", code, raw)
	}
	h.settle(t)
	h.report(t, h.id, "running", "chat.example.com")
}

func signinOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	ps, ok := m["personal_signin"].(map[string]any)
	if !ok {
		t.Fatalf("no personal_signin in %v", m)
	}
	return ps
}

// Turning on asks the console for the client, seals its secret, deploys
// the app with the settings and lists the app for the console; turning
// off deploys it without them, turns the console's client off and takes
// the app off the list. The secret is in no answer, log or history.
func TestPersonalSigninOnAndOff(t *testing.T) {
	logs := captureLogs(t)
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)

	code, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id, nil)
	if ps := signinOf(t, m); code != 200 || ps["available"] != true || ps["state"] != SigninOff || m["signin_url"] != nil {
		t.Fatalf("before: %d %s", code, raw)
	}

	code, m, raw = h.signin(t, h.id, true)
	if code != http.StatusAccepted || signinOf(t, m)["state"] != SigninTurningOn || m["signin_url"] != nil {
		t.Fatalf("turn on: %d %s", code, raw)
	}
	f.mu.Lock()
	var sent appClientRequest
	json.Unmarshal(f.clientPUT[0], &sent)
	f.mu.Unlock()
	if sent.App != h.id || !sent.NewSecret || !slices.Equal(sent.Hosts, []string{"chat.example.com"}) ||
		!slices.Equal(sent.RedirectPaths, []string{"/oauth/oidc/callback", "/oauth/oidc/login/callback"}) {
		t.Fatalf("app client asked for: %+v", sent)
	}
	reqs, _ := h.g.store.OpenInstallRequests()
	if len(reqs) != 1 || reqs[0].App != h.id || !strings.Contains(reqs[0].RequestedBy, "personal sign-in") {
		t.Fatalf("deploy queued: %+v", reqs)
	}

	// The agent, and only the agent, gets the client to render.
	code, m, raw = h.do(t, h.agent, "GET", "/api/apps/"+h.id+"/secrets", nil)
	login, _ := m["login"].(map[string]any)
	if code != 200 || login["client_id"] != "a10" || login["client_secret"] != f.secret || login["issuer"] != h.console.srv.URL {
		t.Fatalf("agent secrets: %d %s", code, raw)
	}
	if code, _, raw = h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/secrets", nil); code == 200 {
		t.Fatalf("the operator read the secrets: %s", raw)
	}

	// The people go once the coalescing ends; the app is in the copy.
	h.g.flushPeople(context.Background())
	p := f.lastPeople(t)
	if len(p.Apps) != 1 || p.Apps[0].App != h.id || p.Apps[0].MemberScope != MemberScopeTeam || len(p.Apps[0].Roles) != 0 {
		t.Fatalf("people: %+v", p)
	}

	h.settle(t)
	h.report(t, h.id, "running", "chat.example.com")
	code, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+h.id, nil)
	if signinOf(t, m)["state"] != SigninOn || m["signin_url"] != "https://chat.example.com/oauth/oidc/login" {
		t.Fatalf("on: %d %s", code, raw)
	}
	_, _, list := h.do(t, h.operator, "GET", "/api/apps", nil)
	if !strings.Contains(list, `"signin_url":"https://chat.example.com/oauth/oidc/login"`) {
		t.Fatalf("list: %s", list)
	}
	// On again: nothing to do, and no restart.
	if code, _, raw = h.signin(t, h.id, true); code != http.StatusAccepted {
		t.Fatalf("on again: %d %s", code, raw)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("on again queued a deploy: %+v", reqs)
	}

	// Off.
	code, m, raw = h.signin(t, h.id, false)
	if code != http.StatusAccepted || signinOf(t, m)["state"] != SigninTurningOff || m["signin_url"] != nil {
		t.Fatalf("turn off: %d %s", code, raw)
	}
	h.g.flushPeople(context.Background())
	if p := f.lastPeople(t); len(p.Apps) != 0 {
		t.Fatalf("an app turning off is still listed: %+v", p)
	}
	code, m, raw = h.do(t, h.agent, "GET", "/api/apps/"+h.id+"/secrets", nil)
	if code != 200 || m["login"] != nil {
		t.Fatalf("the settings stay while turning off: %d %s", code, raw)
	}
	f.mu.Lock()
	dels := len(f.clientDEL)
	f.mu.Unlock()
	if dels != 0 {
		t.Fatal("the client was turned off before the app ran without it")
	}
	h.settle(t)
	h.report(t, h.id, "running", "chat.example.com")
	h.g.DoorTick(context.Background())
	f.mu.Lock()
	dels = len(f.clientDEL)
	gone := dels == 1 && f.clientDEL[0] == h.id
	f.mu.Unlock()
	if !gone {
		t.Fatalf("client deletes: %d", dels)
	}
	code, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+h.id, nil)
	if signinOf(t, m)["state"] != SigninOff {
		t.Fatalf("off: %d %s", code, raw)
	}
	h.g.DoorTick(context.Background())
	f.mu.Lock()
	dels = len(f.clientDEL)
	f.mu.Unlock()
	if dels != 1 {
		t.Fatalf("the client was turned off again: %d", dels)
	}

	// On again reuses the sealed secret: no new one is asked for.
	h.turnOn(t)
	f.mu.Lock()
	var second appClientRequest
	json.Unmarshal(f.clientPUT[len(f.clientPUT)-1], &second)
	f.mu.Unlock()
	if second.NewSecret {
		t.Fatal("a new secret was asked for while one is held")
	}

	// Nowhere but the agent's answer.
	for what, text := range map[string]string{"logs": logs.String(), "list": list, "app": raw} {
		if strings.Contains(text, f.secret) {
			t.Fatalf("the secret is in the %s", what)
		}
	}
	calls, _ := h.g.Calls(context.Background(), CallFilter{})
	for _, c := range calls {
		if strings.Contains(c.ArgsSummary, f.secret) || strings.Contains(c.Error, f.secret) {
			t.Fatalf("the secret is in the history: %+v", c)
		}
	}
	if rows := h.audited(t, "apps.personal_signin"); len(rows) < 3 {
		t.Fatalf("history: %d rows", len(rows))
	}
}

// Each rule that refuses a change says no.
func TestPersonalSigninRefusals(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)

	// An app whose recipe has no login block.
	status := h.createApp(t, "status", "uptime-kuma")
	h.setApp(t, status, func(a *App) { a.State, a.Hosts = "running", []string{"status.example.com"} })
	code, m, raw := h.signin(t, status, true)
	if code != http.StatusConflict || !strings.Contains(raw, "isn't available") || m["error"] == nil {
		t.Fatalf("no login block: %d %s", code, raw)
	}
	_, m, _ = h.do(t, h.operator, "GET", "/api/apps/"+status, nil)
	if signinOf(t, m)["available"] != false {
		t.Fatalf("available: %v", m)
	}

	// A stopped app.
	h.setApp(t, h.id, func(a *App) { a.State, a.Stopped = "stopped", &AppStopped{} })
	if code, m, raw = h.signin(t, h.id, true); code != http.StatusConflict || m["reason"] != ReasonAppStopped {
		t.Fatalf("stopped: %d %s", code, raw)
	}
	h.setApp(t, h.id, func(a *App) { a.State, a.Stopped = "running", nil })

	// While an upgrade is open.
	h.setApp(t, h.id, func(a *App) {
		a.UpgradeTo = &AppRevision{Version: "9.9.9", Revision: 1, SHA256: strings.Repeat("a", 64)}
	})
	if code, m, raw = h.signin(t, h.id, true); code != http.StatusConflict || m["reason"] != ReasonBusy {
		t.Fatalf("upgrading: %d %s", code, raw)
	}
	h.setApp(t, h.id, func(a *App) { a.UpgradeTo = nil })

	// An older revision than the recipe built in.
	h.setApp(t, h.id, func(a *App) { a.RecipeRevision-- })
	if code, _, raw = h.signin(t, h.id, true); code != http.StatusConflict || !strings.Contains(raw, "Upgrade chat") {
		t.Fatalf("older revision: %d %s", code, raw)
	}
	h.setApp(t, h.id, func(a *App) { a.RecipeRevision++ })

	// A second turn-on while the first is turning on, and a turn-off.
	if code, _, raw = h.signin(t, h.id, true); code != http.StatusAccepted {
		t.Fatalf("turn on: %d %s", code, raw)
	}
	if code, m, raw = h.signin(t, h.id, true); code != http.StatusConflict || m["reason"] != ReasonBusy || !strings.Contains(raw, "still in progress") {
		t.Fatalf("double turn-on: %d %s", code, raw)
	}
	if code, m, raw = h.signin(t, h.id, false); code != http.StatusConflict || m["reason"] != ReasonBusy {
		t.Fatalf("turn off while turning on: %d %s", code, raw)
	}
	if code, _, raw = h.do(t, h.operator, "POST", "/api/apps/"+h.id+"/personal-signin", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("no choice: %d %s", code, raw)
	}

	// A failed deploy ends in failed, with a reason; the next click may
	// try again.
	h.settle(t)
	h.report(t, h.id, "failed")
	_, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+h.id, nil)
	if ps := signinOf(t, m); ps["state"] != SigninFailed || ps["message"] == "" || m["signin_url"] != nil {
		t.Fatalf("failed: %s", raw)
	}
}

// Roles: a merge, by email of team members only, "team" removes one, at
// most 500; sent to the console by account id, overrides only.
func TestAppRoles(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	h.turnOn(t)

	code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"roles": map[string]string{"Ben@Example.com": "reader", "cy@example.com": "admin"}})
	roles, _ := m["roles"].(map[string]any)
	if code != 200 || roles["ben@example.com"] != "reader" || roles["cy@example.com"] != "admin" || len(roles) != 2 {
		t.Fatalf("roles: %d %s", code, raw)
	}
	if reqs, _ := h.g.store.OpenInstallRequests(); len(reqs) != 0 {
		t.Fatalf("roles queued a deploy: %+v", reqs)
	}
	h.g.flushPeople(context.Background())
	if p := f.lastPeople(t); len(p.Apps) != 1 || !reflect.DeepEqual(p.Apps[0].Roles, map[string]string{"2": "reader", "3": "admin"}) {
		t.Fatalf("people roles: %+v", p)
	}

	// Someone not on the team: refused, and nothing saved.
	code, _, raw = h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"roles": map[string]string{"zed@example.com": "admin", "ben@example.com": "admin"}})
	if code != http.StatusBadRequest || !strings.Contains(raw, "zed@example.com is not on the team") {
		t.Fatalf("not on the team: %d %s", code, raw)
	}
	for body, why := range map[string]map[string]string{
		"a bad role":  {"ben@example.com": "owner"},
		"not a email": {"ben": "admin"},
	} {
		if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"roles": why}); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", body, code, raw)
		}
	}
	tooMany := map[string]string{}
	for i := range maxAppRoles + 1 {
		tooMany[strings.Repeat("p", 3)+itoa64(int64(i))+"@example.com"] = "team"
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"roles": tooMany}); code != http.StatusBadRequest {
		t.Fatalf("too many: %d %s", code, raw)
	}

	// team removes it; the rest stay (a merge).
	code, m, raw = h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"roles": map[string]string{"ben@example.com": "team"}})
	roles, _ = m["roles"].(map[string]any)
	if code != 200 || len(roles) != 1 || roles["cy@example.com"] != "admin" {
		t.Fatalf("team: %d %s", code, raw)
	}
	h.g.flushPeople(context.Background())
	if p := f.lastPeople(t); !reflect.DeepEqual(p.Apps[0].Roles, map[string]string{"3": "admin"}) {
		t.Fatalf("people roles after team: %+v", p)
	}
	if rows := h.audited(t, "apps.roles"); len(rows) < 2 {
		t.Fatalf("history: %d", len(rows))
	}
}

// The people list holds only apps whose sign-in is on or turning on.
func TestPeopleListOnlyAppsWithSigninOn(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	notes := h.createApp(t, "notes", "open-webui")
	h.report(t, notes, "running", "notes.example.com")
	h.push(t)
	if p := f.lastPeople(t); len(p.Apps) != 0 {
		t.Fatalf("apps without sign-in listed: %+v", p)
	}
	h.turnOn(t)
	h.push(t)
	if p := f.lastPeople(t); len(p.Apps) != 1 || p.Apps[0].App != h.id {
		t.Fatalf("people: %+v", p)
	}
	// A failed turn-on is not listed either.
	if _, err := h.g.store.UpdateAppSignin(notes, func(s *store.AppSignin) error {
		s.State, s.WantOn = SigninFailed, true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h.push(t)
	if p := f.lastPeople(t); len(p.Apps) != 1 || p.Apps[0].App != h.id {
		t.Fatalf("a failed app is listed: %+v", p)
	}
	// Removed: the client goes, and so does the app from the list.
	h.report(t, h.id, "removed")
	h.g.DoorTick(context.Background())
	h.push(t)
	f.mu.Lock()
	dels := slices.Clone(f.clientDEL)
	f.mu.Unlock()
	if p := f.lastPeople(t); len(p.Apps) != 0 || !slices.Equal(dels, []string{h.id}) {
		t.Fatalf("after remove: %+v, deletes %v", p, dels)
	}
}

// A version the console has seen is stale: the push jumps past it, and
// the version survives in the store.
func TestPeopleStaleVersionResendsPastHave(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	if _, err := h.g.store.NextPeopleVersion(5); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.stale, f.staleWant, f.have = fixture(t, "people-put-stale-response.json"), fixture(t, "people-put-stale-request.json"), 7
	f.mu.Unlock()
	h.push(t)
	f.mu.Lock()
	n := len(f.people)
	f.mu.Unlock()
	if p := f.lastPeople(t); n != 2 || p.Version != 8 {
		t.Fatalf("after stale: %d pushes, version %d", n, p.Version)
	}
	if v, _ := h.g.store.NextPeopleVersion(0); v != 9 {
		t.Fatalf("next version %d", v)
	}
}

// fakeWebUI is Open WebUI's admin API, as the disable calls use it.
type fakeWebUI struct {
	mu    sync.Mutex
	calls []string
	fail  bool
	users []map[string]any
	// hang, when set, holds every call until it is closed.
	hang chan struct{}
}

func (h *doorHarness) fakeWebUI(t *testing.T) *fakeWebUI {
	t.Helper()
	f := &fakeWebUI{users: []map[string]any{
		{"id": "u-2", "email": "Ben@example.com", "role": "user"},
		{"id": "u-3", "email": "cy@example.com", "role": "user"},
		{"id": "u-33", "email": "cy@example.com.evil.test", "role": "user"},
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		hang := f.hang
		f.mu.Unlock()
		if hang != nil {
			<-hang
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
		if f.fail {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/api/v1/auths/signin" {
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			if in["email"] != "admin@chat.local" || in["password"] != "admin-pass" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"token": "admin-token", "role": "admin"})
			return
		}
		if r.Header.Get("Authorization") != "Bearer admin-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/users/":
			q := strings.ToLower(r.URL.Query().Get("query"))
			var out []map[string]any
			for _, u := range f.users {
				if strings.Contains(strings.ToLower(u["email"].(string)), q) {
					out = append(out, u)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"users": out, "total": len(out)})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/update"):
			var in map[string]any
			json.NewDecoder(r.Body).Decode(&in)
			if len(in) != 1 || in["role"] != "pending" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": "x"})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/sessions/revoke"):
			w.Write([]byte("true"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	h.g.opts.SetupTarget = func(namespace, service string, port int) string { return addr }
	ctx := context.Background()
	if err := h.g.PutAppOutput(ctx, AgentKeyName, h.id, "chat.admin_username", []byte("admin@chat.local")); err != nil {
		t.Fatal(err)
	}
	if err := h.g.PutAppOutput(ctx, AgentKeyName, h.id, "chat.admin_password", []byte("admin-pass")); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeWebUI) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func drops(t *testing.T, h *doorHarness) []store.AccountDrop {
	t.Helper()
	ds, err := h.g.store.AllAccountDrops()
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// Someone taken off an app's list, and someone who left the team, are
// switched off inside the app: role pending, sessions ended.
func TestRemovalQueueSwitchesPeopleOff(t *testing.T) {
	h := newDoorHarness(t)
	f := h.fakeAccounts(t)
	ui := h.fakeWebUI(t)
	h.turnOn(t)
	h.push(t) // who may sign in: the whole team

	// Cy comes off the list (only Ben is listed; Ana is an admin).
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "listed", "members": []int64{2}}); code != 200 {
		t.Fatalf("list: %d %s", code, raw)
	}
	h.push(t)
	ds := drops(t, h)
	if len(ds) != 1 || ds[0].AccountID != 3 || ds[0].Email != "cy@example.com" || ds[0].AppID != h.id {
		t.Fatalf("queued: %+v", ds)
	}
	h.g.runAccountDrops(context.Background())
	want := []string{
		"POST /api/v1/auths/signin",
		"GET /api/v1/users/?query=cy%40example.com",
		"POST /api/v1/users/u-3/update",
		"POST /api/v1/users/u-3/sessions/revoke",
	}
	if got := ui.took(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n got %v\nwant %v", got, want)
	}
	if ds := drops(t, h); len(ds) != 0 {
		t.Fatalf("left queued: %+v", ds)
	}

	// Ben leaves the team (the console's door_member_drops take him off
	// the list too): queued with the email he had.
	h.console.mu.Lock()
	h.console.members = h.console.members[:1]
	h.console.mu.Unlock()
	h.g.door.members.reset()
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members_remove": []int64{2}}); code != 200 {
		t.Fatalf("leaver off the list: %d %s", code, raw)
	}
	h.push(t)
	ds = drops(t, h)
	if len(ds) != 1 || ds[0].AccountID != 2 || ds[0].Email != "ben@example.com" {
		t.Fatalf("leaver queued: %+v", ds)
	}
	h.g.runAccountDrops(context.Background())
	if got := ui.took(); len(got) != 4 || got[2] != "POST /api/v1/users/u-2/update" {
		t.Fatalf("leaver calls: %v", got)
	}
	_ = f
}

// A leaver from an app open to the whole team is queued too: nothing on
// the app's list changes, only the team.
func TestLeaverOfATeamAppIsQueued(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	h.turnOn(t)
	h.push(t)
	h.console.mu.Lock()
	h.console.members = slices.DeleteFunc(h.console.members, func(m DoorMember) bool { return m.ID == 3 })
	h.console.mu.Unlock()
	h.g.door.members.reset()
	h.push(t)
	if ds := drops(t, h); len(ds) != 1 || ds[0].AccountID != 3 || ds[0].Email != "cy@example.com" {
		t.Fatalf("queued: %+v", ds)
	}
	// Back on the team before the call landed: taken off the queue.
	h.console.mu.Lock()
	h.console.members = append(h.console.members, DoorMember{ID: 3, Email: "cy@example.com", Role: "contributor"})
	h.console.mu.Unlock()
	h.g.door.members.reset()
	h.push(t)
	if ds := drops(t, h); len(ds) != 0 {
		t.Fatalf("still queued: %+v", ds)
	}
}

// A switch-off that fails is tried again after 1 minute, then twice as
// long each time, and given up after 7 days with a warning.
func TestRemovalQueueBacksOffThenGivesUp(t *testing.T) {
	logs := captureLogs(t)
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	ui := h.fakeWebUI(t)
	h.turnOn(t)
	ui.mu.Lock()
	ui.fail = true
	ui.mu.Unlock()
	if err := h.g.store.AddAccountDrop(h.id, 3, "cy@example.com"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	start := h.clock.Now()
	h.g.runAccountDrops(ctx)
	ds := drops(t, h)
	if len(ds) != 1 || ds[0].Tries != 1 || !ds[0].NextTryAt.Equal(start.Add(time.Minute)) || !ds[0].SeenAt.Equal(start) || len(ui.took()) != 1 {
		t.Fatalf("first failure: %+v", ds)
	}
	h.clock.add(30 * time.Second)
	h.g.runAccountDrops(ctx)
	if n := len(ui.took()); n != 0 {
		t.Fatalf("tried before its time: %d calls", n)
	}
	h.clock.add(30 * time.Second)
	h.g.runAccountDrops(ctx)
	ds = drops(t, h)
	if len(ds) != 1 || ds[0].Tries != 2 || !ds[0].NextTryAt.Equal(h.clock.Now().Add(2*time.Minute)) {
		t.Fatalf("second failure: %+v", ds)
	}
	if accountDropWait(10) != 6*time.Hour || accountDropWait(3) != 4*time.Minute {
		t.Fatalf("waits: %v %v", accountDropWait(3), accountDropWait(10))
	}
	h.clock.add(7*24*time.Hour + time.Minute)
	h.g.runAccountDrops(ctx)
	if ds := drops(t, h); len(ds) != 0 {
		t.Fatalf("not given up: %+v", ds)
	}
	if !strings.Contains(logs.String(), "giving up") || strings.Contains(logs.String(), "cy@example.com") || strings.Contains(logs.String(), "admin-pass") {
		t.Fatalf("logs: %s", logs.String())
	}
}

// Only an account whose email is the person's is switched off; a person
// with no account is done with no call.
func TestRemovalMatchesTheEmailExactly(t *testing.T) {
	h := newDoorHarness(t)
	h.fakeAccounts(t)
	ui := h.fakeWebUI(t)
	h.turnOn(t)
	if err := h.g.store.AddAccountDrop(h.id, 9, "cy@example.co"); err != nil {
		t.Fatal(err)
	}
	h.g.runAccountDrops(context.Background())
	if got := ui.took(); len(got) != 2 {
		t.Fatalf("calls for a person with no account: %v", got)
	}
	if ds := drops(t, h); len(ds) != 0 {
		t.Fatalf("left queued: %+v", ds)
	}
}
