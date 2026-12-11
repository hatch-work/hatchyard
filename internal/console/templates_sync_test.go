package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// syncSetup is a workspace whose gateway lists one recipe app, and a way
// to read it as the overview does.
func syncSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, string, func()) {
	t.Helper()
	e, a, g, id := marketSetup(t)
	var teamID int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM installs WHERE id = ?`, id).Scan(&teamID); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.apps = append(g.apps, gateway.App{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{}, Credentials: []string{}})
	g.mu.Unlock()
	read := func() {
		t.Helper()
		in, err := e.store.Install(teamID, id)
		if err != nil {
			t.Fatal(err)
		}
		e.srv.readOne(&in)
	}
	return e, a, g, id, read
}

func addAIInstall(g *fakeGateway, id, name, state string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.apps = append(g.apps, gateway.App{ID: id, Name: name, Template: "website", State: state, CreatedBy: "mcp:claude",
		Hosts: []string{}, Credentials: []string{}, CreatedAt: time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)})
}

func dropApp(g *fakeGateway, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.apps {
		if g.apps[i].ID == id {
			g.apps = append(g.apps[:i], g.apps[i+1:]...)
			return
		}
	}
}

func templateRows(t *testing.T, e *testEnv) []templateInstall {
	t.Helper()
	list, err := e.store.queryTemplates(`SELECT ` + templateColumns + ` FROM template_installs ORDER BY created_at`)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// An install an AI made over MCP gets a row marked as the AI's, with the
// console's states, and the console never runs or changes it.
func TestAIMadeTemplateInstallAppears(t *testing.T) {
	e, a, g, id, read := syncSetup(t)
	addAIInstall(g, hex32("2"), "shop", "installing")
	// A template the console made but has no row for yet is not the AI's.
	g.mu.Lock()
	g.apps = append(g.apps, gateway.App{ID: hex32("3"), Name: "blog", Template: "website", State: "new", CreatedBy: "console:alice@example.test",
		Hosts: []string{}, Credentials: []string{}})
	g.mu.Unlock()
	read()
	rows := templateRows(t, e)
	if len(rows) != 1 || rows[0].Name != "shop" || rows[0].AppID != hex32("2") || rows[0].MadeBy != madeByAI || rows[0].State != "running" || rows[0].Template != "website" {
		t.Fatalf("rows %+v", rows)
	}
	list := a.do("GET", "/installs/"+id+"/templates", nil).Body.String()
	if !strings.Contains(list, "shop") || !strings.Contains(list, "Made by your AI") || !strings.Contains(list, "Setting up") {
		t.Fatalf("list: %s", list)
	}
	// The runner leaves it to the gateway.
	if act, err := e.store.ActiveTemplateInstalls(); err != nil || len(act) != 0 {
		t.Fatalf("the runner would move %+v (%v)", act, err)
	}
	// Its state follows the app's; a second read adds no second row.
	g.changeApp(hex32("2"), func(a *gateway.App) { a.State = "running" })
	read()
	if rows = templateRows(t, e); len(rows) != 1 || rows[0].State != "done" {
		t.Fatalf("rows %+v", rows)
	}
	loc := "/installs/" + id + "/templates/" + rows[0].ID
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "Running") || !strings.Contains(page, "Your AI installed this over MCP") || strings.Contains(page, "Remove shop") ||
		!strings.Contains(page, "/installs/"+id+"/apps/"+hex32("2")) || strings.Contains(page, `http-equiv="refresh"`) {
		t.Fatalf("page: %s", page)
	}
	// Its app page is its own, not a redirect back here.
	if rec := a.do("GET", "/installs/"+id+"/apps/"+hex32("2"), nil); rec.Code != http.StatusOK {
		t.Fatalf("app page: %d", rec.Code)
	}
	// The console does not remove or retry it: the AI does.
	rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"shop"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ask it to try again or to remove it") {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	if rows = templateRows(t, e); len(rows) != 1 || rows[0].State != "done" {
		t.Fatalf("rows after the refused remove %+v", rows)
	}
	// Removed with its data kept, it reads as removed.
	g.changeApp(hex32("2"), func(a *gateway.App) { a.State, a.DataKept = "removed", true })
	read()
	if rows = templateRows(t, e); len(rows) != 1 || rows[0].State != "removed" {
		t.Fatalf("rows %+v", rows)
	}
	for _, w := range []string{"droplet", "bundle", "Failed", "127.0.0.1"} {
		if strings.Contains(a.do("GET", "/installs/"+id+"/templates", nil).Body.String(), w) {
			t.Errorf("the list says %q", w)
		}
	}
}

// A row whose install the gateway no longer has is cleared only after two
// reads at least templateGoneAfter apart both miss it; one that comes back
// in between starts over. Nothing is deleted on the gateway.
func TestTemplateRowClearsOnlyAfterTwoMisses(t *testing.T) {
	e, _, g, id, read := syncSetup(t)
	addAIInstall(g, hex32("2"), "shop", "running")
	read()
	// The console's own install, done, on another app.
	g.mu.Lock()
	g.apps = append(g.apps, gateway.App{ID: hex32("4"), Name: "guests", Template: "web-app-postgres", State: "running", Hosts: []string{}, Credentials: []string{}})
	g.mu.Unlock()
	var acct int64
	if err := e.store.db.QueryRow(`SELECT account_id FROM installs WHERE id = ?`, id).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	addTemplateInstallRow(t, e, acct, id, hex32("4"))
	if rows := templateRows(t, e); len(rows) != 2 {
		t.Fatalf("rows %+v", rows)
	}

	dropApp(g, hex32("2"))
	dropApp(g, hex32("4"))
	read() // first miss
	e.clock.Advance(time.Minute)
	read() // a second miss, too soon
	if rows := templateRows(t, e); len(rows) != 2 {
		t.Fatalf("cleared too soon: %+v", rows)
	}
	// shop comes back: its misses start over.
	addAIInstall(g, hex32("2"), "shop", "running")
	e.clock.Advance(5 * time.Minute)
	read()
	if rows := templateRows(t, e); len(rows) != 1 || rows[0].Name != "shop" {
		t.Fatalf("after 6 minutes: %+v", rows)
	}
	// Removed with its data counts as gone.
	g.changeApp(hex32("2"), func(a *gateway.App) { a.State = "removed" })
	read()
	e.clock.Advance(5 * time.Minute)
	read()
	if rows := templateRows(t, e); len(rows) != 0 {
		t.Fatalf("not cleared: %+v", rows)
	}
	g.mu.Lock()
	deletes := len(g.appDeletes)
	g.mu.Unlock()
	if deletes != 0 {
		t.Fatalf("the reconcile deleted on the gateway: %d", deletes)
	}
}

// A gateway that lists no apps at all (rebuilt, or a blip) clears nothing,
// however long it lasts.
func TestTemplateRowsKeptOnAnEmptyList(t *testing.T) {
	e, _, g, _, read := syncSetup(t)
	addAIInstall(g, hex32("2"), "shop", "running")
	read()
	g.mu.Lock()
	g.apps = nil
	g.mu.Unlock()
	for range 3 {
		read()
		e.clock.Advance(10 * time.Minute)
	}
	if rows := templateRows(t, e); len(rows) != 1 || rows[0].State != "done" {
		t.Fatalf("rows %+v", rows)
	}
}

// The migration adds made_by after the 41 before it.
func TestTemplateMadeByMigration(t *testing.T) {
	if len(migrations) != 42 || !strings.Contains(migrations[41], "ADD COLUMN made_by") {
		t.Fatalf("made_by is not migration 42 of %d", len(migrations))
	}
}
