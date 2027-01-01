package console

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/mail/mailtest"
)

// Granting or taking away admin is asked first; a change that would be
// refused anyway (the last admin) is refused at once, not asked.
func TestTeamAdminChangeAsksFirst(t *testing.T) {
	f := newTeam(t)
	tok := f.admin.csrf("/team")
	role := func(id int64, to, confirm string) *http.Response {
		v := url.Values{"csrf": {tok}, "role": {to}}
		if confirm != "" {
			v.Set("confirm", confirm)
		}
		rec := f.admin.do("POST", "/team/members/"+itoa(id)+"/role", v)
		res := rec.Result()
		res.Header.Set("X-Body", rec.Body.String())
		return res
	}
	roleOf := func(id int64) Role {
		m, err := f.e.store.MembershipOf(id)
		if err != nil {
			t.Fatal(err)
		}
		return m.Role
	}
	if res := role(f.adminID, "developer", ""); res.StatusCode != http.StatusBadRequest || !strings.Contains(res.Header.Get("X-Body"), "last admin") {
		t.Fatalf("the last admin stepping down was not refused at once: %d", res.StatusCode)
	}
	res := role(f.devID, "admin", "")
	body := res.Header.Get("X-Body")
	if res.StatusCode != http.StatusOK || !strings.Contains(body, "Make dev@example.test an admin?") || !strings.Contains(body, `name="confirm" value="yes"`) || roleOf(f.devID) != RoleDeveloper {
		t.Fatalf("making an admin was not asked first: %d, role %s", res.StatusCode, roleOf(f.devID))
	}
	if role(f.devID, "admin", "yes"); roleOf(f.devID) != RoleAdmin {
		t.Fatal("the confirmed change was not saved")
	}
	if body := role(f.devID, "contributor", "").Header.Get("X-Body"); !strings.Contains(body, "Stop dev@example.test being an admin?") || roleOf(f.devID) != RoleAdmin {
		t.Fatal("taking admin away was not asked first")
	}
	if body := role(f.adminID, "developer", "").Header.Get("X-Body"); !strings.Contains(body, "Stop being an admin?") {
		t.Fatal("stepping down was not asked first")
	}
	// A change that neither grants nor takes away admin saves at once.
	if role(f.conID, "developer", ""); roleOf(f.conID) != RoleDeveloper {
		t.Fatal("a change without admin was asked, not saved")
	}
}

// The Members card: admins get a role select that saves on change, a More
// menu with the rest (no Remove on their own row), and the open invites
// under the members; everyone else the same rows read-only.
func TestTeamPageMemberRows(t *testing.T) {
	f := newTeam(t)
	teamInvite(t, f.admin, "developer", "")
	page := f.admin.do("GET", "/team", nil).Body.String()
	for _, want := range []string{
		`<summary class="btn btn-sm">Invite people</summary>`,
		`id="role-` + itoa(f.devID) + `" name="role" data-autosubmit`,
		`aria-label="More for dev@example.test"`, `aria-label="More for con@example.test"`,
		`action="/team/members/` + itoa(f.devID) + `/remove"`,
		"Open invites", "Anyone with the link", "Withdraw",
		`id="days-` + itoa(f.conID) + `"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the admin's team page has no %q", want)
		}
	}
	for _, never := range []string{`action="/team/members/` + itoa(f.adminID) + `/remove"`, `id="days-` + itoa(f.devID) + `"`, "<table>\n    <tr><th>Email</th>"} {
		if strings.Contains(page, never) {
			t.Errorf("the admin's team page has %q", never)
		}
	}
	// The invite form opens only when asked, or after an invite.
	if strings.Contains(page, `id="invite" open`) {
		t.Error("the invite form is open without being asked")
	}
	dev := f.dev.do("GET", "/team", nil).Body.String()
	if !strings.Contains(dev, "con@example.test") {
		t.Error("a developer does not see the members")
	}
	for _, never := range []string{"data-autosubmit", "Invite people", "More for", "/remove", "Open invites"} {
		if strings.Contains(dev, never) {
			t.Errorf("a developer's team page has %q", never)
		}
	}
}

// An invite locked to an email is also emailed when mail is set up, and
// the copy-once link is shown either way; an unlocked one is not mailed.
func TestTeamInviteMailed(t *testing.T) {
	f := newTeam(t)
	rec := &mailtest.Recorder{}
	f.e.srv.mail = rec
	invite := func(email string) string {
		r := f.admin.do("POST", "/team/invites", url.Values{"csrf": {f.admin.csrf("/team")}, "role": {"developer"}, "email": {email}})
		if r.Code != http.StatusCreated {
			t.Fatalf("invite: %d", r.Code)
		}
		return r.Body.String()
	}
	body := invite("new@example.test")
	m := inviteLinkRe.FindStringSubmatch(body)
	if m == nil || !strings.Contains(body, "We emailed the invite to new@example.test.") || !strings.Contains(body, `id="invite" open`) {
		t.Fatal("the invite page does not show the link and say it was emailed")
	}
	sent := rec.Sent()
	if len(sent) != 1 || sent[0].To != "new@example.test" || sent[0].Subject != inviteSubject || !strings.Contains(sent[0].Text, m[1]) || !strings.Contains(sent[0].Text, "boss@example.test invited you") {
		t.Fatalf("sent %+v", sent)
	}
	rec.Reset()
	invite("")
	if len(rec.Sent()) != 0 {
		t.Error("an invite with no email was mailed")
	}
	rec.FailWith(errors.New("the mail server said no"))
	body = invite("other@example.test")
	if !inviteLinkRe.MatchString(body) || !strings.Contains(body, "could not be sent, so send them the link below yourself") {
		t.Error("a failed email does not say so, or hides the link")
	}
	// Without mail, the link alone, and the form does not promise an email.
	f.e.srv.mail = nil
	if body := invite("third@example.test"); !inviteLinkRe.MatchString(body) || strings.Contains(body, "emailed") || strings.Contains(body, "we email it to them") {
		t.Error("without mail the page still speaks of email")
	}
}
