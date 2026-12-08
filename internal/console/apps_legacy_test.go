package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestLegacyAppSaysItsLoginWasMadeByHand(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed, g.apps[0].Hosts, g.apps[0].Setup = "running", true, []string{"status.example.com"}, "legacy"
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+appID, nil).Body.String()
	if !strings.Contains(page, "installed before Hatchyard set apps up on its own") || strings.Contains(page, "Show the admin login") {
		t.Fatalf("page:\n%s", page)
	}
}

// An app whose recipe was taken out of the catalog stays listed and
// removable, with a plain note, and offers no upgrade.
func TestAppNotInCatalogStaysRemovable(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"flows"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed, g.apps[0].Recipe, g.apps[0].NotInCatalog = "running", true, "gone-recipe", true
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+appID, nil).Body.String()
	if !strings.Contains(page, "no longer in the catalog. It keeps running; you can remove it or keep it") ||
		!strings.Contains(page, `value="remove"`) || strings.Contains(page, `value="upgrade"`) {
		t.Fatalf("page:\n%s", page)
	}
	list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String()
	if !strings.Contains(list, "flows") || !strings.Contains(list, "No longer in the catalog; it keeps running.") {
		t.Fatalf("list:\n%s", list)
	}
	// Upgrading is refused plainly; removing is queued.
	queued := len(g.queued)
	tok := f.admin.csrf("/installs/" + f.adminIn + "/apps/" + appID)
	rec := f.admin.do("POST", "/installs/"+f.adminIn+"/apps/"+appID+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}})
	if !strings.Contains(rec.Body.String(), "no longer in the catalog") || len(g.queued) != queued {
		t.Fatalf("upgrade: %d queued %d", rec.Code, len(g.queued)-queued)
	}
	f.admin.do("POST", "/installs/"+f.adminIn+"/apps/"+appID+"/requests", url.Values{"csrf": {tok}, "action": {"remove"}})
	if len(g.queued) != queued+1 || g.queued[len(g.queued)-1].Action != "remove" {
		t.Fatalf("remove was not queued: %+v", g.queued)
	}
	// The console's own catalog not knowing the recipe is enough.
	g.apps[0].NotInCatalog = false
	if page := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+appID, nil).Body.String(); !strings.Contains(page, "no longer in the catalog") {
		t.Fatalf("page:\n%s", page)
	}
}
