package console

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// marketSetup is a signed-in account with one install on a fake gateway.
func marketSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, string) {
	t.Helper()
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, _ := e.signedInBrowser("Alice@Example.test", "192.0.2.40")
	id := a.mustAddInstall("Home box", g.URL(), gwKeyA)
	return e, a, g, id
}

func TestMarketplaceShowsCatalogAndInstalledState(t *testing.T) {
	_, a, _, id := marketSetup(t)
	rec := a.do("GET", "/installs/"+id+"/market", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"argocd", "gitea", "jenkins", "3.1.0", "1.22.6", "Git hosting with pull requests"} {
		if !strings.Contains(body, want) {
			t.Errorf("the marketplace lacks %q", want)
		}
	}
	// the fake gateway has gitea installed and not argocd or jenkins
	if !strings.Contains(body, `data-tool="gitea" data-state="installed"`) {
		t.Error("gitea is not shown as installed")
	}
	if !strings.Contains(body, `data-tool="argocd" data-state="not-installed"`) {
		t.Error("argocd is not shown as not installed")
	}
	if !strings.Contains(body, "Requires") {
		t.Error("no requires shown")
	}
}

func TestInstallFormOnlyDeclaredSetKeys(t *testing.T) {
	_, a, g, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	if !strings.Contains(body, `name="set.skip_orgs"`) {
		t.Error("jenkins's declared key skip_orgs is not a field")
	}
	if n := strings.Count(body, `name="set.`); n != 1 {
		t.Errorf("%d set fields, want only the one declared key", n)
	}
	// an undeclared key posted by hand is refused and nothing is queued
	tok := a.csrf("/installs/" + id + "/market")
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}, "set.evil": {"x"}})
	if rec.Code != http.StatusBadRequest || len(g.queued) != 0 {
		t.Fatalf("undeclared key: status %d, queued %d", rec.Code, len(g.queued))
	}
	// an unknown tool is refused too
	rec = a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"nope"}})
	if rec.Code != http.StatusBadRequest || len(g.queued) != 0 {
		t.Fatalf("unknown tool: status %d, queued %d", rec.Code, len(g.queued))
	}
}

func TestQueueRequestCallsGatewayWithRequestedBy(t *testing.T) {
	_, a, g, id := marketSetup(t)
	// What Jenkins needs is there, so it is queued alone.
	g.bundles = append(g.bundles, gateway.Bundle{Name: "rollouts"}, gateway.Bundle{Name: "argocd"}, gateway.Bundle{Name: "registry"})
	tok := a.csrf("/installs/" + id + "/market")
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}, "set.skip_orgs": {"acme"}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/installs/"+id+"/requests/req") {
		t.Fatalf("status %d location %q body %s", rec.Code, loc, rec.Body.String())
	}
	if len(g.queued) != 1 {
		t.Fatalf("%d queued", len(g.queued))
	}
	q := g.queued[0]
	if q.Action != "add" || q.Bundle != "jenkins" || q.RequestedBy != "console:alice@example.test" || q.Set["skip_orgs"] != "acme" || q.Purge {
		t.Fatalf("queued %+v", q)
	}
	// upgrade of an installed tool
	rec = a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}, "bundle": {"gitea"}})
	if rec.Code != http.StatusSeeOther || len(g.queued) != 2 || g.queued[1].Action != "upgrade" {
		t.Fatalf("upgrade: %d %+v", rec.Code, g.queued)
	}
	// a 409 is plain words, not the gateway's body
	g.refuse, g.refuseMsg = http.StatusConflict, "RAW-CONFLICT-BODY"
	rec = a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}, "bundle": {"gitea"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already waiting or running") || strings.Contains(rec.Body.String(), "RAW-CONFLICT-BODY") {
		t.Fatalf("409: %d %s", rec.Code, rec.Body.String())
	}
	// a 400 body is cut to 200 characters
	g.refuse, g.refuseMsg = http.StatusBadRequest, strings.Repeat("z", 500)
	rec = a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}, "bundle": {"gitea"}})
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), strings.Repeat("z", 201)) {
		t.Fatalf("400: %d", rec.Code)
	}
	// no csrf, nothing queued
	before := len(g.queued)
	g.refuse = 0
	if rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"action": {"upgrade"}, "bundle": {"gitea"}}); rec.Code == http.StatusSeeOther || len(g.queued) != before {
		t.Fatalf("no csrf: %d", rec.Code)
	}
}

func TestRequestPageRefreshesUntilFinal(t *testing.T) {
	e, a, g, id := marketSetup(t)
	now := e.clock.Now()
	g.requests = []gateway.InstallRequest{
		{ID: "pend1", Action: "add", Bundle: "jenkins", State: "pending", CreatedAt: now, UpdatedAt: now},
		{ID: "run1", Action: "add", Bundle: "jenkins", State: "running", Progress: "pulling", CreatedAt: now, UpdatedAt: now},
		{ID: "done1", Action: "add", Bundle: "jenkins", State: "done", CreatedAt: now, UpdatedAt: now},
		{ID: "fail1", Action: "add", Bundle: "jenkins", State: "failed", Message: "boom", CreatedAt: now, UpdatedAt: now},
	}
	const meta = `<meta http-equiv="refresh" content="5">`
	for rid, wantRefresh := range map[string]bool{"pend1": true, "run1": true, "done1": false, "fail1": false} {
		rec := a.do("GET", "/installs/"+id+"/requests/"+rid, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", rid, rec.Code)
		}
		if got := strings.Contains(rec.Body.String(), meta); got != wantRefresh {
			t.Errorf("%s: refresh %v, want %v", rid, got, wantRefresh)
		}
		if strings.Contains(withoutConsoleJS(rec.Body.String()), "<script") {
			t.Errorf("%s: script on the page", rid)
		}
	}
	if body := a.do("GET", "/installs/"+id+"/requests/run1", nil).Body.String(); !strings.Contains(body, "pulling") {
		t.Error("progress not shown")
	}
	if body := a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String(); strings.Contains(body, "No agent has picked this up yet") {
		t.Error("the agent hint shows before two minutes")
	}
	e.clock.Advance(3 * time.Minute)
	body := a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String()
	if !strings.Contains(body, "No agent has picked this up yet. On the box, run: sudo hatchyard agent install") {
		t.Error("no agent hint after two minutes")
	}
	// an id that this install's gateway does not list is a 404
	if rec := a.do("GET", "/installs/"+id+"/requests/other", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown request: %d", rec.Code)
	}
}

func TestRemovePurgeNeedsConfirm(t *testing.T) {
	_, a, g, id := marketSetup(t)
	tok := a.csrf("/installs/" + id + "/market")
	post := func(extra url.Values) *httptest.ResponseRecorder {
		f := url.Values{"csrf": {tok}, "action": {"remove"}, "bundle": {"gitea"}}
		for k, v := range extra {
			f[k] = v
		}
		return a.do("POST", "/installs/"+id+"/requests", f)
	}
	for _, c := range []url.Values{{"purge": {"1"}}, {"purge": {"1"}, "confirm": {""}}, {"purge": {"1"}, "confirm": {"Gitea"}}, {"purge": {"1"}, "confirm": {"gitea "}}} {
		if rec := post(c); rec.Code != http.StatusBadRequest || len(g.queued) != 0 {
			t.Fatalf("%v: status %d, queued %d", c, rec.Code, len(g.queued))
		}
	}
	rec := post(url.Values{"purge": {"1"}, "confirm": {"gitea"}})
	if rec.Code != http.StatusSeeOther || len(g.queued) != 1 || !g.queued[0].Purge || g.queued[0].Action != "remove" {
		t.Fatalf("confirmed purge: %d %+v", rec.Code, g.queued)
	}
	// remove without purge needs no name
	rec = post(nil)
	if rec.Code != http.StatusSeeOther || len(g.queued) != 2 || g.queued[1].Purge {
		t.Fatalf("plain remove: %d %+v", rec.Code, g.queued)
	}
	// purge with anything but remove is refused
	f := url.Values{"csrf": {tok}, "action": {"upgrade"}, "bundle": {"gitea"}, "purge": {"1"}, "confirm": {"gitea"}}
	if rec := a.do("POST", "/installs/"+id+"/requests", f); rec.Code != http.StatusBadRequest || len(g.queued) != 2 {
		t.Fatalf("purge on upgrade: %d", rec.Code)
	}
}

func TestMarketIsolation(t *testing.T) {
	e, a, g, id := marketSetup(t)
	b, _ := e.signedInBrowser("bob@example.test", "192.0.2.41")
	tok := b.csrf("/workspaces")
	for _, p := range []string{"/installs/" + id + "/market", "/installs/" + id + "/requests/req1"} {
		if rec := b.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
	rec := b.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	if rec.Code != http.StatusNotFound || len(g.queued) != 0 {
		t.Fatalf("B queued on A's install: %d, %d queued", rec.Code, len(g.queued))
	}
	_ = a
}

func TestRequestPageRunningQuietSaysAgentStopped(t *testing.T) {
	e, a, g, id := marketSetup(t)
	now := e.clock.Now()
	g.requests = []gateway.InstallRequest{
		{ID: "run1", Action: "add", Bundle: "jenkins", State: "running", CreatedAt: now, StartedAt: now, HeartbeatAt: now, UpdatedAt: now},
		{ID: "pend1", Action: "add", Bundle: "argocd", State: "pending", CreatedAt: now, UpdatedAt: now},
	}
	const stopped = "The agent on the box stopped reporting on this request. Check it with: journalctl -u hatchyard-agent"
	if body := a.do("GET", "/installs/"+id+"/requests/run1", nil).Body.String(); strings.Contains(body, "stopped reporting") {
		t.Error("the hint shows while the agent is reporting")
	}
	e.clock.Advance(3 * time.Minute)
	body := a.do("GET", "/installs/"+id+"/requests/run1", nil).Body.String()
	if !strings.Contains(body, stopped) || strings.Contains(body, "No agent has picked this up yet") {
		t.Errorf("running and quiet: %s", body)
	}
	body = a.do("GET", "/installs/"+id+"/requests/pend1", nil).Body.String()
	if strings.Contains(body, "stopped reporting") || !strings.Contains(body, "No agent has picked this up yet") {
		t.Errorf("pending and quiet: %s", body)
	}
	// A recent heartbeat keeps a long-running request quiet of hints.
	g.requests[0].HeartbeatAt = e.clock.Now().Add(-30 * time.Second)
	if body := a.do("GET", "/installs/"+id+"/requests/run1", nil).Body.String(); strings.Contains(body, "stopped reporting") {
		t.Error("the hint shows after a recent heartbeat")
	}
}

func TestQueueRequestUnreadableKeyIs500(t *testing.T) {
	e, a, g, id := marketSetup(t)
	tok := a.csrf("/installs/" + id + "/market")
	if _, err := e.store.db.Exec(`UPDATE installs SET sealed_key = x'00'`); err != nil {
		t.Fatal(err)
	}
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "could not be opened") || len(g.queued) != 0 {
		t.Fatalf("status %d queued %d body %s", rec.Code, len(g.queued), rec.Body.String())
	}
}
