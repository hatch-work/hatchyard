package console

import (
	"strings"
	"testing"
)

func TestRetainDaysFor(t *testing.T) {
	for plan, want := range map[string]int{
		planStandard:   7,
		planEnterprise: 90,
		"":             7,
		"Enterprise":   7,
		"gold":         7,
	} {
		if got := retainDaysFor(plan); got != want {
			t.Errorf("retainDaysFor(%q) = %d, want %d", plan, got, want)
		}
	}
}

func TestVersionAtLeast(t *testing.T) {
	for _, c := range []struct {
		v    string
		want bool
	}{
		{"v0.3.8", true},
		{"v0.3.9", true},
		{"v0.3.10", true},
		{"v0.4.0", true},
		{"v1.0.0", true},
		{"v0.3.7", false},
		{"v0.2.99", false},
		{"v0.3.8-rc.1", false}, // a pre-release comes before its release
		{"v0.3.9-rc.1", true},
		{"v0.0.1", false},
	} {
		if got := versionAtLeast(c.v, retainDaysSince); got != c.want {
			t.Errorf("versionAtLeast(%q, %q) = %v, want %v", c.v, retainDaysSince, got, c.want)
		}
	}
}

func TestUserDataPassesRetainDaysToNewReleases(t *testing.T) {
	const flag = `--domain "$DOMAIN" --email "$EMAIL" --retain-days 90 || fail`
	for v, want := range map[string]bool{"v0.3.8": true, "v1.2.3": true, "": false, "v0.3.7": false, "v0.3.8-rc.1": false} {
		in := goldenInput
		in.Version = v
		in.RetainDays = 90
		got, err := renderUserData(in)
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if strings.Contains(got, flag) != want {
			t.Errorf("version %q: passes --retain-days = %v, want %v", v, !want, want)
		}
		if !want && strings.Contains(got, "--retain-days") {
			t.Errorf("version %q: an older release is given --retain-days", v)
		}
	}
	// No plan given: no flag, and hatchyard up keeps its own default.
	got, err := renderUserData(goldenInput)
	if err != nil || strings.Contains(got, "--retain-days") {
		t.Fatalf("no retention given: %v", err)
	}
	for _, bad := range []int{-1, 3651} {
		in := goldenInput
		in.RetainDays = bad
		if _, err := renderUserData(in); err == nil {
			t.Errorf("retention %d was accepted", bad)
		}
	}
}

func TestTeamPlanDefaultsToStandard(t *testing.T) {
	e := newEnv(t, "")
	acct := e.addAccount("plan@example.test", "a long test password", false)
	team := teamOf(t, e, acct)
	if p, err := e.store.TeamPlan(team); err != nil || p != planStandard {
		t.Fatalf("new team plan: %q %v", p, err)
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	if p, err := e.store.TeamPlan(team); err != nil || p != planEnterprise {
		t.Fatalf("enterprise plan: %q %v", p, err)
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'gold' WHERE id = ?`, team); err == nil {
		t.Fatal("the database took a plan that does not exist")
	}
	if _, err := e.store.TeamPlan(team + 1000); err == nil {
		t.Fatal("an unknown team has a plan")
	}
}

func TestOrderedServerKeepsToolCallsForTheTeamPlan(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.8"
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.70")
	b.mustOrder("Standard server")
	if ud := e.do.created[0].UserData; !strings.Contains(ud, "--retain-days 7 ") {
		t.Fatal("a standard team's server is not set to keep tool calls 7 days")
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, teamOf(t, e.testEnv, acct)); err != nil {
		t.Fatal(err)
	}
	b.mustOrder("Enterprise server")
	if ud := e.do.created[1].UserData; !strings.Contains(ud, "--retain-days 90 ") {
		t.Fatal("an enterprise team's server is not set to keep tool calls 90 days")
	}
	// A pinned release older than the flag is not given it.
	e.srv.provision.Version = "v0.3.7"
	b.mustOrder("Old release")
	if ud := e.do.created[2].UserData; strings.Contains(ud, "--retain-days") {
		t.Fatal("a release without --retain-days is given it")
	}
}

func TestTeamPageShowsThePlanToAdmins(t *testing.T) {
	f := newTeam(t)
	const line = "Plan: Standard · tool call history kept 7 days"
	if body := f.admin.do("GET", "/team", nil).Body.String(); !strings.Contains(body, line) {
		t.Fatalf("the admin does not see the plan:\n%s", body)
	}
	if body := f.dev.do("GET", "/team", nil).Body.String(); strings.Contains(body, "Plan:") {
		t.Fatal("a developer sees the plan")
	}
	if _, err := f.e.store.db.Exec(`UPDATE teams SET plan = 'enterprise'`); err != nil {
		t.Fatal(err)
	}
	if body := f.admin.do("GET", "/team", nil).Body.String(); !strings.Contains(body, "Plan: Enterprise · tool call history kept 90 days") {
		t.Fatal("the admin does not see the enterprise plan")
	}
	// Read-only: there is no form to change it.
	if body := f.admin.do("GET", "/team", nil).Body.String(); strings.Contains(body, `name="plan"`) {
		t.Fatal("the team page lets the plan be changed")
	}
}
