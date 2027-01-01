package console

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/vault"
)

// A team admin cannot take /admin away from the console's only site admin,
// by removing them from the team or by making them a contributor whose
// access ends.
func TestTeamAdminCannotLockOutSiteAdmin(t *testing.T) {
	for _, how := range []string{"remove", "demote"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t, "")
			siteID := e.addAccount("site@example.test", "a long test password", true)
			site := e.browser("192.0.2.150")
			site.mustSignIn("site@example.test", "a long test password")
			other, _ := joinTeam(t, site, "co-admin@example.test", "admin", "", "192.0.2.151")
			tok := other.csrf("/team")
			switch how {
			case "remove":
				if rec := other.do("POST", "/team/members/"+itoa(siteID)+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusOK {
					t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
				}
				site.mustSignIn("site@example.test", "a long test password")
			case "demote":
				if rec := other.do("POST", "/team/members/"+itoa(siteID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"contributor"}, "days": {"1"}}); rec.Code != http.StatusOK {
					t.Fatalf("demote: %d %s", rec.Code, rec.Body.String())
				}
				e.clock.Advance(25 * time.Hour)
				site.mustSignIn("site@example.test", "a long test password")
			}
			if rec := site.do("GET", "/credentials", nil); rec.Code != http.StatusForbidden {
				t.Fatalf("team pages after %s: %d", how, rec.Code)
			}
			if rec := site.do("GET", "/admin", nil); rec.Code != http.StatusOK {
				t.Fatalf("/admin after %s: %d", how, rec.Code)
			}
			ended := site.do("GET", "/workspaces", nil).Body.String()
			if !strings.Contains(ended, `href="/admin"`) {
				t.Fatal("the ended page has no way to /admin for a site admin")
			}
			// The site admin still runs the console: invites work.
			tok = site.csrf("/admin")
			if rec := site.do("POST", "/admin/invites", url.Values{"csrf": {tok}}); rec.Code != http.StatusCreated {
				t.Fatalf("site admin invite after %s: %d", how, rec.Code)
			}
			// And the last site admin still cannot be turned off.
			if err := e.store.SetDisabled(siteID, true, e.clock.Now()); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("disable the last site admin: %v", err)
			}
		})
	}
}

// A turned-off account is not a member: its bound personal credentials stop
// resolving, it is not listed, and it cannot be acted on as a member.
func TestDisabledAccountIsNotAMember(t *testing.T) {
	f := newTeam(t)
	team := teamOf(t, f.e, f.adminID)
	ctx := t.Context()
	dm, _ := f.e.store.MembershipOf(f.devID)
	if err := f.e.srv.vault.Bind(ctx, dm.vaultMember(), f.devP, "app-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.srv.vault.Resolve(ctx, team, "app-1", vault.Ref{CredentialID: f.devP}); err != nil {
		t.Fatalf("before: %v", err)
	}
	if err := f.e.store.SetDisabled(f.devID, true, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.srv.vault.Resolve(ctx, team, "app-1", vault.Ref{CredentialID: f.devP}); !errors.Is(err, vault.ErrUnusable) {
		t.Fatalf("a turned-off owner's credential resolved: %v", err)
	}
	if _, err := f.e.store.TeamMember(team, f.devID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("team member lookup: %v", err)
	}
	if strings.Contains(f.admin.do("GET", "/team", nil).Body.String(), "dev@example.test") {
		t.Fatal("the team page lists a turned-off account")
	}
	// Turned on again, it resolves again.
	if err := f.e.store.SetDisabled(f.devID, false, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.srv.vault.Resolve(ctx, team, "app-1", vault.Ref{CredentialID: f.devP}); err != nil {
		t.Fatalf("after turning on: %v", err)
	}
}

// A turned-off admin does not count toward the last-admin rule.
func TestDisabledAdminDoesNotCount(t *testing.T) {
	f := newTeam(t)
	tok := f.admin.csrf("/team")
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"admin"}}); rec.Code != http.StatusOK {
		t.Fatalf("promote: %d", rec.Code)
	}
	if err := f.e.store.SetDisabled(f.devID, true, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.adminID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"developer"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("the last turned-on admin stepped down: %d", rec.Code)
	}
}

func teamInvite(t *testing.T, b *browser, role, days string) (*http.Response, string) {
	t.Helper()
	rec := b.do("POST", "/team/invites", url.Values{"csrf": {b.csrf("/team")}, "role": {role}, "days": {days}})
	m := inviteLinkRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		return rec.Result(), ""
	}
	return rec.Result(), "/invite/" + m[2]
}

func TestTeamInvites(t *testing.T) {
	f := newTeam(t)
	team := teamOf(t, f.e, f.adminID)

	// Admin invites last 48 hours; others 7 days.
	_, adminLink := teamInvite(t, f.admin, "admin", "")
	_, devLink := teamInvite(t, f.admin, "developer", "")
	invs, _ := f.e.store.ListTeamInvites(team, 50)
	now := f.e.clock.Now()
	for _, inv := range invs {
		want := now.Add(7 * 24 * time.Hour)
		if inv.Role == RoleAdmin {
			want = now.Add(48 * time.Hour)
		}
		if !inv.Used && !inv.ExpiresAt.Equal(want) {
			t.Errorf("%s invite expires %v, want %v", inv.Role, inv.ExpiresAt, want)
		}
	}
	page := f.admin.do("GET", "/team", nil).Body.String()
	if !strings.Contains(page, "/withdraw") {
		t.Fatal("the team page offers no way to withdraw invites")
	}

	// Withdrawing: the link stops working.
	var devInvite int64
	f.e.store.db.QueryRow(`SELECT id FROM invites WHERE team_id = ? AND role = 'developer' AND used_at IS NULL ORDER BY id DESC LIMIT 1`, team).Scan(&devInvite)
	tok := f.admin.csrf("/team")
	if rec := f.dev.do("POST", "/team/invites/"+itoa(devInvite)+"/withdraw", url.Values{"csrf": {f.dev.csrf("/account")}}); rec.Code != http.StatusForbidden {
		t.Fatalf("a developer withdrew: %d", rec.Code)
	}
	if rec := f.admin.do("POST", "/team/invites/"+itoa(devInvite)+"/withdraw", url.Values{"csrf": {tok}}); rec.Code != http.StatusOK {
		t.Fatalf("withdraw: %d", rec.Code)
	}
	if rec := f.admin.do("POST", "/team/invites/"+itoa(devInvite)+"/withdraw", url.Values{"csrf": {tok}}); rec.Code != http.StatusNotFound {
		t.Fatalf("withdraw twice: %d", rec.Code)
	}
	if rec := f.e.browser("192.0.2.160").do("GET", devLink, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("a withdrawn invite still opens: %d", rec.Code)
	}

	// At most 20 open invites; withdrawn and used ones do not count.
	var open int
	f.e.store.db.QueryRow(`SELECT count(*) FROM invites WHERE team_id = ? AND used_at IS NULL AND withdrawn_at IS NULL`, team).Scan(&open)
	for i := open; i < maxOpenTeamInvites; i++ {
		if res, _ := teamInvite(t, f.admin, "developer", ""); res.StatusCode != http.StatusCreated {
			t.Fatalf("invite %d: %d", i+1, res.StatusCode)
		}
	}
	if res, _ := teamInvite(t, f.admin, "developer", ""); res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("invite past the cap: %d", res.StatusCode)
	}

	// An admin invite stops working after 48 hours.
	f.e.clock.Advance(49 * time.Hour)
	if rec := f.e.browser("192.0.2.161").do("GET", adminLink, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("an admin invite works after 48 hours: %d", rec.Code)
	}
}

// Invites stop working when their maker leaves the team or stops being its
// admin, whether or not anyone withdrew them.
func TestTeamInvitesDieWithTheirMaker(t *testing.T) {
	for _, how := range []string{"demote", "remove", "disable"} {
		t.Run(how, func(t *testing.T) {
			f := newTeam(t)
			tok := f.admin.csrf("/team")
			if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"admin"}}); rec.Code != http.StatusOK {
				t.Fatalf("promote: %d", rec.Code)
			}
			_, link := teamInvite(t, f.dev, "admin", "")
			if link == "" {
				t.Fatal("no invite")
			}
			switch how {
			case "demote":
				f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"developer"}})
			case "remove":
				f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/remove", url.Values{"csrf": {tok}})
			case "disable":
				if err := f.e.store.SetDisabled(f.devID, true, f.e.clock.Now()); err != nil {
					t.Fatal(err)
				}
			}
			b := f.e.browser("192.0.2.170")
			if rec := b.do("GET", link, nil); rec.Code != http.StatusNotFound {
				t.Fatalf("the invite still opens after its maker's %s: %d", how, rec.Code)
			}
			if rec := signUpRaw(b, link, "back@example.test", "a long test password"); rec.Code == http.StatusSeeOther {
				t.Fatalf("signed up with the invite after its maker's %s", how)
			}
			if _, err := f.e.store.AccountByEmail("back@example.test"); !errors.Is(err, ErrNotFound) {
				t.Fatal("an account was made")
			}
		})
	}
}

// A developer made a contributor loses the bindings of their credentials:
// contributors do not bind.
func TestDemotionToContributorDropsBindings(t *testing.T) {
	f := newTeam(t)
	team := teamOf(t, f.e, f.adminID)
	ctx := t.Context()
	dm, _ := f.e.store.MembershipOf(f.devID)
	if err := f.e.srv.vault.Bind(ctx, dm.vaultMember(), f.devP, "app-1"); err != nil {
		t.Fatal(err)
	}
	tok := f.admin.csrf("/team")
	if rec := f.admin.do("POST", "/team/members/"+itoa(f.devID)+"/role", url.Values{"confirm": {"yes"}, "csrf": {tok}, "role": {"contributor"}, "days": {"30"}}); rec.Code != http.StatusOK {
		t.Fatalf("demote: %d", rec.Code)
	}
	if _, err := f.e.srv.vault.Resolve(ctx, team, "app-1", vault.Ref{CredentialID: f.devP}); !errors.Is(err, vault.ErrUnusable) {
		t.Fatalf("a contributor's credential still resolves: %v", err)
	}
	if users, _ := f.e.srv.vault.UsersOf(ctx, team, f.devP); len(users) != 0 {
		t.Fatalf("bindings left: %+v", users)
	}
}

// Contributors see no Team link; developers and admins do.
func TestTeamLinkByRole(t *testing.T) {
	f := newTeam(t)
	for who, b := range map[string]*browser{"admin": f.admin, "dev": f.dev, "con": f.con} {
		body := b.do("GET", "/credentials", nil).Body.String()
		if got, want := strings.Contains(body, `href="/team"`), who != "con"; got != want {
			t.Errorf("%s: team link %v, want %v", who, got, want)
		}
	}
}
