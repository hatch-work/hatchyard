package console

import (
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// noIPWorkspace is a site admin with a workspace whose gateway address is
// made from its server's IP (yard.127.0.0.1.sslip.io, pinned to the fake
// gateway), holding three running or setting-up apps and two removed ones.
func noIPWorkspace(t *testing.T) (*testEnv, *browser, *fakeGateway, string, string) {
	t.Helper()
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.bundles = toolBundles()
	running := strings.Repeat("1", 32)
	g.apps = []gateway.App{
		{ID: running, Name: "status", Recipe: "uptime-kuma", State: "running", Placed: true, Hosts: []string{"status.127.0.0.1.sslip.io"}},
		{ID: strings.Repeat("2", 32), Name: "wiki", Recipe: "uptime-kuma", State: "installing"},
		{ID: strings.Repeat("3", 32), Name: "board", Recipe: "uptime-kuma", State: "failed"},
		{ID: strings.Repeat("4", 32), Name: "oldchat", Recipe: "uptime-kuma", State: "removed", Hosts: []string{"oldchat.example.test"}},
		{ID: strings.Repeat("5", 32), Name: "goingaway", Recipe: "uptime-kuma", State: "removing"},
	}
	acct := e.addAccount("owner@example.test", "a long test password", true)
	id := strings.Repeat("e", 32)
	domainInstallAt(t, e, acct, id, "yard.127.0.0.1.sslip.io", g, gwKeyA)
	b := e.browser("192.0.2.170")
	b.mustSignIn("owner@example.test", "a long test password")
	return e, b, g, id, running
}

func showsIPAddress(body string) bool {
	return strings.Contains(body, "127.0.0.1") || strings.Contains(body, "127-0-0-1") || strings.Contains(body, "sslip.io") || strings.Contains(body, "nip.io")
}

const (
	calmLine  = "The MCP address is being set up. It will appear here shortly."
	adminLine = "Admin: this workspace still uses its temporary address; it is being moved to its own name."
)

// A site admin on a workspace whose address is made from its IP sees no
// IP-based string anywhere: not on Connect your AI, a new key's page, the
// workspace page, an app's page or the map. Where the MCP address would be,
// they read the calm line and one line on what is happening; no nag about
// domains, and no Online pill.
func TestSiteAdminSeesNoIPBasedAddress(t *testing.T) {
	_, b, _, id, running := noIPWorkspace(t)
	base := "/installs/" + id
	for _, p := range []string{base, base + "/keys", base + "/apps", base + "/apps/" + running, base + "/apps?view=fit", base + "/edit", "/workspaces"} {
		rec := b.do("GET", p, nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
		}
		if showsIPAddress(body) {
			t.Errorf("%s shows an IP-based address to a site admin", p)
		}
		for _, bad := range []string{"Add your own domain", "doesn't have its own web address", "domain of its own", "No domain yet",
			`<span class="pill pill-ok">Online</span>`, "Status unknown", "removed app", "oldchat", "goingaway", "/mcp"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s shows %q", p, bad)
			}
		}
	}
	keys := b.do("GET", base+"/keys", nil).Body.String()
	if !strings.Contains(keys, calmLine) || !strings.Contains(keys, adminLine) || strings.Contains(keys, "claude mcp add") {
		t.Errorf("Connect your AI lacks the calm line or the admin line, or shows a command:\n%s", keys)
	}
	rec := b.do("POST", base+"/keys", url.Values{"csrf": {b.csrf(base + "/keys")}, "name": {"laptop"}, "grant": {"gitea:read"}})
	made := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(made, "Your new key") {
		t.Fatalf("make a key: %d\n%s", rec.Code, made)
	}
	if showsIPAddress(made) || strings.Contains(made, "/mcp") || strings.Contains(made, "claude mcp add") || !strings.Contains(made, calmLine) || !strings.Contains(made, adminLine) {
		t.Errorf("the new key's page shows the address or lacks the calm lines:\n%s", made)
	}
}

// A team member who is not a site admin gets the calm line, never the
// admin line.
func TestMemberGetsOnlyTheCalmLine(t *testing.T) {
	e, _, g, _, _ := noIPWorkspace(t)
	acct := e.addAccount("member@example.test", "a long test password", false)
	id := strings.Repeat("d", 32)
	domainInstallAt(t, e, acct, id, "yard.127.0.0.1.sslip.io", g, gwKeyA)
	b := e.browser("192.0.2.171")
	b.mustSignIn("member@example.test", "a long test password")
	body := b.do("GET", "/installs/"+id+"/keys", nil).Body.String()
	if !strings.Contains(body, calmLine) || strings.Contains(body, "Admin: ") || showsIPAddress(body) {
		t.Errorf("a member's Connect your AI:\n%s", body)
	}
}

var (
	fitAppNode = regexp.MustCompile(`<(?:a|g) class="fn"[ >]`)
	appsStat   = regexp.MustCompile(`<text class="donut-value"[^>]*>(\d+)</text>`)
	appRowLink = regexp.MustCompile(`<tr[^>]* data-key="[0-9a-f]{32}"`)
)

// Removed apps, and apps being removed, are gone from every customer view:
// the workspace page's count and list, the apps list and How it fits
// together all show the same apps, and each app in the picture reads
// Running, Setting up or Needs your input, in words.
func TestAppCountsMatchTheFitView(t *testing.T) {
	_, b, _, id, _ := noIPWorkspace(t)
	base := "/installs/" + id
	page := b.do("GET", base, nil).Body.String()
	m := appsStat.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("the workspace page has no app count:\n%s", page)
	}
	mapBody := b.do("GET", base+"/apps?view=fit", nil).Body.String()
	onMap := len(fitAppNode.FindAllString(between(mapBody, `<svg class="fit"`, `</svg>`), -1))
	listed := len(appRowLink.FindAllString(b.do("GET", base+"/apps", nil).Body.String(), -1))
	if m[1] != "3" || onMap != 3 || listed != 3 {
		t.Errorf("apps: counted %s, in the picture %d, listed %d; want 3 each", m[1], onMap, listed)
	}
	for _, want := range []string{"status · Running", "wiki · Setting up", "board · Setting up",
		`<text class="map-state"`, ">Running</text>", ">Setting up</text>"} {
		if !strings.Contains(mapBody, want) {
			t.Errorf("the picture lacks %q", want)
		}
	}
	if strings.Contains(mapBody, "Gateway") || strings.Contains(mapBody, ">online<") {
		t.Error("the picture shows the gateway")
	}
}

// ipLiteral finds IPv4 and IPv6 address literals in text: a run of digits
// and dots, or of hex digits and colons, that parses as an address.
var ipCandidate = regexp.MustCompile(`[0-9]+(?:\.[0-9]+){3}|[0-9A-Fa-f]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f.]*`)

func ipLiterals(text string) []string {
	var out []string
	for _, c := range ipCandidate.FindAllString(text, -1) {
		if _, err := netip.ParseAddr(c); err == nil {
			out = append(out, c)
		}
	}
	return out
}

func TestIPLiterals(t *testing.T) {
	for text, want := range map[string]int{
		"at 192.0.2.7 now": 1, "[2001:db8::1]:443": 1, "::1": 1, "at 09:00:00 on 12 Jan 2027": 0,
		"version 1.2.3": 0, "$19 a month": 0, "fe80::1 and 198.51.100.2": 2,
	} {
		if got := ipLiterals(text); len(got) != want {
			t.Errorf("%q: found %v, want %d", text, got, want)
		}
	}
}
