package console

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func TestCallDaysFor(t *testing.T) {
	for _, c := range []struct {
		plan, version         string
		wantRetain, wantShown int
	}{
		// From v0.3.11 every server keeps 90 days and shows the plan's.
		{planStandard, "v0.3.11", 90, 7},
		{planEnterprise, "v0.3.11", 90, 90},
		{"", "v1.0.0", 90, 7},
		{planStandard, "v0.3.12-rc.1", 90, 7},
		// Before it: keep the plan's days, as before; nothing shown apart.
		{planStandard, "v0.3.10", 7, 0},
		{planEnterprise, "v0.3.10", 90, 0},
		{planStandard, "v0.3.11-rc.1", 7, 0},
		{planStandard, "", 7, 0},
	} {
		r, v := callDaysFor(c.plan, c.version)
		if r != c.wantRetain || v != c.wantShown {
			t.Errorf("callDaysFor(%q, %q) = %d, %d; want %d, %d", c.plan, c.version, r, v, c.wantRetain, c.wantShown)
		}
	}
	for plan, want := range map[string]int{planStandard: 7, planEnterprise: 90, "": 7, "gold": 7} {
		if got := visibleDaysFor(plan); got != want {
			t.Errorf("visibleDaysFor(%q) = %d, want %d", plan, got, want)
		}
	}
}

func TestUserDataPassesVisibleDaysToNewReleases(t *testing.T) {
	for _, c := range []struct {
		version string
		retain  int
		visible int
		want    string // the flags after --email, "" for none
	}{
		{"v0.3.11", 90, 7, "--retain-days 90 --visible-days 7 "},
		{"v0.3.11", 90, 90, "--retain-days 90 --visible-days 90 "},
		{"v0.3.10", 7, 0, "--retain-days 7 "},
		// An older release is never given --visible-days, even if asked.
		{"v0.3.10", 90, 7, "--retain-days 90 "},
		{"", 90, 7, ""},
	} {
		in := goldenInput
		in.Version, in.RetainDays, in.VisibleDays = c.version, c.retain, c.visible
		got, err := renderUserData(in)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if line := `--email "$EMAIL" ` + c.want + `|| fail`; !strings.Contains(got, line) {
			t.Errorf("%s %d/%d: the install line lacks %q", c.version, c.retain, c.visible, line)
		}
	}
	// Shown days must fit in the days kept, and are never sent alone.
	for _, bad := range []struct{ retain, visible int }{{7, 90}, {0, 7}, {90, -1}} {
		in := goldenInput
		in.Version, in.RetainDays, in.VisibleDays = "v0.3.11", bad.retain, bad.visible
		if _, err := renderUserData(in); err == nil {
			t.Errorf("retain %d, visible %d was accepted", bad.retain, bad.visible)
		}
	}
}

func TestOrderedServerShowsToolCallsForTheTeamPlan(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.11"
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.70")
	b.mustOrder("Standard server")
	if ud := e.do.created[0].UserData; !strings.Contains(ud, "--retain-days 90 --visible-days 7 ") {
		t.Fatal("a standard team's server does not keep 90 days and show 7")
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, teamOf(t, e.testEnv, acct)); err != nil {
		t.Fatal(err)
	}
	b.mustOrder("Enterprise server")
	if ud := e.do.created[1].UserData; !strings.Contains(ud, "--retain-days 90 --visible-days 90 ") {
		t.Fatal("an enterprise team's server does not keep and show 90 days")
	}
	e.srv.provision.Version = "v0.3.10"
	b.mustOrder("Older enterprise")
	if ud := e.do.created[2].UserData; !strings.Contains(ud, "--retain-days 90 ") || strings.Contains(ud, "--visible-days") {
		t.Fatal("a release before v0.3.11 is not set up as before")
	}
}

// readyOrderedServer orders a server for a new site admin and registers it
// with the fake gateway, and returns its console install id and team.
func readyOrderedServer(t *testing.T, e *orderEnv) (string, int64) {
	t.Helper()
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.71")
	id := b.mustOrder("Calls server")
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	return e.order(acct, id).InstallRow, teamOf(t, e.testEnv, acct)
}

// policyRequests are the policy requests the fake gateway was sent.
func policyRequests(g *fakeGateway) []gateway.InstallInput {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []gateway.InstallInput
	for _, q := range g.queued {
		if q.Kind == "policy" {
			out = append(out, q)
		}
	}
	return out
}

func (g *fakeGateway) setInfo(retain, visible int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.info = gateway.InstallInfo{MaxSize: "small", RetainDays: retain, VisibleDays: visible}
}

// A standard server on v0.3.11 that still keeps 7 days gets one policy
// request, and no more once it reports 90 kept and 7 shown.
func TestCallDaysPolicySentOnce(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	ctx := context.Background()

	// A gateway from before v0.3.11 reports no shown days: left alone.
	e.gw.setInfo(7, 0)
	e.srv.syncCallDaysOnce(ctx)
	if q := policyRequests(e.gw); len(q) != 0 {
		t.Fatalf("an older gateway was sent %+v", q)
	}

	e.gw.setInfo(7, 7)
	e.srv.syncCallDaysOnce(ctx)
	q := policyRequests(e.gw)
	if len(q) != 1 {
		t.Fatalf("%d policy requests, want 1", len(q))
	}
	if q[0].Action != gateway.PolicyAction || q[0].Set[gateway.PolicyRetainDays] != "90" || q[0].Set[gateway.PolicyVisibleDays] != "7" ||
		q[0].RequestedBy != callDaysRequestedBy {
		t.Fatalf("the request: %+v", q[0])
	}
	// Not yet applied: not sent again.
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests while the first waits, want 1", n)
	}
	// Applied: nothing more.
	e.gw.setInfo(90, 7)
	e.srv.syncCallDaysOnce(ctx)
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests after it was applied, want 1", n)
	}
}

func TestCallDaysPolicyForEnterprise(t *testing.T) {
	e := newOrderEnv(t)
	_, team := readyOrderedServer(t, e)
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Already right: nothing is sent.
	e.gw.setInfo(90, 90)
	e.srv.syncCallDaysOnce(ctx)
	if q := policyRequests(e.gw); len(q) != 0 {
		t.Fatalf("a server already right was sent %+v", q)
	}
	// Keeps more than 90: shown days set, the days kept left as they are.
	e.gw.setInfo(365, 30)
	e.srv.syncCallDaysOnce(ctx)
	q := policyRequests(e.gw)
	if len(q) != 1 || q[0].Set[gateway.PolicyVisibleDays] != "90" || q[0].Set[gateway.PolicyRetainDays] != "" {
		t.Fatalf("the request: %+v", q)
	}
}

// A refused request (another policy request is open) is tried again on
// the next sweep.
func TestCallDaysPolicyRetriedAfterConflict(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	ctx := context.Background()
	e.gw.setInfo(7, 7)
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusConflict, "a policy request is already open"
	e.gw.mu.Unlock()
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 0 {
		t.Fatalf("%d policy requests taken, want 0", n)
	}
	e.gw.mu.Lock()
	e.gw.refuse = 0
	e.gw.mu.Unlock()
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests after the conflict cleared, want 1", n)
	}
}

// setPlan sets the team's plan, as the owner does in the database.
func setPlan(t *testing.T, e *orderEnv, team int64, plan string) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = ? WHERE id = ?`, plan, team); err != nil {
		t.Fatal(err)
	}
}

// An Enterprise team that moves to Standard: its server ends showing 7
// days, and keeps its 90.
func TestCallDaysPolicyAfterDowngrade(t *testing.T) {
	e := newOrderEnv(t)
	_, team := readyOrderedServer(t, e)
	setPlan(t, e, team, planEnterprise)
	e.gw.setInfo(90, 90)
	ctx := context.Background()
	e.srv.syncCallDaysOnce(ctx)
	setPlan(t, e, team, planStandard)
	e.srv.syncCallDaysOnce(ctx)
	q := policyRequests(e.gw)
	if len(q) != 1 || q[0].Set[gateway.PolicyVisibleDays] != "7" || q[0].Set[gateway.PolicyRetainDays] != "" {
		t.Fatalf("the requests: %+v", q)
	}
	e.gw.setInfo(90, 7)
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests once it shows 7 days, want 1", n)
	}
}

// A Standard team that moves to Enterprise: its server ends showing 90.
func TestCallDaysPolicyAfterUpgrade(t *testing.T) {
	e := newOrderEnv(t)
	_, team := readyOrderedServer(t, e)
	e.gw.setInfo(90, 7)
	ctx := context.Background()
	e.srv.syncCallDaysOnce(ctx)
	setPlan(t, e, team, planEnterprise)
	e.srv.syncCallDaysOnce(ctx)
	q := policyRequests(e.gw)
	if len(q) != 1 || q[0].Set[gateway.PolicyVisibleDays] != "90" || q[0].Set[gateway.PolicyRetainDays] != "" {
		t.Fatalf("the requests: %+v", q)
	}
	e.gw.setInfo(90, 90)
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests once it shows 90 days, want 1", n)
	}
}

// A server the customer connected themselves is theirs to set.
func TestCallDaysPolicyLeavesConnectedServers(t *testing.T) {
	e := newOrderEnv(t)
	b, _ := e.signedInBrowser("owner@example.test", "192.0.2.72")
	b.mustAddInstall("Own box", e.gw.URL(), gwKeyA)
	e.gw.setInfo(7, 7)
	e.srv.syncCallDaysOnce(context.Background())
	if q := policyRequests(e.gw); len(q) != 0 {
		t.Fatalf("a connected server was sent %+v", q)
	}
}

// A refusal other than 409 is logged once and not sent again.
func TestCallDaysPolicyRefusedIsNotResent(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	errs := e.orderErrors()
	e.gw.setInfo(7, 7)
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusBadRequest, "visible_days is not a number"
	e.gw.mu.Unlock()
	ctx := context.Background()
	e.srv.syncCallDaysOnce(ctx)
	e.gw.mu.Lock()
	e.gw.refuse = 0
	e.gw.mu.Unlock()
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 0 {
		t.Fatalf("%d policy requests taken after a refusal, want 0", n)
	}
	got := errs()
	if len(got) != 1 || got[0]["msg"] != "tool call records: the gateway refused the request to change the days kept and shown" {
		t.Fatalf("error lines: %v", got)
	}
}

// The plan changes while the first request is still open: the new one is
// refused (409) until the first is applied, then sent.
func TestCallDaysPolicyPlanChangeWhileOpen(t *testing.T) {
	e := newOrderEnv(t)
	_, team := readyOrderedServer(t, e)
	e.gw.setInfo(7, 7)
	ctx := context.Background()
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests, want 1", n)
	}
	setPlan(t, e, team, planEnterprise)
	e.gw.mu.Lock()
	e.gw.refuse, e.gw.refuseMsg = http.StatusConflict, "a policy request is already open"
	e.gw.mu.Unlock()
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 1 {
		t.Fatalf("%d policy requests while the first is open, want 1", n)
	}
	// The first is applied; the open request is gone.
	e.gw.mu.Lock()
	e.gw.refuse = 0
	e.gw.mu.Unlock()
	e.gw.setInfo(90, 7)
	e.srv.syncCallDaysOnce(ctx)
	q := policyRequests(e.gw)
	if len(q) != 2 || q[1].Set[gateway.PolicyVisibleDays] != "90" || q[1].Set[gateway.PolicyRetainDays] != "" {
		t.Fatalf("the requests: %+v", q)
	}
}

// A request the installer agent failed is sent again on a later sweep.
func TestCallDaysPolicyResentAfterAgentFailed(t *testing.T) {
	e := newOrderEnv(t)
	readyOrderedServer(t, e)
	e.gw.setInfo(7, 7)
	ctx := context.Background()
	e.srv.syncCallDaysOnce(ctx)
	e.gw.mu.Lock()
	for i := range e.gw.requests {
		if e.gw.requests[i].Kind == "policy" {
			e.gw.requests[i].State = "failed"
		}
	}
	e.gw.mu.Unlock()
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 2 {
		t.Fatalf("%d policy requests after the first failed, want 2", n)
	}
	// The second waits: not sent again.
	e.srv.syncCallDaysOnce(ctx)
	if n := len(policyRequests(e.gw)); n != 2 {
		t.Fatalf("%d policy requests while the second waits, want 2", n)
	}
}
