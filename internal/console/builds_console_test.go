package console

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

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
// hatchyard/build alone, its key gets no builds rights, and a failed build
// points at the builds tools.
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
	// The install never calls a builds tool, so its key gets no builds
	// right: builds.start could build and deploy any repository.
	if len(keys) == 0 || slices.Contains(keys[0].Grants, "builds:read") || slices.Contains(keys[0].Grants, "builds:build") {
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

// The overview reads builds from the gateway's build queue, and falls back
// to Jenkins only where Jenkins is installed and the queue has nothing.
func TestOverviewReadsTheBuildQueue(t *testing.T) {
	gitea, argocd := toolBundles()[0], toolBundles()[2]
	jenkins := toolBundles()[1]
	queue := gateway.Bundle{Name: "builds", Revision: 1, Scopes: map[string][]string{"read": {"builds.list"}, "build": {"builds.start"}}}
	for _, tc := range []struct {
		name    string
		bundles []gateway.Bundle
		list    string // "full", "empty" or "" (no builds.list tool)
		jenkins bool   // jenkins.builds_list answers
		grants  string
		today   string
	}{
		// The queue: api's commit b failed, a docs build passed, api's
		// newest build runs; web's blocked scan counts as failed.
		{"queue", []gateway.Bundle{gitea, argocd, queue}, "full", false, "observer,gitea:read,argocd:read,builds:read", "Today: 1 passed, 2 stopped by a check"},
		{"queue empty, Jenkins", []gateway.Bundle{gitea, jenkins, argocd, queue}, "empty", true, "observer,gitea:read,jenkins:read,argocd:read,builds:read", "Today: 0 passed, 2 stopped by a check"},
		{"no builds.list, Jenkins", []gateway.Bundle{gitea, jenkins, argocd, queue}, "", true, "observer,gitea:read,jenkins:read,argocd:read,builds:read", "Today: 0 passed, 2 stopped by a check"},
		// Neither: the scans alone, and no note that builds are missing.
		{"neither", []gateway.Bundle{gitea, argocd}, "", false, "observer,gitea:read,argocd:read", "Today: 1 passed, 1 stopped by a check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newInstallEnv(t)
			now := e.clock.Now()
			g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
			g.bundles = tc.bundles
			tools := stackTools("alpha", now)
			if !tc.jenkins {
				delete(tools, "jenkins.builds_list")
			}
			switch tc.list {
			case "full":
				tools["builds.list"] = func(map[string]any) any {
					return map[string]any{"builds": []map[string]any{
						{"id": 9, "repo": "yard/alpha-api", "commit": strings.Repeat("e", 40), "state": "running", "phase": "build", "created_at": now.Add(-time.Minute)},
						{"id": 8, "repo": "yard/alpha-docs", "commit": strings.Repeat("9", 40), "state": "succeeded", "created_at": now.Add(-80 * time.Minute), "finished_at": now.Add(-75 * time.Minute)},
						{"id": 7, "repo": "yard/alpha-api", "commit": strings.Repeat("b", 40), "state": "failed", "created_at": now.Add(-95 * time.Minute), "finished_at": now.Add(-90 * time.Minute)},
						{"id": 6, "repo": "yard/alpha-api", "commit": strings.Repeat("f", 40), "state": "cancelled", "created_at": now.Add(-100 * time.Minute), "finished_at": now.Add(-99 * time.Minute)},
					}}
				}
			case "empty":
				tools["builds.list"] = func(map[string]any) any { return map[string]any{"builds": []any{}} }
			}
			g.mcp = fakeToolsMCP(tools)
			e.addAccount("lead@example.test", "the lead's long password", false)
			a := e.browser("192.0.2.82")
			a.mustSignIn("lead@example.test", "the lead's long password")
			a.mustAddInstall("Alpha", g.URL(), gwKeyA)
			body := a.do("GET", "/workspaces", nil).Body.String()
			if len(g.overviewKeys) != 1 || strings.Join(g.overviewKeys[0].Grants, ",") != tc.grants {
				t.Fatalf("overview keys %+v", g.overviewKeys)
			}
			if !strings.Contains(body, "<title>"+tc.today+"</title>") {
				i := strings.Index(body, "<title>Today")
				t.Errorf("want %q, chart says %q", tc.today, body[max(i, 0):min(max(i, 0)+80, len(body))])
			}
			if strings.Contains(body, "running builds") || strings.Contains(body, "Couldn&#39;t") {
				t.Errorf("the overview says something could not be read")
			}
		})
	}
}

// A template's built component is built on the person's server, by the
// gateway's build queue: no page says Jenkins builds it.
func TestBuildWordsSayYourServer(t *testing.T) {
	e := newInstallEnv(t)
	var notes []string
	for _, c := range (templateItem{t: buildsTemplate(t, e), all: e.srv.recipes}).Components() {
		notes = append(notes, c.Note)
	}
	if got := strings.Join(notes, " "); !strings.Contains(got, "Built from your repository on your server") || strings.Contains(got, "Jenkins") {
		t.Errorf("component notes %q", got)
	}
	home := e.browser("192.0.2.71").do("GET", "/workspaces", nil).Body.String()
	for _, bad := range []string{"<em>Jenkins</em>", "Jenkins, on every push"} {
		if strings.Contains(home, bad) {
			t.Errorf("the homepage says a template builds with Jenkins: %q", bad)
		}
	}
}

// Where Jenkins built the commit (it sets hatchyard/audit), a failed build
// points at the Jenkins tools instead.
func TestTemplateBuildFailedInJenkins(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	f.buildRes = "FAILURE"
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	for range 3 {
		e.srv.AdvanceTemplates(ctx)
	}
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "did not pass") || !strings.Contains(page, "jenkins.builds_list") || !strings.Contains(page, "jenkins.build_log") || strings.Contains(page, "builds.log") {
		t.Fatalf("failed page: %s", page)
	}
}
