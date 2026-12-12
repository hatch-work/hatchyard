package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	opsRunA = "0123456789abcdef0123456789abcdef"
	opsRunB = "fedcba9876543210fedcba9876543210"
)

// addTestRunRoutes gives the fake console the test run routes; it answers
// 401 to any token but want.
func (f *opsConsoleFake) addTestRunRoutes(t *testing.T, want string, paths *[]string) {
	t.Helper()
	mux := f.srv.Config.Handler.(*http.ServeMux)
	start := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
	end := start.Add(40 * time.Minute)
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		f.mu.Lock()
		*paths = append(*paths, r.URL.RequestURI())
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+want {
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{"error": "sign in again with: hatchyard ops login"})
			return false
		}
		return true
	}
	mux.HandleFunc("GET /api/ops/testruns", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{
			{"id": opsRunA, "trigger": "release", "state": "done", "release": "v1.2.3", "outcome": "failed", "reason": "1 of 13 apps tried failed.",
				"passed": 12, "failed": 1, "skipped": 2, "queued_at": start, "started_at": start, "ended_at": end},
			{"id": opsRunB, "trigger": "nightly", "state": "testing", "release": "v1.2.3", "queued_at": start.Add(-24 * time.Hour)},
		}})
	})
	mux.HandleFunc("GET /api/ops/testruns/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if r.PathValue("id") != opsRunA {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"error": "No test run has that id."})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"run": map[string]any{"id": opsRunA, "trigger": "release", "state": "done", "release": "v1.2.3", "outcome": "failed",
				"reason": "1 of 13 apps tried failed.", "passed": 12, "failed": 1, "skipped": 2, "queued_at": start, "started_at": start, "ended_at": end},
			"apps": []map[string]any{
				{"recipe": "uptime-kuma", "version": "2.0 (revision 1)", "outcome": "passed", "running_ms": 42000, "url_status": 200},
				{"recipe": "umami", "version": "2.13 (revision 3)", "outcome": "url_failed", "note": "Its public address answered with a server error (502).\x1b[2J",
					"running_ms": 61000, "url_status": 502, "log_excerpt": "starting up\nerror: could not reach the database\x1b]0;x\x07"},
				{"recipe": "postgres", "version": "16 (revision 1)", "outcome": "skipped", "note": "Tested through the apps that need it."},
			},
		})
	})
}

func TestOpsTestRuns(t *testing.T) {
	f := newOpsFake(t)
	withOpsDeps(t)
	var paths []string
	f.addTestRunRoutes(t, "hyops_test", &paths)
	var out, errOut bytes.Buffer

	// Not signed in: it signs in first, then lists.
	if code := runOps([]string{"testruns", "--console", f.srv.URL}, IO{Stdout: &out, Stderr: &errOut}); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out.String(), errOut.String())
	}
	s := out.String()
	for _, want := range []string{"ABCD-EFGH", "ID", "OUTCOME", "REASON", opsRunA, "failed", "1 of 13 apps tried failed.", "40m0s", opsRunB, "testing"} {
		if !strings.Contains(s, want) {
			t.Errorf("the list lacks %q:\n%s", want, s)
		}
	}
	if paths[len(paths)-1] != "/api/ops/testruns" {
		t.Fatalf("asked %v", paths)
	}

	// One run by the start of its id, with the saved sign-in.
	polls := f.polls
	out.Reset()
	if code := runOps([]string{"testruns", opsRunA[:8]}, IO{Stdout: &out, Stderr: &errOut}); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out.String(), errOut.String())
	}
	if f.polls != polls {
		t.Fatal("signed in again with a good token")
	}
	s = out.String()
	for _, want := range []string{"Run       " + opsRunA, "12 passed, 1 failed, 2 skipped", "APP", "NOTE", "umami", "url_failed", "1m1s", "502",
		"server error (502).", "postgres", "skipped", "Tested through the apps that need it.", "Last log lines of umami", "    error: could not reach the database"} {
		if !strings.Contains(s, want) {
			t.Errorf("the run lacks %q:\n%s", want, s)
		}
	}
	if strings.ContainsAny(s, "\x1b\x07") {
		t.Errorf("control characters reach the terminal: %q", s)
	}
	if strings.Contains(s, "Last log lines of postgres") || strings.Contains(s, "Last log lines of uptime-kuma") {
		t.Errorf("an empty log is shown:\n%s", s)
	}
	if paths[len(paths)-1] != "/api/ops/testruns/"+opsRunA {
		t.Fatalf("asked %v", paths)
	}

	// --limit is passed on; out of range is refused before asking.
	out.Reset()
	if code := runOps([]string{"testruns", "--limit", "3"}, IO{Stdout: &out, Stderr: &errOut}); code != 0 || paths[len(paths)-1] != "/api/ops/testruns?limit=3" {
		t.Fatalf("exit %d, asked %v", code, paths)
	}
	n := len(paths)
	errOut.Reset()
	if code := runOps([]string{"testruns", "--limit", "51"}, IO{Stdout: &out, Stderr: &errOut}); code == 0 || len(paths) != n || !strings.Contains(errOut.String(), "1 to 50") {
		t.Fatalf("--limit 51: exit %d %s", code, errOut.String())
	}
	if code := runOps([]string{"ssh", "--limit", "3", "acme"}, IO{Stdout: &out, Stderr: &errOut}); code == 0 {
		t.Fatal("--limit taken by ops ssh")
	}

	// An unknown run, a prefix no run has, and an id that is not one.
	for _, c := range []struct{ id, want string }{
		{strings.Repeat("9", 32), "No test run has that id."},
		{"9999", "none of the newest 50 runs"},
		{"../x", "32 letters and digits"},
	} {
		errOut.Reset()
		if code := runOps([]string{"testruns", c.id}, IO{Stdout: &out, Stderr: &errOut}); code == 0 || !strings.Contains(errOut.String(), c.want) {
			t.Errorf("%s: exit %d %s", c.id, code, errOut.String())
		}
	}
}

// A token the console no longer takes signs in again and asks again.
func TestOpsTestRunsSignsInAgainOn401(t *testing.T) {
	f := newOpsFake(t)
	withOpsDeps(t)
	var paths []string
	f.addTestRunRoutes(t, "hyops_test", &paths)
	if err := saveOpsConfig(opsConfig{Console: f.srv.URL, Token: "hyops_old", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := runOps([]string{"testruns"}, IO{Stdout: &out, Stderr: &errOut}); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out.String(), errOut.String())
	}
	if len(paths) != 2 || !strings.Contains(out.String(), "ABCD-EFGH") || !strings.Contains(out.String(), opsRunA) {
		t.Fatalf("asked %v; said %s", paths, out.String())
	}
}
