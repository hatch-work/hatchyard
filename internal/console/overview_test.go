package console

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeToolsMCP is an MCP endpoint with the given tools, each answering the
// JSON its function returns, like the gateway's tools do.
func fakeToolsMCP(tools map[string]func(args map[string]any) any) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "0"}, nil)
	for name, f := range tools {
		srv.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			json.Unmarshal(req.Params.Arguments, &args)
			out, _ := json.Marshal(f(args))
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil
		})
	}
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true})
}

// httpAnswer is how the gateway answers for a tool of upstream kind http,
// such as the ArgoCD and Jenkins reads: the API's answer with its status.
func httpAnswer(body any) any {
	return map[string]any{"status": 200, "body": body}
}

// toolBundles are Gitea, Jenkins and ArgoCD with their read scopes.
func toolBundles() []gateway.Bundle {
	return []gateway.Bundle{
		{Name: "gitea", Revision: 3, Scopes: map[string][]string{"read": {"gitea.org_list_repos", "gitea.repo_get_all_commits"}, "write": {"gitea.repo_create_file"}}},
		{Name: "jenkins", Revision: 1, Scopes: map[string][]string{"read": {"jenkins.builds_list"}, "build": {"jenkins.build_start"}}},
		{Name: "argocd", Revision: 1, Scopes: map[string][]string{"read": {"argocd.app_list", "argocd.app_get"}, "deploy": {"argocd.app_sync"}}},
	}
}

// stackFixture is a fake gateway with repositories, builds, deploys, apps
// and AI calls, all named after prefix.
func stackFixture(t *testing.T, key, installID, prefix string, now time.Time) *fakeGateway {
	g := newFakeGateway(t, key, installID)
	g.bundles = toolBundles()
	repo := "yard/" + prefix + "-web"
	g.scans = []gateway.Scan{
		{Repo: repo, Commit: strings.Repeat("a", 40), Verdict: "blocked", Blocking: true, Summary: gateway.ScanSummary{Secrets: 2, High: 3}, ReceivedAt: now.Add(-time.Hour), KeyName: "jenkins-scans"},
		{Repo: "yard/" + prefix + "-api", Commit: strings.Repeat("b", 40), Verdict: "clean", ReceivedAt: now.Add(-2 * time.Hour), KeyName: "jenkins-scans"},
	}
	g.apps = []gateway.App{
		{ID: strings.Repeat("1", 32), Name: prefix + "-status", Recipe: "uptime-kuma", RecipeVersion: "1.23", State: "running", Hosts: []string{prefix + "-status.example.org", "status.203.0.113.7.sslip.io"}, UpdatedAt: now},
		{ID: strings.Repeat("2", 32), Name: prefix + "-wiki", Recipe: "uptime-kuma", RecipeVersion: "1.23", State: "needs-setup", Hosts: []string{prefix + "-wiki.example.org"}, UpdatedAt: now},
	}
	g.calls = []gateway.Call{
		{At: now.Add(-10 * time.Minute), KeyName: "claude-laptop", Tool: "gitea.repo_create_file", ArgsSummary: `{"owner":"yard","repo":"` + prefix + `-web","path":"README.md","content":"DB_PASSWORD=hunter2 203.0.113.9"}`, Status: "ok"},
		{At: now.Add(-5 * time.Minute), KeyName: "console-overview-0badc0de", Tool: "gitea.org_list_repos", Status: "ok"},
		{At: now.Add(-4 * time.Minute), KeyName: "operator", Tool: "/api/keys", Status: "ok"},
	}
	g.mcp = fakeToolsMCP(map[string]func(map[string]any) any{
		"gitea.org_list_repos": func(map[string]any) any {
			return []map[string]any{
				{"name": prefix + "-web", "full_name": repo, "updated_at": now.Add(-30 * time.Minute), "owner": map[string]any{"login": "yard"}},
				{"name": prefix + "-api", "full_name": "yard/" + prefix + "-api", "updated_at": now.Add(-3 * time.Hour), "owner": map[string]any{"login": "yard"}},
			}
		},
		"gitea.repo_get_all_commits": func(args map[string]any) any {
			if args["repo"] == prefix+"-web" {
				return []map[string]any{{"sha": strings.Repeat("c", 40), "commit": map[string]any{"message": "Add the readme\n\nlong body", "author": map[string]any{"name": "hatchyard-admin", "date": now.Add(-30 * time.Minute)}}, "author": map[string]any{"login": "hatchyard-admin"}}}
			}
			return []map[string]any{{"sha": strings.Repeat("d", 40), "commit": map[string]any{"message": "Fix the login", "author": map[string]any{"name": "Dana Person", "date": now.Add(-3 * time.Hour)}}, "author": map[string]any{"login": "dana"}}}
		},
		"jenkins.builds_list": func(map[string]any) any {
			return httpAnswer(map[string]any{"builds": []map[string]any{
				{"number": 7, "result": nil, "timestamp": now.Add(-time.Minute).UnixMilli(), "displayName": "#7 yard/" + prefix + "-api " + strings.Repeat("e", 8)},
				{"number": 6, "result": "FAILURE", "timestamp": now.Add(-90 * time.Minute).UnixMilli(), "displayName": "#6 yard/" + prefix + "-api " + strings.Repeat("b", 8)},
			}})
		},
		"argocd.app_list": func(map[string]any) any {
			return httpAnswer(map[string]any{"items": []map[string]any{
				{"metadata": map[string]any{"name": "yard-" + prefix + "-web"}, "status": map[string]any{"sync": map[string]any{"status": "Synced"}, "health": map[string]any{"status": "Healthy"}}},
				{"metadata": map[string]any{"name": "yard-" + prefix + "-api"}, "status": map[string]any{"sync": map[string]any{"status": "OutOfSync"}, "health": map[string]any{"status": "Degraded"}}},
			}})
		},
		"argocd.app_get": func(args map[string]any) any {
			return httpAnswer(map[string]any{"status": map[string]any{
				"sync":      map[string]any{"status": "Synced", "revision": strings.Repeat("f", 40)},
				"health":    map[string]any{"status": map[bool]string{true: "Healthy", false: "Degraded"}[args["name"] == "yard-"+prefix+"-web"]},
				"summary":   map[string]any{"externalURLs": []string{"https://" + prefix + "-web.203.0.113.7.sslip.io", "https://" + prefix + "-web.example.org"}},
				"resources": []map[string]any{{"kind": "Rollout", "health": map[string]any{"status": "Suspended"}}},
			}})
		},
	})
	return g
}

// The overview reads every stack with its own read-only key, survives a
// slow and a down stack within its time limit, keeps their last data,
// caches for a minute, and filters by stack and repository.
func TestOverviewAcrossStacksSlowAndDown(t *testing.T) {
	e := newInstallEnv(t)
	e.srv.overviewTimeout = 400 * time.Millisecond
	now := e.clock.Now()
	alpha := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	bravo := stackFixture(t, gwKeyB, "b0000000000000000000000000000002", "bravo", now)
	charlie := stackFixture(t, gwKeyA, "c0000000000000000000000000000003", "charlie", now)
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.80")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", alpha.URL(), gwKeyA)
	a.mustAddInstall("Bravo", bravo.URL(), gwKeyB)
	charlieID := a.mustAddInstall("Charlie", charlie.URL(), gwKeyA)

	body := a.do("GET", "/", nil).Body.String()
	for _, want := range []string{
		"Needs attention", "yard/alpha-web", "yard/bravo-api", "yard/charlie-web",
		"Add the readme", "through the gateway", "dana", // who pushed: the AI, and a person
		"Blocked", "Running", "A security scan stopped the deploy of yard/alpha-web on Alpha: 2 secrets, 3 high.",
		"yard-alpha-api is degraded on Alpha.", "waiting to switch", "https://alpha-web.example.org", "ffffffff",
		"alpha-wiki on Alpha is waiting for its setup.", "https://alpha-status.example.org",
		"gitea.repo_create_file", "AI key claude-laptop", "connected a stack", "lead@example.test",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the overview does not show %q", want)
		}
	}
	for _, never := range []string{"203.0.113.7", alpha.URL(), "a0000000000000000000000000000001", "console-overview-0badc0de", "/api/keys"} {
		if strings.Contains(body, never) {
			t.Errorf("the overview shows %q", never)
		}
	}
	// An app's id shows only in the link to its own page.
	if appID := strings.Repeat("1", 32); strings.Count(body, appID) != strings.Count(body, "/apps/"+appID+`"`) {
		t.Errorf("the overview shows an app's id outside the link to its page")
	}
	// Each stack got one read-only key: observer and the three read scopes,
	// and every read went with it, never with the operator key.
	for _, g := range []*fakeGateway{alpha, bravo, charlie} {
		if len(g.overviewKeys) != 1 || strings.Join(g.overviewKeys[0].Grants, ",") != "observer,gitea:read,jenkins:read,argocd:read" {
			t.Fatalf("overview keys %+v", g.overviewKeys)
		}
		g.mu.Lock()
		for i, p := range g.paths {
			switch p {
			case "/api/scans/latest", "/api/calls", "/api/apps", "/mcp":
				if strings.Contains(g.authSeen[i], g.key) {
					t.Errorf("the overview read %s with the operator key", p)
				}
			}
		}
		g.mu.Unlock()
	}

	// Within a minute the page comes from the cache: no gateway is asked.
	hits := alpha.hits.Load() + bravo.hits.Load() + charlie.hits.Load()
	e.clock.Advance(30 * time.Second)
	a.do("GET", "/", nil)
	if got := alpha.hits.Load() + bravo.hits.Load() + charlie.hits.Load(); got != hits {
		t.Fatalf("a fresh overview asked the gateways %d times", got-hits)
	}

	// Bravo turns slow and Charlie goes down; a minute on, the page still
	// comes back in time, with their last data and a plain note.
	bravo.mu.Lock()
	bravo.slow = 5 * time.Second
	bravo.mu.Unlock()
	charlie.srv.Close()
	e.clock.Advance(time.Minute)
	start := time.Now()
	rec := a.do("GET", "/", nil)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the overview took %v with a slow stack", took)
	}
	body = rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d", rec.Code)
	}
	for _, want := range []string{
		"Couldn&#39;t reach Bravo, showing data from 2026-12-04 09:00 UTC",
		"Couldn&#39;t reach Charlie, showing data from 2026-12-04 09:00 UTC",
		"yard/charlie-web", "yard/bravo-web", "yard/alpha-web",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("with a slow and a down stack the overview does not show %q", want)
		}
	}
	if c, err := e.store.OverviewCache(charlieID); err != nil || c.Problem == "" || c.ReadAt != now {
		t.Fatalf("Charlie's cache: %+v %v", c, err)
	}

	// Filters: by stack, then by repository.
	body = a.do("GET", "/?stack=Alpha", nil).Body.String()
	if !strings.Contains(body, "<strong>yard/alpha-web</strong>") || strings.Contains(body, "<strong>yard/bravo-web</strong>") || strings.Contains(body, "Couldn&#39;t reach Bravo") {
		t.Error("the stack filter does not keep to Alpha")
	}
	body = a.do("GET", "/?repo=yard/alpha-api", nil).Body.String()
	if !strings.Contains(body, "<strong>yard-alpha-api</strong>") || strings.Contains(body, "<strong>yard/alpha-web</strong>") || strings.Contains(body, "<strong>yard-alpha-web</strong>") {
		t.Error("the repository filter does not keep to yard/alpha-api")
	}
	// An unknown filter value is ignored, not reflected.
	body = a.do("GET", "/?stack=%3Cscript%3E", nil).Body.String()
	if strings.Contains(body, "<script>") || !strings.Contains(body, "yard/alpha-web") {
		t.Error("an unknown stack filter was not ignored")
	}
}

// A revoked overview key is replaced; an old gateway without the observer
// grant gets a plain note, and the operator key is never used to read.
func TestOverviewKeyReplacedAndOldGateway(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	old := newFakeGateway(t, gwKeyB, "b0000000000000000000000000000002")
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.81")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	a.mustAddInstall("Old", old.URL(), gwKeyB)
	old.keyRefuse = `grant "observer" must look like bundle:scope`

	body := a.do("GET", "/", nil).Body.String()
	if !strings.Contains(body, "Couldn&#39;t reach Old, so nothing from it is shown yet: its gateway is older than this console") {
		t.Errorf("no plain note for the old gateway")
	}
	if len(old.calls) != 0 {
		t.Fatal("fixture")
	}
	old.mu.Lock()
	for i, p := range old.paths {
		if p == "/api/scans/latest" || p == "/api/calls" || p == "/api/apps" {
			t.Errorf("the overview read %s from the old gateway (key %q)", p, old.authSeen[i][:12])
		}
	}
	old.mu.Unlock()

	// Revoke the key on the box: the next read makes a new one.
	g.mu.Lock()
	g.observers = map[string]bool{}
	g.mu.Unlock()
	e.clock.Advance(2 * time.Minute)
	body = a.do("GET", "/", nil).Body.String()
	if len(g.overviewKeys) != 2 || !strings.Contains(body, "yard/alpha-web") || strings.Contains(body, "Couldn&#39;t reach Alpha") {
		t.Fatalf("the revoked key was not replaced: %d keys", len(g.overviewKeys))
	}
	if len(g.revoked) != 1 || g.revoked[0] != g.overviewKeys[0].Name {
		t.Fatalf("the old overview key was not revoked: %v", g.revoked)
	}
}

// Roles: everyone in the team sees the team's stacks, read-only. Only the
// owner's own stack is linked; a contributor sees no AI call details and
// no team to-dos; another team sees nothing.
func TestOverviewRolesAndTeams(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	e.addAccount("lead@example.test", "the lead's long password", false)
	admin := e.browser("192.0.2.90")
	admin.mustSignIn("lead@example.test", "the lead's long password")
	id := admin.mustAddInstall("Alpha", g.URL(), gwKeyA)
	in, err := e.store.Install(mustAccount(t, e, "lead@example.test"), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetInstallBaseDomain(in.AccountID, id, "apps.acme.org", false); err != nil {
		t.Fatal(err)
	}
	dev, _ := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.91")
	con, _ := joinTeam(t, admin, "con@example.test", "contributor", "10", "192.0.2.92")
	outsider, _ := e.signedInBrowser("outsider@example.test", "192.0.2.93")

	adminBody := admin.do("GET", "/", nil).Body.String()
	devBody := dev.do("GET", "/", nil).Body.String()
	conBody := con.do("GET", "/", nil).Body.String()
	for who, body := range map[string]string{"admin": adminBody, "developer": devBody, "contributor": conBody} {
		if !strings.Contains(body, "yard/alpha-web") || !strings.Contains(body, "alpha-wiki on Alpha is waiting for its setup.") {
			t.Errorf("the %s does not see the team's stack", who)
		}
		if strings.Contains(body, "<form") && strings.Contains(body, `method="post" action="/installs/`) {
			t.Errorf("the %s's overview has a form that changes a stack", who)
		}
	}
	// Links go only to the viewer's own stack pages.
	if !strings.Contains(adminBody, `href="/installs/`+id+`"`) || !strings.Contains(adminBody, `/installs/`+id+`/scans`) {
		t.Error("the owner's overview does not link their stack")
	}
	for who, body := range map[string]string{"developer": devBody, "contributor": conBody} {
		if strings.Contains(body, id) {
			t.Errorf("the %s's overview names the owner's install id", who)
		}
	}
	// Team to-dos: contributors ending soon for admins, base domains for
	// admins and developers, neither for contributors.
	if !strings.Contains(adminBody, "con@example.test&#39;s access ends") || strings.Contains(devBody, "access ends") || strings.Contains(conBody, "access ends") {
		t.Error("the contributor's end date is not an admin-only to-do")
	}
	if !strings.Contains(adminBody, "apps.acme.org on Alpha is not checked yet") || !strings.Contains(devBody, "apps.acme.org on Alpha is not checked yet") || strings.Contains(conBody, "apps.acme.org") {
		t.Error("the unchecked base domain is not for admins and developers only")
	}
	// AI calls: the tool and what it touched for admins and developers,
	// never the other arguments; the tool alone for a contributor.
	for who, body := range map[string]string{"admin": adminBody, "developer": devBody, "contributor": conBody} {
		if strings.Contains(body, "README.md") || strings.Contains(body, "203.0.113.9") || strings.Contains(body, "hunter2") {
			t.Errorf("the %s sees an AI call's arguments", who)
		}
		if !strings.Contains(body, "gitea.repo_create_file") {
			t.Errorf("the %s does not see the AI's tool", who)
		}
	}
	if !strings.Contains(adminBody, `<span class="sub">yard/alpha-web</span>`) || !strings.Contains(adminBody, "AI key claude-laptop") {
		t.Error("the admin does not see what the AI call touched, or its key")
	}
	if strings.Contains(conBody, `<span class="sub">yard/alpha-web</span>`) || strings.Contains(conBody, "claude-laptop") || !strings.Contains(conBody, "a teammate&#39;s AI key") {
		t.Error("the contributor sees the AI call's target or key")
	}
	// People: a contributor sees only their own actions, and no admin's.
	if !strings.Contains(adminBody, "invited someone to the team") || !strings.Contains(adminBody, "lead@example.test") {
		t.Error("the admin does not see the team's activity")
	}
	if strings.Contains(conBody, "invited someone") || strings.Contains(conBody, "connected a stack") || strings.Contains(conBody, "dev@example.test") {
		t.Error("the contributor sees a teammate's activity or email")
	}
	if !strings.Contains(conBody, "You can look at all of it") {
		t.Error("the contributor is not told the overview is read-only for them")
	}
	// Another team sees nothing of it, and does not reach the gateway.
	hits := g.hits.Load()
	body := outsider.do("GET", "/", nil).Body.String()
	if strings.Contains(body, "alpha") || strings.Contains(body, "Alpha") || strings.Contains(body, "lead@example.test") || g.hits.Load() != hits {
		t.Error("another team sees the stack")
	}
	// A contributor whose access ended is refused the page.
	e.clock.Advance(11 * 24 * time.Hour)
	con.signIn("con@example.test", "a long test password")
	if rec := con.do("GET", "/", nil); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "alpha") {
		t.Errorf("an ended contributor: %d", rec.Code)
	}
}

func mustAccount(t *testing.T, e *testEnv, email string) int64 {
	t.Helper()
	a, err := e.store.AccountByEmail(email)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// Many stacks and repositories: the sections page, and the links keep the
// filters.
func TestOverviewPages(t *testing.T) {
	_, _, p := paginate(45, "2", "rp", map[string][]string{"stack": {"Alpha"}})
	if p.From != 21 || p.To != 40 || p.Total != 45 || p.Prev != "/?stack=Alpha" || p.Next != "/?rp=3&stack=Alpha" {
		t.Fatalf("page 2: %+v", p)
	}
	lo, hi, p := paginate(45, "9", "rp", nil)
	if lo != 40 || hi != 45 || p.Next != "" || p.Prev != "/?rp=2" {
		t.Fatalf("past the end: %d %d %+v", lo, hi, p)
	}
	lo, hi, p = paginate(0, "x", "rp", nil)
	if lo != 0 || hi != 0 || p.Prev != "" || p.Next != "" {
		t.Fatalf("empty: %d %d %+v", lo, hi, p)
	}
}
