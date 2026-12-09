package console

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// queuedBundles are the bundles of the requests the fake took, in order.
func queuedBundles(g *fakeGateway) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, q := range g.queued {
		out = append(out, q.Bundle)
	}
	return out
}

// Installing Jenkins on an empty server queues what it needs first, each
// after what it needs, the same order Deploy uses; settings go to Jenkins
// only, and the page says beforehand what is installed first.
func TestPlatformInstallQueuesRequirementsFirst(t *testing.T) {
	e, a, g, id := marketSetup(t)
	g.bundles = nil
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	want := "Installing Gitea, Registry, Argo Rollouts and ArgoCD first, then Jenkins."
	if !strings.Contains(body, want) {
		t.Errorf("the Platform section lacks %q", want)
	}
	if strings.Contains(body, "first, then Gitea") {
		t.Error("Gitea, which needs nothing, says something comes first")
	}
	tok := a.csrf("/installs/" + id + "/market")
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}, "set.skip_orgs": {"acme"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	got := queuedBundles(g)
	if order := []string{"gitea", "registry", "rollouts", "argocd", "jenkins"}; !slices.Equal(got, order) {
		t.Fatalf("queued %v, want %v", got, order)
	}
	reqs := e.srv.blockRequires()
	for i, b := range got {
		for _, d := range reqs[b] {
			if j := slices.Index(got, d); j < 0 || j > i {
				t.Errorf("%s is queued before %s, which it needs", b, d)
			}
		}
	}
	for _, q := range g.queued {
		if (q.Kind != "" && q.Kind != "bundle") || q.Action != "add" || q.RequestedBy != "console:alice@example.test" || q.Purge {
			t.Errorf("queued %+v", q)
		}
		if q.Bundle != "jenkins" && q.Set != nil {
			t.Errorf("%s got Jenkins's settings %v", q.Bundle, q.Set)
		}
	}
	if last := g.queued[len(g.queued)-1]; last.Set["skip_orgs"] != "acme" {
		t.Errorf("jenkins lost its settings: %+v", last)
	}
	// The redirect follows Jenkins's own request.
	if loc := rec.Header().Get("Location"); loc != "/installs/"+id+"/requests/"+g.requests[len(g.requests)-1].ID {
		t.Errorf("location %q", loc)
	}
	var audits int
	e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'install_request_queued'`).Scan(&audits)
	if audits != 5 {
		t.Errorf("%d audit rows, want one per request", audits)
	}
}

// With what Jenkins needs already there, only Jenkins is queued; with Gitea
// alone there, Gitea is not queued again.
func TestPlatformInstallSkipsInstalledRequirements(t *testing.T) {
	_, a, g, id := marketSetup(t)
	g.bundles = []gateway.Bundle{{Name: "gitea"}, {Name: "registry"}, {Name: "rollouts"}, {Name: "argocd"}}
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	if strings.Contains(body, "first, then") {
		t.Error("the page says something comes first, though all is there")
	}
	tok := a.csrf("/installs/" + id + "/market")
	if rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	if got := queuedBundles(g); !slices.Equal(got, []string{"jenkins"}) {
		t.Fatalf("queued %v, want only jenkins", got)
	}

	_, a, g, id = marketSetup(t)
	g.bundles = []gateway.Bundle{{Name: "gitea"}}
	tok = a.csrf("/installs/" + id + "/market")
	if rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	if got := queuedBundles(g); slices.Contains(got, "gitea") || got[len(got)-1] != "jenkins" {
		t.Fatalf("queued %v", got)
	}
}

// A block that needs nothing is queued alone, as before.
func TestPlatformInstallWithoutRequirements(t *testing.T) {
	_, a, g, id := marketSetup(t)
	g.bundles = nil
	tok := a.csrf("/installs/" + id + "/market")
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"gitea"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/installs/"+id+"/requests/req") {
		t.Fatalf("status %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := queuedBundles(g); !slices.Equal(got, []string{"gitea"}) {
		t.Fatalf("queued %v", got)
	}
}

// When the gateway refuses a requirement, the page says what was queued
// and nothing after it is.
func TestPlatformInstallRequirementRefused(t *testing.T) {
	_, a, g, id := marketSetup(t)
	g.bundles = nil
	g.refuse, g.refuseMsg = http.StatusBadRequest, "no room"
	tok := a.csrf("/installs/" + id + "/market")
	rec := a.do("POST", "/installs/"+id+"/requests", url.Values{"csrf": {tok}, "action": {"add"}, "bundle": {"jenkins"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Gitea could not be queued") ||
		!strings.Contains(rec.Body.String(), "Nothing was queued.") {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body.String())
	}
}
