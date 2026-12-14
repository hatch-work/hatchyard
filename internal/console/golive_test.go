package console

import (
	"encoding/json"
	"html"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// How your sites go online: the four steps in a row, each with Open (through
// the console's own link, which goes through personal sign-in when it is
// on), or Not set up with a link to add it for team admins.
func TestGoLiveStrip(t *testing.T) {
	f := newAppTeam(t)
	f.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.hatch.example.com"}}}
	port := f.g.URL()[strings.LastIndex(f.g.URL(), ":"):]
	if _, err := f.e.store.db.Exec(`UPDATE installs SET url = ?, pin_ip = '127.0.0.1' WHERE id = ?`, "http://yard.hatch.example.com"+port, f.devIn); err != nil {
		t.Fatal(err)
	}
	// Nothing read yet, nothing built from code: no strip.
	if body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String(); strings.Contains(body, goLiveTitle) {
		t.Error("a workspace that builds no code shows how sites go online")
	}
	body, _ := json.Marshal(stackSnap{Bundles: []string{"gitea", "jenkins"}})
	if err := f.e.store.PutOverviewRead(f.adminIn, string(body), f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	base := "/installs/" + f.adminIn
	admin := html.UnescapeString(f.admin.do("GET", base, nil).Body.String())
	strip := between(admin, `id="h-golive"`, "</section>")
	for _, want := range []string{goLiveTitle, "Repositories", "Gitea", `href="` + base + `/open/gitea"`, "Builds and scans", "Jenkins", `href="` + base + `/open/jenkins"`,
		"Deploys", "ArgoCD", goLiveMissing, `href="` + base + `/market#tool-argocd"`, "Your address", "&lt;name&gt;.hatch.example.com", `href="` + base + `/apps"`} {
		if !strings.Contains(strip, html.UnescapeString(want)) && !strings.Contains(strip, want) {
			t.Errorf("the strip lacks %q: %s", want, strip)
		}
	}
	assertOrder(t, strip, "Repositories", "Builds and scans", "Deploys", "Your address")
	assertCustomerPage(t, "overview", admin)
	if strings.Count(strip, ">"+goLiveOpen+"<") != 3 {
		t.Errorf("want three Open links: %s", strip)
	}
	// A developer reads Not set up without the link to add it.
	dev := between(f.dev.do("GET", base, nil).Body.String(), `id="h-golive"`, "</section>")
	if !strings.Contains(dev, goLiveMissing) || strings.Contains(dev, "/market#tool-argocd") {
		t.Errorf("a developer's strip: %s", dev)
	}
}
