package console

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// opsGet GETs an ops API route with token.
func (e *testEnv) opsGet(path, token string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest("GET", testPublicURL+path, nil)
	req.RemoteAddr = "198.51.100.20:50000"
	req.Header.Set("User-Agent", "hatchyard-ops-test/1")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// When a run ends, the console's log names each app that did not pass,
// with its note and timings, and a summary with the counts; never a log
// excerpt or an address.
func TestTestRunEndLogsEachAppThatDidNotPass(t *testing.T) {
	e := newRunEnv(t)
	var out bytes.Buffer
	e.srv.log = consoleLogger(Config{Log: &out})
	at := e.clock.Now()
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.InsertTestRun(TestRun{ID: id, Trigger: triggerNightly, State: runQueued, Release: "v1.2.3", QueuedAt: at}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []TestRunApp{
		{Recipe: "uptime-kuma", Version: "2.0 (revision 1)", Outcome: appPassed, RunningMS: 4000, URLStatus: 200},
		{Recipe: "umami", Version: "2.13 (revision 3)", Outcome: appURLFailed, Note: "Its public address answered with a server error (502) from 203.0.113.9.",
			RunningMS: 61000, URLStatus: 502, LogExcerpt: "error: could not reach the database"},
		{Recipe: "postgres", Version: "16 (revision 1)", Outcome: appSkipped, Note: "Tested through the apps that need it."},
	} {
		a.RunID, a.StartedAt, a.EndedAt = id, at, at
		if err := e.store.AddTestRunApp(a); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.finishTestRun(context.Background(), id, runFailed, "1 of 2 apps tried failed.")

	var failed, skipped, summary string
	for _, l := range strings.Split(out.String(), "\n") {
		switch {
		case strings.Contains(l, "app failed"):
			failed += l
		case strings.Contains(l, "app skipped"):
			skipped += l
		case strings.Contains(l, "test run: ended"):
			summary += l
		}
	}
	for _, want := range []string{"level=WARN", "component=console", "recipe=umami", `version="2.13 (revision 3)"`,
		"outcome=url_failed", "running_ms=61000", "url_status=502", "server error (502)"} {
		if !strings.Contains(failed, want) {
			t.Errorf("the failed app's line lacks %s: %s", want, failed)
		}
	}
	for _, want := range []string{"level=INFO", "component=console", "recipe=postgres", "Tested through the apps that need it."} {
		if !strings.Contains(skipped, want) {
			t.Errorf("the skipped app's line lacks %s: %s", want, skipped)
		}
	}
	for _, want := range []string{"level=WARN", "component=console", "outcome=failed", "passed=1", "failed=1", "skipped=1", "release=v1.2.3", "trigger=nightly"} {
		if !strings.Contains(summary, want) {
			t.Errorf("the summary lacks %s: %s", want, summary)
		}
	}
	if strings.Count(out.String(), "test run: app") != 2 || strings.Contains(out.String(), "uptime-kuma") {
		t.Errorf("a passed app is logged, or an app twice: %s", out.String())
	}
	for _, gone := range []string{"203.0.113.9", "could not reach the database"} {
		if strings.Contains(out.String(), gone) {
			t.Errorf("the log has %q: %s", gone, out.String())
		}
	}
}

// A passed run logs its summary at INFO, and no app line.
func TestTestRunEndLogsAPassedRunQuietly(t *testing.T) {
	e := newRunEnv(t)
	var out bytes.Buffer
	e.srv.log = consoleLogger(Config{Log: &out})
	id, _ := newRowID()
	at := e.clock.Now()
	if err := e.store.InsertTestRun(TestRun{ID: id, Trigger: triggerManual, State: runQueued, QueuedAt: at}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.AddTestRunApp(TestRunApp{RunID: id, Recipe: "umami", Version: "1", Outcome: appPassed, StartedAt: at, EndedAt: at}); err != nil {
		t.Fatal(err)
	}
	e.srv.finishTestRun(context.Background(), id, runPassed, "All 1 apps tried passed.")
	if s := out.String(); !strings.Contains(s, "level=INFO") || !strings.Contains(s, "passed=1") || strings.Contains(s, "level=WARN") || strings.Contains(s, "test run: app") {
		t.Fatalf("log: %s", s)
	}
}

func TestOpsTestRunsAPI(t *testing.T) {
	e := newRunEnv(t)
	e.rgw.behave["umami"] = "failed"
	e.tick()
	run := e.registerTestServer()
	e.checkin(run.ID)
	e.tick()
	if r := e.run(run.ID); r.State != runDone || r.Outcome != runFailed {
		t.Fatalf("the run: %+v", r)
	}

	// No token, a token that is not one, and a browser session: 401.
	member, _ := e.signedInBrowser("member@example.test", "192.0.2.91")
	for _, p := range []string{"/api/ops/testruns", "/api/ops/testruns/" + run.ID} {
		if rec := e.opsGet(p, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a token: %d", p, rec.Code)
		}
		if rec := e.opsGet(p, opsTokenPrefix+strings.Repeat("a", 43)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s with a made-up token: %d", p, rec.Code)
		}
		if rec := member.do("GET", p, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s from a browser: %d", p, rec.Code)
		}
	}

	admin, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.92")
	tok := e.signInCLI(admin)
	var audits int
	e.store.db.QueryRow(`SELECT count(*) FROM audit`).Scan(&audits)

	rec := e.opsGet("/api/ops/testruns", tok)
	var list struct {
		Runs []map[string]any `json:"runs"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Runs) != 1 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	got := list.Runs[0]
	if got["id"] != run.ID || got["outcome"] != runFailed || got["trigger"] != triggerRelease || got["release"] != "v1.2.3" ||
		got["failed"] != float64(1) || got["reason"] == "" || got["started_at"] == nil || got["ended_at"] == nil {
		t.Fatalf("the listed run: %v", got)
	}

	rec = e.opsGet("/api/ops/testruns/"+run.ID, tok)
	var detail struct {
		Run  map[string]any   `json:"run"`
		Apps []map[string]any `json:"apps"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &detail) != nil {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
	}
	if detail.Run["id"] != run.ID || len(detail.Apps) != len(e.srv.recipeNames) {
		t.Fatalf("detail: %v, %d apps", detail.Run, len(detail.Apps))
	}
	var umami map[string]any
	for _, a := range detail.Apps {
		if a["recipe"] == "umami" {
			umami = a
		}
	}
	if umami == nil || umami["outcome"] != appInstallFailed || !strings.Contains(umami["note"].(string), "could not be pulled") ||
		!strings.Contains(umami["log_excerpt"].(string), "could not reach the database") {
		t.Fatalf("umami: %v", umami)
	}
	body := rec.Body.String()
	for _, secret := range []string{"hunter2", "s3cretpw", "abcd1234efgh"} {
		if strings.Contains(body, secret) {
			t.Errorf("the answer has %s", secret)
		}
	}
	if ip := regexp.MustCompile(`\b(127\.0\.0\.1|203\.0\.113\.\d+)\b`); ip.MatchString(body) {
		t.Fatalf("the answer has an IP address: %s", body)
	}
	for _, field := range []string{"pin_ip", "gateway", "sealed", "token", "droplet", "volume"} {
		if strings.Contains(rec.Body.String(), `"`+field) {
			t.Errorf("the answer has a %s field", field)
		}
	}

	// limit: 50 at most; not a number is refused.
	for i := 0; i < 3; i++ {
		addFinishedRun(t, e.testEnv, e.clock.Now().Add(time.Duration(i+1)*time.Hour), map[string]string{"umami": appPassed})
	}
	for q, want := range map[string]int{"?limit=2": 2, "?limit=500": 4, "": 4} {
		rec := e.opsGet("/api/ops/testruns"+q, tok)
		var l struct{ Runs []opsTestRun }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &l) != nil || len(l.Runs) != want {
			t.Fatalf("%q: %d %s", q, rec.Code, rec.Body.String())
		}
	}
	for _, q := range []string{"?limit=0", "?limit=x", "?limit=-1"} {
		if rec := e.opsGet("/api/ops/testruns"+q, tok); rec.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d", q, rec.Code)
		}
	}
	for _, id := range []string{"0123", strings.Repeat("0", 32)} {
		if rec := e.opsGet("/api/ops/testruns/"+id, tok); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "No test run") {
			t.Fatalf("unknown run %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
	var after int
	e.store.db.QueryRow(`SELECT count(*) FROM audit`).Scan(&after)
	if after != audits {
		t.Fatalf("reads were audited: %d rows, then %d", audits, after)
	}
}

// The default list is the newest 10.
func TestOpsTestRunsAPIDefaultLimit(t *testing.T) {
	e := newRunEnv(t)
	admin, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.92")
	tok := e.signInCLI(admin)
	for i := 0; i < 12; i++ {
		addFinishedRun(t, e.testEnv, e.clock.Now().Add(time.Duration(i)*time.Minute), nil)
	}
	rec := e.opsGet("/api/ops/testruns", tok)
	var l struct{ Runs []opsTestRun }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &l) != nil || len(l.Runs) != opsTestRunsDefault {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !l.Runs[0].QueuedAt.After(l.Runs[9].QueuedAt) {
		t.Fatal("not newest first")
	}
}
