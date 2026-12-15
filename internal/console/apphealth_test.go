package console

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// healthOf is an app health as the gateway reports it, checked at.
func healthOf(state, cause string, status int, at time.Time) *gateway.AppHealth {
	return &gateway.AppHealth{State: state, Cause: cause, Status: status, MS: 120, CheckedAt: &at}
}

// An app that runs but whose address is not answering needs the
// customer's input; every other health keeps the gateway state's word.
func TestShownStateOfHealth(t *testing.T) {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	until := at.Add(5 * time.Minute)
	settling := &gateway.AppHealth{State: model.HealthUnknown, UnknownUntil: &until}
	for _, c := range []struct {
		name  string
		app   gateway.App
		shown string
	}{
		{"up", gateway.App{State: "running", Health: healthOf(model.HealthUp, "", 200, at)}, shownRunning},
		{"not answering", gateway.App{State: "running", Health: healthOf(model.HealthDown, model.ProbeCauseNotFound, 404, at)}, shownNeedsInput},
		{"not answering, sleeping", gateway.App{State: "sleeping", Health: healthOf(model.HealthDown, model.ProbeCauseTimeout, 0, at)}, shownNeedsInput},
		{"settling", gateway.App{State: "running", Health: settling}, shownRunning},
		{"not probe-able", gateway.App{State: "running", Health: &gateway.AppHealth{State: model.HealthUnknown}}, shownRunning},
		{"older gateway", gateway.App{State: "running"}, shownRunning},
		{"stopped stays stopped", gateway.App{State: "stopped", Health: healthOf(model.HealthDown, model.ProbeCauseRefused, 0, at)}, shownStopped},
		{"setting up stays setting up", gateway.App{State: "installing", Health: healthOf(model.HealthDown, model.ProbeCauseNoDeploy, 404, at)}, shownSettingUp},
		{"first-run setup", gateway.App{State: "needs-setup"}, shownNeedsInput},
		{"setup stopped", gateway.App{State: "new", Template: "website", SetupStopped: "The build did not pass."}, shownNeedsInput},
		{"setup stopped, not answering", gateway.App{State: "running", Template: "website", SetupStopped: "The build did not pass.", Health: healthOf(model.HealthDown, "", 0, at)}, shownNeedsInput},
	} {
		if got := shownStateOf(c.app); got != c.shown {
			t.Errorf("%s: shownStateOf = %q, want %q", c.name, got, c.shown)
		}
		if got, want := stateLabelOf(c.app), shownLabel(c.shown); got != want {
			t.Errorf("%s: stateLabelOf = %q, want %q", c.name, got, want)
		}
	}
	if !appNotAnswering(gateway.App{State: "running", Health: healthOf(model.HealthDown, "", 0, at)}) || appNotAnswering(gateway.App{State: "needs-setup"}) {
		t.Error("appNotAnswering tells a first-run setup from an address that is not answering")
	}
}

// A template install an AI started whose setup stopped shows on its card
// as needing the customer's input, with the gateway's reason in their
// words, never as setting up.
func TestAppTileSetupStopped(t *testing.T) {
	s := &Server{}
	in := &Install{ID: "w1"}
	why := "The build of yard/site did not pass (npm run build failed)."
	a := gateway.App{ID: strings.Repeat("a", 32), Name: "acme", Template: "website", State: "new", SetupStopped: why}
	tile := s.appTileOf(in, a, time.Now())
	if tile.State != shownNeedsInput || tile.Word != "Needs your input" || tile.NotAnswering {
		t.Fatalf("tile: %+v", tile)
	}
	if !strings.Contains(tile.Why, why) || tile.Todo == "" || tile.Line == "" || tile.Open != "" {
		t.Fatalf("tile: %+v", tile)
	}
	a.SetupStopped = ""
	if tile := s.appTileOf(in, a, time.Now()); tile.State != shownSettingUp || strings.Contains(tile.Why, why) {
		t.Fatalf("tile of an install still setting up: %+v", tile)
	}
}

// Each cause has its own sentence, the status where it has one, and when
// the address was last checked; and what to do, from the same table.
func TestHealthReasonWords(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	at := now.Add(-3 * time.Minute)
	for cause, want := range map[string]string{
		model.ProbeCauseNotFound:    `Its address answers "page not found" (404). Last checked 3 minutes ago.`,
		model.ProbeCauseNoDeploy:    "It isn't online yet: nothing has been deployed to it. Last checked 3 minutes ago.",
		model.ProbeCauseServerError: "Its address answers with a server error (502). Last checked 3 minutes ago.",
		model.ProbeCauseClientError: "Its address refuses requests (502). Last checked 3 minutes ago.",
		model.ProbeCauseTimeout:     "Its address took too long to answer. Last checked 3 minutes ago.",
		model.ProbeCauseTLS:         "Its address's security certificate isn't working. Last checked 3 minutes ago.",
		model.ProbeCauseDNS:         "Its address can't be found. Last checked 3 minutes ago.",
		model.ProbeCauseRefused:     "Its address isn't accepting connections. Last checked 3 minutes ago.",
		"something-new":             "Its address isn't answering. Last checked 3 minutes ago.",
	} {
		h := healthOf(model.HealthDown, cause, 502, at)
		if got := healthReason(h, now); got != want {
			t.Errorf("%s: %q, want %q", cause, got, want)
		}
		if healthFix(h) == "" {
			t.Errorf("%s: no line says what to do", cause)
		}
		for _, never := range []string{"Traefik", "pod", "probe", "down", "failed", "%d", "{status}"} {
			if strings.Contains(healthReason(h, now)+healthFix(h), never) {
				t.Errorf("%s: the words hold %q", cause, never)
			}
		}
	}
	if got := healthFix(healthOf(model.HealthDown, model.ProbeCauseNoDeploy, 404, at)); got != "Deploy it from its setup page" {
		t.Errorf("no_deploy: %q", got)
	}
	if got := healthFix(healthOf(model.HealthDown, model.ProbeCauseNotFound, 404, at)); got != "Check that your app serves its home page" {
		t.Errorf("not_found: %q", got)
	}
	// No status: the sentence leaves the brackets out; never checked: no
	// "Last checked".
	h := &gateway.AppHealth{State: model.HealthDown, Cause: model.ProbeCauseServerError}
	if got := healthReason(h, now); got != "Its address answers with a server error." {
		t.Errorf("no status, never checked: %q", got)
	}
}

// An incident row: how long it lasted, when it ended (or that it goes
// on), and its cause in a few words.
func TestIncidentWords(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	ended := now.Add(-2 * time.Hour)
	inc := gateway.Incident{App: model.IncidentApp{Name: "blog"}, StartedAt: ended.Add(-12 * time.Minute), EndedAt: &ended, Cause: model.ProbeCauseNotFound}
	if got := incidentText(inc, now); got != "Not answering for 12 min, ended 2 h ago — page not found" {
		t.Errorf("ended: %q", got)
	}
	open := gateway.Incident{StartedAt: now.Add(-40 * time.Minute), Cause: model.ProbeCauseTimeout}
	if got := incidentText(open, now); got != "Not answering for 40 min so far — too slow to answer" {
		t.Errorf("open: %q", got)
	}
	for d, want := range map[time.Duration]string{30 * time.Second: "under 1 min", 5 * time.Minute: "5 min", 3 * time.Hour: "3 h", 72 * time.Hour: "3 days"} {
		if got := spanWords(d); got != want {
			t.Errorf("spanWords(%v) = %q, want %q", d, got, want)
		}
	}
	// The last 7 days only, newest first, at most healthIncidents.
	var all []gateway.Incident
	for i := range 9 {
		end := now.Add(-time.Duration(i) * 24 * time.Hour)
		all = append(all, gateway.Incident{ID: int64(i), StartedAt: end.Add(-time.Minute), EndedAt: &end})
	}
	got := recentIncidents(all, now)
	if len(got) != healthIncidents || got[0].ID != 0 || got[len(got)-1].ID != int64(healthIncidents-1) {
		t.Errorf("recent incidents: %+v", got)
	}
	old := now.Add(-8 * 24 * time.Hour)
	if got := recentIncidents([]gateway.Incident{{StartedAt: old.Add(-time.Hour), EndedAt: &old}, {StartedAt: old}}, now); len(got) != 1 || got[0].EndedAt != nil {
		t.Errorf("an incident that ended 8 days ago is shown, or an open one is not: %+v", got)
	}
}

// An app whose address is not answering still runs: MCP clients can call
// its tools, so How it fits together keeps its MCP line.
func TestFitKeepsMCPForNotAnswering(t *testing.T) {
	a := fitOf("shop", "shop", "ghost", shownNeedsInput, true)
	a.NotAnswering = true
	setup := fitOf("blog", "blog", "ghost", shownNeedsInput, false)
	v := buildFit(fitInput{Workspace: "Hatch", Apps: []fitApp{a, setup}})
	if n := len(edgesOf(v, "mcp")); n != 1 {
		t.Errorf("%d MCP lines, want 1 (to shop only)", n)
	}
	if !slices.Contains(v.Words, fitWordsMCP) {
		t.Errorf("the words leave out MCP clients: %v", v.Words)
	}
}
