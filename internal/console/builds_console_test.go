package console

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// buildsTemplate is the website template as it reads once builds run in
// the gateway's build queue: the registry instead of Jenkins, and the
// builds tools for the AI.
func buildsTemplate(t *testing.T, e *testEnv) *templates.Template {
	t.Helper()
	tpl := e.srv.tmpls["website"]
	if tpl == nil {
		t.Fatal("the website template is not shipped")
	}
	c := *tpl
	c.NeedsPlatform = []string{"gitea", "registry", "argocd", "rollouts"}
	c.AI.Tools = []string{"gitea", "builds", "argocd", "apps"}
	return &c
}

// The builds tools are the gateway's own, like the apps tools: counted and
// listed with them, though no building block ships them.
func TestBuildsToolsCountedWithTheGateway(t *testing.T) {
	e := newInstallEnv(t)
	counts := e.srv.catalogToolCounts()
	if counts["builds"] != 6 {
		t.Errorf("builds tools counted %d, want 6 (%v)", counts["builds"], counts)
	}
	tv := e.srv.itemTools(templateItem{t: buildsTemplate(t, e), all: e.srv.recipes})
	var names []string
	for _, g := range tv.Groups {
		if g.Bundle != "builds" {
			continue
		}
		for _, td := range g.Tools {
			names = append(names, td.Name+"@"+g.Scope)
		}
	}
	want := []string{"builds.list@read", "builds.get@read", "builds.log@read", "builds.start@build", "builds.wait@build", "builds.cancel@build"}
	for _, w := range want {
		if !slices.Contains(names, w) {
			t.Errorf("the template's tools miss %s: %v", w, names)
		}
	}
	if len(names) != len(want) {
		t.Errorf("builds tools %v", names)
	}
}

// On a live stack the build queue's tools are the gateway's own: no box of
// their own, counted with the gateway, and the registry says the queue
// fills it. Without Jenkins there is no webhook line.
func TestStackMapBuildsAreTheGateways(t *testing.T) {
	in := mapFixture()
	var bs []gateway.Bundle
	for _, b := range in.Bundles {
		if b.Name != "jenkins" {
			bs = append(bs, b)
		}
	}
	in.Bundles = append(bs, buildsBundle())
	m := buildStackMap(in)
	for _, n := range m.Nodes {
		if n.Key == "platform:builds" || n.Key == "platform:jenkins" {
			t.Errorf("drawn as a platform tool: %s", n.Key)
		}
	}
	gw := nodeNamed(m, "Gateway")
	if gw == nil || gw.Tools != 5+2+4+6 {
		t.Fatalf("gateway: %+v", gw)
	}
	var groups []string
	for _, g := range gw.ToolGroups {
		groups = append(groups, g.Label)
	}
	if got := strings.Join(gw.ToolGroups[len(gw.ToolGroups)-1].Names, ","); !strings.Contains(got, "builds.") {
		t.Errorf("the gateway's tool list has no builds tools: %v", groups)
	}
	if !slices.ContainsFunc(gw.Links, func(l string) bool { return strings.Contains(l, "build queue") }) {
		t.Errorf("gateway links %v", gw.Links)
	}
	reg := nodeNamed(m, "Registry")
	if reg == nil || strings.Contains(reg.Role, "Jenkins") || !slices.ContainsFunc(reg.Links, func(l string) bool { return strings.Contains(l, "build queue") }) {
		t.Errorf("registry: %+v", reg)
	}
	for _, e := range m.Edges {
		if e.Label == "webhook" {
			t.Errorf("a webhook line without Jenkins: %+v", e)
		}
	}
}

// With builds in the gateway's build queue there is no hatchyard/audit
// status: the build step follows hatchyard/build-<component> and
// hatchyard/build alone, its key may read and start builds, and a failed
// build points at the builds tools.
func TestTemplateBuildFollowsTheBuildQueue(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	g.bundles = append(g.bundles, gateway.Bundle{Name: "builds", Revision: 1, Scopes: map[string][]string{"read": {"builds.list"}, "build": {"builds.start"}}})
	f.queue, f.buildRes = true, "FAILURE"
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	for range 3 {
		e.srv.AdvanceTemplates(ctx)
	}
	keys := runKeys(g)
	if len(keys) == 0 || !slices.Contains(keys[0].Grants, "builds:read") || !slices.Contains(keys[0].Grants, "builds:build") {
		t.Fatalf("keys %+v", keys)
	}
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "did not pass") || !strings.Contains(page, "builds.list") || !strings.Contains(page, "builds.log") || strings.Contains(page, "jenkins.") {
		t.Fatalf("failed page: %s", page)
	}
	f.buildRes = "SUCCESS"
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "live at https://guests.example.com") {
		t.Fatalf("after retry: %s", page)
	}
}
