package console

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// saveTeamChanges posts the Team page's Changes section as b.
func saveTeamChanges(b *browser, form url.Values) *httpResult {
	form.Set("csrf", b.csrf("/team"))
	rec := b.do("POST", teamChangesPath, form)
	return &httpResult{code: rec.Code, body: rec.Body.String()}
}

// weekdayWindow is the form of one window, Monday to Friday, 09:00-17:00,
// and one freeze, in Europe/Amsterdam.
func weekdayWindow() url.Values {
	return url.Values{"time_zone": {"Europe/Amsterdam"}, "go_live": {"windows"}, "windows": {"1"},
		"w0-day": {"1", "2", "3", "4", "5"}, "w0-start": {"09:00"}, "w0-end": {"17:00"},
		"freezes": {"1"}, "f0-from": {"2026-12-24"}, "f0-to": {"2026-12-27"}, "f0-reason": {"Holidays"}}
}

// An admin sees the section at its day-1 values: any time, the zone
// field empty for the browser to fill (console.js), and a blank window.
func TestTeamChangesSection(t *testing.T) {
	f := newAppTeam(t)
	page := f.admin.do("GET", "/team", nil).Body.String()
	assertHas(t, "team", page, `action="/team/changes"`, `name="time_zone" type="text" value=""`, "data-tz-default",
		`name="go_live" value="any" checked`, `name="w0-start"`, `name="f0-from"`, `action="/team/members/`+itoa(f.devID)+`/approver"`, "Approves as an admin")
	if strings.Contains(page, "<script>") {
		t.Fatal("an inline script")
	}
	if dev := f.dev.do("GET", "/team", nil).Body.String(); strings.Contains(dev, `action="/team/changes"`) || strings.Contains(dev, "/approver") {
		t.Fatal("a developer sees the admin's forms")
	}
}

// Saving windows and a freeze keeps them, audits it and sends every
// server the policy at once, in the team's zone.
func TestTeamChangesSaveWindows(t *testing.T) {
	f := newAppTeam(t)
	res := saveTeamChanges(f.admin, weekdayWindow())
	if res.code != http.StatusOK || !strings.Contains(res.body, "Saved.") {
		t.Fatalf("save: %d %s", res.code, between(res.body, "<main", "</main>"))
	}
	team := settingsTeam(t, f)
	sch, err := f.e.store.ChangeSchedule(team)
	if err != nil || sch.AnyTime || len(sch.Windows) != 1 || len(sch.Windows[0].Days) != 5 || sch.Windows[0].Start != "09:00" || len(sch.Freezes) != 1 || sch.Freezes[0].ID == "" {
		t.Fatalf("stored: %+v %v", sch, err)
	}
	if tz, _ := f.e.store.TeamTimeZone(team); tz != "Europe/Amsterdam" {
		t.Fatalf("zone %q", tz)
	}
	puts := f.g.policyPuts()
	if len(puts) != 1 {
		t.Fatalf("%d puts", len(puts))
	}
	if p := puts[0]; p.TimeZone != "Europe/Amsterdam" || p.AnyTime || len(p.Windows) != 1 || p.Windows[0].Days[0] != time.Monday || len(p.Freezes) != 1 || p.Freezes[0].Reason != "Holidays" {
		t.Fatalf("pushed %+v", p)
	}
	if n := f.auditCount("change_policy_changed", "team "+itoa(team)+": zone Europe/Amsterdam, 1 window, 1 freeze"); n != 1 {
		t.Fatalf("%d audit rows", n)
	}
	// The page draws them back, with room for one more of each.
	page := f.admin.do("GET", "/team", nil).Body.String()
	assertHas(t, "team", page, `value="Europe/Amsterdam"`, `name="go_live" value="windows" checked`, `name="w0-day" value="1" checked`,
		`name="w1-start"`, `value="Holidays"`, `name="f1-from"`)
	// Removing the freeze and going back to any time.
	f2 := url.Values{"time_zone": {"Europe/Amsterdam"}, "go_live": {"any"}, "windows": {"1"}, "w0-day": {"1"}, "w0-start": {"09:00"}, "w0-end": {"17:00"},
		"freezes": {"1"}, "f0-id": {sch.Freezes[0].ID}, "f0-from": {"2026-12-24"}, "f0-to": {"2026-12-27"}, "f0-remove": {"on"}}
	if res := saveTeamChanges(f.admin, f2); res.code != http.StatusOK {
		t.Fatalf("second save: %d", res.code)
	}
	puts = f.g.policyPuts()
	if p := puts[len(puts)-1]; !p.AnyTime || len(p.Freezes) != 0 || p.Version != 2 {
		t.Fatalf("pushed %+v", p)
	}
}

// What would leave nothing able to go live, or that a server would
// refuse, is refused with words and nothing kept; the form comes back as
// sent.
func TestTeamChangesRefusals(t *testing.T) {
	f := newAppTeam(t)
	for name, c := range map[string]struct {
		form url.Values
		want string
	}{
		"no windows":   {url.Values{"time_zone": {"Europe/Amsterdam"}, "go_live": {"windows"}}, changeWindowsNoneText},
		"bad zone":     {url.Values{"time_zone": {"Mars/Olympus"}, "go_live": {"any"}}, changeZoneText},
		"local zone":   {url.Values{"time_zone": {"Local"}, "go_live": {"any"}}, changeZoneText},
		"no zone":      {url.Values{"go_live": {"windows"}, "windows": {"1"}, "w0-day": {"1"}, "w0-start": {"09:00"}, "w0-end": {"17:00"}}, "Choose your team's time zone first"},
		"no days":      {url.Values{"time_zone": {"UTC"}, "go_live": {"windows"}, "windows": {"1"}, "w0-start": {"09:00"}, "w0-end": {"17:00"}}, "Tick the days of window 1."},
		"bad time":     {url.Values{"time_zone": {"UTC"}, "go_live": {"windows"}, "windows": {"1"}, "w0-day": {"1"}, "w0-start": {"9am"}, "w0-end": {"17:00"}}, "Give window 1 a start and an end"},
		"freeze order": {url.Values{"time_zone": {"UTC"}, "go_live": {"any"}, "freezes": {"1"}, "f0-from": {"2026-12-27"}, "f0-to": {"2026-12-24"}}, "Freeze 1 ends before it starts."},
	} {
		res := saveTeamChanges(f.admin, c.form)
		if res.code != http.StatusBadRequest || !strings.Contains(res.body, html.EscapeString(c.want)) {
			t.Errorf("%s: %d %s", name, res.code, between(res.body, `role="alert"`, "</p>"))
		}
	}
	if sch, _ := f.e.store.ChangeSchedule(settingsTeam(t, f)); !sch.AnyTime || len(sch.Windows) != 0 {
		t.Fatalf("kept: %+v", sch)
	}
	if n := len(f.g.policyPuts()); n != 0 {
		t.Fatalf("%d puts", n)
	}
	// The form comes back with what was typed.
	res := saveTeamChanges(f.admin, url.Values{"time_zone": {"Mars/Olympus"}, "go_live": {"windows"}, "windows": {"1"}, "w0-day": {"3"}, "w0-start": {"10:00"}, "w0-end": {"11:00"}})
	assertHas(t, "refused", res.body, `value="Mars/Olympus"`, `name="w0-day" value="3" checked`, `value="10:00"`)
}

// Saving needs a recent sign-in; developers and contributors may not.
func TestTeamChangesStepUpAndRoles(t *testing.T) {
	f := newAppTeam(t)
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		rec := b.do("POST", teamChangesPath, url.Values{"csrf": {b.csrf("/account")}, "go_live": {"any"}})
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	f.e.clock.Advance(time.Hour)
	page := f.admin.do("GET", "/team", nil).Body.String()
	assertHas(t, "stale", page, html.EscapeString(stepUpWords[stepUpChangeRules].Text), html.EscapeString(stepUpHrefFor("/team#h-team-changes", stepUpChangeRules)))
	if res := saveTeamChanges(f.admin, weekdayWindow()); res.code != http.StatusForbidden {
		t.Fatalf("stale save: %d", res.code)
	}
	if res := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/approver", url.Values{"csrf": {f.admin.csrf("/team")}, "approver": {"on"}}); res.Code != http.StatusForbidden {
		t.Fatalf("stale approver: %d", res.Code)
	}
	if n := len(f.g.policyPuts()); n != 0 {
		t.Fatalf("%d puts", n)
	}
}

// The per-member switch: an admin lets a developer approve, which every
// server hears at once, and turns it off again. An admin takes no mark.
func TestTeamApproverSwitch(t *testing.T) {
	f := newAppTeam(t)
	post := func(id int64, v string) *httpResult {
		rec := f.admin.do("POST", "/team/members/"+itoa(id)+"/approver", url.Values{"csrf": {f.admin.csrf("/team")}, "approver": {v}})
		return &httpResult{code: rec.Code, body: rec.Body.String()}
	}
	if res := post(f.devID, "on"); res.code != http.StatusOK || !strings.Contains(res.body, "dev@example.test can approve changes now.") {
		t.Fatalf("on: %d", res.code)
	}
	puts := f.g.policyPuts()
	if m, _ := memberOf(puts[len(puts)-1], "dev@example.test"); len(puts) != 1 || !m.Approver {
		t.Fatalf("pushed %+v", puts)
	}
	if page := f.admin.do("GET", "/team", nil).Body.String(); !strings.Contains(page, `<span class="pill pill-ok pill-plain">Can approve changes</span>`) {
		t.Fatal("the page doesn't show it")
	}
	if res := post(f.devID, "off"); res.code != http.StatusOK || !strings.Contains(res.body, "no longer approves") {
		t.Fatalf("off: %d", res.code)
	}
	if m, _ := memberOf(f.g.policyPuts()[1], "dev@example.test"); m.Approver {
		t.Fatal("still an approver")
	}
	if res := post(f.adminID, "on"); res.code != http.StatusBadRequest {
		t.Fatalf("admin: %d", res.code)
	}
	if res := f.dev.do("POST", "/team/members/"+itoa(f.devID)+"/approver", url.Values{"csrf": {f.dev.csrf("/account")}, "approver": {"on"}}); res.Code == http.StatusOK {
		t.Fatal("a developer marked themselves")
	}
	if ap, _ := f.e.store.ChangeApprovers(settingsTeam(t, f)); ap[f.devID] {
		t.Fatal("kept")
	}
}

// Approvers are developers only: a contributor can't be marked; a mark a
// contributor somehow holds counts nowhere (the policy sent, the console's
// own check); and any role change drops the mark.
func TestApproversAreDevelopersOnly(t *testing.T) {
	f := newAppTeam(t)
	team := settingsTeam(t, f)
	con, err := f.e.store.db.Query(`SELECT m.account_id FROM memberships m JOIN accounts a ON a.id = m.account_id WHERE a.email = 'con@example.test'`)
	if err != nil {
		t.Fatal(err)
	}
	var conID int64
	for con.Next() {
		con.Scan(&conID)
	}
	con.Close()
	rec := f.admin.do("POST", "/team/members/"+itoa(conID)+"/approver", url.Values{"csrf": {f.admin.csrf("/team")}, "approver": {"on"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), html.EscapeString(changeContributorText)) {
		t.Fatalf("contributor marked: %d", rec.Code)
	}
	if ap, _ := f.e.store.ChangeApprovers(team); ap[conID] {
		t.Fatal("the mark was kept")
	}
	if page := f.admin.do("GET", "/team", nil).Body.String(); strings.Contains(page, `/team/members/`+itoa(conID)+`/approver`) {
		t.Fatal("the switch is offered on a contributor")
	}
	// A mark a contributor holds anyway (set before this rule) counts
	// nowhere.
	if _, err := f.e.store.SetChangeApprover(team, conID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	f.e.srv.syncChangePolicies(context.Background())
	puts := f.g.policyPuts()
	if m, _ := memberOf(puts[len(puts)-1], "con@example.test"); m.Approver {
		t.Fatal("the policy lists a contributor as an approver")
	}
	f.g.addChange(model.Change{Number: 5, Kind: model.ChangeKindCode, State: model.ChangeWaitingApproval, AppName: "crm", Summary: "x",
		RequestedBy: model.ChangeActor{Member: "424242"}, ApproverSet: model.ChangeApproversAny})
	form := url.Values{"csrf": {f.con.csrf("/installs/" + f.adminIn + "/changes/5")}}
	if rec := f.con.do("POST", "/installs/"+f.adminIn+"/changes/5/approve", form); rec.Code != http.StatusForbidden {
		t.Fatalf("marked contributor approved: %d", rec.Code)
	}
	// A developer's mark goes with a role change, both ways.
	if _, err := f.e.store.SetChangeApprover(team, f.devID, f.adminID, true, f.e.srv.now()); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"contributor", "developer"} {
		rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {f.admin.csrf("/team")}, "role": {role}})
		if rec.Code != http.StatusOK {
			t.Fatalf("role %s: %d", role, rec.Code)
		}
		if ap, _ := f.e.store.ChangeApprovers(team); ap[f.devID] {
			t.Fatalf("after becoming %s the mark is kept", role)
		}
	}
	puts = f.g.policyPuts()
	if m, _ := memberOf(puts[len(puts)-1], "dev@example.test"); m.Approver || m.Role != model.RoleDeveloper {
		t.Fatalf("after the round trip: %+v", m)
	}
}

// A server that refuses the policy is told apart from one that can't be
// reached: the admin hears it was refused and what to do, and the log
// says so at error level.
func TestTeamChangesServerRefuses(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.chg.refusePolicy = "too many members"
	f.g.mu.Unlock()
	res := saveTeamChanges(f.admin, weekdayWindow())
	if res.code != http.StatusOK {
		t.Fatalf("save: %d", res.code)
	}
	body := html.UnescapeString(res.body)
	if !strings.Contains(body, "A server refused it and keeps its last rules.") || strings.Contains(body, "couldn't be reached") {
		t.Fatalf("notice: %s", between(body, "<main", "</main>"))
	}
	if !strings.Contains(f.e.log.String(), "a server refused its team's change policy") || !strings.Contains(f.e.log.String(), "level=ERROR") {
		t.Fatalf("log: %s", f.e.log.String())
	}
}
