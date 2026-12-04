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
