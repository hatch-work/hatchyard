package console

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func (g *fakeGateway) allowChanges() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.allowSets)
}

// reachPost posts one change of the Who can reach it card as b.
func reachPost(b *browser, path string, form url.Values) *controlResult {
	form.Set("csrf", b.csrf(path))
	rec := b.do("POST", path+"/reach", form)
	return &controlResult{code: rec.Code, loc: rec.Header().Get("Location"), body: rec.Body.String()}
}

func reachCard(t *testing.T, page string) string {
	t.Helper()
	if !strings.Contains(page, `id="h-reach"`) {
		t.Fatalf("no Who can reach it card")
	}
	return between(page, `id="h-reach"`, `</section>`)
}

func TestReachCardHiddenOnAnOldWorkspace(t *testing.T) {
	f := newAppTeam(t)
	_, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	// The fake answers without allow_mode, as a gateway from before it.
	if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(page, "Who can reach it") {
		t.Fatal("the card shows for a workspace that does not know the choice")
	}
}

func TestReachCardAdminRestrictsAndLists(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{} })

	page := f.admin.do("GET", path, nil).Body.String()
	card := reachCard(t, page)
	for _, want := range []string{"Who can reach it", ">Anyone</label>", "Only these networks</label>", `value="anyone" checked`,
		"Network address or range (for example 203.0.113.0/24)", "Add network", `action="` + path + `/reach"`} {
		if !strings.Contains(card, strings.TrimPrefix(want, ">")) {
			t.Errorf("the card lacks %q: %s", want, card)
		}
	}
	for _, banned := range []string{"CIDR", "cidr range", "allowlist", "allow list", "IP allowlist", "middleware", "Middleware", "Traefik", "traefik"} {
		if strings.Contains(visibleText(card), banned) {
			t.Errorf("the card says %q", banned)
		}
	}

	// Only these networks, nothing listed: locked.
	res := reachPost(f.admin, path, url.Values{"action": {"mode"}, "mode": {"networks"}})
	if res.code != http.StatusSeeOther || !strings.Contains(res.loc, "done=reach-saved") {
		t.Fatalf("lock: %d %q %s", res.code, res.loc, res.body)
	}
	after := f.admin.do("GET", res.loc, nil).Body.String()
	assertCustomerPage(t, "after locking", after, "Saved. It applies to crm in about a minute.", "Nobody can reach it yet. Add the networks that may.")
	if card := reachCard(t, after); !strings.Contains(card, `value="networks" checked`) {
		t.Errorf("not shown as restricted: %s", card)
	}

	// Add two, remove one.
	for _, add := range [][2]string{{"203.0.113.0/24", "Head office"}, {"198.51.100.7/32", ""}} {
		if res := reachPost(f.admin, path, url.Values{"action": {"add"}, "cidr": {add[0]}, "label": {add[1]}}); res.code != http.StatusSeeOther {
			t.Fatalf("add %s: %d %s", add[0], res.code, res.body)
		}
	}
	card = reachCard(t, f.admin.do("GET", path, nil).Body.String())
	if !strings.Contains(card, "203.0.113.0/24") || !strings.Contains(card, "Head office") || !strings.Contains(card, "198.51.100.7/32") || strings.Contains(card, "Nobody can reach it yet") {
		t.Fatalf("listed: %s", card)
	}
	if res := reachPost(f.admin, path, url.Values{"action": {"remove"}, "cidr": {"203.0.113.0/24"}}); res.code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", res.code, res.body)
	}
	// Anyone again clears the list.
	if res := reachPost(f.admin, path, url.Values{"action": {"mode"}, "mode": {"anyone"}}); res.code != http.StatusSeeOther {
		t.Fatalf("anyone: %d %s", res.code, res.body)
	}
	want := []string{"networks ", "networks 203.0.113.0/24", "networks 203.0.113.0/24,198.51.100.7/32", "networks 198.51.100.7/32", "anyone "}
	if got := f.g.allowChanges(); !slices.Equal(got, want) {
		t.Fatalf("gateway got %q, want %q", got, want)
	}
	if f.auditCount("app_reach", "stack "+gwInstallID+" app "+appID+" networks 1 network") != 2 {
		t.Error("no app_reach audit rows")
	}
}

func TestReachCardRefusalNamesOnlyWhatWasTyped(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowNetworks, []gateway.AllowEntry{} })
	f.g.mu.Lock()
	f.g.allowRefuse = "0.0.0.0/0 means every network; choose Anyone instead of listing it"
	f.g.mu.Unlock()
	res := reachPost(f.admin, path, url.Values{"action": {"add"}, "cidr": {"0.0.0.0/0"}})
	if res.code != http.StatusBadRequest || !strings.Contains(res.body, "0.0.0.0/0 means every network; choose Anyone instead of listing it. Nothing was changed.") {
		t.Fatalf("refused: %d %s", res.code, res.body)
	}
	if res := reachPost(f.admin, path, url.Values{"action": {"add"}, "cidr": {"  "}}); res.code != http.StatusBadRequest || !strings.Contains(res.body, "Type a network address or range first") {
		t.Fatalf("empty: %d %s", res.code, res.body)
	}
}

// Everyone but a team admin sees the card read-only, and cannot post.
func TestReachCardReadOnlyForDevelopers(t *testing.T) {
	f := newAppTeam(t)
	appID, _ := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) {
		a.AllowMode, a.AllowFrom = gateway.AllowNetworks, []gateway.AllowEntry{{CIDR: "203.0.113.0/24", Label: "Head office"}}
	})
	devPath := "/installs/" + f.devIn + "/apps/" + appID
	card := reachCard(t, f.dev.do("GET", devPath, nil).Body.String())
	if !strings.Contains(card, "203.0.113.0/24") || !strings.Contains(card, "Only team admins can change who can reach it.") ||
		strings.Contains(card, "<form") || strings.Contains(card, "Remove") {
		t.Fatalf("developer's card: %s", card)
	}
	res := reachPost(f.dev, devPath, url.Values{"action": {"mode"}, "mode": {"anyone"}})
	if res.code != http.StatusForbidden || !strings.Contains(res.body, "Only a team admin can change who can reach an app") {
		t.Fatalf("developer posts: %d %s", res.code, res.body)
	}
	if got := f.g.allowChanges(); len(got) != 0 {
		t.Fatalf("a developer changed it: %v", got)
	}
}

// A workspace that cannot apply the choice (no domain) says so, and the
// card is hidden.
func TestReachCardHiddenWhenTheWorkspaceCannotApplyIt(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) {
		a.AllowMode, a.AllowFrom, a.AllowFixed = gateway.AllowAnyone, []gateway.AllowEntry{}, true
	})
	if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(page, "Who can reach it") {
		t.Fatal("the card shows where it cannot apply")
	}
	if res := reachPost(f.admin, path, url.Values{"action": {"mode"}, "mode": {"networks"}}); res.code != http.StatusConflict {
		t.Fatalf("post: %d %s", res.code, res.body)
	}
	if got := f.g.allowChanges(); len(got) != 0 {
		t.Fatalf("changed: %v", got)
	}
}

// A stopped app: the workspace's own sentence, nothing changed.
func TestReachCardStoppedApp(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{} })
	f.g.mu.Lock()
	f.g.allowStopped = true
	f.g.mu.Unlock()
	res := reachPost(f.admin, path, url.Values{"action": {"mode"}, "mode": {"networks"}})
	if res.code != http.StatusConflict || !strings.Contains(res.body, "Start the app first, then change who can reach it.") {
		t.Fatalf("stopped: %d %s", res.code, res.body)
	}
}
