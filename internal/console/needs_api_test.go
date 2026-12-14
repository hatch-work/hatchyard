package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// needsCall is method path with a bearer token and, when body is not "",
// a JSON body.
func (e *testEnv) needsCall(method, path, token, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, testPublicURL+path, strings.NewReader(body))
	req.RemoteAddr = tokenAddr + ":40000"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// needOf decodes an item answer with status want.
func needOf(t *testing.T, name string, rec *httptest.ResponseRecorder, want int) needJSON {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("%s: %d %s, want %d", name, rec.Code, rec.Body.String(), want)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("%s: headers %v", name, rec.Header())
	}
	var n needJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// wantNeedsError checks a refusal: status, the code, a message, no-store.
func wantNeedsError(t *testing.T, name string, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var v struct{ Error, Message string }
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &v) != nil || v.Error != code || v.Message == "" {
		t.Errorf("%s: %d %s, want %d %s with a message", name, rec.Code, rec.Body.String(), status, code)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s: headers %v", name, rec.Header())
	}
}

func listOf(t *testing.T, rec *httptest.ResponseRecorder) []needJSON {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	var l struct{ Items []needJSON }
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil {
		t.Fatal(err)
	}
	return l.Items
}

// needsTeam is a team of an admin (e.b, e.acct) and a developer, each with
// a Hatch token for the queue, and the admin's assistant token.
type needsTeam struct {
	*tokenEnv
	admin, assist string
	dev           string
	devB          *browser
	devID         int64
}

func newNeedsTeam(t *testing.T) *needsTeam {
	t.Helper()
	e := newTokenEnv(t)
	f := &needsTeam{tokenEnv: e}
	f.devB, f.devID = joinTeam(t, e.b, "dev@example.test", "developer", "", "192.0.2.41")
	f.admin = e.needsToken(e.b)
	f.dev = e.needsToken(f.devB)
	f.assist = e.assistToken(f.admin).AccessToken
	return f
}

func (f *needsTeam) create(token, body string, want int) needJSON {
	f.t.Helper()
	return needOf(f.t, "create "+body, f.needsCall("POST", "/api/needs", token, body), want)
}

func TestNeedsCreateTaskShape(t *testing.T) {
	f := newNeedsTeam(t)
	n := f.create(f.admin, `{"kind":"task","title":"  Fix the footer  ","link":"/chat/12"}`, http.StatusCreated)
	me := strconv.FormatInt(f.acct, 10)
	if len(n.ID) != 24 || n.Kind != "task" || n.Title != "Fix the footer" || n.Link != "/chat/12" || n.Source != "hatch" ||
		n.SourceRef != "" || n.CreatedBy != me || n.CreatedByAssistant || n.Assignee != nil || len(n.Approvers) != 0 ||
		n.State != "open" || n.ClosedBy != nil || n.ClosedAt != nil || n.Reason != "" || n.CreatedAt != f.clock.Now().UTC().Format(time.RFC3339) {
		t.Errorf("item %+v", n)
	}
	raw := f.needsCall("GET", "/api/needs/"+n.ID, f.dev, "").Body.String()
	want := `{"id":"` + n.ID + `","kind":"task","title":"Fix the footer","link":"/chat/12","source":"hatch","source_ref":"",` +
		`"created_by":"` + me + `","created_by_assistant":false,"assignee":null,"approvers":[],"state":"open","closed_by":null,` +
		`"closed_by_assistant":false,"closed_at":null,"reason":"","created_at":"` + n.CreatedAt + `"}`
	if raw != want {
		t.Errorf("item\n %s\nwant\n %s", raw, want)
	}
	var events int
	if err := f.store.db.QueryRow(`SELECT count(*) FROM needs_events WHERE item_id = ? AND action = 'create' AND actor = ? AND assistant = 0`, n.ID, f.acct).Scan(&events); err != nil || events != 1 {
		t.Errorf("create events %d %v", events, err)
	}
}

func TestNeedsCreateChecks(t *testing.T) {
	f := newNeedsTeam(t)
	long := strings.Repeat("é", 121)
	for _, c := range []struct {
		body   string
		status int
		code   string
	}{
		{`{"kind":"task","title":"x","source":"gitea"}`, 400, "bad_body"},
		{`{"kind":"task","title":"x"} {}`, 400, "bad_body"},
		{`not json`, 400, "bad_body"},
		{`{"kind":"bug","title":"x"}`, 400, "bad_kind"},
		{`{"kind":"task","title":""}`, 400, "bad_title"},
		{`{"kind":"task","title":"` + long + `"}`, 400, "bad_title"},
		{`{"kind":"task","title":"two\nlines"}`, 400, "bad_title"},
		{`{"kind":"task","title":"x","link":"http://example.com/"}`, 400, "bad_link"},
		{`{"kind":"task","title":"x","link":"//example.com/"}`, 400, "bad_link"},
		{`{"kind":"task","title":"x","link":"javascript:alert(1)"}`, 400, "bad_link"},
		{`{"kind":"task","title":"x","link":"https://user@example.com/"}`, 400, "bad_link"},
		{`{"kind":"task","title":"x","link":"chat/1"}`, 400, "bad_link"},
		{`{"kind":"task","title":"x","assignee":"999999"}`, 400, "bad_assignee"},
		{`{"kind":"task","title":"x","approvers":["` + strconv.FormatInt(f.acct, 10) + `"]}`, 400, "bad_approvers"},
		{`{"kind":"approval","title":"x"}`, 400, "bad_approvers"},
		{`{"kind":"approval","title":"x","approvers":["999999"]}`, 400, "bad_approvers"},
		{`{"kind":"task","title":"x","source_ref":"has space"}`, 400, "bad_source_ref"},
	} {
		wantNeedsError(t, c.body, f.needsCall("POST", "/api/needs", f.admin, c.body), c.status, c.code)
	}
	// Exactly 120 characters is fine, and so is an https link.
	f.create(f.admin, `{"kind":"task","title":"`+strings.Repeat("é", 120)+`","link":"https://hatch.example.com/c/1?x=1#m"}`, http.StatusCreated)
	// The body must be JSON.
	req := httptest.NewRequest("POST", testPublicURL+"/api/needs", strings.NewReader(`{"kind":"task","title":"x"}`))
	req.Header.Set("Authorization", "Bearer "+f.admin)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	wantNeedsError(t, "form body", rec, http.StatusUnsupportedMediaType, "bad_body")
	if n := f.count("needs_items"); n != 1 {
		t.Errorf("%d items stored, want 1", n)
	}
}

func TestNeedsAuth(t *testing.T) {
	f := newNeedsTeam(t)
	wantNeedsError(t, "no token", f.needsCall("GET", "/api/needs", "", ""), http.StatusUnauthorized, "invalid_token")
	wantNeedsError(t, "bad token", f.needsCall("GET", "/api/needs", accessPrefix+"nope", ""), http.StatusUnauthorized, "invalid_token")
	noNeeds := f.signInTokens().AccessToken
	rec := f.needsCall("GET", "/api/needs", noNeeds, "")
	wantNeedsError(t, "no scope", rec, http.StatusForbidden, "insufficient_scope")
	if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer error="insufficient_scope", scope="hatchyard:needs"` {
		t.Errorf("WWW-Authenticate %q", got)
	}
	// A token in the query is refused even beside a good header.
	wantNeedsError(t, "query token", f.needsCall("GET", "/api/needs?access_token="+f.admin, f.admin, ""), http.StatusUnauthorized, "invalid_token")
	// A rate limit per token.
	for i := 0; i < needsCallsPerMinute; i++ {
		if rec := f.needsCall("GET", "/api/needs", f.dev, ""); rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i, rec.Code)
		}
	}
	wantNeedsError(t, "over the limit", f.needsCall("GET", "/api/needs", f.dev, ""), http.StatusTooManyRequests, "rate_limited")
	if rec := f.needsCall("GET", "/api/needs", f.admin, ""); rec.Code != http.StatusOK {
		t.Errorf("another token is not limited: %d", rec.Code)
	}
}

func TestNeedsListETagAndScope(t *testing.T) {
	f := newNeedsTeam(t)
	a := f.create(f.admin, `{"kind":"task","title":"Anyone"}`, http.StatusCreated)
	f.clock.Advance(time.Second)
	b := f.create(f.admin, `{"kind":"task","title":"For dev","assignee":"`+strconv.FormatInt(f.devID, 10)+`"}`, http.StatusCreated)
	f.clock.Advance(time.Second)
	c := f.create(f.dev, `{"kind":"approval","title":"Ship it","approvers":["`+strconv.FormatInt(f.devID, 10)+`"],"source_ref":"change-12"}`, http.StatusCreated)

	team := listOf(t, f.needsCall("GET", "/api/needs?scope=team", f.dev, ""))
	if len(team) != 3 || team[0].ID != a.ID || team[1].ID != b.ID || team[2].ID != c.ID {
		t.Errorf("team list %+v", team)
	}
	mine := listOf(t, f.needsCall("GET", "/api/needs?scope=me", f.dev, ""))
	if len(mine) != 2 || mine[0].ID != b.ID || mine[1].ID != c.ID {
		t.Errorf("dev's list %+v", mine)
	}
	if mine := listOf(t, f.needsCall("GET", "/api/needs?scope=me", f.admin, "")); len(mine) != 0 {
		t.Errorf("admin's list %+v", mine)
	}
	wantNeedsError(t, "bad scope", f.needsCall("GET", "/api/needs?scope=all", f.dev, ""), http.StatusBadRequest, "bad_scope")

	rec := f.needsCall("GET", "/api/needs", f.dev, "")
	etag := rec.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) {
		t.Fatalf("ETag %q", etag)
	}
	req := httptest.NewRequest("GET", testPublicURL+"/api/needs", nil)
	req.Header.Set("Authorization", "Bearer "+f.dev)
	req.Header.Set("If-None-Match", etag)
	got := httptest.NewRecorder()
	f.h.ServeHTTP(got, req)
	if got.Code != http.StatusNotModified || got.Body.Len() != 0 || got.Header().Get("ETag") != etag {
		t.Errorf("If-None-Match: %d %q", got.Code, got.Body.String())
	}
	// A change gives a new ETag.
	needOf(t, "done", f.needsCall("POST", "/api/needs/"+a.ID+"/done", f.dev, ""), http.StatusOK)
	if rec := f.needsCall("GET", "/api/needs", f.dev, ""); rec.Header().Get("ETag") == etag {
		t.Error("the ETag did not change with the list")
	}
}

func TestNeedsSourceRefIsIdempotent(t *testing.T) {
	f := newNeedsTeam(t)
	body := `{"kind":"approval","title":"Approve change 12","link":"/previews/12","approvers":["` + strconv.FormatInt(f.acct, 10) + `"],"source_ref":"change-12"}`
	first := f.create(f.admin, body, http.StatusCreated)
	again := f.create(f.dev, body, http.StatusOK)
	if again.ID != first.ID || f.count("needs_items") != 1 {
		t.Errorf("a retried create made %+v", again)
	}
	// Another client, not a source, may not set source_ref, approvers, or
	// make approvals and questions.
	secret := f.addClient(otherClient)
	other := f.needsTokenFor(f.b, otherClient.ID, secret, needsScope)
	wantNeedsError(t, "other ref", f.needsCall("POST", "/api/needs", other, `{"kind":"task","title":"x","source_ref":"change-12"}`), http.StatusForbidden, "not_a_source")
	wantNeedsError(t, "other approval", f.needsCall("POST", "/api/needs", other, body), http.StatusForbidden, "not_a_source")
	wantNeedsError(t, "other question", f.needsCall("POST", "/api/needs", other, `{"kind":"question","title":"x"}`), http.StatusForbidden, "not_allowed")
	n := f.create(other, `{"kind":"task","title":"x"}`, http.StatusCreated)
	if n.Source != otherClient.ID {
		t.Errorf("source %q, want the client's id", n.Source)
	}
	// The assistant never sets a source_ref, and a ref taken by one kind
	// of item never answers for another.
	wantNeedsError(t, "assistant ref", f.needsCall("POST", "/api/needs", f.assist, `{"kind":"task","title":"x","source_ref":"deploy-1"}`), http.StatusForbidden, "assistant_not_allowed")
	f.create(f.dev, `{"kind":"task","title":"x","source_ref":"deploy-1"}`, http.StatusCreated)
	wantNeedsError(t, "ref of a task", f.needsCall("POST", "/api/needs", f.admin,
		`{"kind":"approval","title":"x","approvers":["`+strconv.FormatInt(f.acct, 10)+`"],"source_ref":"deploy-1"}`), http.StatusConflict, "source_ref_taken")
}

func TestNeedsTitleRefusesHiddenCharacters(t *testing.T) {
	f := newNeedsTeam(t)
	for _, title := range []string{"abc\u202edef", "a\u200bb", "one\u2028two", "tab\there"} {
		b, _ := json.Marshal(map[string]string{"kind": "task", "title": title})
		wantNeedsError(t, title, f.needsCall("POST", "/api/needs", f.admin, string(b)), http.StatusBadRequest, "bad_title")
	}
}

// Assistant tokens share the rate limit of the person's token they came
// from, so exchanging again buys no more calls.
func TestNeedsAssistantSharesTheRateLimit(t *testing.T) {
	f := newNeedsTeam(t)
	for i := 0; i < needsCallsPerMinute; i++ {
		tok := f.admin
		if i%2 == 1 {
			tok = f.assist
		}
		if rec := f.needsCall("GET", "/api/needs", tok, ""); rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d", i, rec.Code)
		}
	}
	fresh := f.assistToken(f.admin).AccessToken
	wantNeedsError(t, "fresh assistant token", f.needsCall("GET", "/api/needs", fresh, ""), http.StatusTooManyRequests, "rate_limited")
}

func TestNeedsAssistantRules(t *testing.T) {
	f := newNeedsTeam(t)
	n := f.create(f.assist, `{"kind":"question","title":"Which pricing tier?"}`, http.StatusCreated)
	if !n.CreatedByAssistant || n.CreatedBy != strconv.FormatInt(f.acct, 10) {
		t.Errorf("assistant item %+v", n)
	}
	wantNeedsError(t, "approval", f.needsCall("POST", "/api/needs", f.assist, `{"kind":"approval","title":"x","approvers":["`+strconv.FormatInt(f.acct, 10)+`"]}`), http.StatusForbidden, "assistant_not_allowed")
	wantNeedsError(t, "assignee", f.needsCall("POST", "/api/needs", f.assist, `{"kind":"task","title":"x","assignee":"`+strconv.FormatInt(f.devID, 10)+`"}`), http.StatusForbidden, "assistant_not_allowed")
	for i := 0; i < assistantOpenMax-1; i++ {
		f.create(f.assist, `{"kind":"task","title":"Note `+strconv.Itoa(i)+`"}`, http.StatusCreated)
	}
	wantNeedsError(t, "sixth", f.needsCall("POST", "/api/needs", f.assist, `{"kind":"task","title":"One too many"}`), http.StatusConflict, "assistant_limit")
	// The cap is per team and counts open ones: a person's items do not
	// count, and closing one makes room.
	person := f.create(f.admin, `{"kind":"task","title":"Mine"}`, http.StatusCreated)
	wantNeedsError(t, "close without reason", f.needsCall("POST", "/api/needs/"+n.ID+"/done", f.assist, `{}`), http.StatusBadRequest, "reason_required")
	wantNeedsError(t, "close a person's", f.needsCall("POST", "/api/needs/"+person.ID+"/dismiss", f.assist, `{"reason":"dup"}`), http.StatusForbidden, "not_your_item")
	closed := needOf(t, "assistant done", f.needsCall("POST", "/api/needs/"+n.ID+"/done", f.assist, `{"reason":"Answered in chat"}`), http.StatusOK)
	if closed.State != "done" || !closed.ClosedByAssistant || closed.Reason != "Answered in chat" || closed.ClosedBy == nil {
		t.Errorf("closed %+v", closed)
	}
	f.create(f.assist, `{"kind":"task","title":"Room again"}`, http.StatusCreated)
	// The assistant never reopens, assigns or decides.
	wantNeedsError(t, "reopen", f.needsCall("POST", "/api/needs/"+n.ID+"/reopen", f.assist, ""), http.StatusForbidden, "assistant_not_allowed")
	wantNeedsError(t, "assign", f.needsCall("POST", "/api/needs/"+person.ID+"/assign", f.assist, `{"assignee":""}`), http.StatusForbidden, "assistant_not_allowed")
	wantNeedsError(t, "decide", f.needsCall("POST", "/api/needs/"+person.ID+"/decide", f.assist, `{"decision":"approve"}`), http.StatusForbidden, "assistant_cannot_decide")
	// An item another person's assistant made is not this one's.
	devAssist := f.assistToken(f.dev).AccessToken
	other := listOf(t, f.needsCall("GET", "/api/needs", f.assist, ""))
	var ofAdmin string
	for _, it := range other {
		if it.CreatedByAssistant && it.CreatedBy == strconv.FormatInt(f.acct, 10) && it.State == "open" {
			ofAdmin = it.ID
		}
	}
	wantNeedsError(t, "other assistant's", f.needsCall("POST", "/api/needs/"+ofAdmin+"/done", devAssist, `{"reason":"x"}`), http.StatusForbidden, "not_your_item")
	var assisted int
	if err := f.store.db.QueryRow(`SELECT count(*) FROM needs_events WHERE assistant = 1`).Scan(&assisted); err != nil || assisted < 7 {
		t.Errorf("%d assistant events %v", assisted, err)
	}
}

func TestNeedsPersonCloseReopenAssign(t *testing.T) {
	f := newNeedsTeam(t)
	n := f.create(f.admin, `{"kind":"task","title":"Fix it"}`, http.StatusCreated)
	q := f.create(f.assist, `{"kind":"question","title":"Ask?"}`, http.StatusCreated)
	done := needOf(t, "done", f.needsCall("POST", "/api/needs/"+n.ID+"/done", f.dev, ""), http.StatusOK)
	if done.State != "done" || done.ClosedBy == nil || *done.ClosedBy != strconv.FormatInt(f.devID, 10) || done.ClosedByAssistant || done.ClosedAt == nil {
		t.Errorf("done %+v", done)
	}
	wantNeedsError(t, "done again", f.needsCall("POST", "/api/needs/"+n.ID+"/dismiss", f.dev, ""), http.StatusConflict, "not_open")
	wantNeedsError(t, "assign closed", f.needsCall("POST", "/api/needs/"+n.ID+"/assign", f.dev, `{"assignee":""}`), http.StatusConflict, "not_open")
	open := needOf(t, "reopen", f.needsCall("POST", "/api/needs/"+n.ID+"/reopen", f.admin, ""), http.StatusOK)
	if open.State != "open" || open.ClosedBy != nil || open.ClosedAt != nil || open.Reason != "" {
		t.Errorf("reopened %+v", open)
	}
	wantNeedsError(t, "reopen open", f.needsCall("POST", "/api/needs/"+n.ID+"/reopen", f.admin, ""), http.StatusConflict, "already_open")
	// A person dismisses the assistant's question, with a reason.
	dis := needOf(t, "dismiss", f.needsCall("POST", "/api/needs/"+q.ID+"/dismiss", f.dev, `{"reason":"Not needed"}`), http.StatusOK)
	if dis.State != "dismissed" || dis.Reason != "Not needed" {
		t.Errorf("dismissed %+v", dis)
	}
	dev := strconv.FormatInt(f.devID, 10)
	got := needOf(t, "assign", f.needsCall("POST", "/api/needs/"+n.ID+"/assign", f.admin, `{"assignee":"`+dev+`"}`), http.StatusOK)
	if got.Assignee == nil || *got.Assignee != dev {
		t.Errorf("assigned %+v", got)
	}
	got = needOf(t, "unassign", f.needsCall("POST", "/api/needs/"+n.ID+"/assign", f.admin, `{"assignee":""}`), http.StatusOK)
	if got.Assignee != nil {
		t.Errorf("unassigned %+v", got)
	}
	wantNeedsError(t, "assign stranger", f.needsCall("POST", "/api/needs/"+n.ID+"/assign", f.admin, `{"assignee":"999"}`), http.StatusBadRequest, "bad_assignee")
	wantNeedsError(t, "assign nothing", f.needsCall("POST", "/api/needs/"+n.ID+"/assign", f.admin, `{}`), http.StatusBadRequest, "bad_assignee")
	wantNeedsError(t, "bad reason", f.needsCall("POST", "/api/needs/"+n.ID+"/done", f.admin, `{"reason":"a\nb"}`), http.StatusBadRequest, "bad_reason")

	var actions []string
	rows, err := f.store.db.Query(`SELECT action || ':' || detail FROM needs_events WHERE item_id = ? ORDER BY id`, n.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, s)
	}
	want := []string{"create:task", "close:done", "reopen:done", "assign:" + dev, "assign:anyone"}
	if strings.Join(actions, " ") != strings.Join(want, " ") {
		t.Errorf("events %v, want %v", actions, want)
	}
	// Nothing is ever deleted or rewritten.
	if _, err := f.store.db.Exec(`DELETE FROM needs_items WHERE id = ?`, n.ID); err == nil {
		t.Error("an item was deleted")
	}
	if _, err := f.store.db.Exec(`DELETE FROM needs_events`); err == nil {
		t.Error("events were deleted")
	}
	if _, err := f.store.db.Exec(`UPDATE needs_events SET actor = 0`); err == nil {
		t.Error("events were changed")
	}
}

func TestNeedsApprovals(t *testing.T) {
	f := newNeedsTeam(t)
	admin := strconv.FormatInt(f.acct, 10)
	a := f.create(f.dev, `{"kind":"approval","title":"Publish change 12","approvers":["`+admin+`"],"source_ref":"c12"}`, http.StatusCreated)
	task := f.create(f.dev, `{"kind":"task","title":"x"}`, http.StatusCreated)
	wantNeedsError(t, "done", f.needsCall("POST", "/api/needs/"+a.ID+"/done", f.admin, `{"reason":"x"}`), http.StatusForbidden, "approval_not_closable")
	wantNeedsError(t, "assistant dismiss", f.needsCall("POST", "/api/needs/"+a.ID+"/dismiss", f.assist, `{"reason":"x"}`), http.StatusForbidden, "assistant_not_allowed")
	wantNeedsError(t, "reopen", f.needsCall("POST", "/api/needs/"+a.ID+"/reopen", f.admin, ""), http.StatusConflict, "cannot_reopen")
	wantNeedsError(t, "assign", f.needsCall("POST", "/api/needs/"+a.ID+"/assign", f.admin, `{"assignee":"`+admin+`"}`), http.StatusConflict, "cannot_assign")
	wantNeedsError(t, "not an approver", f.needsCall("POST", "/api/needs/"+a.ID+"/decide", f.dev, `{"decision":"approve"}`), http.StatusForbidden, "not_an_approver")
	wantNeedsError(t, "assistant", f.needsCall("POST", "/api/needs/"+a.ID+"/decide", f.assist, `{"decision":"approve"}`), http.StatusForbidden, "assistant_cannot_decide")
	wantNeedsError(t, "bad decision", f.needsCall("POST", "/api/needs/"+a.ID+"/decide", f.admin, `{"decision":"maybe"}`), http.StatusBadRequest, "bad_decision")
	wantNeedsError(t, "a reason", f.needsCall("POST", "/api/needs/"+a.ID+"/decide", f.admin, `{"decision":"decline","reason":"no"}`), http.StatusBadRequest, "bad_body")
	wantNeedsError(t, "a task", f.needsCall("POST", "/api/needs/"+task.ID+"/decide", f.admin, `{"decision":"approve"}`), http.StatusConflict, "not_an_approval")
	got := needOf(t, "approve", f.needsCall("POST", "/api/needs/"+a.ID+"/decide", f.admin, `{"decision":"approve"}`), http.StatusOK)
	if got.State != "approved" || got.ClosedBy == nil || *got.ClosedBy != admin || got.ClosedByAssistant {
		t.Errorf("approved %+v", got)
	}
	wantNeedsError(t, "again", f.needsCall("POST", "/api/needs/"+a.ID+"/decide", f.admin, `{"decision":"decline"}`), http.StatusConflict, "not_open")
	if got := needOf(t, "read", f.needsCall("GET", "/api/needs/"+a.ID, f.dev, ""), http.StatusOK); got.State != "approved" {
		t.Errorf("read back %+v", got)
	}

	// Its source withdraws an approval, with a reason.
	b := f.create(f.dev, `{"kind":"approval","title":"Publish change 13","approvers":["`+admin+`"]}`, http.StatusCreated)
	wantNeedsError(t, "no reason", f.needsCall("POST", "/api/needs/"+b.ID+"/dismiss", f.dev, ""), http.StatusBadRequest, "reason_required")
	secret := f.addClient(otherClient)
	other := f.needsTokenFor(f.b, otherClient.ID, secret, needsScope)
	wantNeedsError(t, "another client", f.needsCall("POST", "/api/needs/"+b.ID+"/dismiss", other, `{"reason":"x"}`), http.StatusForbidden, "approval_not_closable")
	got = needOf(t, "withdraw", f.needsCall("POST", "/api/needs/"+b.ID+"/dismiss", f.dev, `{"reason":"Change discarded"}`), http.StatusOK)
	if got.State != "dismissed" || got.Reason != "Change discarded" {
		t.Errorf("withdrawn %+v", got)
	}
	var decided int
	if err := f.store.db.QueryRow(`SELECT count(*) FROM needs_events WHERE item_id = ? AND action = 'decide' AND detail = 'approve' AND actor = ?`, a.ID, f.acct).Scan(&decided); err != nil || decided != 1 {
		t.Errorf("decide events %d %v", decided, err)
	}
}

func TestNeedsOtherTeamsAre404(t *testing.T) {
	f := newNeedsTeam(t)
	n := f.create(f.admin, `{"kind":"task","title":"Ours"}`, http.StatusCreated)
	f.addAccount("stranger@example.test", "a long test password", false)
	sb := f.browser("192.0.2.77")
	sb.mustSignIn("stranger@example.test", "a long test password")
	stranger := f.needsToken(sb)
	strangerAssist := f.assistToken(stranger).AccessToken
	for _, tok := range []string{stranger, strangerAssist} {
		wantNeedsError(t, "get", f.needsCall("GET", "/api/needs/"+n.ID, tok, ""), http.StatusNotFound, "not_found")
		for _, act := range []string{"done", "dismiss", "reopen"} {
			wantNeedsError(t, act, f.needsCall("POST", "/api/needs/"+n.ID+"/"+act, tok, ""), http.StatusNotFound, "not_found")
		}
		if l := listOf(t, f.needsCall("GET", "/api/needs", tok, "")); len(l) != 0 {
			t.Errorf("a stranger lists %+v", l)
		}
	}
	wantNeedsError(t, "assign", f.needsCall("POST", "/api/needs/"+n.ID+"/assign", stranger, `{"assignee":""}`), http.StatusNotFound, "not_found")
	wantNeedsError(t, "bad id", f.needsCall("GET", "/api/needs/nope", f.admin, ""), http.StatusNotFound, "not_found")
	// Approvers and assignees from another team are refused.
	var sid int64
	if err := f.store.db.QueryRow(`SELECT id FROM accounts WHERE email = 'stranger@example.test'`).Scan(&sid); err != nil {
		t.Fatal(err)
	}
	wantNeedsError(t, "foreign approver", f.needsCall("POST", "/api/needs", f.admin, `{"kind":"approval","title":"x","approvers":["`+strconv.FormatInt(sid, 10)+`"]}`), http.StatusBadRequest, "bad_approvers")
	wantNeedsError(t, "foreign assignee", f.needsCall("POST", "/api/needs", f.admin, `{"kind":"task","title":"x","assignee":"`+strconv.FormatInt(sid, 10)+`"}`), http.StatusBadRequest, "bad_assignee")
}

func TestNeedsClosedList(t *testing.T) {
	f := newNeedsTeam(t)
	old := f.create(f.admin, `{"kind":"task","title":"Old"}`, http.StatusCreated)
	needOf(t, "done old", f.needsCall("POST", "/api/needs/"+old.ID+"/done", f.admin, ""), http.StatusOK)
	if _, err := f.store.db.Exec(`UPDATE needs_items SET closed_at = ? WHERE id = ?`, ts(f.clock.Now().Add(-8*24*time.Hour)), old.ID); err != nil {
		t.Fatal(err)
	}
	recent := f.create(f.admin, `{"kind":"task","title":"Recent"}`, http.StatusCreated)
	needOf(t, "done recent", f.needsCall("POST", "/api/needs/"+recent.ID+"/dismiss", f.admin, ""), http.StatusOK)
	f.create(f.admin, `{"kind":"task","title":"Open"}`, http.StatusCreated)
	if l := listOf(t, f.needsCall("GET", "/api/needs/closed", f.admin, "")); len(l) != 1 || l[0].ID != recent.ID {
		t.Errorf("closed this week %+v", l)
	}
	if l := listOf(t, f.needsCall("GET", "/api/needs/closed?days=30", f.admin, "")); len(l) != 2 || l[0].ID != recent.ID || l[1].ID != old.ID {
		t.Errorf("closed this month %+v", l)
	}
	for _, d := range []string{"0", "91", "x", "-1"} {
		wantNeedsError(t, "days "+d, f.needsCall("GET", "/api/needs/closed?days="+d, f.admin, ""), http.StatusBadRequest, "bad_days")
	}
}
