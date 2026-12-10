package console

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
)

var requestIDPat = regexp.MustCompile(`^[a-f0-9]{16}$`)

// Every response carries a fresh request ID; a well-formed incoming one is
// reused, and anything else is replaced and never echoed.
func TestRequestID(t *testing.T) {
	e := newEnv(t, "")
	seen := map[string]bool{}
	for _, target := range []string{testPublicURL + "/", testPublicURL + "/no-such-page", testPublicURL + "/healthz", "http://old.example.com/signin"} {
		id := serve(e.h, httptest.NewRequest("GET", target, nil)).Header().Get(requestIDHeader)
		if !requestIDPat.MatchString(id) {
			t.Fatalf("%s: X-Request-ID = %q", target, id)
		}
		if seen[id] {
			t.Fatalf("%s: request ID %s was used twice", target, id)
		}
		seen[id] = true
	}

	const good = "0123456789abcdef"
	req := httptest.NewRequest("GET", testPublicURL+"/workspaces", nil)
	req.Header.Set(requestIDHeader, good)
	if got := serve(e.h, req).Header().Get(requestIDHeader); got != good {
		t.Fatalf("X-Request-ID = %q, want the incoming %s", got, good)
	}

	for _, bad := range []string{
		"0123456789ABCDEF",
		"0123456789abcde",
		"0123456789abcdef0",
		"0123456789abcdeg",
		"0123456789abcd\nf",
		"",
		strings.Repeat("a", 10<<10),
	} {
		req := httptest.NewRequest("GET", testPublicURL+"/workspaces", nil)
		req.Header[requestIDHeader] = []string{bad}
		got := serve(e.h, req).Header().Get(requestIDHeader)
		if !requestIDPat.MatchString(got) || got == bad || (bad != "" && strings.Contains(bad, got)) {
			t.Fatalf("X-Request-ID %.40q: answered %q, want a fresh ID", bad, got)
		}
	}
}

// One access line per request, with the route's pattern rather than the
// path (an invite's token stays out), at Info; none for /healthz and the
// static files.
func TestAccessLog(t *testing.T) {
	e, out := newObsEnv(t, "")
	rec := serve(e.h, httptest.NewRequest("GET", testPublicURL+"/invite/s3cr3t-invite-token?x=1", nil))
	lines := logLines(t, out)
	var access []map[string]any
	for _, l := range lines {
		if l["msg"] == "request" {
			access = append(access, l)
		}
	}
	if len(access) != 1 {
		t.Fatalf("access lines = %d, want 1: %s", len(access), out.String())
	}
	a := access[0]
	if a["level"] != "INFO" || a["method"] != "GET" || a["path"] != "/invite/{token}" ||
		a["status"] != float64(rec.Code) || a["request_id"] != rec.Header().Get(requestIDHeader) ||
		a["bytes"] != float64(rec.Body.Len()) {
		t.Fatalf("access line %v, response status %d, %d bytes", a, rec.Code, rec.Body.Len())
	}
	if _, ok := a["duration_ms"]; !ok {
		t.Fatalf("access line has no duration_ms: %v", a)
	}
	if strings.Contains(out.String(), "s3cr3t-invite-token") {
		t.Fatalf("the invite token reached the log: %s", out.String())
	}

	out.Reset()
	serve(e.h, httptest.NewRequest("GET", testPublicURL+"/healthz", nil))
	for _, p := range []string{"/static/app.css", "/favicon.svg", "/favicon.ico", "/marketplace/assets/x/icon.svg", "/avatars/1.webp"} {
		serve(e.h, httptest.NewRequest("GET", testPublicURL+p, nil))
	}
	if s := out.String(); strings.Contains(s, `"msg":"request"`) {
		t.Fatalf("/healthz or a static file was logged: %s", s)
	}
}

// A panic is a 500 page that gives the request ID as a reference, one Error
// line with the request ID, the path and the stack, and a Warn access line.
// A panic with an error logs the error's text, emails hidden.
func TestPanicGivesReference(t *testing.T) {
	e, out := newObsEnv(t, "")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) {
		panic(errors.New("database is locked for someone@example.com"))
	})
	rec := serve(e.srv.wrap(mux), httptest.NewRequest("GET", testPublicURL+"/boom", nil))
	id := rec.Header().Get(requestIDHeader)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Something went wrong on our side. Try again in a moment. Reference: "+id) {
		t.Fatalf("the page does not give the reference %s: %s", id, rec.Body.String())
	}
	lines := logLines(t, out)
	errs := linesAt(lines, "ERROR")
	if len(errs) != 1 {
		t.Fatalf("Error lines = %d, want 1: %s", len(errs), out.String())
	}
	l := errs[0]
	stack, _ := l["stack"].(string)
	if l["request_id"] != id || l["path"] != "/boom" || !strings.Contains(stack, "goroutine") || !strings.Contains(stack, "TestPanicGivesReference") {
		t.Fatalf("Error line %v", l)
	}
	if got, _ := l["err"].(string); !strings.Contains(got, "database is locked") || strings.Contains(got, "someone@example.com") {
		t.Fatalf("Error line err = %q", got)
	}
	warn := linesAt(lines, "WARN")
	if len(warn) != 1 || warn[0]["msg"] != "request" || warn[0]["status"] != float64(500) || warn[0]["request_id"] != id {
		t.Fatalf("want one Warn access line for the 500: %s", out.String())
	}
}

// A page that has started to go out is not followed by a second one: the
// panic is logged, the connection is dropped (http.ErrAbortHandler) and the
// access line records a 500.
func TestPanicAfterWriteAborts(t *testing.T) {
	e, out := newObsEnv(t, "")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /half", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("half a page"))
		panic("later")
	})
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			if v := recover(); v != http.ErrAbortHandler {
				t.Fatalf("recovered %v, want http.ErrAbortHandler", v)
			}
		}()
		e.srv.wrap(mux).ServeHTTP(rec, httptest.NewRequest("GET", testPublicURL+"/half", nil))
	}()
	if rec.Body.String() != "half a page" {
		t.Fatalf("body %q", rec.Body.String())
	}
	lines := logLines(t, out)
	if errs := linesAt(lines, "ERROR"); len(errs) != 1 || errs[0]["path"] != "/half" {
		t.Fatalf("want one Error line: %s", out.String())
	}
	if w := linesAt(lines, "WARN"); len(w) != 1 || w[0]["msg"] != "request" || w[0]["status"] != float64(500) {
		t.Fatalf("want one Warn access line with status 500: %s", out.String())
	}
}

// A page whose template fails is logged with the template's name and the
// request ID, and the answer gives the reference.
func TestTemplateErrorLogged(t *testing.T) {
	e, out := newObsEnv(t, "")
	broken, err := e.srv.pages["message"].Clone()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := broken.New("extra").Parse(`{{define "base"}}{{.Title}}{{.NoSuchField}}{{end}}`); err != nil {
		t.Fatal(err)
	}
	e.srv.pages["broken"] = broken
	mux := http.NewServeMux()
	mux.HandleFunc("GET /broken", func(w http.ResponseWriter, r *http.Request) {
		e.srv.render(w, http.StatusOK, "broken", page{Title: "x"})
	})
	rec := serve(e.srv.wrap(mux), httptest.NewRequest("GET", testPublicURL+"/broken", nil))
	id := rec.Header().Get(requestIDHeader)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "Reference: "+id) {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	errs := linesAt(logLines(t, out), "ERROR")
	if len(errs) != 1 || errs[0]["template"] != "broken" || errs[0]["request_id"] != id {
		t.Fatalf("want one Error line with the template and request ID: %s", out.String())
	}
}

// Calls to a gateway carry the request ID of the request being served.
func TestGatewayCallsCarryRequestID(t *testing.T) {
	var mu sync.Mutex
	var got []string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get(requestIDHeader))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer gw.Close()
	e := newEnv(t, "")
	e.srv.gatewayHTTP = &http.Client{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /call", func(w http.ResponseWriter, r *http.Request) {
		if err := e.srv.gatewayClient(gw.URL, "operator-key").Health(r.Context()); err != nil {
			t.Errorf("health: %v", err)
		}
	})
	const id = "00112233aabbccdd"
	req := httptest.NewRequest("GET", testPublicURL+"/call", nil)
	req.Header.Set(requestIDHeader, id)
	serve(e.srv.wrap(mux), req)

	// Outside a request, no header is made up.
	if err := e.srv.gatewayClient(gw.URL, "operator-key").Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != id || got[1] != "" {
		t.Fatalf("X-Request-ID the gateway saw = %q, want [%s \"\"]", got, id)
	}
}

// No log line holds a request's Authorization header, session cookie, CSRF
// token or password, whatever the request led to.
func TestNoSecretsInLogs(t *testing.T) {
	e, out := newObsEnv(t, "")
	const email, password = "logs@example.com", "correct horse battery staple"
	e.addAccount(email, password, true)
	b := e.browser("192.0.2.41")
	b.mustSignIn(email, password)
	session := b.cookies[sessionCookie].Value
	const bearer = "hy_op_9f8e7d6c5b4a3f2e1d0c9b8a7f6e5d4c"
	b.header.Set("Authorization", "Bearer "+bearer)

	mux := http.NewServeMux()
	e.srv.routes(mux.HandleFunc)
	mux.HandleFunc("GET /boom", func(w http.ResponseWriter, r *http.Request) {
		panic(errors.New("boom"))
	})
	e.h = e.srv.wrap(mux)

	tok := b.csrf("/account")
	b.do("GET", "/workspaces", nil)
	b.do("GET", "/no-such-page?token="+bearer, nil)
	b.do("GET", "/boom", nil)
	b.do("POST", "/account/password", url.Values{"csrf": {"wrong"}, "current": {password}, "password": {password}})
	b.do("POST", "/account/password", url.Values{"csrf": {tok}, "current": {"not-" + password}, "password": {password + "2"}})

	log := out.String()
	if !strings.Contains(log, `"msg":"request"`) {
		t.Fatalf("no access lines were written: %s", log)
	}
	for name, secret := range map[string]string{
		"Authorization header": bearer, "session cookie": session, "CSRF token": tok,
		"password": password, "email": email,
	} {
		if strings.Contains(log, secret) {
			t.Fatalf("the %s reached the log: %s", name, log)
		}
	}
}

// A workspace refusing an action (4xx) is logged at Info; one that answers
// 5xx or not at all is a Warn. Emails in the error are hidden.
func TestAppGatewayProblemLevels(t *testing.T) {
	e, out := newObsEnv(t, "")
	status := http.StatusConflict
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(`{"error":"no for someone@example.com"}`))
	}))
	defer gw.Close()
	e.srv.gatewayHTTP = &http.Client{}
	in := &Install{ID: "0123456789abcdef0123456789abcdef", URL: gw.URL}
	for _, c := range []struct {
		status int
		level  string
	}{
		{http.StatusConflict, "INFO"},
		{http.StatusBadRequest, "INFO"},
		{http.StatusInternalServerError, "WARN"},
		{0, "WARN"},
	} {
		out.Reset()
		status = c.status
		url := gw.URL
		if c.status == 0 {
			url = "http://127.0.0.1:1"
		}
		_, err := e.srv.gatewayClient(url, "k").InstallID(context.Background())
		if err == nil {
			t.Fatalf("%d: no error", c.status)
		}
		e.srv.appGatewayProblem(httptest.NewRequest("POST", testPublicURL+"/x", nil), in, err)
		var got []map[string]any
		for _, l := range logLines(t, out) {
			if l["msg"] == "a workspace refused or did not answer an action" {
				got = append(got, l)
			}
		}
		if len(got) != 1 || got[0]["level"] != c.level || got[0]["install_id"] != in.ID {
			t.Fatalf("%d: want one %s line: %s", c.status, c.level, out.String())
		}
		if strings.Contains(out.String(), "someone@example.com") {
			t.Fatalf("%d: an email reached the log: %s", c.status, out.String())
		}
	}
}
