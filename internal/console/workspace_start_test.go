package console

import (
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// chartMarkup is what any of the Overview's charts draws.
var chartMarkup = []string{`class="donut"`, `class="bars"`, "calls-line", "Calls per day", `id="h-mcp"`, `id="h-health"`}

// startSteps is Get started's steps as "title=done" or "title=todo", in
// order, each with its link ("" for none).
func startSteps(t *testing.T, body string) (steps []string, links []string) {
	t.Helper()
	list := between(body, `id="ws-start"`, "</ol>")
	if list == "" {
		t.Fatalf("no Get started list: %s", body)
	}
	for _, li := range regexp.MustCompile(`(?s)<li( class="done")?>(.*?)</li>`).FindAllStringSubmatch(list, -1) {
		title := regexp.MustCompile(`<b>([^<]+)</b>`).FindStringSubmatch(li[2])
		if title == nil {
			t.Fatalf("a step has no title: %s", li[2])
		}
		state := "todo"
		if li[1] != "" {
			state = "done"
		}
		steps = append(steps, html.UnescapeString(title[1])+"="+state)
		href := ""
		if m := regexp.MustCompile(`<a class="btn[^"]*" href="([^"]+)"`).FindStringSubmatch(li[2]); m != nil {
			href = m[1]
		}
		links = append(links, href)
	}
	return steps, links
}

func sameList(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

// A workspace with no apps is Get started: the steps, each done or not
// from the team's real state and with its link, and Your team. No chart
// is drawn, and nothing of the apps layout either.
func TestOverviewNoApps(t *testing.T) {
	f := newAppTeam(t) // three members, billing off
	body := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "Get started", "1 of 3 done", "Add your first app", "Connect your AI", "Invite your team",
		"Your team", "Plan", "Standard", "Workspaces", "Members")
	steps, links := startSteps(t, body)
	if want := []string{"Add your first app=todo", "Connect your AI=todo", "Invite your team=done"}; !sameList(steps, want) {
		t.Errorf("steps %v, want %v", steps, want)
	}
	if want := []string{"/installs/" + f.adminIn + "/market", "/installs/" + f.adminIn + "/keys", "/team"}; !sameList(links, want) {
		t.Errorf("links %v, want %v", links, want)
	}
	for _, bad := range append(chartMarkup, `id="h-yours"`, `id="h-fit"`, "No requests yet", "Choose a plan", `class="go"`) {
		if strings.Contains(body, bad) {
			t.Errorf("the empty overview has %q", bad)
		}
	}
	if !strings.Contains(body, `data-shape="start"`) || !strings.Contains(body, `data-live id="ws-start"`) {
		t.Error("the empty overview is not marked for the freshness poll")
	}
	team := html.UnescapeString(between(body, `id="ws-team"`, "</dl>"))
	for _, want := range []string{"<dt>Plan</dt><dd>Standard</dd>", "<dt>Workspaces</dt><dd>1</dd>", "<dt>Apps</dt><dd>0</dd>", "<dt>Members</dt><dd>3</dd>"} {
		if !strings.Contains(team, want) {
			t.Errorf("Your team lacks %q: %s", want, team)
		}
	}
	if strings.Contains(team, "Recent use") {
		t.Error("Your team shows use with no calls")
	}

	// An API key ticks off Connect your AI; its calls show in Your team.
	now := f.e.clock.Now()
	f.g.keys = []gateway.Key{{Name: "anas-laptop", Grants: []string{"apps:read"}, LastUsedAt: now.Add(-time.Hour)}}
	f.g.calls = []gateway.Call{{ID: 1, At: now.Add(-time.Hour), KeyName: "anas-laptop", Tool: "crm.list", Status: gateway.StatusOK}}
	f.e.srv.usageMu.Lock()
	f.e.srv.usage = nil
	f.e.srv.usageMu.Unlock()
	body = f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	steps, _ = startSteps(t, body)
	if want := []string{"Add your first app=todo", "Connect your AI=done", "Invite your team=done"}; !sameList(steps, want) {
		t.Errorf("with a key: steps %v, want %v", steps, want)
	}
	assertCustomerPage(t, "overview", body, "2 of 3 done", "1 API key active.")
	if !strings.Contains(between(body, `id="ws-team"`, "</dl>"), "MCP tool call") {
		t.Error("Your team does not show recent tool calls")
	}
	for _, bad := range chartMarkup {
		if strings.Contains(body, bad) {
			t.Errorf("the empty overview with calls has %q", bad)
		}
	}

	// A contributor cannot invite: the step says who can, with no link.
	body = f.con.do("GET", "/installs/"+f.conIn, nil).Body.String()
	_, links = startSteps(t, body)
	if links[2] != "" {
		t.Errorf("a contributor gets the team link %q", links[2])
	}
}

// The only member of a team: Invite your team is not done, and links a
// team admin to the team page.
func TestOverviewNoAppsAlone(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	e.addAccount("solo@example.com", "a long test password", false)
	b := e.browser("192.0.2.120")
	b.mustSignIn("solo@example.com", "a long test password")
	in := b.mustAddInstall("Solo", g.URL(), gwKeyA)
	body := b.do("GET", "/installs/"+in, nil).Body.String()
	steps, links := startSteps(t, body)
	if want := []string{"Add your first app=todo", "Connect your AI=todo", "Invite your team=todo"}; !sameList(steps, want) {
		t.Errorf("steps %v, want %v", steps, want)
	}
	if links[2] != "/team" {
		t.Errorf("Invite your team links %q", links[2])
	}
	assertCustomerPage(t, "overview", body, "0 of 3 done", "Invite people")
}

// With billing on, Choose a plan is a step, done once the plan is active,
// and Your team names the plan.
func TestOverviewNoAppsPlan(t *testing.T) {
	e := newBillingEnv(t)
	b := e.admin()
	_, team := e.adminTeam()
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	in := b.mustAddInstall("Shop", g.URL(), gwKeyA)
	body := b.do("GET", "/installs/"+in, nil).Body.String()
	steps, links := startSteps(t, body)
	if len(steps) != 4 || steps[3] != "Choose a plan=todo" || links[3] != "/billing/plans" {
		t.Fatalf("steps %v, links %v", steps, links)
	}
	if !strings.Contains(between(body, `id="ws-team"`, "</dl>"), "<dd>No plan yet</dd>") {
		t.Error("Your team does not say there is no plan")
	}
	plan := billingPlans[0]
	if _, err := e.store.db.Exec(`INSERT INTO billing_subscriptions (team_id, stripe_subscription_id, plan, interval, status,
			current_period_end, cancel_at_period_end, stripe_updated, updated_at) VALUES (?, 'sub_example', ?, 'month', 'active', ?, 0, 1, ?)`,
		team, plan.ID, ts(e.clock.Now().AddDate(0, 1, 0)), ts(e.clock.Now())); err != nil {
		t.Fatal(err)
	}
	body = b.do("GET", "/installs/"+in, nil).Body.String()
	steps, links = startSteps(t, body)
	if steps[3] != "Choose a plan=done" || links[3] != "/billing" {
		t.Errorf("with a plan: steps %v, links %v", steps, links)
	}
	if !strings.Contains(between(body, `id="ws-team"`, "</dl>"), "<dd>"+html.EscapeString(plan.Name)+"</dd>") {
		t.Errorf("Your team does not name %s", plan.Name)
	}
}

// A workspace with apps but no MCP tool calls yet says so in a line and
// draws no empty chart.
func TestOverviewAppsNoTraffic(t *testing.T) {
	f := newAppTeam(t)
	f.g.apps = []gateway.App{{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}}}
	rec := f.admin.do("GET", "/installs/"+f.adminIn, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview: %d", rec.Code)
	}
	body := rec.Body.String()
	assertCustomerPage(t, "overview", body, "MCP tool calls · last 7 days", "No requests yet.", "Your apps")
	for _, bad := range []string{"calls-line", "Calls per day", "No MCP tool calls in the last", `id="ws-start"`, `class="bars"`} {
		if strings.Contains(body, bad) {
			t.Errorf("the quiet overview has %q", bad)
		}
	}
	if !strings.Contains(body, `data-shape="apps"`) {
		t.Error("the overview with apps is not marked as such")
	}
}
