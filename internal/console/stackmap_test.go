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
	if n := nodes["Gateway"]; n.Tools != 14 || n.State != "online" {
		t.Errorf("gateway %+v", n)
	}
	if n := nodes["plane"]; n.State != "installing" {
		t.Errorf("plane is %q", n.State)
	}
	if n := nodes["Registry"]; n.Public || n.State != "running" {
		t.Errorf("registry %+v", n)
	}
	if n := nodes["chat"]; !n.Public || len(n.Addresses) != 1 || n.Addresses[0] != "chat (on your stack's address)" || n.Creds[0] != "Team OpenAI (OpenAI API key)" {
		t.Errorf("chat %+v", n)
	}
	if n := nodes["status"]; n.State != "installing" || len(n.Addresses) != 1 || n.Addresses[0] != "status (once it runs)" {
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
		if n.Name == "chat" && n.State != "needs setup" || n.Name == "PostgreSQL" && n.State != "waiting" {
			t.Errorf("%s is %q", n.Name, n.State)
		}
	}
}

func TestAddressNameDropsIPs(t *testing.T) {
	for host, want := range map[string]string{
		"chat.example.com":            "chat.example.com",
		"chat.203-0-113-7.sslip.io":   "chat (on your stack's address)",
		"chat.203.0.113.7.nip.io":     "chat (on your stack's address)",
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
		`<svg class="map"`, `role="img"`, `aria-label="Map of stack Boss box`,
		`href="/installs/` + f.adminIn + `/map" aria-current="page">Stack map</a>`,
		"Your AI connects here", "Gitea", "Jenkins", "ArgoCD", "Registry", "PostgreSQL", "chat",
		"Team OpenAI (OpenAI API key)", "chat (on your stack&#39;s address)", "5 tools", "webhook", "repository", "images",
		`class="map-edge map-edge-dep"`, `class="map-edge map-edge-tools"`, "running",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the map lacks %q", want)
		}
	}
	// CSP: no scripts, no inline styles, no event handlers, nothing from
	// another origin.
	low := strings.ToLower(body)
	if strings.Contains(low, "<script") || strings.Contains(low, " style=") || strings.Contains(low, "<style") ||
		regexp.MustCompile(`\son[a-z]+=`).MatchString(low) || regexp.MustCompile(`(src|href)="(https?:)?//`).MatchString(low) {
		t.Error("the map page has a script, an inline style, a handler or an outside resource")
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
	if rec := f.admin.do("GET", "/map", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Stack map") {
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
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "not reachable") || strings.Contains(rec.Body.String(), "127.0.0.1") {
		t.Fatalf("unreachable map: %d", rec.Code)
	}
}
