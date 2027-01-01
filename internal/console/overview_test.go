package console

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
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
	g.mcp = fakeToolsMCP(stackTools(prefix, now))
	return g
}

// stackTools are the MCP tools of stackFixture's gateway: Gitea, Jenkins
// and ArgoCD reads.
func stackTools(prefix string, now time.Time) map[string]func(map[string]any) any {
	repo := "yard/" + prefix + "-web"
	return map[string]func(map[string]any) any{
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
	}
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

	body := a.do("GET", "/workspaces", nil).Body.String()
	for _, want := range []string{
		"Needs attention", "yard/alpha-web", "yard/bravo-api", "yard/charlie-web",
		"A security scan stopped the deploy of yard/alpha-web on Alpha: 2 secrets, 3 high.",
		"alpha-wiki on Alpha needs your input to finish its setup.",
		"gitea.repo_create_file", "API key claude-laptop", "connected a workspace", "<small>Lead · ", // the name before the @, not the email
		// The charts: three stacks of one running app and one waiting for
		// setup; today each built two repositories, both stopped by a check.
		`aria-label="App health: 3 running, 0 setting up, 3 needs your input, of 6 apps."`,
		"<title>Today: 0 passed, 6 stopped by a check</title>",
		`<a class="see-all" href="/apps">See all apps</a>`, `<a class="see-all" href="/builds">See all builds</a>`,
		`<a class="see-all" href="/activity">See all activity</a>`, "Recent activity",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the overview does not show %q", want)
		}
	}
	// No number tiles and no long tables: those are on each workspace's pages.
	for _, gone := range []string{`class="stat"`, `class="stats"`, "<table>", `class="pager"`, "Add the readme", "<small>lead@example.test", "a stack", "server"} {
		if strings.Contains(body, gone) {
			t.Errorf("the overview still has %q", gone)
		}
	}
	if n := strings.Count(body, `<li><svg class="av av-`); n != overviewRecent {
		t.Errorf("recent activity has %d rows, want %d", n, overviewRecent)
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
	a.do("GET", "/workspaces", nil)
	if got := alpha.hits.Load() + bravo.hits.Load() + charlie.hits.Load(); got != hits {
		t.Fatalf("a fresh overview asked the gateways %d times", got-hits)
	}

	// Bravo turns slow and Charlie goes down; a minute on, the page does
	// not wait for them at all: it draws the stored reads and refreshes in
	// the background. Once that ends, the page has their last data and a
	// plain note, and its freshness version has moved.
	v0 := a.do("GET", overviewFreshURL, nil).Body.String()
	bravo.mu.Lock()
	bravo.slow = 5 * time.Second
	bravo.mu.Unlock()
	charlie.srv.Close()
	e.clock.Advance(time.Minute)
	start := time.Now()
	rec := a.do("GET", "/workspaces", nil)
	if took := time.Since(start); took > 200*time.Millisecond {
		t.Fatalf("the overview took %v with a slow stack", took)
	}
	if !strings.Contains(rec.Body.String(), "yard/bravo-web") {
		t.Error("the overview did not draw the stored reads while refreshing")
	}
	e.srv.waitOverview()
	if v1 := a.do("GET", overviewFreshURL, nil).Body.String(); v1 == v0 || !strings.Contains(v1, `"v":"`) {
		t.Errorf("the freshness version did not move with the refresh: %s then %s", v0, v1)
	}
	rec = a.do("GET", "/workspaces", nil)
	body = rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d", rec.Code)
	}
	// A stack that does not answer is ours to fix: it shows no status of
	// its own, only the data last read, and not why. No "Connected" pill.
	for _, want := range []string{
		"Showing data from 2026-12-04 09:00 UTC",
		"yard/charlie-web", "yard/bravo-web", "yard/alpha-web",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("with a slow and a down stack the overview does not show %q", want)
		}
	}
	for _, bad := range []string{"Couldn&#39;t reach", "Couldn't reach", "not reachable", ">Connected<"} {
		if strings.Contains(body, bad) {
			t.Errorf("with a slow and a down stack the overview says %q", bad)
		}
	}
	if c, err := e.store.OverviewCache(charlieID); err != nil || c.Problem == "" || c.ReadAt != now {
		t.Fatalf("Charlie's cache: %+v %v", c, err)
	}

	// Filters: by stack, then by repository.
	body = a.do("GET", "/?stack=Alpha", nil).Body.String()
	if !strings.Contains(body, "deploy of yard/alpha-web on Alpha") || strings.Contains(body, "on Bravo") || strings.Contains(body, "Couldn&#39;t reach Bravo") ||
		!strings.Contains(body, "<title>Today: 0 passed, 2 stopped by a check</title>") || !strings.Contains(body, "1 running, 0 setting up, 1 needs your input") {
		t.Error("the stack filter does not keep to Alpha")
	}
	body = a.do("GET", "/?repo=yard/alpha-api", nil).Body.String()
	// (yard/alpha-web is still a choice in the filter's list.)
	// Deploy health is for site admins only (TestTeamOverviewDeployRowsForSiteAdmins).
	if strings.Contains(body, "yard-alpha-api is degraded on Alpha.") || strings.Contains(body, "deploy of yard/alpha-web") || strings.Contains(body, "yard-alpha-web") ||
		!strings.Contains(body, "<title>Today: 0 passed, 1 stopped by a check</title>") ||
		// Apps belong to no repository: the ring still counts all of them.
		!strings.Contains(body, `aria-label="App health: 3 running, 0 setting up, 3 needs your input, of 6 apps."`) {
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
	// A site admin: the note on a stack that did not answer is theirs.
	e.addAccount("lead@example.test", "the lead's long password", true)
	a := e.browser("192.0.2.81")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	a.mustAddInstall("Old", old.URL(), gwKeyB)
	old.keyRefuse = `grant "observer" must look like <building block>:<scope>`

	body := a.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(body, "For site admins: Couldn&#39;t reach Old, so nothing from it is shown yet: its gateway is older than this console") {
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
	body = a.do("GET", "/workspaces", nil).Body.String()
	if len(g.overviewKeys) != 2 || !strings.Contains(body, "yard/alpha-web") || strings.Contains(body, "Couldn&#39;t reach Alpha") {
		t.Fatalf("the revoked key was not replaced: %d keys", len(g.overviewKeys))
	}
	if len(g.revoked) != 1 || g.revoked[0] != g.overviewKeys[0].Name {
		t.Fatalf("the old overview key was not revoked: %v", g.revoked)
	}
}

// Roles: everyone in the team sees the team's stacks, read-only, each
// linked to its pages; a contributor sees no AI call details and
// no team to-dos; another team sees nothing.
func TestOverviewRolesAndTeams(t *testing.T) {
	e := newInstallEnv(t)
	now := e.clock.Now()
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", now)
	e.addAccount("lead@example.test", "the lead's long password", false)
	admin := e.browser("192.0.2.90")
	admin.mustSignIn("lead@example.test", "the lead's long password")
	id := admin.mustAddInstall("Alpha", g.URL(), gwKeyA)
	in, err := e.store.Install(teamOf(t, e, mustAccount(t, e, "lead@example.test")), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetInstallBaseDomain(in.TeamID, id, "apps.acme.org", false); err != nil {
		t.Fatal(err)
	}
	dev, _ := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.91")
	con, _ := joinTeam(t, admin, "con@example.test", "contributor", "10", "192.0.2.92")
	outsider, _ := e.signedInBrowser("outsider@example.test", "192.0.2.93")

	adminBody := admin.do("GET", "/workspaces", nil).Body.String()
	devBody := dev.do("GET", "/workspaces", nil).Body.String()
	conBody := con.do("GET", "/workspaces", nil).Body.String()
	for who, body := range map[string]string{"admin": adminBody, "developer": devBody, "contributor": conBody} {
		if !strings.Contains(body, "yard/alpha-web") || !strings.Contains(body, "alpha-wiki on Alpha needs your input to finish its setup.") {
			t.Errorf("the %s does not see the team's stack", who)
		}
		if strings.Contains(body, "<form") && strings.Contains(body, `method="post" action="/installs/`) {
			t.Errorf("the %s's overview has a form that changes a stack", who)
		}
	}
	// The stack is the team's: every member's overview links its pages.
	for who, body := range map[string]string{"admin": adminBody, "developer": devBody, "contributor": conBody} {
		if !strings.Contains(body, `href="/installs/`+id+`"`) {
			t.Errorf("the %s's overview does not link the team's stack", who)
		}
	}
	// Team to-dos, for admins only: contributors ending soon and base
	// domains not checked yet.
	if !strings.Contains(adminBody, "con@example.test&#39;s access ends") || strings.Contains(devBody, "access ends") || strings.Contains(conBody, "access ends") {
		t.Error("the contributor's end date is not an admin-only to-do")
	}
	if !strings.Contains(adminBody, "apps.acme.org on Alpha is not checked yet") || strings.Contains(devBody, "apps.acme.org") || strings.Contains(conBody, "apps.acme.org") {
		t.Error("the unchecked base domain is not for admins only")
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
	if !strings.Contains(adminBody, `<span class="sub">yard/alpha-web</span>`) || !strings.Contains(adminBody, "API key claude-laptop") {
		t.Error("the admin does not see what the AI call touched, or its key")
	}
	if strings.Contains(conBody, `<span class="sub">yard/alpha-web</span>`) || strings.Contains(conBody, "claude-laptop") || !strings.Contains(conBody, "a teammate&#39;s API key") {
		t.Error("the contributor sees the AI call's target or key")
	}
	// People: a contributor sees only their own actions, and no admin's.
	if !strings.Contains(adminBody, "invited someone to the team") || !strings.Contains(adminBody, "<small>Lead · ") {
		t.Error("the admin does not see the team's activity")
	}
	if strings.Contains(conBody, "invited someone") || strings.Contains(conBody, "connected a workspace") || strings.Contains(conBody, "dev@example.test") {
		t.Error("the contributor sees a teammate's activity or email")
	}
	if !strings.Contains(conBody, "You can look at all of it") {
		t.Error("the contributor is not told the overview is read-only for them")
	}
	// Another team sees nothing of it, and does not reach the gateway.
	hits := g.hits.Load()
	body := outsider.do("GET", "/workspaces", nil).Body.String()
	if strings.Contains(body, "alpha") || strings.Contains(body, "Alpha") || strings.Contains(body, "lead@example.test") || g.hits.Load() != hits {
		t.Error("another team sees the stack")
	}
	// A contributor whose access ended is refused the page.
	e.clock.Advance(11 * 24 * time.Hour)
	con.signIn("con@example.test", "a long test password")
	if rec := con.do("GET", "/workspaces", nil); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "alpha") {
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

// The build chart counts every finished run of the last 14 days: a run a
// scan blocked counts as failed, a scan with no run counts on its own
// unless it did not finish, and stopped, running or older runs do not count.
func TestDailyBuilds(t *testing.T) {
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	runs := []buildRun{
		{Repo: "yard/web", Commit: "aaaaaaaa", At: now.Add(-time.Hour)},
		{Repo: "yard/web", Commit: "bbbbbbbb", At: now.Add(-2 * time.Hour)},
		{Repo: "yard/web", Commit: "cccccccc", At: now.Add(-26 * time.Hour), Failed: true},
		{Repo: "yard/api", Commit: "dddddddd", At: now.AddDate(0, 0, -13).Add(-8 * time.Hour)}, // 13 days ago, 01:00
		{Repo: "yard/api", Commit: "eeeeeeee", At: now.AddDate(0, 0, -14)},                     // too old
	}
	scans := []gateway.Scan{
		{Repo: "yard/web", Commit: strings.Repeat("A", 40), Blocking: true, ReceivedAt: now.Add(-time.Hour)},
		{Repo: "yard/api", Commit: strings.Repeat("f", 40), Verdict: "clean", ReceivedAt: now.Add(-3 * time.Hour)},
		{Repo: "yard/api", Commit: strings.Repeat("9", 40), Verdict: "error", ReceivedAt: now.Add(-3 * time.Hour)},
	}
	got := dailyBuilds(runs, scans, now)
	want := []snapDay{
		{Day: "2026-11-21", Repo: "yard/api", Passed: 1},
		{Day: "2026-12-03", Repo: "yard/web", Failed: 1},
		{Day: "2026-12-04", Repo: "yard/api", Passed: 1},
		{Day: "2026-12-04", Repo: "yard/web", Passed: 1, Failed: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("day %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	days := lastDays(map[string][2]int{"2026-11-21": {1, 0}, "2026-12-04": {2, 2}}, now)
	if len(days) != 14 || days[0].Label != "Nov 21" || days[0].Passed != 1 || days[13].Label != "Today" || days[13].Failed != 2 {
		t.Errorf("last days: %+v", days)
	}
}

// A team with no apps and no builds gets a sentence in place of each
// chart: no drawing, no NaN.
func TestOverviewChartsEmpty(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, "a0000000000000000000000000000001")
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.82")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	rec := a.do("GET", "/workspaces", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d", rec.Code)
	}
	for _, want := range []string{"No apps yet.", "No builds in the last 14 days.", "Nothing needs your attention right now.", "App health", "Builds and deploys"} {
		if !strings.Contains(body, want) {
			t.Errorf("the empty overview lacks %q", want)
		}
	}
	for _, never := range []string{`class="donut"`, `class="bars"`, "NaN", "Inf", `class="bell-dot"`} {
		if strings.Contains(body, never) {
			t.Errorf("the empty overview has %q", never)
		}
	}
}

// The bell lights on every signed-in page when the team's overview has
// something to look at, from the stored reads: those pages never ask a
// gateway for it.
func TestBellOnEveryPage(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", e.clock.Now())
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.83")
	a.mustSignIn("lead@example.test", "the lead's long password")
	id := a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	dev, _ := joinTeam(t, a, "dev@example.test", "developer", "", "192.0.2.84")
	const dot = `class="bell-dot"`
	// Nothing read yet: no dot.
	if body := a.do("GET", "/credentials", nil).Body.String(); strings.Contains(body, dot) {
		t.Error("the bell lights before anything was read")
	}
	a.do("GET", "/workspaces", nil) // reads the stack: a blocked build, a degraded deploy
	hits := g.hits.Load()
	for _, p := range []string{"/credentials", "/account", "/marketplace", "/search?q=alpha"} {
		if body := a.do("GET", p, nil).Body.String(); !strings.Contains(body, dot) {
			t.Errorf("%s: the bell does not light", p)
		}
	}
	if body := dev.do("GET", "/credentials", nil).Body.String(); !strings.Contains(body, dot) {
		t.Error("a teammate's bell does not light for the team's stack")
	}
	// A filter that hides the trouble does not put the bell out.
	if body := a.do("GET", "/workspaces?repo=nothing", nil).Body.String(); !strings.Contains(body, dot) {
		t.Error("the bell went out under a filter")
	}
	if g.hits.Load() != hits {
		// Only the overview itself may read, and it is still fresh.
		t.Errorf("pages asked the gateway %d times for the bell", g.hits.Load()-hits)
	}
	// A workspace's own page (which reads its apps itself) lights it too.
	if body := a.do("GET", "/installs/"+id+"/apps", nil).Body.String(); !strings.Contains(body, dot) {
		t.Error("the workspace's apps page does not light the bell")
	}
}

// The bell's answer is kept for a minute per team, so two pages in a row
// read the stored snapshots once; reading the team's overview again
// forgets it.
func TestBellIsCachedUntilTheOverviewRefreshes(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", e.clock.Now())
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.85")
	a.mustSignIn("lead@example.test", "the lead's long password")
	a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	const dot = `class="bell-dot"`
	a.do("GET", "/workspaces", nil) // reads the stack: a blocked build, a degraded deploy
	if body := a.do("GET", "/credentials", nil).Body.String(); !strings.Contains(body, dot) {
		t.Fatal("the bell does not light")
	}
	// The stored read turns calm. A page within the minute does not read
	// it again: the bell stays as it was.
	if _, err := e.store.db.Exec(`UPDATE overview_cache SET body = '{}'`); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(10 * time.Second)
	if body := a.do("GET", "/account", nil).Body.String(); !strings.Contains(body, dot) {
		t.Error("the second page read the snapshots again")
	}
	// The overview refreshes the team (its stack is still fresh, so no
	// gateway is asked): the next page reads the calm read.
	e.clock.Advance(overviewRefreshGap)
	a.do("GET", "/workspaces", nil)
	if body := a.do("GET", "/account", nil).Body.String(); strings.Contains(body, dot) {
		t.Error("the bell kept its answer after the team's overview refreshed")
	}
}

// The bell's cache is safe for pages drawn at once.
func TestBellCacheConcurrent(t *testing.T) {
	var c bellCache
	now := time.Unix(1e9, 0)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 200 {
				c.put(int64(i%3), RoleDeveloper, j%2 == 0, now, c.generation(int64(i%3)))
				c.get(int64(i%3), RoleDeveloper, now)
				if j%50 == 0 {
					c.forget(int64(i % 3))
				}
			}
		}()
	}
	wg.Wait()
	c.put(1, RoleAdmin, true, now, c.generation(1))
	if on, ok := c.get(1, RoleAdmin, now.Add(bellFor-time.Second)); !ok || !on {
		t.Error("the bell's answer was not kept within its minute")
	}
	if _, ok := c.get(1, RoleAdmin, now.Add(bellFor)); ok {
		t.Error("the bell's answer was kept past its minute")
	}
}

// An answer worked out from reads that a refresh overtook is not kept: put
// stores only when the team's generation is still the one taken before
// the reads.
func TestBellCacheDropsAnswersFromBeforeAForget(t *testing.T) {
	var c bellCache
	now := time.Unix(1e9, 0)
	gen := c.generation(1)
	c.forget(1) // a refresh ends while the page reads the old snapshots
	c.put(1, RoleAdmin, true, now, gen)
	if _, ok := c.get(1, RoleAdmin, now); ok {
		t.Error("an answer from before the team's refresh was kept")
	}
	gen = c.generation(1)
	c.forget(0) // an install's overview is dropped
	c.put(1, RoleAdmin, true, now, gen)
	if _, ok := c.get(1, RoleAdmin, now); ok {
		t.Error("an answer from before an overview was dropped was kept")
	}
	gen = c.generation(1)
	c.forget(2) // another team's refresh does not matter
	c.put(1, RoleAdmin, true, now, gen)
	if on, ok := c.get(1, RoleAdmin, now); !ok || !on {
		t.Error("an answer with the current generation was not kept")
	}
}

// A workspace never read before holds the page back at most
// overviewFirstWait, then the page draws without it; the refresh goes on
// and stores what it got.
func TestOverviewWaitsBrieflyForANewWorkspace(t *testing.T) {
	e := newInstallEnv(t)
	e.srv.overviewTimeout = 4 * time.Second
	g := stackFixture(t, gwKeyA, "a0000000000000000000000000000001", "alpha", e.clock.Now())
	e.addAccount("lead@example.test", "the lead's long password", false)
	a := e.browser("192.0.2.86")
	a.mustSignIn("lead@example.test", "the lead's long password")
	id := a.mustAddInstall("Alpha", g.URL(), gwKeyA)
	g.mu.Lock()
	g.slow = overviewFirstWait + time.Second
	g.mu.Unlock()
	start := time.Now()
	body := a.do("GET", "/workspaces", nil).Body.String()
	if took := time.Since(start); took > overviewFirstWait+500*time.Millisecond {
		t.Fatalf("the overview waited %v for a new workspace", took)
	}
	if !strings.Contains(body, "Nothing read from it yet") || !strings.Contains(body, `data-fresh="`+overviewFreshURL+`"`) {
		t.Error("the overview does not say the new workspace is not read yet, or has no freshness line")
	}
	// The refresh went on after the page was drawn, and its answer (here
	// a read too slow for the time limit) is stored for the next look.
	e.srv.waitOverview()
	if c, err := e.store.OverviewCache(id); err != nil || c.TriedAt.IsZero() {
		t.Errorf("the refresh stored nothing after the page was drawn: %+v %v", c, err)
	}
}
