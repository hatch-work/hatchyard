package console

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// saveTeamSettings posts the Team page's settings form as b, ticking on.
func saveTeamSettings(b *browser, on ...string) *httpResult {
	form := url.Values{"csrf": {b.csrf("/team")}}
	for _, n := range on {
		form.Set(n, "on")
	}
	rec := b.do("POST", "/team/settings", form)
	return &httpResult{code: rec.Code, body: rec.Body.String()}
}

// settingsPuts is a copy of the PUTs of team settings the fake got.
func (g *fakeGateway) settingsPuts() []gateway.TeamSettings {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]gateway.TeamSettings(nil), g.env.settingsPuts...)
}

// Every team setting has its words on the Team page.
func TestTeamSettingWordsCoverEverySetting(t *testing.T) {
	for name := range gateway.TeamSettingDefaults {
		if w := teamSettingWords[name]; w.Label == "" || w.Help == "" {
			t.Errorf("team setting %s has no words", name)
		}
	}
}

// A team admin sees the setting off by default, turns it on: it is
// stored at the next version, audited with old and new, and every server
// of the team is sent the whole settings with their hash.
func TestTeamSettingAdminTurnsOn(t *testing.T) {
	f := newAppTeam(t)
	page := f.admin.do("GET", "/team", nil).Body.String()
	for _, want := range []string{`action="/team/settings"`, `name="ai_secret_values"`, "Let AI tools set secret values.",
		"When off, an AI can add a secret&#39;s name and a person pastes the value here."} {
		if !strings.Contains(page, want) {
			t.Errorf("the Team page lacks %q", want)
		}
	}
	if strings.Contains(between(page, `name="ai_secret_values"`, ">"), "checked") {
		t.Error("the setting is on by default")
	}
	res := saveTeamSettings(f.admin, gateway.TeamSettingAISecretValues)
	if res.code != http.StatusOK || !strings.Contains(res.body, "Saved.") {
		t.Fatalf("save: %d %s", res.code, res.body)
	}
	cur, err := f.e.store.TeamSettings(settingsTeam(t, f))
	if err != nil || cur.Version != teamSettingsFirstVersion+1 || !cur.Values[gateway.TeamSettingAISecretValues] {
		t.Fatalf("stored: %+v %v", cur, err)
	}
	puts := f.g.settingsPuts()
	if len(puts) != 1 {
		t.Fatalf("%d pushes", len(puts))
	}
	want := map[string]bool{gateway.TeamSettingAISecretValues: true}
	if p := puts[0]; p.Version != cur.Version || !p.Settings[gateway.TeamSettingAISecretValues] || len(p.Settings) != len(gateway.TeamSettingDefaults) ||
		p.ContentHash != teamSettingsHash(want) || len(p.ContentHash) != 64 {
		t.Fatalf("pushed %+v", p)
	}
	if n := f.auditCount("team_setting_changed", "team "+strconv.FormatInt(settingsTeam(t, f), 10)+": ai_secret_values off → on"); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
	if !strings.Contains(between(f.admin.do("GET", "/team", nil).Body.String(), `name="ai_secret_values"`, ">"), "checked") {
		t.Error("the page does not show it on")
	}
	// The same again changes nothing and sends nothing.
	if res := saveTeamSettings(f.admin, gateway.TeamSettingAISecretValues); !strings.Contains(res.body, "Nothing changed.") || len(f.g.settingsPuts()) != 1 {
		t.Fatalf("again: %s %d", res.body, len(f.g.settingsPuts()))
	}
	// Unticked is off.
	saveTeamSettings(f.admin)
	if cur, _ := f.e.store.TeamSettings(settingsTeam(t, f)); cur.Values[gateway.TeamSettingAISecretValues] || cur.Version != teamSettingsFirstVersion+2 {
		t.Fatalf("off again: %+v", cur)
	}
}

// Only team admins see or change it: a developer's page has no form and a
// forged post is refused, as is a contributor's.
func TestTeamSettingNotForOthers(t *testing.T) {
	f := newAppTeam(t)
	if page := f.dev.do("GET", "/team", nil).Body.String(); strings.Contains(page, "/team/settings") || strings.Contains(page, "ai_secret_values") {
		t.Error("a developer sees the team settings")
	}
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		rec := b.do("POST", "/team/settings", url.Values{"csrf": {b.csrf("/account")}, gateway.TeamSettingAISecretValues: {"on"}})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if cur, _ := f.e.store.TeamSettings(settingsTeam(t, f)); cur.Values[gateway.TeamSettingAISecretValues] || cur.Version != teamSettingsFirstVersion {
		t.Fatalf("changed: %+v", cur)
	}
	if n := len(f.g.settingsPuts()); n != 0 {
		t.Fatalf("%d pushes", n)
	}
}

// The resync sends every server its team's current settings, also when
// nothing changed (a server restored from a backup catches up).
func TestTeamSettingsResync(t *testing.T) {
	f := newAppTeam(t)
	f.e.srv.syncTeamSettings(context.Background())
	puts := f.g.settingsPuts()
	if len(puts) != 1 || puts[0].Version != teamSettingsFirstVersion || puts[0].Settings[gateway.TeamSettingAISecretValues] {
		t.Fatalf("defaults: %+v", puts)
	}
	saveTeamSettings(f.admin, gateway.TeamSettingAISecretValues)
	f.e.srv.SweepIssuers(context.Background())
	puts = f.g.settingsPuts()
	if last := puts[len(puts)-1]; last.Version != teamSettingsFirstVersion+1 || !last.Settings[gateway.TeamSettingAISecretValues] {
		t.Fatalf("after change: %+v", puts)
	}
}

// A server with a newer version (the console's database came back from an
// older backup) refuses as stale: the console takes its version + 1 and
// sends once more, and keeps that version.
func TestTeamSettingsStaleRetry(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.env.settings = &gateway.TeamSettings{Version: 9, ContentHash: "other", Settings: map[string]bool{gateway.TeamSettingAISecretValues: true}}
	f.g.mu.Unlock()
	saveTeamSettings(f.admin, gateway.TeamSettingAISecretValues)
	puts := f.g.settingsPuts()
	if len(puts) != 2 || puts[0].Version != teamSettingsFirstVersion+1 || puts[1].Version != 10 || !puts[1].Settings[gateway.TeamSettingAISecretValues] {
		t.Fatalf("puts: %+v", puts)
	}
	if cur, _ := f.e.store.TeamSettings(settingsTeam(t, f)); cur.Version != 10 || !cur.Values[gateway.TeamSettingAISecretValues] {
		t.Fatalf("stored: %+v", cur)
	}
	// The sweep meets the same again: once more past it.
	f.g.mu.Lock()
	f.g.env.settings = &gateway.TeamSettings{Version: 50, ContentHash: "other"}
	f.g.mu.Unlock()
	if err := f.e.srv.pushTeamSettings(context.Background(), installOf(t, f)); err != nil {
		t.Fatal(err)
	}
	if puts := f.g.settingsPuts(); len(puts) != 4 || puts[3].Version != 51 {
		t.Fatalf("second stale: %+v", puts)
	}
}

// A server older than the route answers 404: logged once, never an error
// for the person.
func TestTeamSettingsOldServer(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.env.noSettings = true
	f.g.mu.Unlock()
	res := saveTeamSettings(f.admin, gateway.TeamSettingAISecretValues)
	if res.code != http.StatusOK || !strings.Contains(res.body, "Saved.") {
		t.Fatalf("save: %d %s", res.code, res.body)
	}
	f.e.srv.syncTeamSettings(context.Background())
	f.e.srv.syncTeamSettings(context.Background())
	if n := strings.Count(f.e.log.String(), "a server takes no team settings yet"); n != 1 {
		t.Fatalf("logged %d times", n)
	}
	if strings.Contains(f.e.log.String(), "could not be sent its team's settings") {
		t.Fatal("a 404 is logged as a failure")
	}
}

// settingsTeam is the team of f's admin.
func settingsTeam(t *testing.T, f *appTeam) int64 {
	t.Helper()
	return installOf(t, f).TeamID
}

// installOf is f's workspace.
func installOf(t *testing.T, f *appTeam) *Install {
	t.Helper()
	ins, err := f.e.store.allInstalls()
	if err != nil || len(ins) != 1 {
		t.Fatalf("installs: %v %d", err, len(ins))
	}
	return &ins[0]
}

// A server that can't be reached when a setting is saved: the setting is
// kept, and the admin is told when that server gets it.
func TestTeamSettingSavedWhileAServerIsDown(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.down = http.StatusBadGateway
	f.g.mu.Unlock()
	r := saveTeamSettings(f.admin, gateway.TeamSettingAISecretValues)
	f.g.mu.Lock()
	f.g.down = 0
	f.g.mu.Unlock()
	want := "Saved. A server that couldn&#39;t be reached right now gets it within " + plainMinutes(issuerSweepEvery.Minutes()) + "."
	if r.code != http.StatusOK || !strings.Contains(r.body, want) {
		t.Fatalf("save: %d %s", r.code, between(r.body, "<main", "</main>"))
	}
	ts, err := f.e.store.TeamSettings(settingsTeam(t, f))
	if err != nil || !ts.Values[gateway.TeamSettingAISecretValues] {
		t.Fatalf("not kept: %+v %v", ts, err)
	}
}
