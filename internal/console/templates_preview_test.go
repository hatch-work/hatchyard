package console

import (
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// previewCounts is a catalog's tool counts as the console reads them: every
// catalog bundle has a key, 0 when it lists no tools.
var previewCounts = map[string]int{"gitea": 12, "jenkins": 5, "argocd": 7, "rollouts": 0, "registry": 0}

func nodeNamed(m *stackMap, name string) *mapNode {
	for _, n := range m.Nodes {
		if n.Name == name {
			return n
		}
	}
	return nil
}

func nodeTitle(n *mapNode) string {
	if n == nil {
		return "(no box)"
	}
	return n.TitleText
}

func hasEdge(m *stackMap, from, to, label string) bool {
	for _, e := range m.Edges {
		if e.From == from && e.To == to && e.Label == label {
			return true
		}
	}
	return false
}

// The website template builds in the gateway's build queue: the map draws
// Gitea, the registry the builds push to, ArgoCD and Argo Rollouts, and no
// Jenkins.
func TestTemplatePreviewWebsite(t *testing.T) {
	e := newInstallEnv(t)
	tpl := buildsTemplate(t, e)
	counts := map[string]int{"builds": 6}
	for k, v := range previewCounts {
		counts[k] = v
	}
	m := templatePreview(tpl, e.srv.recipes, map[string]bool{"gitea": true, "jenkins": true}, true, counts)
	want := map[string]string{
		"Gateway":       "already here",
		"Gitea":         "already here",
		"ArgoCD":        "will be installed",
		"Argo Rollouts": "will be installed",
		"Registry":      "will be installed",
		"Your website":  "will be created",
	}
	for name, state := range want {
		n := nodeNamed(m, name)
		if n == nil {
			t.Errorf("no node %q", name)
			continue
		}
		if n.State != state {
			t.Errorf("%s: state %q, want %q", name, n.State, state)
		}
	}
	for _, n := range m.Nodes {
		if n.Kind == "platform" && (n.Name == "Jenkins" || n.Name == "builds" || n.Name == "Builds") {
			t.Errorf("the map draws %s as a platform tool", n.Name)
		}
	}
	for _, e := range m.Edges {
		if e.From == "platform:jenkins" || e.To == "platform:jenkins" {
			t.Errorf("a Jenkins line: %+v", e)
		}
	}
	// Tools known by count only: the hover gives the count, never "none".
	for name, want := range map[string]string{"Gitea": "Gitea · already here\n12 AI tools", "Gateway": "Gateway · already here\n"} {
		if n := nodeNamed(m, name); n == nil || !strings.HasPrefix(n.TitleText, want) || strings.Contains(n.TitleText, "No AI tools") {
			t.Errorf("%s tooltip %q", name, nodeTitle(n))
		}
	}
	// The gateway's own tools: 12 Gitea + 7 ArgoCD + 4 apps + 6 builds.
	if gw := nodeNamed(m, "Gateway"); gw == nil || gw.Tools != 29 {
		t.Errorf("gateway tools: %+v", gw)
	}
	if n := nodeNamed(m, "Gitea"); n != nil && n.Tone != "ok" {
		t.Errorf("Gitea tone %q", n.Tone)
	}
	if n := nodeNamed(m, "ArgoCD"); n != nil && n.Tone != "warn" {
		t.Errorf("ArgoCD tone %q", n.Tone)
	}
	app := nodeNamed(m, "Your website")
	if app == nil || !app.Public || app.Tone != "warn" {
		t.Fatalf("the website node: %+v", app)
	}
	if !hasEdge(m, "platform:argocd", "platform:gitea", "repository") {
		t.Error("no repository line from ArgoCD to Gitea")
	}
	// The registry says who builds what it keeps, without Jenkins.
	if reg := nodeNamed(m, "Registry"); reg == nil || strings.Contains(reg.Role, "Jenkins") || !strings.Contains(strings.Join(reg.Links, " "), "build queue") {
		t.Errorf("registry: %+v", reg)
	}
	// Tools only for the groups the template opens.
	if !hasEdge(m, "gateway", "platform:gitea", "12 tools") {
		t.Error("no tools line to Gitea")
	}
	for _, e := range m.Edges {
		if e.From == "gateway" && e.To == "platform:rollouts" {
			t.Error("a tools line to Argo Rollouts, which opens no tools")
		}
	}
	if !strings.HasPrefix(m.Label, "What the Website with a build template sets up: ") {
		t.Errorf("label %q", m.Label)
	}
	if m.W == 0 || m.H == 0 {
		t.Error("not laid out")
	}
}

// A template that names Jenkins still gets it on its map, with the webhook
// from Gitea and the images it pushes to the registry.
func TestTemplatePreviewJenkinsWhenListed(t *testing.T) {
	e := newInstallEnv(t)
	tpl := *buildsTemplate(t, e)
	tpl.NeedsPlatform = []string{"gitea", "jenkins", "argocd", "rollouts"}
	tpl.AI.Tools = []string{"gitea", "jenkins", "argocd", "apps"}
	m := templatePreview(&tpl, e.srv.recipes, map[string]bool{"gitea": true, "jenkins": true}, true, previewCounts)
	for name, state := range map[string]string{"Jenkins": "already here", "Registry": "will be installed"} {
		if n := nodeNamed(m, name); n == nil || n.State != state {
			t.Errorf("%s: %+v", name, n)
		}
	}
	if !hasEdge(m, "platform:jenkins", "platform:gitea", "webhook") {
		t.Error("no webhook line between Jenkins and Gitea")
	}
	if !hasEdge(m, "platform:jenkins", "platform:registry", "images") {
		t.Error("no images line from Jenkins to the registry")
	}
}

// The shipped website template draws Jenkins exactly when it lists it.
func TestTemplatePreviewShippedJenkinsFollowsTheList(t *testing.T) {
	e := newInstallEnv(t)
	for name, tpl := range e.srv.tmpls {
		m := templatePreview(tpl, e.srv.recipes, nil, false, previewCounts)
		listed := slices.Contains(tpl.NeedsPlatform, "jenkins")
		if drawn := nodeNamed(m, "Jenkins") != nil; drawn != listed {
			t.Errorf("%s: Jenkins drawn %t, listed %t", name, drawn, listed)
		}
	}
}

func TestTemplatePreviewDatabase(t *testing.T) {
	e := newInstallEnv(t)
	tpl := e.srv.tmpls["web-app-postgres"]
	if tpl == nil {
		t.Fatal("the web-app-postgres template is not shipped")
	}
	m := templatePreview(tpl, e.srv.recipes, map[string]bool{}, true, previewCounts)
	db := nodeNamed(m, "PostgreSQL")
	if db == nil || db.Kind != "dep" {
		t.Fatalf("no database node: %+v", db)
	}
	if db.State != "will be created" || db.Tone != "warn" {
		t.Errorf("database state %q %q", db.State, db.Tone)
	}
	app := nodeNamed(m, "Your app")
	if app == nil {
		t.Fatal("no app node")
	}
	if !hasEdge(m, app.Key, db.Key, "db") {
		t.Error("no line from the app to its database")
	}
	if n := nodeNamed(m, "Gitea"); n == nil || n.State != "will be installed" {
		t.Errorf("Gitea: %+v", n)
	}
}

func TestTemplatePreviewUnread(t *testing.T) {
	e := newInstallEnv(t)
	m := templatePreview(e.srv.tmpls["website"], e.srv.recipes, nil, false, previewCounts)
	for _, n := range m.Nodes {
		if n.Kind == "platform" && (n.State != "installed if missing" || n.Tone != "neutral") {
			t.Errorf("%s: %q %q", n.Name, n.State, n.Tone)
		}
	}
}

func TestTemplatePreviewUnknownBundle(t *testing.T) {
	tpl := &templates.Template{Name: "odd", Title: "Odd", NeedsPlatform: []string{"foo"},
		Components: []templates.Component{{Name: "web", Build: &templates.ComponentBuild{From: "source"}}}}
	m := templatePreview(tpl, nil, map[string]bool{}, true, nil)
	if n := nodeNamed(m, "foo"); n == nil || n.State != "will be installed" {
		t.Errorf("foo: %+v", n)
	}
	if n := nodeNamed(m, "Your app"); n == nil || n.Public {
		t.Errorf("app: %+v", n)
	}
}

func TestTemplatePageDrawsPreview(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/market/templates/website", nil).Body.String()
	for _, want := range []string{`class="map"`, "What it sets up", "Your website", "already here", "will be installed"} {
		if !strings.Contains(body, want) {
			t.Errorf("the template page lacks %q", want)
		}
	}
	body = a.do("GET", "/installs/"+id+"/market/postgres", nil).Body.String()
	if strings.Contains(body, `class="map"`) || strings.Contains(body, "What it sets up") {
		t.Error("a recipe page draws a stack preview")
	}
}

// An app stack builds nothing from source: each component is a ready-made
// app, so each must be its own box on the map, with the services its recipe
// brings along, instead of the map showing only the gateway.
func TestTemplatePreviewAppStack(t *testing.T) {
	e := newInstallEnv(t)
	for _, name := range []string{"marketing-kit", "ad-studio", "automation-hub", "private-ai-workspace"} {
		tpl := e.srv.tmpls[name]
		if tpl == nil {
			t.Fatalf("the %s template is not shipped", name)
		}
		m := templatePreview(tpl, e.srv.recipes, map[string]bool{}, true, previewCounts)
		for _, c := range tpl.Components {
			rec := e.srv.recipes[c.Recipe]
			if rec == nil {
				t.Fatalf("%s: recipe %s not shipped", name, c.Recipe)
			}
			n := nodeNamed(m, shorten(rec.Title))
			if n == nil || n.Kind != "app" {
				t.Errorf("%s: no app box for %s (%s): %+v", name, c.Name, rec.Title, n)
				continue
			}
			if n.State != "will be created" {
				t.Errorf("%s: %s state %q", name, rec.Title, n.State)
			}
		}
	}
}
