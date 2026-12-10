package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

type freshAnswer struct {
	V  string `json:"v"`
	At int64  `json:"at"`
}

func decodeFresh(t *testing.T, rec *httptest.ResponseRecorder) freshAnswer {
	t.Helper()
	var got freshAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer %d %q: %v", rec.Code, rec.Body, err)
	}
	return got
}

func decodeV(t *testing.T, rec *httptest.ResponseRecorder) string { return decodeFresh(t, rec).V }

// freshApps gives the fake gateway two apps.
func freshApps(f *appTeam) {
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	f.g.apps = []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}},
		{ID: hex32("2"), Name: "blog", Recipe: "ghost", State: "installing"},
	}
}

func TestFreshVersionCachedAndChanges(t *testing.T) {
	f := newAppTeam(t)
	freshApps(f)
	path := "/installs/" + f.devIn + "/fresh"
	before := f.g.hits.Load()
	var v1 string
	for i := 0; i < 5; i++ { // five viewers within the TTL: one gateway read pair
		rec := f.dev.do("GET", path, nil)
		got := decodeFresh(t, rec)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || got.V == "" || got.At == 0 {
			t.Fatalf("answer %d %q %v", rec.Code, rec.Body, rec.Header())
		}
		if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Errorf("Content-Type %q", rec.Header().Get("Content-Type"))
		}
		if len(got.V) != 12 || strings.Trim(got.V, "0123456789abcdef") != "" {
			t.Errorf("version %q is not 12 hex digits", got.V)
		}
		if v1 != "" && got.V != v1 {
			t.Errorf("the version moved within the TTL: %q then %q", v1, got.V)
		}
		v1 = got.V
	}
	if n := f.g.hits.Load() - before; n > 2 {
		t.Errorf("%d gateway reads for five polls", n)
	}
	// The same data a moment later is the same version.
	f.e.clock.Advance(freshTTL)
	if v := decodeV(t, f.dev.do("GET", path, nil)); v != v1 {
		t.Errorf("same data, new version %q (was %q)", v, v1)
	}
	f.g.mu.Lock()
	f.g.apps[0].State = "needs-setup"
	f.g.mu.Unlock()
	f.e.clock.Advance(freshTTL)
	v2 := decodeV(t, f.dev.do("GET", path, nil))
	if v2 == v1 {
		t.Error("version did not change with an app's state")
	}
	// A new MCP tool call changes it too; the console's own reads do not.
	f.g.mu.Lock()
	f.g.calls = []gateway.Call{{ID: 7, At: f.e.clock.Now(), KeyName: overviewKeyPrefix + "-1", Tool: "crm.list", Status: gateway.StatusOK}}
	f.g.mu.Unlock()
	f.e.clock.Advance(freshTTL)
	if v := decodeV(t, f.dev.do("GET", path, nil)); v != v2 {
		t.Error("the console's own call changed the version")
	}
	f.g.mu.Lock()
	f.g.calls = append([]gateway.Call{{ID: 8, At: f.e.clock.Now(), KeyName: "anas-laptop", Tool: "crm.list", Status: gateway.StatusOK}}, f.g.calls...)
	f.g.mu.Unlock()
	f.e.clock.Advance(freshTTL)
	v3 := decodeV(t, f.dev.do("GET", path, nil))
	if v3 == v2 {
		t.Error("version did not change with a new MCP tool call")
	}
	// The overview carries the same version and the partial.
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "Updated", "ago · refreshes every 5s")
	if !strings.Contains(body, `data-fresh="`+path+`"`) || !strings.Contains(body, `src="/static/console.js?v=`) {
		t.Error("no freshness wiring")
	}
	if !strings.Contains(body, `data-v="`+v3+`"`) {
		t.Errorf("the overview's version is not %q", v3)
	}
	if !strings.Contains(body, `<p class="fresh" data-fresh="`+path+`" data-v="`+v3+`" data-at="`) ||
		!strings.Contains(body, `">Updated <b data-ago>0s</b> ago · refreshes every 5s</p>`) {
		t.Errorf("the freshness line: %s", between(body, `<p class="fresh"`, "</p>"))
	}
	if !allowedScriptTag(body) {
		t.Error("the overview has a script tag other than the first-party scripts")
	}
}

// When the workspace cannot be read, the poll answers with the last good
// version and its old time, never an error; with nothing known it is 503.
func TestFreshVersionWhenUnreadable(t *testing.T) {
	f := newAppTeam(t)
	freshApps(f)
	path := "/installs/" + f.devIn + "/fresh"
	good := decodeFresh(t, f.dev.do("GET", path, nil))
	f.g.mu.Lock()
	f.g.down = http.StatusBadGateway
	f.g.mu.Unlock()
	f.e.clock.Advance(time.Minute)
	rec := f.dev.do("GET", path, nil)
	if got := decodeFresh(t, rec); rec.Code != http.StatusOK || got != good {
		t.Errorf("unreadable: %d %+v, want the last good %+v", rec.Code, got, good)
	}
	// The failed read is cached too: a second poll does not try again.
	before := f.g.hits.Load()
	f.dev.do("GET", path, nil)
	if n := f.g.hits.Load() - before; n != 0 {
		t.Errorf("%d gateway reads within the TTL after a failure", n)
	}
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	if !strings.Contains(body, `data-v="`+good.V+`"`) {
		t.Error("the overview of an unreadable workspace lost the last good version")
	}
	assertCustomerPage(t, "overview", body, "ago · refreshes every 5s")

	g := newAppTeam(t)
	g.g.mu.Lock()
	g.g.down = http.StatusBadGateway
	g.g.mu.Unlock()
	rec = g.dev.do("GET", "/installs/"+g.devIn+"/fresh", nil)
	if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != "{}" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("never read: %d %q", rec.Code, rec.Body)
	}
}

// A gateway from before the apps API still has a version, from its calls.
func TestFreshVersionOldGateway(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.noAppsAPI = true
	f.g.mu.Unlock()
	if rec := f.dev.do("GET", "/installs/"+f.devIn+"/fresh", nil); rec.Code != http.StatusOK || decodeV(t, rec) == "" {
		t.Errorf("old gateway: %d %q", rec.Code, rec.Body)
	}
}

func TestFreshVersionIsTheTeamsOnly(t *testing.T) {
	f := newAppTeam(t)
	freshApps(f)
	path := "/installs/" + f.devIn + "/fresh"
	f.dev.do("GET", path, nil) // cached for the team
	before := f.g.hits.Load()
	outsider, _ := f.e.signedInBrowser("outsider@example.test", "192.0.2.119")
	if rec := outsider.do("GET", path, nil); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), `"v"`) {
		t.Errorf("another team's member: %d %q", rec.Code, rec.Body)
	}
	anon := f.e.browser("192.0.2.120")
	if rec := anon.do("GET", path, nil); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), `"v"`) {
		t.Errorf("signed out: %d %q", rec.Code, rec.Body)
	}
	if n := f.g.hits.Load() - before; n != 0 {
		t.Errorf("%d gateway reads for strangers", n)
	}
}

// console.js follows the scripts' rules, and swaps only the live regions.
func TestConsoleJSRules(t *testing.T) {
	b, err := scriptFS.ReadFile("static/console.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if f := marketJSFault(src); f != "" {
		t.Errorf("console.js %s", f)
	}
	for _, want := range []string{`"use strict"`, "prefers-reduced-motion", "document.hidden", "visibilitychange", "data-live",
		"DOMParser", "no-store", "same-origin", "animationend"} {
		if !strings.Contains(src, want) {
			t.Errorf("console.js lacks %s", want)
		}
	}
	for _, bad := range []string{"style.", "localStorage", "XMLHttpRequest", "location ="} {
		if strings.Contains(src, bad) {
			t.Errorf("console.js uses %s", bad)
		}
	}
}
