package console

import (
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// healthTeam is a workspace of four apps: three whose addresses answer,
// and "shop", which runs as far as the server knows but was never
// deployed, so its address answers 404: the owner's case.
func healthTeam(t *testing.T) *appTeam {
	t.Helper()
	f := newAppTeam(t)
	now := f.e.clock.Now()
	checked := now.Add(-2 * time.Minute)
	up := func() *gateway.AppHealth {
		return &gateway.AppHealth{State: model.HealthUp, Status: 200, MS: 120, CheckedAt: &checked}
	}
	f.g.apps = []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}, Health: up()},
		{ID: hex32("2"), Name: "lists", Recipe: "listmonk", State: "running", Hosts: []string{"lists.example.com"}, Health: up()},
		{ID: hex32("3"), Name: "status", Recipe: "uptime-kuma", State: "sleeping", Hosts: []string{"status.example.com"}, Health: &gateway.AppHealth{State: model.HealthUnknown}},
		{ID: hex32("4"), Name: "shop", Recipe: "ghost", State: "running", Hosts: []string{"shop.example.com"},
			Health: &gateway.AppHealth{State: model.HealthDown, Cause: model.ProbeCauseNoDeploy, Status: 404, CheckedAt: &checked}},
	}
	ended := now.Add(-2 * time.Hour)
	f.g.incidents = []gateway.Incident{
		{ID: 2, App: model.IncidentApp{Name: "shop"}, StartedAt: now.Add(-20 * time.Minute), Cause: model.ProbeCauseNoDeploy},
		{ID: 1, App: model.IncidentApp{Name: "crm"}, StartedAt: ended.Add(-12 * time.Minute), EndedAt: &ended, Cause: model.ProbeCauseNotFound},
	}
	return f
}

// Every page, count and map agrees: an app whose address is not answering
// shows Needs your input with the reason, and members who can deploy read
// what to do.
func TestNotAnsweringShownEverywhere(t *testing.T) {
	f := healthTeam(t)
	reason := "It isn't online yet: nothing has been deployed to it. Last checked 2 minutes ago."
	body := html.UnescapeString(f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String())
	row := regexp.MustCompile(`(?s)<tr[^>]*data-key="` + hex32("4") + `".*?</tr>`).FindString(body)
	for _, want := range []string{`data-state="needs-input"`, "Needs your input", reason, "Deploy it from its setup page.", "shop.example.com", `href="https://shop.example.com"`} {
		if !strings.Contains(row, want) {
			t.Errorf("the overview row of shop lacks %q: %s", want, row)
		}
	}
	if strings.Contains(row, "Finish setup") || strings.Contains(row, "Private until its setup is done") {
		t.Errorf("shop reads as waiting for its first-run setup: %s", row)
	}
	health := between(body, `id="h-health"`, "</section>")
	for _, want := range []string{"<b>1</b> needs your input", "<b>3</b> running"} {
		if !strings.Contains(health, want) {
			t.Errorf("App health lacks %q: %s", want, health)
		}
	}
	input := between(body, `id="input"`, "</section>")
	for _, want := range []string{"shop", reason, "Deploy it from its setup page.", ">" + healthButton, "/apps/" + hex32("4")} {
		if !strings.Contains(input, want) {
			t.Errorf("Needs your input lacks %q: %s", want, input)
		}
	}
	// A contributor reads why, not what to do, and gets no button.
	con := html.UnescapeString(f.con.do("GET", "/installs/"+f.conIn, nil).Body.String())
	if !strings.Contains(con, reason) || strings.Contains(con, "Deploy it from its setup page") {
		t.Error("a contributor's overview: the reason is missing or the deploy step shows")
	}
	for _, never := range []string{"not_answering", "no_deploy", "Not answering", "down", "probe"} {
		if strings.Contains(between(body, `id="h-yours"`, `</table>`), never) {
			t.Errorf("Your apps says %q", never)
		}
	}

	// The Apps page counts it under Needs your input, and its map agrees.
	apps := html.UnescapeString(f.dev.do("GET", "/installs/"+f.devIn+"/apps", nil).Body.String())
	for _, want := range []string{"Needs your input<span class=\"n\">1</span>", "Running<span class=\"n\">3</span>"} {
		if !strings.Contains(apps, want) {
			t.Errorf("the Apps page lacks %q", want)
		}
	}
	if !strings.Contains(apps, reason) {
		t.Error("the Apps page does not say why shop needs input")
	}

	// Its own page: the reason, what to do, and Restart still offered,
	// since it runs as far as the server knows; Restart goes through.
	appID, path := controlApp(t, f, "uptime-kuma", "web", "running")
	checked := f.e.clock.Now().Add(-2 * time.Minute)
	f.g.changeApp(appID, func(a *gateway.App) {
		a.Health = &gateway.AppHealth{State: model.HealthDown, Cause: model.ProbeCauseNotFound, Status: 404, CheckedAt: &checked}
	})
	page := html.UnescapeString(f.admin.do("GET", path, nil).Body.String())
	head := between(page, `id="ap-head"`, "</header>")
	for _, want := range []string{"Needs your input", `Its address answers "page not found" (404). Last checked 2 minutes ago.`,
		"Check that your app serves its home page.", "Restart web", "Stop web", "Open Uptime Kuma"} {
		if !strings.Contains(head, want) {
			t.Errorf("the page of an app not answering lacks %q: %s", want, head)
		}
	}
	if strings.Contains(head, "Finish setup") {
		t.Error("the page of an app not answering sends to a setup it does not have")
	}
	if res := control(f.admin, path, "restart"); res.code != http.StatusSeeOther || !slices.Equal(f.g.controls(), []string{"restart " + appID}) {
		t.Errorf("restart of an app not answering: %d %v", res.code, f.g.controls())
	}

	// The freshness version changes when the address stops answering.
	f.g.mu.Lock()
	healthy := append([]gateway.App{}, f.g.apps...)
	f.g.mu.Unlock()
	healthy[3].Health = &gateway.AppHealth{State: model.HealthUp}
	if freshHash(f.g.apps, nil) == freshHash(healthy, nil) {
		t.Error("the page does not refresh when an app's address stops answering")
	}
}

// The team's overview reads the same: its ring counts shop under Needs
// your input and Needs attention says why.
func TestNotAnsweringTeamOverview(t *testing.T) {
	f := healthTeam(t)
	body := html.UnescapeString(f.admin.do("GET", "/workspaces", nil).Body.String())
	for _, want := range []string{
		`aria-label="App health: 3 running, 0 setting up, 1 needs your input, of 4 apps."`,
		"shop on Boss box: It isn't online yet: nothing has been deployed to it.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the team overview lacks %q", want)
		}
	}
	if strings.Contains(body, "shop on Boss box needs your input to finish its setup") {
		t.Error("the team overview says shop waits for its setup")
	}
}

// The Overview's Uptime card: each app with its state word, response time
// and when it was checked, and the recent incidents of the apps shown; an
// older gateway has no card, and is asked for incidents once a minute at
// most.
func TestUptimeCard(t *testing.T) {
	f := healthTeam(t)
	gone := f.e.clock.Now().Add(-time.Hour)
	f.g.incidents = append(f.g.incidents, gateway.Incident{ID: 3, App: model.IncidentApp{Name: "oldsite"}, StartedAt: gone.Add(-5 * time.Minute), EndedAt: &gone, Cause: model.ProbeCauseTimeout})
	body := html.UnescapeString(f.con.do("GET", "/installs/"+f.conIn, nil).Body.String())
	card := between(body, `id="h-uptime"`, "</section>")
	for _, want := range []string{uptimeTitle, "crm", "120 ms", "Checked 2 minutes ago", "Needs your input", "Recent incidents",
		"Not answering for 20 min so far — nothing deployed yet", "Not answering for 12 min, ended 2 h ago — page not found",
		`href="/installs/` + f.conIn + `/apps/` + hex32("1") + `"`} {
		if !strings.Contains(card, want) {
			t.Errorf("the Uptime card lacks %q: %s", want, card)
		}
	}
	if strings.Contains(card, "oldsite") {
		t.Error("the card lists an incident of an app that is gone")
	}
	assertOrder(t, card, "Not answering for 20 min so far", "Not answering for 12 min, ended")
	if !strings.Contains(body, `data-live id="ws-uptime"`) {
		t.Error("the Uptime card is not refreshed with the page")
	}
	if strings.Contains(body, `<h2 id="h-uptime">Health</h2>`) {
		t.Error("the card is still called Health, beside App health")
	}

	// As many apps as Your apps lists, then See all.
	for i := range wsApps {
		f.g.apps = append(f.g.apps, gateway.App{ID: hex32(string(rune('a' + i))), Name: "extra" + string(rune('a'+i)), Recipe: "twenty", State: "running",
			Health: f.g.apps[0].Health})
	}
	card = between(f.con.do("GET", "/installs/"+f.conIn, nil).Body.String(), `id="h-uptime"`, "</section>")
	if n := strings.Count(between(card, "<tbody>", "</tbody>"), "<tr>"); n != wsApps {
		t.Errorf("the card lists %d apps, want %d", n, wsApps)
	}
	if !strings.Contains(card, "See all") {
		t.Error("the card has no See all")
	}

	// A gateway from before the probe: no card, and incidents asked once
	// while the answer is kept.
	g := newAppTeam(t)
	g.g.noIncidents = true
	g.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}}}
	for range 3 {
		if rec := g.dev.do("GET", "/installs/"+g.devIn, nil); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `id="h-uptime"`) {
			t.Errorf("an older gateway: status %d, or an Uptime card with nothing to say", rec.Code)
		}
	}
	g.g.mu.Lock()
	asked := 0
	for _, p := range g.g.paths {
		if p == "/api/incidents" {
			asked++
		}
	}
	g.g.mu.Unlock()
	if asked != 1 {
		t.Errorf("an older gateway was asked for incidents %d times", asked)
	}
}

// The owner's case on Template installs: a website setup that finished,
// whose site was never deployed, needs the customer's input there too.
func TestNotAnsweringTemplateInstalls(t *testing.T) {
	e, a, g, id, read := syncSetup(t)
	addAIInstall(g, hex32("2"), "shop", "running")
	read()
	rows := templateRows(t, e)
	if len(rows) != 1 || rows[0].State != "done" {
		t.Fatalf("rows %+v", rows)
	}
	pill := func(page string) string {
		return between(a.do("GET", page, nil).Body.String(), `class="pill`, "</span>")
	}
	list, run := "/installs/"+id+"/templates", "/installs/"+id+"/templates/"+rows[0].ID
	if !strings.Contains(pill(list), "Running") || !strings.Contains(pill(run), "Running") {
		t.Fatalf("a finished setup whose site answers: %q %q", pill(list), pill(run))
	}
	checked := e.clock.Now()
	g.changeApp(hex32("2"), func(a *gateway.App) {
		a.Health = &gateway.AppHealth{State: model.HealthDown, Cause: model.ProbeCauseNoDeploy, Status: 404, CheckedAt: &checked}
	})
	for _, page := range []string{list, run} {
		if got := pill(page); !strings.Contains(got, "Needs your input") || !strings.Contains(got, "pill-warn") {
			t.Errorf("%s: %q", page, got)
		}
	}
}
