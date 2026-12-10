package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func overviewRevokesLeft(t *testing.T, e *testEnv) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM overview_revokes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Page views at once make one key per stack, expiring after 30 days, and
// share one read.
func TestOverviewConcurrentViewsMakeOneKey(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", e.clock.Now())
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.70")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	hits := g.hits.Load()
	cookie := a.cookies[sessionCookie]
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", testPublicURL+"/workspaces", nil)
			req.RemoteAddr = "192.0.2.70:40000"
			req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "yard/alpha-web") {
				t.Errorf("a page view at once: %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	if len(g.overviewKeys) != 1 {
		t.Fatalf("%d overview keys for one stack", len(g.overviewKeys))
	}
	if len(g.overviewTTLs) != 1 || g.overviewTTLs[0] != int((30*24*time.Hour).Seconds()) {
		t.Fatalf("overview key lifetime %v, want 30 days", g.overviewTTLs)
	}
	// One read: the scans were asked for once, not once per view.
	n := 0
	g.mu.Lock()
	for _, p := range g.paths {
		if p == "/api/scans/latest" {
			n++
		}
	}
	g.mu.Unlock()
	if n != 1 || g.hits.Load() == hits {
		t.Fatalf("the scans were read %d times for 8 views at once", n)
	}
	// Near its expiry the key is made again and the old one revoked.
	e.clock.Advance(26 * 24 * time.Hour)
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.do("GET", "/workspaces", nil)
	if len(g.overviewKeys) != 2 || len(g.revoked) != 1 || g.revoked[0] != g.overviewKeys[0].Name {
		t.Fatalf("renewal: %d keys, revoked %v", len(g.overviewKeys), g.revoked)
	}
}

// At most one refresh per team every 15 seconds; in between the cache is
// served. A viewer who leaves does not stop the read or poison the cache.
func TestOverviewRefreshGapAndDetachedRead(t *testing.T) {
	e := newInstallEnv(t)
	e.srv.overviewTimeout = 3 * time.Second
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", e.clock.Now())
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.71")
	a.mustSignIn("lead@example.test", "the lead's long password")
	id := a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	a.do("GET", "/workspaces", nil)
	// The cache is gone (as if stale), but the team refreshed just now.
	if _, err := e.store.db.Exec(`DELETE FROM overview_cache`); err != nil {
		t.Fatal(err)
	}
	hits := g.hits.Load()
	e.clock.Advance(10 * time.Second)
	a.do("GET", "/workspaces", nil)
	if g.hits.Load() != hits {
		t.Fatal("a refresh ran within 15 seconds of the last one")
	}
	// Past the gap, a viewer comes and leaves at once while the stack is
	// slow. The read goes on and its result is kept as a good read.
	e.clock.Advance(10 * time.Second)
	g.mu.Lock()
	g.slow = 300 * time.Millisecond
	g.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", testPublicURL+"/workspaces", nil).WithContext(ctx)
	req.RemoteAddr = "192.0.2.71:40000"
	c := a.cookies[sessionCookie]
	req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	// The viewer leaves as soon as the read's first request reaches the
	// stack, while that request waits out the 300ms. Later requests answer
	// at once: one slow request in flight is enough, and ten took 3s. The
	// gateway notes a request's path under g.mu as it reads g.slow, so once
	// the path shows, that request has taken the 300ms.
	paths := func() int {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.paths)
	}
	before := paths()
	go func() {
		for end := time.Now().Add(5 * time.Second); paths() == before && time.Now().Before(end); {
			time.Sleep(time.Millisecond)
		}
		cancel()
		g.mu.Lock()
		g.slow = 0
		g.mu.Unlock()
	}()
	e.h.ServeHTTP(httptest.NewRecorder(), req)
	deadline := time.Now().Add(5 * time.Second)
	for {
		cached, err := e.store.OverviewCache(id)
		if err == nil {
			if cached.Problem != "" || cached.ReadAt.IsZero() {
				t.Fatalf("a viewer leaving was noted against the stack: %+v", cached)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the read stopped when the viewer left")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Removing an install revokes its overview key on the gateway; a revoke
// that fails is retried every tick. The member who added a stack leaving
// the team revokes nothing: the stack stays with the team.
func TestOverviewKeysRevokedOnRemoveLeaveAndRetried(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	dg := stackFixture(t, gwKeyB, "b0000000000000000000000000000002", "devbox", now)
	leadID := e.addAccount("lead@example.test", "the lead's long password", false)
	admin := e.browser("192.0.2.72")
	admin.mustSignIn("lead@example.test", "the lead's long password")
	id := admin.mustAddInstall("Alpha", g.URL(), gwKeyA)
	_, devID := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.73")
	// Only team admins connect workspaces now; this one was added by the
	// developer before that.
	seedTeamInstall(t, e, teamOf(t, e, leadID), devID, "Dev box", dg)
	if body := admin.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(body, "yard/devbox-web") {
		t.Fatal("the developer's stack is not on the team overview")
	}
	if len(g.overviewKeys) != 1 || len(dg.overviewKeys) != 1 {
		t.Fatal("no overview keys")
	}

	// The developer leaves: the stack they added stays, and so does its key.
	tok := admin.csrf("/team")
	if rec := admin.do("POST", "/team/members/"+itoa(devID)+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusOK {
		t.Fatalf("remove member: %d", rec.Code)
	}
	if len(dg.revoked) != 0 {
		t.Fatalf("the leaver's stack lost its overview key: %v", dg.revoked)
	}
	e.clock.Advance(time.Minute)
	if body := admin.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(body, "devbox") {
		t.Fatal("the stack the leaver added left the team's overview")
	}

	// The gateway fails the revoke on removal: queued, retried, done.
	g.mu.Lock()
	g.revokeFail = true
	g.mu.Unlock()
	tok = admin.csrf("/installs/" + id + "/remove")
	if rec := admin.do("POST", "/installs/"+id+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove install: %d", rec.Code)
	}
	if overviewRevokesLeft(t, e) != 1 {
		t.Fatal("the failed revoke is not queued")
	}
	e.srv.RetryOverviewRevokes(context.Background())
	if overviewRevokesLeft(t, e) != 1 || len(g.revoked) != 0 {
		t.Fatal("a failed retry dropped the revoke")
	}
	g.mu.Lock()
	g.revokeFail = false
	g.mu.Unlock()
	e.srv.RetryOverviewRevokes(context.Background())
	if overviewRevokesLeft(t, e) != 0 || len(g.revoked) != 1 || g.revoked[0] != g.overviewKeys[0].Name {
		t.Fatalf("the retry did not revoke the key: %v", g.revoked)
	}
}

func TestOverviewShownURLAndCallTarget(t *testing.T) {
	for in, want := range map[string]string{
		"https://app.example.org":          "https://app.example.org",
		"https://App.Example.org/path?q=1": "https://app.example.org",
		"http://app.example.org":           "",
		"//app.example.org":                "",
		"javascript:alert(1)":              "",
		"https://user@app.example.org":     "",
		"https://app.example.org:8443":     "",
		"https://app.203.0.113.7.sslip.io": "",
		"https://203.0.113.7":              "",
		"https://[2001:db8::1]":            "",
	} {
		if got := shownURL([]string{in}); got != want {
			t.Errorf("shownURL(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		`{"owner":"yard","repo":"web","path":"README.md","content":"x"}`: "yard/web",
		`{"repo":"web"}`:                             "web",
		`{"name":"status"}`:                          "status",
		`{"job":"build","number":3}`:                 "build",
		`{"path":"a/b","content":"secret"}`:          "",
		`{"repo":"web.203.0.113.7.sslip.io"}`:        "",
		`{"repo":"` + strings.Repeat("r", 70) + `"}`: "",
		`{"repo":"a b"}`:                             "",
		`not json "repo":"web"`:                      "",
	} {
		if got := callTarget(in); got != want {
			t.Errorf("callTarget(%s) = %q, want %q", in, got, want)
		}
	}
}

// Two members who added the same server with the same key (before
// installs belonged to the team; the migration kept both rows) see it
// once; a gateway that only claims another's install id is a stack of its
// own.
func TestOverviewDedupesByStackIdentity(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.bundles = []gateway.Bundle{}
	spoof := newFakeGateway(t, gwKeyB, gwInstallID)
	spoof.bundles = []gateway.Bundle{}
	e.addAccount("lead@example.test", "the lead's long password", false)
	admin := e.browser("192.0.2.74")
	admin.mustSignIn("lead@example.test", "the lead's long password")
	admin.mustAddInstall("Shared", g.URL(), gwKeyA)
	_, devID := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.75")
	team := teamOf(t, e, devID)
	seedLegacyInstall(t, e, team, devID, "Shared again", g)
	_, otherID := joinTeam(t, admin, "other@example.test", "developer", "", "192.0.2.76")
	seedLegacyInstall(t, e, team, otherID, "Claims the same id", spoof)
	// The switcher lists every row the team can open; the overview's
	// stacks are merged.
	body := admin.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(body, "<strong>Shared</strong>") || strings.Contains(body, "<strong>Shared again</strong>") || !strings.Contains(body, "<strong>Claims the same id</strong>") {
		t.Fatal("the stacks were not told apart by address and key")
	}
}
