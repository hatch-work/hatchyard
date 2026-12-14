package console

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// Add it back is a team admin's alone for now: a developer is told why.
func TestActingEnvWireAdminOnly(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	for _, b := range []*browser{f.dev, f.con} {
		rec := b.do("POST", path+"/wire", url.Values{"csrf": {b.csrf(path)}, "component": {"web"}})
		if rec.Code != http.StatusForbidden || !strings.Contains(html.UnescapeString(rec.Body.String()), envWireAdminText) {
			t.Fatalf("wire: %d %s", rec.Code, between(rec.Body.String(), "<main", "</main>"))
		}
	}
}

// A restore needs Confirm it's you, and goes as the admin.
func TestActingRestoreConfirmsAndActsAsAdmin(t *testing.T) {
	f := newAppTeam(t)
	path := "/installs/" + f.adminIn + "/backups"
	f.e.clock.Advance(SecretStepUpWindow + 1)
	rec := f.admin.do("POST", path+"/restore", url.Values{"csrf": {f.admin.csrf(path)}, "item": {"app:" + strings.Repeat("e", 32)},
		"snapshot": {"abcdef12"}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), stepUpPath) || !strings.Contains(rec.Header().Get("Location"), "for=restore") {
		t.Fatalf("stale restore: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := f.auditCount("backup_restore_refused", "stack "+gwInstallID+" item app:"+strings.Repeat("e", 32)+" snapshot abcdef12: not confirmed recently"); n != 1 {
		t.Errorf("%d refusals audited", n)
	}
	if got := actingOn(f, 0, "POST", "/api/installs"); len(got) != 0 {
		t.Fatalf("a stale restore was sent: %+v", got)
	}
}

// A bought domain's deploy goes as who chose its app; when they left the
// team nothing is changed, the domain needs the team's input, and an
// admin choosing its app again points it as theirs.
func TestActingDomainPointer(t *testing.T) {
	p := newPointEnv(t)
	p.ownApp(shopSiteApp)
	p.payFor("")
	_, team := p.adminTeam()
	p.memberAs(RoleDeveloper)
	var leaverID int64
	if err := p.store.db.QueryRow(`SELECT id FROM accounts WHERE email = ?`, "member1@example.test").Scan(&leaverID); err != nil {
		t.Fatal(err)
	}
	if err := p.store.SetBoughtTarget(team, pointName, p.installID, shopSiteApp, leaverID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.db.Exec(`DELETE FROM memberships WHERE account_id = ?`, leaverID); err != nil {
		t.Fatal(err)
	}
	writes := len(recordWrites(p.reg))
	p.srv.pointBought(context.Background(), p.boughtNow())
	if n := p.upgrades(shopSiteApp); n != 0 || len(recordWrites(p.reg)) != writes {
		t.Fatalf("pointed after its chooser left: %d upgrades, %d writes", n, len(recordWrites(p.reg))-writes)
	}
	for _, where := range []string{"/domains", "/domains/" + pointName} {
		body := html.UnescapeString(plainText(p.admin().do("GET", where, nil).Body.String()))
		if !strings.Contains(body, "Needs your input") || !strings.Contains(body, domainPointerLeftText) {
			t.Errorf("%s: %s", where, body)
		}
	}
	// The admin chooses the same app again: pointed, as them.
	adminID, _ := p.adminTeam()
	n := len(p.gw.actingSeen())
	b := p.admin()
	rec := b.do("POST", "/domains/"+pointName+"/app", url.Values{"csrf": {b.csrf("/domains/" + pointName)}, "app": {p.appValue(shopSiteApp)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("choose again: %d", rec.Code)
	}
	if d := p.boughtNow(); d.PointedAt == nil || d.PointedBy != adminID {
		t.Fatalf("bought %+v", d)
	}
	var got []string
	for _, c := range p.gw.actingSeen()[n:] {
		if c.Method == "POST" && c.Path == "/api/installs" && c.Acting != nil {
			got = append(got, c.Acting.Member+" "+c.Acting.Role)
		}
	}
	if len(got) != 1 || got[0] != subjectOf(adminID)+" admin" {
		t.Fatalf("the deploy's acting %v", got)
	}
}

// The console's own pushes that just read the gateway's release go by it:
// none to an older one even when no check-in says so, {"operator":true}
// to a newer one, and by the check-in when it is not known.
func TestActingConsoleAtLiveRelease(t *testing.T) {
	f := newAppTeam(t)
	in := *installOf(t, f)
	f.e.srv.uncheckedGatewayVersion = ""
	for _, tc := range []struct {
		checkin, live string
		operator      bool
	}{
		{"", "v0.3.14", false}, {"", minActingGatewayVersion, true}, {"", "", true},
		{"v0.3.14", minActingGatewayVersion, true}, {"v0.3.14", "", false}, {minActingGatewayVersion, "v0.3.14", false},
	} {
		if _, err := f.e.store.db.Exec(`UPDATE installs SET checkin_version = ?, last_checkin_at = ?`, tc.checkin, ts(f.e.clock.Now())); err != nil {
			t.Fatal(err)
		}
		a := client.ActingFrom(f.e.srv.asConsoleAt(context.Background(), in, tc.live))
		if got := a != nil && a.Who.Operator; got != tc.operator {
			t.Errorf("check-in %q, live %q: operator %v", tc.checkin, tc.live, got)
		}
	}
}
