package console

import (
	"math/rand"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func toolsNamed(bundle string, n int) []gateway.Tool {
	var out []gateway.Tool
	for i := range n {
		out = append(out, gateway.Tool{Name: bundle + ".tool_" + string(rune('a'+i))})
	}
	return out
}

// mapFixture is a stack with the four platform tools, the gateway's app
// tools, an app with a dependency and one without.
func mapFixture() mapInput {
	t0 := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	return mapInput{
		Stack: "Prod", Reached: true, BundlesRead: true, AppsRead: true, ScansRead: true,
		Bundles: []gateway.Bundle{
			{Name: "gitea", Tools: toolsNamed("gitea", 5)},
			{Name: "jenkins", Tools: toolsNamed("jenkins", 3)},
			{Name: "argocd", Tools: toolsNamed("argocd", 2)},
			{Name: "registry"},
			{Name: "apps", Tools: toolsNamed("apps", 4)},
		},
		Requests: []gateway.InstallRequest{
			{Kind: "bundle", Bundle: "gitea", Action: "add", State: "done", CreatedAt: t0},
			{Kind: "bundle", Bundle: "plane", Action: "add", State: "running", CreatedAt: t0.Add(time.Minute)},
		},
		Apps: []mapAppIn{
			{App: gateway.App{ID: strings.Repeat("a", 32), Name: "chat", Recipe: "open-webui", State: "running",
				Hosts: []string{"chat.203-0-113-7.sslip.io"}}, Title: "Open WebUI", Public: true,
				Deps: []mapDepIn{{As: "db", Title: "PostgreSQL"}}, Creds: []string{"Team OpenAI (OpenAI API key)"}},
			{App: gateway.App{ID: strings.Repeat("b", 32), Name: "status", Recipe: "uptime-kuma", State: "installing"}, Title: "Uptime Kuma",
				Public: true, Prefixes: []string{"status"}, NeedsSetup: false},
		},
		Scans:    []gateway.Scan{{Repo: "team/site", Verdict: "clean", ReceivedAt: t0}},
		Platform: map[string]platformInfo{"gitea": {Public: true, Hosts: []string{"gitea"}}, "registry": {}},
	}
}

func TestStackMapLayoutIsDeterministic(t *testing.T) {
	want := buildStackMap(mapFixture())
	if again := buildStackMap(mapFixture()); !reflect.DeepEqual(want, again) {
		t.Fatal("the same input gave two maps")
	}
	rng := rand.New(rand.NewSource(7))
	for range 20 {
		in := mapFixture()
		rng.Shuffle(len(in.Bundles), func(i, j int) { in.Bundles[i], in.Bundles[j] = in.Bundles[j], in.Bundles[i] })
		rng.Shuffle(len(in.Apps), func(i, j int) { in.Apps[i], in.Apps[j] = in.Apps[j], in.Apps[i] })
		rng.Shuffle(len(in.Requests), func(i, j int) { in.Requests[i], in.Requests[j] = in.Requests[j], in.Requests[i] })
		if got := buildStackMap(in); !reflect.DeepEqual(want, got) {
			t.Fatal("the gateway's order changed the map")
		}
	}
	// Rows: gateway, platform, apps, dependencies; nothing overlaps.
	y := map[string]int{}
	for _, n := range want.Nodes {
		if prev, ok := y[n.Kind]; ok && prev != n.Y {
			t.Errorf("%s boxes on two lines", n.Kind)
		}
		y[n.Kind] = n.Y
		if n.X < 0 || n.Y < 0 || n.Right > want.W || n.Bottom > want.H {
			t.Errorf("%s is outside the drawing", n.Name)
		}
		for _, o := range want.Nodes {
			if o != n && n.X < o.Right && o.X < n.Right && n.Y < o.Bottom && o.Y < n.Bottom {
				t.Errorf("%s overlaps %s", n.Name, o.Name)
			}
		}
	}
	if !(y["gateway"] < y["platform"] && y["platform"] < y["app"] && y["app"] < y["dep"]) {
		t.Fatalf("rows out of order: %v", y)
	}
	var order []string
	for _, n := range want.Nodes {
		if n.Kind == "platform" {
			order = append(order, n.Name)
		}
	}
	if strings.Join(order, ",") != "Registry,Jenkins,Gitea,ArgoCD,plane" {
		t.Fatalf("platform order %v", order)
	}
}

func TestStackMapEdgesFromGatewayData(t *testing.T) {
	m := buildStackMap(mapFixture())
	key := map[string]string{}
	nodes := map[string]*mapNode{}
	for _, n := range m.Nodes {
		key[n.Key] = n.Name
		nodes[n.Name] = n
	}
	var got []string
	for _, e := range m.Edges {
		got = append(got, key[e.From]+" -> "+key[e.To]+" ["+e.Kind+": "+e.Label+"]")
		if e.Path == "" || !regexp.MustCompile(`^[MLCQ0-9 ,-]+$`).MatchString(e.Path) {
			t.Errorf("edge %s -> %s path %q", e.From, e.To, e.Path)
		}
	}
	want := []string{
		"chat -> PostgreSQL [dep: db]",
		"Jenkins -> Gitea [flow: webhook]",
		"Jenkins -> Registry [flow: images]",
		"ArgoCD -> Gitea [flow: repository]",
		"Gateway -> chat [manage: 4 app tools]",
		"Gateway -> status [manage: ]",
		"Gateway -> Jenkins [tools: 3 tools]",
		"Gateway -> Gitea [tools: 5 tools]",
		"Gateway -> ArgoCD [tools: 2 tools]",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("edges\n got %q\nwant %q", got, want)
	}
	if n := nodes["Gateway"]; n.Tools != 14 || n.State != "" {
		t.Errorf("gateway %+v", n)
	}
	if n := nodes["plane"]; n.State != "Setting up" {
		t.Errorf("plane is %q", n.State)
	}
	if n := nodes["Registry"]; n.Public || n.State != "Running" {
		t.Errorf("registry %+v", n)
	}
	if n := nodes["chat"]; !n.Public || len(n.Addresses) != 1 || n.Addresses[0] != "chat (on your workspace's address)" || n.Creds[0] != "Team OpenAI (OpenAI API key)" {
		t.Errorf("chat %+v", n)
	}
	if n := nodes["status"]; n.State != "Setting up" || len(n.Addresses) != 1 || n.Addresses[0] != "status (once it runs)" {
		t.Errorf("status %+v", n)
	}
	if n := nodes["Jenkins"]; !strings.Contains(n.Scan, "1 repository scanned") || !strings.Contains(n.Scan, "clean") {
		t.Errorf("jenkins scan %q", n.Scan)
	}
	// An app that waits for a credential says so, and so does what it brings.
	in := mapFixture()
	in.Apps[0].NeedsSetup = true
	m = buildStackMap(in)
	for _, n := range m.Nodes {
		if n.Name == "chat" && n.State != "Needs your input" || n.Name == "PostgreSQL" && n.State != "Waiting" {
			t.Errorf("%s is %q", n.Name, n.State)
		}
	}
}

func TestAddressNameDropsIPs(t *testing.T) {
	for host, want := range map[string]string{
		"chat.example.com":            "chat.example.com",
		"chat.203-0-113-7.sslip.io":   "chat (on your workspace's address)",
		"chat.203.0.113.7.nip.io":     "chat (on your workspace's address)",
		"203-0-113-7.sslip.io":        "",
		"not a host":                  "",
		"app.2001-db8--1.example.com": "app.2001-db8--1.example.com",
	} {
		if got := addressName(host); got != want {
			t.Errorf("addressName(%q) = %q, want %q", host, got, want)
		}
	}
}

// ipInText finds an IPv4 address with dots or dashes.
var ipInText = regexp.MustCompile(`\b\d{1,3}[.-]\d{1,3}[.-]\d{1,3}[.-]\d{1,3}\b`)

func TestStackMapPage(t *testing.T) {
	f := newAppTeam(t)
	g := f.g
	g.bundles = []gateway.Bundle{
		{Name: "gitea", Revision: 3, Tools: toolsNamed("gitea", 5)},
		{Name: "jenkins", Revision: 3, Tools: toolsNamed("jenkins", 3)},
		{Name: "argocd", Revision: 2, Tools: toolsNamed("argocd", 2)},
		{Name: "registry", Revision: 3},
		{Name: "apps", Tools: toolsNamed("apps", 4)},
	}
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("M"))
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g.mu.Lock()
	g.apps[0].State = "running"
	g.apps[0].Hosts = []string{"chat.203-0-113-7.sslip.io"}
	g.mu.Unlock()

	rec := f.admin.do("GET", "/installs/"+f.adminIn+"/map", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("map: %d %s", rec.Code, body)
	}
	for _, want := range []string{
		`<svg class="map"`, `role="img"`, `aria-label="Map of workspace Boss box`,
		`href="/installs/` + f.adminIn + `/map" aria-current="page">`,
		"Your AI connects here", "Gitea", "Jenkins", "ArgoCD", "Registry", "PostgreSQL", "chat",
		"Team OpenAI (OpenAI API key)", "chat (on your workspace&#39;s address)", "5 tools", "webhook", "repository", "images",
		`class="map-edge map-edge-dep"`, `class="map-edge map-edge-tools"`, "Running",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the map lacks %q", want)
		}
	}
	// CSP: no scripts, no inline styles, no event handlers, nothing from
	// another origin. The one link out allowed is the profile menu's Docs.
	low := strings.ToLower(withoutDocsLink(body))
	if strings.Contains(low, "<script") || strings.Contains(low, " style=") || strings.Contains(low, "<style") ||
		regexp.MustCompile(`\son[a-z]+=`).MatchString(low) || regexp.MustCompile(`(src|href)="(https?:)?//`).MatchString(low) {
		t.Error("the map page has a script, an inline style, a handler or an outside link")
	}
	// No ids and no addresses.
	for _, secret := range []string{gwInstallID, appID, credID, "127.0.0.1", g.URL(), "203-0-113-7", "203.0.113.7"} {
		if strings.Contains(body, secret) {
			t.Errorf("the map page shows %q", secret)
		}
	}
	if m := ipInText.FindString(body); m != "" {
		t.Errorf("the map page shows an address: %q", m)
	}
	// The visible text has no install row id either (only links carry it).
	text := regexp.MustCompile(`<[^>]*>`).ReplaceAllString(body, " ")
	if strings.Contains(text, f.adminIn) {
		t.Error("the map's text shows the install's id")
	}

	// The sidebar's hub reaches the map too.
	if rec := f.admin.do("GET", "/map", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<h1>Map</h1>") {
		t.Fatalf("hub: %d", rec.Code)
	}
	// Another member of the team, through the same connection, sees the
	// same labels.
	rec = f.dev.do("GET", "/installs/"+f.devIn+"/map", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Team OpenAI") {
		t.Fatalf("dev map: %d", rec.Code)
	}
}

func TestStackMapUnreachableGateway(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	e.addAccount("solo@example.test", "a long test password", false)
	b := e.browser("192.0.2.120")
	b.mustSignIn("solo@example.test", "a long test password")
	id := b.mustAddInstall("Solo", g.URL(), gwKeyA)
	g.srv.Close()
	rec := b.do("GET", "/installs/"+id+"/map", nil)
	// Ours to fix: the gateway shows no state of its own, never down.
	if body := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(body, "Gateway ·") || strings.Contains(body, "not reachable") ||
		strings.Contains(body, "127.0.0.1") {
		t.Fatalf("unreachable map: %d", rec.Code)
	}
}

// Each box's tooltip lists every AI tool the part gives, grouped by scope in
// a fixed order, and the list says the same.
func TestStackMapToolsByScope(t *testing.T) {
	in := mapFixture()
	in.Bundles[0] = gateway.Bundle{Name: "gitea", Tools: []gateway.Tool{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}},
		Scopes: map[string][]string{"write": {"c", "ghost"}, "read": {"a", "b"}, "issues": {"d"}, "admin": {"ghost"}}}
	in.Bundles[4] = gateway.Bundle{Name: "apps", Tools: []gateway.Tool{{Name: "apps.list"}, {Name: "apps.install"}}, Scopes: map[string][]string{"read": {"apps.list"}, "deploy": {"apps.install"}}}
	m := buildStackMap(in)
	nodes := map[string]*mapNode{}
	for _, n := range m.Nodes {
		nodes[n.Name] = n
	}
	if got, want := nodes["Gitea"].TitleText, "Gitea · Running\nRead: a, b\nWrite: c\nIssues: d"; got != want {
		t.Errorf("gitea tooltip %q, want %q", got, want)
	}
	if n := nodes["Gitea"]; n.Tools != 4 || n.ToolsSummary != "Show the 4 tools" {
		t.Errorf("a tool only a scope names was counted: %d %q", n.Tools, n.ToolsSummary)
	}
	if got := nodes["Gitea"].ToolGroups; len(got) != 3 || got[0].Label != "Read" || strings.Join(got[0].Names, ",") != "a,b" {
		t.Errorf("gitea groups %+v", got)
	}
	if got, want := nodes["Gateway"].TitleText, "Gateway\nRead: apps.list\nDeploy: apps.install"; got != want {
		t.Errorf("gateway tooltip %q, want %q", got, want)
	}
	if got, want := nodes["Registry"].TitleText, "Registry · Running\nNo AI tools of its own."; got != want {
		t.Errorf("registry tooltip %q, want %q", got, want)
	}
	if nodes["PostgreSQL"].ToolsUnknown {
		t.Error("a service's tools are never unknown")
	}
	if got, want := nodes["PostgreSQL"].TitleText, "PostgreSQL · Running\nNo AI tools of its own."; got != want {
		t.Errorf("dependency tooltip %q, want %q", got, want)
	}
	// A bundle with tools and no scopes still lists them all.
	if got, want := nodes["Jenkins"].TitleText, "Jenkins · Running\nTools: jenkins.tool_a, jenkins.tool_b, jenkins.tool_c"; got != want {
		t.Errorf("jenkins tooltip %q, want %q", got, want)
	}
}

// Removed apps, and apps being removed, are simply gone from the map:
// neither drawn, listed nor counted, and no note says so.
func TestStackMapLeavesOutRemovedApps(t *testing.T) {
	in := mapFixture()
	before := 0
	for _, n := range buildStackMap(in).Nodes {
		if n.Kind == "app" {
			before++
		}
	}
	in.Apps = append(in.Apps,
		mapAppIn{App: gateway.App{ID: strings.Repeat("c", 32), Name: "gone", State: "removed"}, Title: "Old"},
		mapAppIn{App: gateway.App{ID: strings.Repeat("d", 32), Name: "going", State: "removing"}, Title: "Old"})
	m := buildStackMap(in)
	after := 0
	for _, n := range m.Nodes {
		if n.Name == "gone" || n.Name == "going" {
			t.Fatalf("a removed app is on the map: %s", n.Name)
		}
		if n.Kind == "app" {
			after++
		}
	}
	if after != before {
		t.Errorf("app nodes %d with removed apps, %d without", after, before)
	}
	if strings.Contains(m.Label, "gone") || strings.Contains(m.Label, "removed") {
		t.Errorf("the map's label mentions removed apps: %q", m.Label)
	}
}

// A stack with a domain of its own shows the full address of every tool and
// app; removed apps are left out, with no note.
func TestStackMapShowsAddressesOnDomainStack(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.bundles = toolBundles()
	for i, b := range g.bundles {
		for _, names := range b.Scopes {
			for _, n := range names {
				g.bundles[i].Tools = append(g.bundles[i].Tools, gateway.Tool{Name: n})
			}
		}
	}
	g.apps = []gateway.App{
		{ID: strings.Repeat("1", 32), Name: "status", Recipe: "uptime-kuma", State: "running", Hosts: []string{"status.example.com", "status.203.0.113.7.sslip.io"}},
		{ID: strings.Repeat("2", 32), Name: "oldwiki", Recipe: "uptime-kuma", State: "removed", Hosts: []string{"oldwiki.example.com"}},
	}
	acct := e.addAccount("addr@example.test", "a long test password", false)
	id := strings.Repeat("c", 32)
	domainInstall(t, e, acct, id, g, gwKeyA)
	b := e.browser("192.0.2.160")
	b.mustSignIn("addr@example.test", "a long test password")
	rec := b.do("GET", "/installs/"+id+"/map", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("map: %d", rec.Code)
	}
	for _, want := range []string{
		`href="https://gitea.example.com" rel="noreferrer">https://gitea.example.com</a>`,
		`href="https://status.example.com" rel="noreferrer">https://status.example.com</a>`,
		"Gitea · Running\nRead: gitea.org_list_repos, gitea.repo_get_all_commits\nWrite: gitea.repo_create_file",
		"Show the 3 tools", "gitea.repo_create_file", "argocd.app_sync", "jenkins.build_start",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the map lacks %q", want)
		}
	}
	for _, bad := range []string{"oldwiki", "203.0.113.7", "sslip.io", "made from its server", "removed app"} {
		if strings.Contains(body, bad) {
			t.Errorf("the map shows %q", bad)
		}
	}
}

// A stack without a domain of its own shows no addresses, and no note
// about domains either.
func TestStackMapOnIPStackHintsAtDomain(t *testing.T) {
	e := newInstallEnv(t)
	g := stackFixture(t, gwKeyA, gwInstallID, "alpha", e.clock.Now())
	acct := e.addAccount("iphint@example.test", "a long test password", false)
	id := strings.Repeat("f", 32)
	domainInstallAt(t, e, acct, id, "yard.127.0.0.1.sslip.io", g, gwKeyA)
	b := e.browser("192.0.2.161")
	b.mustSignIn("iphint@example.test", "a long test password")
	rec := b.do("GET", "/installs/"+id+"/map", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("map: %d", rec.Code)
	}
	if strings.Contains(body, "domain of its own") {
		t.Error("the map nags about a domain")
	}
	for _, want := range []string{
		`href="/installs/` + id + `/open/gitea" rel="noreferrer">Open Gitea</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the map lacks %q", want)
		}
	}
	// The page links nowhere outside but Docs, and its own content not to
	// the settings (the profile menu has Workspace settings).
	content := body[strings.Index(body, `<main`):]
	for _, bad := range []string{"127.0.0.1", "sslip.io", "203.0.113.7"} {
		if strings.Contains(body, bad) {
			t.Errorf("the map shows %q", bad)
		}
	}
	if strings.Contains(withoutDocsLink(body), `href="https://`) {
		t.Error("the map links outside the console")
	}
	if strings.Contains(content, `/edit">`) {
		t.Error("the map's content links to the settings")
	}
}

// docsLink is the profile menu's link to the docs, the one outside link
// every signed-in page has.
const docsLink = `href="https://github.com/hatch-work/hatchyard/tree/main/docs"`

// withoutDocsLink is body with the Docs link taken out, so a check for
// outside links finds any other.
func withoutDocsLink(body string) string {
	return strings.ReplaceAll(body, docsLink, "")
}
