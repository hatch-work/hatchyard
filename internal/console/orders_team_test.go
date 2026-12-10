package console

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const teamChoiceError = "Choose a team for this workspace"

func TestOrderForATeam(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	custID := e.addAccount("customer@example.test", "a long test password", false)
	cust := e.browser("192.0.2.71")
	cust.mustSignIn("customer@example.test", "a long test password")
	dev, _ := joinTeam(t, cust, "dev@example.test", "developer", "", "192.0.2.72")
	custTeam, ownTeam := teamOf(t, e.testEnv, custID), teamOf(t, e.testEnv, acct)

	body := b.do("GET", "/servers/new", nil).Body.String()
	for _, want := range []string{`name="team"`, "Workspace for team", "The team whose members will see this workspace.",
		`value="` + strconv.FormatInt(custTeam, 10) + `"`, `value="` + strconv.FormatInt(ownTeam, 10) + `" selected`} {
		if !strings.Contains(body, want) {
			t.Fatalf("order form lacks %q: %s", want, body)
		}
	}

	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"Customer server"}, "team": {strconv.FormatInt(custTeam, 10)}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		t.Fatalf("order: %d %s", rec.Code, rec.Body.String())
	}
	id := m[1]
	o := e.order(acct, id)
	if o.TeamID != custTeam {
		t.Fatalf("order team %d, want %d", o.TeamID, custTeam)
	}
	if got := b.do("GET", "/servers/"+id, nil).Body.String(); !strings.Contains(got, "customer@example.test") {
		t.Fatalf("order page does not name the team: %s", got)
	}

	tokn := e.do.tokenOf(t, 0)
	if rec := e.register(tokn, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	o = e.order(acct, id)
	in, err := e.store.Install(custTeam, o.InstallRow)
	if err != nil || in.TeamID != custTeam {
		t.Fatalf("install: %+v %v", in, err)
	}
	// The install is in the customer's team, so the site admin gets no link
	// to it (it would 404), only the team's name.
	page := b.do("GET", "/servers/"+id, nil).Body.String()
	if strings.Contains(page, `href="/installs/`+o.InstallRow+`"`) || strings.Contains(page, "Open the workspace") ||
		!strings.Contains(page, "It is in the workspaces of team customer@example.test.") {
		t.Fatalf("order page for another team's workspace: %s", page)
	}
	if got := b.do("GET", "/servers/"+id+"/delete", nil).Body.String(); !strings.Contains(got, "Its workspace is removed from team customer@example.test too.") {
		t.Fatalf("delete page does not name the team: %s", got)
	}
	if _, err := e.store.Install(ownTeam, o.InstallRow); err == nil {
		t.Fatal("the site admin's own team can see the install")
	}
	if got := dev.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(got, "/installs/"+in.ID) {
		t.Fatalf("a developer of the customer team does not see it: %s", got)
	}
	if got := b.do("GET", "/workspaces", nil).Body.String(); strings.Contains(got, "/installs/"+in.ID) {
		t.Fatal("the site admin's own team sees it on the start page")
	}
}

func TestOrderForUnknownTeamRefused(t *testing.T) {
	e := newOrderEnv(t)
	b, _ := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	for _, team := range []string{"999999", "abc", "", "0", "-1"} {
		tok := b.csrf("/servers/new")
		rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"X"}, "team": {team}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), teamChoiceError) {
			t.Fatalf("team %q: %d %s", team, rec.Code, rec.Body.String())
		}
	}
	if len(e.do.created) != 0 {
		t.Fatalf("%d droplets created", len(e.do.created))
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT COUNT(*) FROM orders`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("orders: %d %v", n, err)
	}
}

func TestOldOrderRegistersIntoItsTeam(t *testing.T) {
	e := newOrderEnv(t)
	_, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	custID := e.addAccount("customer@example.test", "a long test password", false)
	custTeam := teamOf(t, e.testEnv, custID)
	tok, err := randomToken()
	if err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	o := Order{ID: strings.Repeat("a", 32), TeamID: custTeam, AccountID: acct, Name: "Old", State: orderBooting, TokenHash: hashToken(tok),
		TokenExpiresAt: now.Add(orderTokenTTL), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", CreatedAt: now, Slug: "old"}
	if err := e.store.CreateOrder(o, e.srv.orderLimits()); err != nil {
		t.Fatal(err)
	}
	e.do.droplets[1001] = &Droplet{ID: 1001, Status: "active", PublicIPv4: e.do.ip, Tags: []string{orderTag(o.ID)}}
	if err := e.store.RecordDroplet(acct, o.ID, 1001, now); err != nil {
		t.Fatal(err)
	}
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code/100 != 2 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	got := e.order(acct, o.ID)
	in, err := e.store.Install(custTeam, got.InstallRow)
	if err != nil || in.TeamID != custTeam {
		t.Fatalf("install: %+v %v", in, err)
	}
}

var selectedTeam = regexp.MustCompile(`<option value="(\d+)" selected>`)

// ownTeamOption is the team the order form preselects for the browser.
func (b *browser) ownTeamOption() string {
	b.e.t.Helper()
	m := selectedTeam.FindStringSubmatch(b.do("GET", "/servers/new", nil).Body.String())
	if m == nil {
		b.e.t.Fatal("the order form preselects no team")
	}
	return m[1]
}

func TestOrderFormKeepsTheChosenTeamAfterAnError(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	custTeam := teamOf(t, e.testEnv, e.addAccount("customer@example.test", "a long test password", false))
	own := teamOf(t, e.testEnv, acct)
	for name, form := range map[string]url.Values{
		"empty name": {"name": {""}},
		"long name":  {"name": {strings.Repeat("x", 101)}},
		"bad DSN":    {"name": {"Fine"}, "sentry_dsn": {"not a dsn"}},
	} {
		form.Set("csrf", b.csrf("/servers/new"))
		form.Set("team", strconv.FormatInt(custTeam, 10))
		rec := b.do("POST", "/servers", form)
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", name, rec.Code)
		}
		if !strings.Contains(body, `value="`+strconv.FormatInt(custTeam, 10)+`" selected`) {
			t.Errorf("%s: the customer team is not selected", name)
		}
		if strings.Contains(body, `value="`+strconv.FormatInt(own, 10)+`" selected`) {
			t.Errorf("%s: the admin's own team is selected", name)
		}
	}
	if len(e.do.created) != 0 {
		t.Fatal("a droplet was created")
	}
}

func TestOrderPageLinksOwnTeamWorkspace(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"Own server"}, "team": {strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		t.Fatalf("order: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, m[1])
	page := b.do("GET", "/servers/"+m[1], nil).Body.String()
	if !strings.Contains(page, `href="/installs/`+o.InstallRow+`"`) || !strings.Contains(page, "Open the workspace") || strings.Contains(page, "It is in the workspaces of team") {
		t.Fatalf("order page for the admin's own team: %s", page)
	}
}

// A site admin in no team gets the "access has ended" page on the order
// pages, never a crash: they are refused before any order handler runs.
func TestOrderPagesForSiteAdminInNoTeam(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.71")
	tok := b.csrf("/servers/new")
	rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"Own server"}, "team": {strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		t.Fatalf("order: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, acct); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/servers/new", "/servers/" + m[1]} {
		if rec := b.do("GET", p, nil); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Your access has ended") {
			t.Fatalf("%s for a site admin in no team: %d", p, rec.Code)
		}
	}
	if rec := b.do("POST", "/servers", url.Values{"csrf": {tok}, "name": {"x"}, "team": {"1"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("an order from a site admin in no team: %d", rec.Code)
	}
}
